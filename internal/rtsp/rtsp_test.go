package rtsp

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/AlexxIT/go2rtc/internal/streams"
	"github.com/AlexxIT/go2rtc/pkg/core"
	"github.com/AlexxIT/go2rtc/pkg/rtsp"
	"github.com/AlexxIT/go2rtc/pkg/tcp"
	"github.com/stretchr/testify/require"
)

const (
	sdpVideo = "v=0\r\no=- 0 0 IN IP4 127.0.0.1\r\ns=-\r\nt=0 0\r\n" +
		"m=video 0 RTP/AVP 96\r\na=rtpmap:96 H264/90000\r\na=control:track1\r\n"
	sdpTalk = sdpVideo + "m=audio 0 RTP/AVP 8\r\na=rtpmap:8 PCMA/8000\r\na=sendonly\r\na=control:track2\r\n"
)

// testCamera answers each DESCRIBE with the SDP for the n-th connection, from
// 1, or with 404 for none. It reports the connections the client closed.
type testCamera struct {
	ln     net.Listener
	dialed atomic.Int32
	closed chan int32
}

func newTestCamera(t *testing.T, sdps ...string) *testCamera {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	cam := &testCamera{ln: ln, closed: make(chan int32, 10)}

	var wg sync.WaitGroup
	var mu sync.Mutex
	var open []net.Conn
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		for _, conn := range open {
			_ = conn.Close()
		}
		mu.Unlock()
		wg.Wait()
	})

	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			open = append(open, conn)
			mu.Unlock()
			n := cam.dialed.Add(1)
			wg.Add(1)
			go func() {
				defer wg.Done()
				cam.serve(conn, n, sdps)
			}()
		}
	}()
	return cam
}

func (cam *testCamera) serve(conn net.Conn, n int32, sdps []string) {
	r := bufio.NewReader(conn)
	for {
		req, err := tcp.ReadRequest(r)
		if err != nil {
			if closedByClient(err) {
				cam.closed <- n
			}
			return
		}

		res := "RTSP/1.0 200 OK\r\nCSeq: " + req.Header.Get("CSeq") + "\r\n"
		if req.Method == "DESCRIBE" {
			if int(n) <= len(sdps) && sdps[n-1] != "" {
				sdp := sdps[n-1]
				res += fmt.Sprintf("Content-Type: application/sdp\r\nContent-Length: %d\r\n\r\n%s", len(sdp), sdp)
			} else {
				res = "RTSP/1.0 404 Not Found\r\nCSeq: " + req.Header.Get("CSeq") + "\r\n\r\n"
			}
		} else {
			res += "\r\n"
		}
		if _, err = conn.Write([]byte(res)); err != nil {
			if closedByClient(err) {
				cam.closed <- n
			}
			return
		}
	}
}

// The client sends TEARDOWN and closes without waiting for the answer. That
// answer then meets a closed socket, so the camera sees the end either as EOF
// or as a reset. The test closing the connection is neither.
func closedByClient(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE)
}

func (cam *testCamera) url(query string) string {
	return "rtsp://" + cam.ln.Addr().String() + "/stream" + query
}

// closedConns returns the connections the client closed, once there are
// want of them, or after a while
func (cam *testCamera) closedConns(want int) (closed []int32) {
	timeout := time.After(time.Second)
	for len(closed) < want {
		select {
		case n := <-cam.closed:
			closed = append(closed, n)
		case <-timeout:
			return
		}
	}
	// none more
	select {
	case n := <-cam.closed:
		closed = append(closed, n)
	case <-time.After(50 * time.Millisecond):
	}
	slices.Sort(closed)
	return
}

