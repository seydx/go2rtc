package rtsp

import (
	"bufio"
	"fmt"
	"net"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AlexxIT/go2rtc/pkg/tcp"
	"github.com/stretchr/testify/require"
)

const (
	basicUserPass   = "Basic dXNlcjpwYXNz" // user:pass
	resUnauthorized = "RTSP/1.0 401 Unauthorized\r\nWWW-Authenticate: Basic realm=\"test\""
	resOK           = "RTSP/1.0 200 OK"
)

// fakeServer answers every request with reply. conn numbers the connections
// from 1, a redirect dials a new one.
type fakeServer struct {
	ln    net.Listener
	conns atomic.Int32
}

func newFakeServer(t *testing.T, reply func(conn int32, req *tcp.Request) string) *fakeServer {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	s := &fakeServer{ln: ln}

	var wg sync.WaitGroup
	var mu sync.Mutex
	var open []net.Conn
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		for _, conn := range open {
			_ = conn.Close() // the client may still hold it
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
			n := s.conns.Add(1)
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer conn.Close()
				r := bufio.NewReader(conn)
				for {
					req, err := tcp.ReadRequest(r)
					if err != nil {
						return
					}
					res := reply(n, req) + "\r\nCSeq: " + req.Header.Get("CSeq") + "\r\n\r\n"
					if _, err = conn.Write([]byte(res)); err != nil {
						return
					}
				}
			}()
		}
	}()

	return s
}

func (s *fakeServer) port() string {
	return s.ln.Addr().(*net.TCPAddr).AddrPort().String()[len("127.0.0.1:"):]
}

func (s *fakeServer) url(path string) string {
	return "rtsp://127.0.0.1:" + s.port() + path
}

// A camera that redirects to itself is no reason to dial forever.
func TestRedirectLoopEnds(t *testing.T) {
	var server *fakeServer
	server = newFakeServer(t, func(conn int32, _ *tcp.Request) string {
		if conn > 10*maxRedirects {
			// the client didn't stop: end it before it runs out of ports
			return "RTSP/1.0 500 Internal Server Error"
		}
		return "RTSP/1.0 302 Found\r\nLocation: " + server.url("/stream")
	})

	client := NewClient(server.url("/stream"))
	require.NoError(t, client.Dial())
	require.EqualError(t, client.Options(), "rtsp: too many redirects")
	require.Equal(t, int32(1+maxRedirects), server.conns.Load(), "every redirect dials once")
}

// Every redirect dials anew, and the new connection authenticates again. The
// retry after the 401 is the same request: it keeps counting its redirects.
func TestRedirectLoopWithAuthEnds(t *testing.T) {
	for _, test := range []struct {
		name, user, challenge string
		authorized            func(req *tcp.Request) bool
	}{
		{
			"basic", "user:pass@", resUnauthorized,
			func(req *tcp.Request) bool { return req.Header.Get("Authorization") == basicUserPass },
		},
		{
			"tp-link", "", "RTSP/1.0 401 Unauthorized\r\nWWW-Authenticate: Digest realm=\"TP-LINK Streaming Media\"",
			func(req *tcp.Request) bool { return req.URL.Host == "127.0.0.1" }, // without the port
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var server *fakeServer
			server = newFakeServer(t, func(conn int32, req *tcp.Request) string {
				if conn > 10*maxRedirects {
					return "RTSP/1.0 500 Internal Server Error"
				}
				if !test.authorized(req) {
					return test.challenge
				}
				return "RTSP/1.0 302 Found\r\nLocation: " + server.url("/stream")
			})

			client := NewClient("rtsp://" + test.user + "127.0.0.1:" + server.port() + "/stream")
			require.NoError(t, client.Dial())
			require.EqualError(t, client.Options(), "rtsp: too many redirects")
			require.Equal(t, int32(1+maxRedirects), server.conns.Load())
		})
	}
}

// The redirects count per request. A reconnect dials the same Conn again, and
// a camera that redirects each dial once has to keep working however often
// the stream reconnects.
func TestRedirectEveryDialKeepsWorking(t *testing.T) {
	var server *fakeServer
	server = newFakeServer(t, func(conn int32, _ *tcp.Request) string {
		if conn%2 == 1 {
			return "RTSP/1.0 302 Found\r\nLocation: " + server.url("/stream")
		}
		return resOK
	})

	client := NewClient(server.url("/stream"))
	for range 2 * maxRedirects {
		require.NoError(t, client.Dial())
		require.NoError(t, client.Options())
	}
	require.Equal(t, int32(4*maxRedirects), server.conns.Load())
}

