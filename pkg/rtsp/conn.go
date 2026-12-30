package rtsp

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/AlexxIT/go2rtc/pkg/core"
	"github.com/AlexxIT/go2rtc/pkg/tcp"
	"github.com/pion/rtp"
)

type Conn struct {
	core.Connection
	core.Listener

	// public

	Backchannel bool
	Keepalive   int    // keepalive interval in seconds, 0 - auto, -1 - disabled
	Keyframe    string // how video tracks request keyframes
	Media       string
	OnClose     func() error
	PacketSize  uint16
	SessionName string
	// Timeout bounds the wait for media in seconds; HandshakeTimeout bounds
	// each RTSP request/response exchange. Zero means the package default.
	Timeout          int
	HandshakeTimeout int
	Transport        string // custom transport support, ex. RTSP over WebSocket

	UseGOP bool

	URL *url.URL

	// Authorize decides a request whose login is not the one set by Auth
	Authorize func(req *tcp.Request) bool
	// ListenOnly: the login may not talk, a server gives it no backchannel
	ListenOnly bool

	// streamNamed: a DESCRIBE or ANNOUNCE set URL, it names the stream
	streamNamed bool

	// internal

	auth        *tcp.Auth
	backchannel atomic.Pointer[Conn] // separate session for backchannel, added while playing
	conn        net.Conn
	firstAddr   net.Addr // where the first Dial went, a redirect may lead elsewhere
	keepalive   int
	mode        core.Mode
	playOK      atomic.Bool // set by the reading side, read by the sender goroutines
	playErr     error
	reader      *bufio.Reader
	ioMu        sync.RWMutex // guards conn and reader, which Dial swaps on reconnect
	sequence    int
	session     string
	uri         string

	state   atomicState
	stateMu sync.Mutex // serializes the transitions that depend on state

	// infoMu guards the Connection fields the API marshals: a reconnect sets
	// them up again while the session is visible, and the counters run with
	// the traffic. Never held across I/O, stateMu is.
	infoMu sync.Mutex

	writeMu sync.Mutex // one RTSP message or interleaved batch at a time

	udpConn []*net.UDPConn
	udpAddr []*net.UDPAddr

	lastTimestamp   map[byte]uint32
	lastSeq         map[byte]uint16
	timestampOffset map[byte]uint32
	seqOffset       map[byte]uint16
	trackMu         sync.Mutex

	// latm are the medias whose MP4A-LATM codec is offered as AAC, guarded
	// by infoMu; latmPay repacks the packets of their channels, by trackMu
	latm    map[*core.Media]bool
	latmPay map[byte]core.HandlerFunc

	keyframeNext atomic.Int64 // earliest time of the next RequestKeyframe
	keyframeChan atomic.Uint32
	keyframeSSRC atomic.Uint32
	firSeq       atomic.Uint32
}

// ErrBackchannelBusy: the camera refused the talk track, typically because
// another session holds its single backchannel (Dahua/Amcrest).
var ErrBackchannelBusy = errors.New("rtsp: backchannel is busy")

const (
	ProtoRTSP      = "RTSP/1.0"
	MethodOptions  = "OPTIONS"
	MethodSetup    = "SETUP"
	MethodTeardown = "TEARDOWN"
	MethodDescribe = "DESCRIBE"
	MethodPlay     = "PLAY"
	MethodPause    = "PAUSE"
	MethodAnnounce = "ANNOUNCE"
	MethodRecord   = "RECORD"
)

type State byte

func (s State) String() string {
	switch s {
	case StateNone:
		return "NONE"
	case StateConn:
		return "CONN"
	case StateSetup:
		return MethodSetup
	case StatePlay:
		return MethodPlay
	}
	return strconv.Itoa(int(s))
}

const (
	StateNone State = iota
	StateConn
	StateSetup
	StatePlay
)

// atomicState holds the connection State. The sender goroutines check it on
// every packet without stateMu, which Start holds during the PLAY round trip,
// so every read and write is atomic.
type atomicState struct{ v atomic.Uint32 }

func (s *atomicState) Load() State   { return State(s.v.Load()) }
func (s *atomicState) Store(v State) { s.v.Store(uint32(v)) }

