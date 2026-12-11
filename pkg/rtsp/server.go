package rtsp

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"

	"github.com/AlexxIT/go2rtc/pkg/core"
	"github.com/AlexxIT/go2rtc/pkg/tcp"
)

var FailedAuth = errors.New("failed authentication")

func NewServer(conn net.Conn) *Conn {
	return &Conn{
		Connection: core.Connection{
			ID:         core.NewID(),
			FormatName: "rtsp",
			Protocol:   "rtsp+tcp",
			RemoteAddr: conn.RemoteAddr().String(),
		},
		conn:            conn,
		reader:          bufio.NewReader(conn),
		lastTimestamp:   make(map[byte]uint32), // channel -> last timestamp
		timestampOffset: make(map[byte]uint32), // channel -> constant timestamp offset after reconnect
		lastSeq:         make(map[byte]uint16), // channel -> last sequence number
		seqOffset:       make(map[byte]uint16), // channel -> constant seq offset after reconnect
	}
}

func (c *Conn) Auth(username, password string) {
	info := url.UserPassword(username, password)
	c.auth = tcp.NewAuth(info)
}

func (c *Conn) Accept() error {
	for {
		req, err := c.ReadRequest()
		if err != nil {
			return err
		}

		if c.URL == nil {
			c.URL = req.URL
			c.UserAgent = req.Header.Get("User-Agent")
		}

		c.Fire(req)

		valid, empty := c.auth.Validate(req)
		if !valid && !empty && c.Authorize != nil {
			valid = c.Authorize(req)
		}
		if !valid {
			res := &tcp.Response{
				Status:  "401 Unauthorized",
				Header:  map[string][]string{"Www-Authenticate": {`Basic realm="go2rtc"`}},
				Request: req,
			}
			if err = c.WriteResponse(res); err != nil {
				return err
			}
			if empty {
				// eliminate false positive: ffmpeg sends first request without
				// authorization header even if the user provides credentials
				continue
			}
			return FailedAuth
		}

		// Receiver: OPTIONS > DESCRIBE > SETUP... > PLAY > TEARDOWN
		// Sender: OPTIONS > ANNOUNCE > SETUP... > RECORD > TEARDOWN
		switch req.Method {
		case MethodOptions:
			res := &tcp.Response{
				Header: map[string][]string{
					"Public": {"OPTIONS, SETUP, TEARDOWN, DESCRIBE, PLAY, PAUSE, ANNOUNCE, RECORD"},
				},
				Request: req,
			}
			if err = c.WriteResponse(res); err != nil {
				return err
			}

		case MethodAnnounce:
			if req.Header.Get("Content-Type") != "application/sdp" {
				return errors.New("wrong content type")
			}

			medias, err := UnmarshalSDP(req.Body)
			if err != nil {
				return err
			}

			for _, media := range medias {
				if len(media.Codecs) == 0 {
					return errors.New("SDP media has no codecs")
				}
			}

			c.infoMu.Lock()
			c.SDP = string(req.Body) // for info
			c.Medias = medias
			c.latm = unpackLATM(medias)
			// TODO: fix someday...
			for i, media := range c.Medias {
				track := core.NewReceiver(media, media.Codecs[0])
				track.ID = byte(i * 2)
				c.Receivers = append(c.Receivers, track)
			}
			latm := c.latm
			receivers := c.Receivers
			c.infoMu.Unlock()

			for _, track := range receivers {
				if latm[track.Media] {
					c.repackLATM(track.ID, track)
				}
			}

			c.mode = core.ModePassiveProducer
			c.streamURL(req)
			c.Fire(MethodAnnounce)

			res := &tcp.Response{Request: req}
			if err = c.WriteResponse(res); err != nil {
				return err
			}

		case MethodDescribe:
			c.mode = core.ModePassiveConsumer
			c.streamURL(req)
			c.Fire(MethodDescribe)

			if c.Senders == nil {
				res := &tcp.Response{
					Status:  "404 Not Found",
					Request: req,
				}
				return c.WriteResponse(res)
			}

			res := &tcp.Response{
				Header: map[string][]string{
					"Content-Type": {"application/sdp"},
				},
				Request: req,
			}

			// convert tracks to real output medias medias
			var medias []*core.Media
			for i, track := range c.Senders {
				media := &core.Media{
					Kind:      core.GetKind(track.Codec.Name),
					Direction: core.DirectionRecvonly,
					Codecs:    []*core.Codec{track.Codec},
					ID:        "trackID=" + strconv.Itoa(i),
				}
				medias = append(medias, media)
			}

			for i, track := range c.Receivers {
				media := &core.Media{
					Kind:      core.GetKind(track.Codec.Name),
					Direction: core.DirectionSendonly,
					Codecs:    []*core.Codec{track.Codec},
					ID:        "trackID=" + strconv.Itoa(i+len(c.Senders)),
				}
				medias = append(medias, media)
			}

			res.Body, err = core.MarshalSDP(c.SessionName, medias)
			if err != nil {
				return err
			}

			c.infoMu.Lock()
			c.SDP = string(res.Body) // for info
			c.infoMu.Unlock()

			if err = c.WriteResponse(res); err != nil {
				return err
			}

		case MethodSetup:
			res := &tcp.Response{
				Header:  map[string][]string{},
				Request: req,
			}

			// Test if client requests TCP transport, otherwise return 461 Transport not supported
			// This allows smart clients who initially requested UDP to fall back on TCP transport
			if tr := tcpTransport(req.Header.Get("Transport")); tr != "" {
				// one session for all tracks: the SETUP of each further track
				// joins the session of the first one
				if c.session == "" {
					c.session = core.RandString(8, 10)
				}
				c.state.Store(StateSetup)

				if c.mode == core.ModePassiveConsumer {
					if i := reqTrackID(req); i >= 0 && i < len(c.Senders)+len(c.Receivers) {
						if i < len(c.Senders) {
							c.Senders[i].Media.ID = MethodSetup
						} else {
							receiverIdx := i - len(c.Senders)
							c.Receivers[receiverIdx].Media.ID = MethodSetup
							// Update receiver's channel ID to match the interleaved channel
							// This is critical for backchannel: handleRawPacket routes data
							// based on receiver.ID matching the incoming channel number
							c.Receivers[receiverIdx].ID = byte(i * 2)
						}
						tr = fmt.Sprintf("RTP/AVP/TCP;unicast;interleaved=%d-%d", i*2, i*2+1)
						res.Header.Set("Transport", tr)
					} else {
						res.Status = "400 Bad Request"
					}
				} else {
					res.Header.Set("Transport", tr)
				}
			} else {
				res.Status = "461 Unsupported transport"
			}

			if err = c.WriteResponse(res); err != nil {
				return err
			}

		case MethodRecord, MethodPlay:
			if c.mode == core.ModePassiveConsumer {
				// stop unconfigured senders
				for _, track := range c.Senders {
					if track.Media.ID != MethodSetup {
						track.Close()
					} else {
						track.Start()
					}
				}
			}

			res := &tcp.Response{Request: req}
			err = c.WriteResponse(res)
			c.playOK.Store(true)
			return err

		case MethodTeardown:
			res := &tcp.Response{Request: req}
			_ = c.WriteResponse(res)
			c.state.Store(StateNone)
			conn, _ := c.netIO()
			return conn.Close()

		default:
			return fmt.Errorf("unsupported method: %s", req.Method)
		}
	}
}

func reqTrackID(req *tcp.Request) int {
	var s string
	if req.URL.RawQuery != "" {
		s = req.URL.RawQuery
	} else {
		s = req.URL.Path
	}
	if i := strings.LastIndexByte(s, '='); i > 0 {
		if i, err := strconv.Atoi(s[i+1:]); err == nil {
			return i
		}
	}
	return -1
}

// tcpTransport returns the TCP interleaved one of the transports a client
// lists in the order of its preference (RFC 2326 12.39), or none
func tcpTransport(header string) string {
	for tr := range strings.SplitSeq(header, ",") {
		if tr = strings.TrimSpace(tr); strings.HasPrefix(tr, "RTP/AVP/TCP") {
			return tr
		}
	}
	return ""
}

// streamURL takes the URL of the first DESCRIBE or ANNOUNCE as the one of the
// connection: it names the stream. The first request of a client may be
// OPTIONS * or for the bare server URL (RFC 2326 10.1). A DESCRIBE again stays
// with the stream the connection is attached to.
func (c *Conn) streamURL(req *tcp.Request) {
	if !c.streamNamed {
		c.streamNamed = true
		c.URL = req.URL
	}
}