// Every DESCRIBE that fails leaves no connection behind: a camera counts an
// open one against its sessions until the process collects it, and refuses
// new clients when there are too many. Only the one that is returned stays.
func TestHandlerClosesFailedDescribes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		query  string
		sdps   []string
		ok     bool
		dialed int32
		closed []int32
	}{
		{"without backchannel", "#backchannel=0", nil, false, 1, []int32{1}},
		{"backchannel refused, then without", "", nil, false, 2, []int32{1, 2}},
		{"backchannel refused, then without works", "", []string{"", sdpVideo}, true, 2, []int32{1}},
		{"no talk track, then without", "", []string{sdpVideo}, false, 2, []int32{1, 2}},
		{"talk track", "", []string{sdpTalk}, true, 1, nil},
		// other options keep the backchannel on (#2723), only backchannel=0 turns it off
		{"options without backchannel, no talk track", "#timeout=10", []string{sdpVideo, sdpVideo}, true, 2, []int32{1}},
		{"options with backchannel=0", "#timeout=10#backchannel=0", []string{sdpVideo}, true, 1, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cam := newTestCamera(t, tc.sdps...)
			prod, err := rtspHandler(cam.url(tc.query))
			if tc.ok {
				require.NoError(t, err)
				t.Cleanup(func() { _ = prod.(io.Closer).Close() })
			} else {
				require.Error(t, err)
			}
			require.Equal(t, tc.dialed, cam.dialed.Load())
			require.Equal(t, tc.closed, cam.closedConns(len(tc.closed)))
		})
	}
}

// #keepalive reaches the connection: an interval in s, or -1 for none (#2746)
func TestHandlerKeepalive(t *testing.T) {
	for _, tc := range []struct {
		query     string
		keepalive int
	}{
		{"", 0},
		{"#keepalive=10", 10},
		{"#keepalive=-1", -1},
		{"#backchannel=0#keepalive=-1", -1},
	} {
		t.Run(tc.query, func(t *testing.T) {
			cam := newTestCamera(t, sdpVideo, sdpVideo)
			prod, err := rtspHandler(cam.url(tc.query))
			require.NoError(t, err)
			t.Cleanup(func() { _ = prod.(io.Closer).Close() })
			require.Equal(t, tc.keepalive, prod.(*rtsp.Conn).Keepalive)
		})
	}
}

// stubCamera is a source with an H264 track that sends nothing
type stubCamera struct {
	core.Connection
	stopped chan struct{}
	once    sync.Once
}

func (c *stubCamera) GetTrack(media *core.Media, codec *core.Codec) (*core.Receiver, error) {
	receiver := core.NewReceiver(media, codec)
	c.Receivers = append(c.Receivers, receiver)
	return receiver, nil
}

func (c *stubCamera) Start() error {
	<-c.stopped
	return nil
}

func (c *stubCamera) Stop() error {
	c.once.Do(func() { close(c.stopped) })
	return c.Connection.Stop()
}

func newStubStream(t *testing.T, name string) {
	streams.HandleFunc("rtspstubcam", func(string) (core.Producer, error) {
		return &stubCamera{
			Connection: core.Connection{Medias: []*core.Media{{
				Kind:      core.KindVideo,
				Direction: core.DirectionRecvonly,
				Codecs:    []*core.Codec{{Name: core.CodecH264, ClockRate: 90000, PayloadType: 96}},
			}}},
			stopped: make(chan struct{}),
		}, nil
	})
	_, err := streams.New(name, "rtspstubcam://"+name)
	require.NoError(t, err)
	t.Cleanup(func() { streams.Delete(name) })
}

// serveRTSP runs the handler of the RTSP server on a listener of its own
func serveRTSP(t *testing.T) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go tcpHandler(rtsp.NewServer(conn))
		}
	}()
	return ln.Addr().String()
}

func consumersOf(t *testing.T, name string) int {
	b, err := streams.Get(name).MarshalJSON()
	require.NoError(t, err)
	var info struct {
		Consumers []json.RawMessage `json:"consumers"`
	}
	require.NoError(t, json.Unmarshal(b, &info))
	return len(info.Consumers)
}