func (c *Conn) Handle() (err error) {
	c.stateMu.Lock()
	mode := c.mode
	keepalive := c.keepalive
	udpConns := c.udpConn
	c.stateMu.Unlock()

	var timeout time.Duration

	switch mode {
	case core.ModeActiveProducer:
		var keepaliveDT time.Duration

		switch {
		case c.Keepalive > 0:
			keepaliveDT = time.Duration(c.Keepalive) * time.Second
		case c.Keepalive < 0:
			// disabled: some servers break when they get a request while streaming
		case keepalive > 5:
			keepaliveDT = time.Duration(keepalive-5) * time.Second
		default:
			keepaliveDT = 25 * time.Second
		}

		if keepaliveDT > 0 {
			ctx, cancel := context.WithCancel(context.Background())
			go c.handleKeepalive(ctx, keepaliveDT)
			defer cancel()
		}

		if c.Timeout == 0 {
			// polling frames from remote RTSP Server (ex Camera)
			timeout = time.Second * 5

			if receivers, _ := c.tracks(); len(receivers) == 0 || c.Transport == "udp" {
				// if we only send audio to camera
				// https://github.com/AlexxIT/go2rtc/issues/659
				timeout += keepaliveDT
			}
		} else {
			timeout = time.Second * time.Duration(c.Timeout)
		}

	case core.ModePassiveProducer:
		// polling frames from remote RTSP Client (ex FFmpeg)
		if c.Timeout == 0 {
			timeout = time.Second * 15
		} else {
			timeout = time.Second * time.Duration(c.Timeout)
		}

	case core.ModePassiveConsumer:
		// pushing frames to remote RTSP Client (ex VLC)
		timeout = time.Second * 60

	default:
		return fmt.Errorf("wrong RTSP conn mode: %d", mode)
	}

	for i, udpConn := range udpConns {
		go c.handleUDPData(udpConn, byte(i))
	}

	// The loop stays on the connection it started with. A reconnect (SETUP
	// during PLAY) swaps c.conn and c.reader under it: reading the fields
	// again would pull bytes from the new session while the handshake reads
	// its responses there. The old connection is closed by then, so this
	// loop gets an error and ends, and Start plays the new session.
	conn, reader := c.netIO()

	for c.state.Load() != StateNone {
		ts := time.Now()

		_ = conn.SetReadDeadline(ts.Add(timeout))

		if err = c.handleTCPData(conn, reader); err != nil {
			return
		}
	}

	return
}

func (c *Conn) handleKeepalive(ctx context.Context, d time.Duration) {
	ticker := time.NewTicker(d)
	for {
		select {
		case <-ticker.C:
			req := &tcp.Request{Method: MethodOptions, URL: c.URL}
			if err := c.WriteRequest(req); err != nil {
				return
			}
		case <-ctx.Done():
			return
		}
	}
}

func (c *Conn) handleUDPData(conn *net.UDPConn, channel byte) {
	// TODO: handle timeouts and drop TCP connection after any error

	for {
		// TP-Link Tapo camera has crazy 10000 bytes packet size
		buf := make([]byte, 10240)

		n, _, err := conn.ReadFromUDP(buf)
		if err != nil {
			return
		}

		if err = c.handleRawPacket(channel, buf[:n]); err != nil {
			return
		}
	}
}