// A relative Location stays on the host of the request, and so do the
// credentials.
func TestRedirectRelativeLocationKeepsCredentials(t *testing.T) {
	var paths []string
	var mu sync.Mutex
	server := newFakeServer(t, func(_ int32, req *tcp.Request) string {
		if req.Header.Get("Authorization") != basicUserPass {
			return resUnauthorized
		}
		mu.Lock()
		paths = append(paths, req.URL.Path)
		mu.Unlock()
		if req.URL.Path == "/stream" {
			return "RTSP/1.0 302 Found\r\nLocation: /moved"
		}
		return resOK
	})

	client := NewClient("rtsp://user:pass@127.0.0.1:" + server.port() + "/stream")
	require.NoError(t, client.Dial())
	require.NoError(t, client.Options())

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []string{"/stream", "/moved"}, paths)
}

// Another host never sees the credentials: not in the URL, and not in the
// Authorization header the camera had asked for before it redirected.
func TestRedirectToOtherHostDropsCredentials(t *testing.T) {
	var leaked atomic.Bool
	other := newFakeServer(t, func(_ int32, req *tcp.Request) string {
		if req.Header.Get("Authorization") != "" {
			leaked.Store(true)
		}
		return resUnauthorized
	})
	camera := newFakeServer(t, func(_ int32, req *tcp.Request) string {
		if req.Header.Get("Authorization") != basicUserPass {
			return resUnauthorized
		}
		// same machine, another host name
		return "RTSP/1.0 302 Found\r\nLocation: rtsp://localhost:" + other.port() + "/stream"
	})

	client := NewClient("rtsp://user:pass@127.0.0.1:" + camera.port() + "/stream")
	require.NoError(t, client.Dial())
	require.EqualError(t, client.Options(), "user/pass not provided")
	require.Positive(t, other.conns.Load(), "the redirect reached the other host")
	require.False(t, leaked.Load(), "the other host got credentials")
	require.False(t, strings.Contains(client.uri, "pass"), "the redirected URL keeps no credentials")
}

// The new connection has no session yet: the one of the old connection
// stays behind with it.
func TestRedirectLeavesSessionBehind(t *testing.T) {
	var sessions []string
	var mu sync.Mutex
	other := newFakeServer(t, func(_ int32, req *tcp.Request) string {
		mu.Lock()
		sessions = append(sessions, req.Header.Get("Session"))
		mu.Unlock()
		return resOK
	})
	camera := newFakeServer(t, func(_ int32, req *tcp.Request) string {
		return "RTSP/1.0 302 Found\r\nLocation: " + other.url("/stream")
	})

	client := NewClient(camera.url("/stream"))
	require.NoError(t, client.Dial())
	client.session = "12345678" // a session the camera had set up
	_, err := client.Do(&tcp.Request{Method: MethodPlay, URL: client.URL})
	require.NoError(t, err)

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []string{""}, sessions)
}

func TestRedirectOrigin(t *testing.T) {
	for _, tt := range []struct {
		origin   string
		location string
		want     bool
	}{
		// Same server.
		{"rtsp://127.0.0.1:0", "rtsp://127.0.0.1:0", true},

		// Host names in any case.
		{"rtsp://LOCALHOST:0", "rtsp://localhost:0", true},

		// Different host or port.
		{"rtsp://127.0.0.2:0", "rtsp://127.0.0.1:0", false},
		{"rtsp://127.0.0.1:554", "rtsp://127.0.0.1:0", false},

		// TLS upgrade.
		{"rtsp://127.0.0.1:0", "rtsps://127.0.0.1:0", true},
		{"rtsp://127.0.0.1:0", "rtspx://127.0.0.1:0", true},

		// TLS downgrade.
		{"rtsps://127.0.0.1:0", "rtsp://127.0.0.1:0", false},
		{"rtspx://127.0.0.1:0", "rtsp://127.0.0.1:0", false},

		// Same TLS scheme.
		{"rtsps://127.0.0.1:0", "rtsps://127.0.0.1:0", true},
		{"rtspx://127.0.0.1:0", "rtspx://127.0.0.1:0", true},

		// Different TLS verification modes.
		{"rtsps://127.0.0.1:0", "rtspx://127.0.0.1:0", false},
		{"rtspx://127.0.0.1:0", "rtsps://127.0.0.1:0", false},
	} {
		t.Run(tt.origin+" -> "+tt.location, func(t *testing.T) {
			origin, err := url.Parse(tt.origin + "/stream")
			require.NoError(t, err)
			origin.User = url.UserPassword("user", "pass")

			client := NewClient(origin.String())
			client.auth = tcp.NewAuth(origin.User)

			origin.User = nil
			client.URL = origin

			conn, server := net.Pipe()
			defer conn.Close()
			defer server.Close()

			client.conn = conn
			client.reader = bufio.NewReader(conn)

			go func() {
				defer server.Close()

				if _, err := tcp.ReadRequest(bufio.NewReader(server)); err != nil {
					return
				}

				_, _ = fmt.Fprintf(server,
					"RTSP/1.0 302 Found\r\nLocation: %s/other\r\n\r\n",
					tt.location,
				)
			}()

			// Port zero is intentionally unreachable. Credentials are
			// already updated in client.uri before dialing the new server.
			require.Error(t, client.Options())

			u, err := url.Parse(client.uri)
			require.NoError(t, err)
			require.Equal(t, tt.want, u.User != nil)

			if tt.want {
				require.Equal(t, "user:pass", u.User.String())
			}
		})
	}
}