// A client may send DESCRIBE again on its connection (ex. Hikvision ISC). Each
// one attached the connection to the stream once more: the second answer
// listed every track twice, and the disconnect left one attachment behind,
// which kept the camera connected for nobody.
func TestDescribeAgainAttachesOnce(t *testing.T) {
	newStubStream(t, "describe")
	addr := serveRTSP(t)

	conn, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
	reader := bufio.NewReader(conn)

	describe := func(cseq int) string {
		_, err := fmt.Fprintf(conn, "DESCRIBE rtsp://%s/describe?video RTSP/1.0\r\nCSeq: %d\r\nAccept: application/sdp\r\n\r\n", addr, cseq)
		require.NoError(t, err)
		res, err := tcp.ReadResponse(reader)
		require.NoError(t, err)
		require.Equal(t, 200, res.StatusCode)
		return string(res.Body)
	}

	first := describe(1)
	require.Equal(t, first, describe(2))
	require.Equal(t, 1, consumersOf(t, "describe"))

	require.NoError(t, conn.Close())
	require.Eventually(t, func() bool {
		return consumersOf(t, "describe") == 0
	}, 2*time.Second, 10*time.Millisecond, "an attachment outlived the client")
}

// A saved config changes the login, the packet size and the default query for
// the next client of the server, without a restart of go2rtc
func TestServerConfigOfSavedConfig(t *testing.T) {
	before := serverConfig.Load()
	t.Cleanup(func() { serverConfig.Store(before) })

	reloadServerConfig([]byte("rtsp:\n  username: cam\n  password: secret\n  pkt_size: 1200\n  default_query: video\n"))
	conf := serverConfig.Load()
	require.Equal(t, "cam", conf.username)
	require.Equal(t, "secret", conf.password)
	require.Equal(t, uint16(1200), conf.packetSize)
	require.Len(t, conf.medias, 1)
	require.Equal(t, core.KindVideo, conf.medias[0].Kind)

	// without the block: no login, the default query of go2rtc
	reloadServerConfig([]byte("streams: {}\n"))
	conf = serverConfig.Load()
	require.Empty(t, conf.username)
	require.Zero(t, conf.packetSize)
	require.Len(t, conf.medias, 2)

	// a config that is no YAML for the module changes nothing
	reloadServerConfig([]byte("rtsp:\n  username: [cam]\n"))
	require.Same(t, conf, serverConfig.Load())
}

type authorizerCall struct{ user, pass, stream string }

// serveRTSPWithLogin runs the server with the login cam:secret, as for a client
// from the network, and an authorizer that allows the login tok:good
func serveRTSPWithLogin(t *testing.T, allow func(stream string) bool) (string, chan authorizerCall) {
	calls := make(chan authorizerCall, 10)
	SetAuthorizer(func(user, pass, stream string) Reader {
		calls <- authorizerCall{user, pass, stream}
		if user != "tok" || pass != "good" || (stream != "" && !allow(stream)) {
			return Reader{}
		}
		return Reader{Tag: "rtsp:tok", ListenOnly: stream == "listen"}
	})
	t.Cleanup(func() { authorizer.Store(nil) })

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			c := rtsp.NewServer(conn)
			c.Auth("cam", "secret")
			c.Authorize = authorizeFunc(c)
			go tcpHandler(c)
		}
	}()
	return ln.Addr().String(), calls
}

type rtspClient struct {
	t      *testing.T
	conn   net.Conn
	reader *bufio.Reader
	addr   string
	cseq   int
}

func dialRTSP(t *testing.T, addr string) *rtspClient {
	conn, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
	return &rtspClient{t: t, conn: conn, reader: bufio.NewReader(conn), addr: addr}
}

func (c *rtspClient) send(method, path, login, extra string) int {
	c.cseq++
	auth := ""
	if login != "" {
		auth = "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(login)) + "\r\n"
	}
	_, err := fmt.Fprintf(c.conn, "%s rtsp://%s/%s RTSP/1.0\r\nCSeq: %d\r\n%s%s\r\n", method, c.addr, path, c.cseq, auth, extra)
	require.NoError(c.t, err)
	res, err := tcp.ReadResponse(c.reader)
	require.NoError(c.t, err)
	return res.StatusCode
}

func (c *rtspClient) closedByServer() bool {
	_, err := c.reader.ReadByte()
	return err != nil
}

func consumerTags(t *testing.T, name string) []string {
	b, err := streams.Get(name).MarshalJSON()
	require.NoError(t, err)
	var info struct {
		Consumers []struct {
			Tag string `json:"tag"`
		} `json:"consumers"`
	}
	require.NoError(t, json.Unmarshal(b, &info))
	tags := make([]string, 0, len(info.Consumers))
	for _, consumer := range info.Consumers {
		tags = append(tags, consumer.Tag)
	}
	return tags
}