func (c *Conn) handleTCPData(conn net.Conn, reader *bufio.Reader) error {
	// we can read:
	// 1. RTP interleaved: `$` + 1B channel number + 2B size
	// 2. RTSP response:   RTSP/1.0 200 OK
	// 3. RTSP request:    OPTIONS ...
	var buf4 []byte // `$` + 1B channel number + 2B size
	var err error

	buf4, err = reader.Peek(4)
	if err != nil {
		return err
	}

	var channel byte
	var size uint16

	if buf4[0] != '$' {
		switch string(buf4) {
		case "RTSP":
			var res *tcp.Response
			if res, err = c.readResponse(conn, reader); err != nil {
				return err
			}
			c.Fire(res)
			// for playing backchannel only after OK response on play
			c.playOK.Store(true)
			return nil

		case "OPTI", "TEAR", "DESC", "SETU", "PLAY", "PAUS", "RECO", "ANNO", "GET_", "SET_":
			var req *tcp.Request
			if req, err = c.readRequest(conn, reader); err != nil {
				return err
			}
			c.Fire(req)
			if req.Method == MethodOptions {
				res := &tcp.Response{Request: req}
				if err = c.writeResponse(conn, res); err != nil {
					return err
				}
			}
			return nil

		default:
			c.Fire("RTSP wrong input")

			for i := 0; ; i++ {
				// search next start symbol
				if _, err = reader.ReadBytes('$'); err != nil {
					return err
				}

				if channel, err = reader.ReadByte(); err != nil {
					return err
				}

				// TODO: better check maximum good channel ID
				if channel >= 20 {
					continue
				}

				buf4 = make([]byte, 2)
				if _, err = io.ReadFull(reader, buf4); err != nil {
					return err
				}

				// check if size good for RTP
				size = binary.BigEndian.Uint16(buf4)
				if size <= 1500 {
					break
				}

				// 10 tries to find good packet
				if i >= 10 {
					return fmt.Errorf("RTSP wrong input")
				}
			}
		}
	} else {
		// hope that the odd channels are always RTCP
		channel = buf4[1]

		// get data size
		size = binary.BigEndian.Uint16(buf4[2:])

		// skip 4 bytes from reader.Peek
		if _, err = reader.Discard(4); err != nil {
			return err
		}
	}

	// init memory for data
	buf := make([]byte, size)
	if _, err = io.ReadFull(reader, buf); err != nil {
		return err
	}

	c.addRecv(int(size))

	return c.handleRawPacket(channel, buf)
}

func (c *Conn) handleRawPacket(channel byte, buf []byte) error {
	if channel&1 == 0 {
		packet := &rtp.Packet{}
		if err := packet.Unmarshal(buf); err != nil {
			return err
		}
		if c.keyframeChan.Load() == uint32(channel) {
			c.keyframeSSRC.Store(packet.SSRC)
		}

		receivers, _ := c.tracks()

		// Detect and fix timestamp resets after reconnect
		// Some cameras (e.g., Tapo) reset RTP timestamp to 0 after reconnect,
		// which causes "non monotonically increasing dts" in clients
		c.trackMu.Lock()

		// Calculate offset on first packet with timestamp=0 after reconnect
		if packet.Timestamp == 0 && c.timestampOffset[channel] == 0 {
			if lastTS := c.lastTimestamp[channel]; lastTS > 0 {
				var offsetTs uint32 = 0

				for _, r := range receivers {
					if r.ID == channel {
						offsetTs = r.Codec.ClockRate / 10 // 100ms
						break
					}
				}

				c.timestampOffset[channel] = lastTS + offsetTs
			}
		}
		if packet.SequenceNumber == 0 && c.seqOffset[channel] == 0 {
			if lastSeq := c.lastSeq[channel]; lastSeq > 0 {
				c.seqOffset[channel] = lastSeq + 1
			}
		}

		packet.Timestamp += c.timestampOffset[channel]
		packet.SequenceNumber += c.seqOffset[channel]

		c.lastTimestamp[channel] = packet.Timestamp
		c.lastSeq[channel] = packet.SequenceNumber

		latm := c.latmPay[channel]

		c.trackMu.Unlock()

		if latm != nil {
			latm(packet)
			return nil
		}

		for _, receiver := range receivers {
			if receiver.ID == channel {
				receiver.WriteRTP(packet)
				break
			}
		}
	} else {
		msg := &RTCP{Channel: channel}

		if err := msg.Header.Unmarshal(buf); err != nil {
			return nil
		}

		//var err error
		//msg.Packets, err = rtcp.Unmarshal(buf)
		//if err != nil {
		//	return nil
		//}

		c.Fire(msg)
	}

	return nil
}

// handshakeTimeout returns the deadline used for RTSP command request/response
// exchanges (DESCRIBE, SETUP, PLAY, ...). A slow-waking camera needs more time
// here without the media timeout changing (ex. rtsp://...#handshake_timeout=30).
func (c *Conn) handshakeTimeout() time.Duration {
	if c.HandshakeTimeout > 0 {
		return time.Second * time.Duration(c.HandshakeTimeout)
	}
	return core.ConnDeadline
}