func TestRTSPRedirectDropsCredentials(t *testing.T) {
	listen := func() *net.TCPListener {
		ln, err := net.ListenTCP("tcp4", &net.TCPAddr{
			IP: net.IPv4(127, 0, 0, 1),
		})
		require.NoError(t, err)

		t.Cleanup(func() { _ = ln.Close() })
		require.NoError(t, ln.SetDeadline(time.Now().Add(5*time.Second)))

		return ln
	}

	first, second := listen(), listen()
	location := "rtsp://" + second.Addr().String() + "/stream"

	serve := func(ln *net.TCPListener, fn func(net.Conn) error) <-chan error {
		done := make(chan error, 1)

		go func() {
			conn, err := ln.Accept()
			if err == nil {
				defer conn.Close()

				err = conn.SetDeadline(time.Now().Add(5 * time.Second))
				if err == nil {
					err = fn(conn)
				}
			}

			done <- err
		}()

		return done
	}

	a := serve(first, func(conn net.Conn) error {
		r := bufio.NewReader(conn)

		if _, err := tcp.ReadRequest(r); err != nil {
			return err
		}

		res := &tcp.Response{
			Proto:  ProtoRTSP,
			Status: "401 Unauthorized",
			Header: map[string][]string{
				"Www-Authenticate": {`Basic realm="camera"`},
			},
		}
		if err := res.Write(conn); err != nil {
			return err
		}

		req, err := tcp.ReadRequest(r)
		if err != nil {
			return err
		}
		if req.Header.Get("Authorization") == "" {
			return fmt.Errorf("expected authentication at original origin")
		}

		// Location is not emitted by tcp.Response.Write.
		_, err = fmt.Fprintf(conn,
			"RTSP/1.0 302 Found\r\nLocation: %s\r\n\r\n",
			location,
		)
		return err
	})

	b := serve(second, func(conn net.Conn) error {
		req, err := tcp.ReadRequest(bufio.NewReader(conn))
		if err != nil {
			return err
		}
		if req.Header.Get("Authorization") != "" {
			return fmt.Errorf("authorization forwarded to another origin")
		}

		res := &tcp.Response{
			Proto:  ProtoRTSP,
			Status: "200 OK",
		}
		return res.Write(conn)
	})

	c := NewClient("rtsp://user:pass@" + first.Addr().String() + "/stream")
	require.NoError(t, c.Dial())
	defer func() { _ = c.conn.Close() }()

	require.NoError(t, c.Options())
	require.Equal(t, tcp.AuthNone, c.auth.Method)

	require.NoError(t, <-a)
	require.NoError(t, <-b)
}

// Another device may not send us on to this machine, the server here trusts
// its own callers. The address of the first dial counts for the reconnects too.
func TestRedirectToThisMachine(t *testing.T) {
	home := newFakeServer(t, func(_ int32, _ *tcp.Request) string { return resOK })
	camera := newFakeServer(t, func(_ int32, _ *tcp.Request) string {
		return "RTSP/1.0 302 Found\r\nLocation: " + home.url("/hidden")
	})

	client := NewClient(camera.url("/stream"))
	require.NoError(t, client.Dial())
	client.firstAddr = &net.TCPAddr{IP: net.IPv4(192, 0, 2, 10), Port: 554}
	require.ErrorIs(t, client.Options(), tcp.ErrLeadsHome)
	require.ErrorIs(t, client.Dial(), tcp.ErrLeadsHome)

	local := NewClient(camera.url("/stream"))
	require.NoError(t, local.Dial())
	require.NoError(t, local.Options(), "a source on this machine may stay here")
}