func consumersThatTalk(t *testing.T, name string) []bool {
	b, err := streams.Get(name).MarshalJSON()
	require.NoError(t, err)
	var info struct {
		Consumers []struct {
			Medias []string `json:"medias"`
		} `json:"consumers"`
	}
	require.NoError(t, json.Unmarshal(b, &info))
	talk := make([]bool, 0, len(info.Consumers))
	for _, consumer := range info.Consumers {
		talk = append(talk, strings.Contains(strings.Join(consumer.Medias, "\n"), core.DirectionRecvonly))
	}
	return talk
}

func TestConfiguredLoginNeedsNoAuthorizer(t *testing.T) {
	newStubStream(t, "global")
	addr, calls := serveRTSPWithLogin(t, func(string) bool { return false })

	client := dialRTSP(t, addr)
	require.Equal(t, 401, client.send("DESCRIBE", "global?video&tag=mine", "", ""))
	require.Equal(t, 200, client.send("DESCRIBE", "global?video&tag=mine", "cam:secret", ""))
	require.Equal(t, []string{"mine"}, consumerTags(t, "global"))
	require.Empty(t, calls)
}

func TestAuthorizedLoginReadsTheStreamItWasAllowed(t *testing.T) {
	newStubStream(t, "allowed")
	addr, calls := serveRTSPWithLogin(t, func(stream string) bool { return stream == "allowed" })

	client := dialRTSP(t, addr)
	require.Equal(t, 200, client.send("OPTIONS", "allowed", "tok:good", ""))
	require.Equal(t, authorizerCall{"tok", "good", ""}, <-calls)

	// the client cannot pick the tag, the server ends readers by it
	require.Equal(t, 200, client.send("DESCRIBE", "allowed?video&tag=mine", "tok:good", ""))
	require.Equal(t, authorizerCall{"tok", "good", "allowed"}, <-calls)
	require.Equal(t, []string{"rtsp:tok"}, consumerTags(t, "allowed"))

	require.Equal(t, 200, client.send("SETUP", "allowed/trackID=0", "tok:good", "Transport: RTP/AVP/TCP;unicast;interleaved=0-1\r\n"))
	require.Equal(t, 200, client.send("DESCRIBE", "allowed?video", "tok:good", ""))
	require.Empty(t, calls)

	require.Equal(t, 401, client.send("OPTIONS", "allowed", "cam:secret2", ""))
	require.True(t, client.closedByServer())
}

func TestListenOnlyLoginGetsNoBackchannel(t *testing.T) {
	newStubStream(t, "listen")
	newStubStream(t, "talk")
	addr, _ := serveRTSPWithLogin(t, func(string) bool { return true })

	require.Equal(t, 200, dialRTSP(t, addr).send("DESCRIBE", "listen?video&backchannel=pcma", "tok:good", ""))
	require.Equal(t, 200, dialRTSP(t, addr).send("DESCRIBE", "talk?video&backchannel=pcma", "tok:good", ""))
	require.Equal(t, 200, dialRTSP(t, addr).send("DESCRIBE", "listen?video&backchannel=pcma", "cam:secret", ""))

	require.Equal(t, []bool{false, true}, consumersThatTalk(t, "listen"))
	require.Equal(t, []bool{true}, consumersThatTalk(t, "talk"))
}

func TestAuthorizerRefusals(t *testing.T) {
	newStubStream(t, "private")
	addr, _ := serveRTSPWithLogin(t, func(string) bool { return false })

	cases := []struct{ name, method, login string }{
		{"stream refused", "DESCRIBE", "tok:good"},
		{"wrong password", "OPTIONS", "tok:bad"},
		{"publishing", "ANNOUNCE", "tok:good"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := dialRTSP(t, addr)
			require.Equal(t, 401, client.send(tc.method, "private", tc.login, ""))
			require.True(t, client.closedByServer())
		})
	}
	require.Empty(t, consumerTags(t, "private"))

	authorizer.Store(nil)
	client := dialRTSP(t, addr)
	require.Equal(t, 401, client.send("OPTIONS", "private", "tok:good", ""))
}