func (c *Conn) WriteRequest(req *tcp.Request) error {
	if req.Proto == "" {
		req.Proto = ProtoRTSP
	}

	if req.Header == nil {
		req.Header = make(map[string][]string)
	}

	c.sequence++
	// important to send case sensitive CSeq
	// https://github.com/AlexxIT/go2rtc/issues/7
	req.Header["CSeq"] = []string{strconv.Itoa(c.sequence)}

	c.auth.Write(req)

	if c.session != "" {
		req.Header.Set("Session", c.session)
	}

	// ONVIF Streaming Specification 5.3.1 requires the backchannel tag in
	// requests that use this feature.
	if c.Backchannel {
		req.Header.Set("Require", "www.onvif.org/ver20/backchannel")
	}

	if req.Body != nil {
		val := strconv.Itoa(len(req.Body))
		req.Header.Set("Content-Length", val)
	}

	c.Fire(req)

	conn, _ := c.netIO()
	return c.write(conn, []byte(req.String()))
}

func (c *Conn) ReadRequest() (*tcp.Request, error) {
	return c.readRequest(c.netIO())
}

func (c *Conn) readRequest(conn net.Conn, reader *bufio.Reader) (*tcp.Request, error) {
	if err := conn.SetReadDeadline(time.Now().Add(c.handshakeTimeout())); err != nil {
		return nil, err
	}
	return tcp.ReadRequest(reader)
}

func (c *Conn) WriteResponse(res *tcp.Response) error {
	conn, _ := c.netIO()
	return c.writeResponse(conn, res)
}

func (c *Conn) writeResponse(conn net.Conn, res *tcp.Response) error {
	if res.Proto == "" {
		res.Proto = ProtoRTSP
	}

	if res.Status == "" {
		res.Status = "200 OK"
	}

	if res.Header == nil {
		res.Header = make(map[string][]string)
	}

	if res.Request != nil && res.Request.Header != nil {
		seq := res.Request.Header.Get("CSeq")
		if seq != "" {
			res.Header["CSeq"] = []string{seq}
		}
	}

	if c.session != "" {
		if res.Request != nil && res.Request.Method == MethodSetup {
			res.Header.Set("Session", c.session+";timeout=60")
		} else {
			res.Header.Set("Session", c.session)
		}
	}

	if res.Body != nil {
		val := strconv.Itoa(len(res.Body))
		res.Header.Set("Content-Length", val)
	}

	c.Fire(res)

	return c.write(conn, []byte(res.String()))
}

func (c *Conn) ReadResponse() (*tcp.Response, error) {
	return c.readResponse(c.netIO())
}

func (c *Conn) readResponse(conn net.Conn, reader *bufio.Reader) (*tcp.Response, error) {
	if err := conn.SetReadDeadline(time.Now().Add(c.handshakeTimeout())); err != nil {
		return nil, err
	}
	return tcp.ReadResponse(reader)
}

// netIO returns the current connection and its reader.
func (c *Conn) netIO() (net.Conn, *bufio.Reader) {
	c.ioMu.RLock()
	defer c.ioMu.RUnlock()
	return c.conn, c.reader
}

// tracks returns Receivers and Senders: GetTrack and AddTrack append to them
// while the session reads packets and Stop runs elsewhere. append never
// touches what an earlier slice header covers, so the caller can range freely.
func (c *Conn) tracks() ([]*core.Receiver, []*core.Sender) {
	c.infoMu.Lock()
	defer c.infoMu.Unlock()
	return c.Receivers, c.Senders
}

func (c *Conn) addRecv(n int) {
	c.infoMu.Lock()
	c.Recv += n
	c.infoMu.Unlock()
}

func (c *Conn) addSend(n int) {
	c.infoMu.Lock()
	c.Send += n
	c.infoMu.Unlock()
}

// write sends one whole RTSP message or interleaved RTP batch.
// A failed or short write leaves part of a message on the wire. Anything sent
// after it would be read by the peer as the missing tail and break its framing,
// so the connection is closed instead.
func (c *Conn) write(conn net.Conn, b []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	err := conn.SetWriteDeadline(time.Now().Add(c.handshakeTimeout()))

	if err == nil {
		var n int
		n, err = conn.Write(b)
		if err == nil && n < len(b) {
			err = io.ErrShortWrite
		}
	}

	if err != nil {
		_ = conn.Close()
	}
	return err
}
