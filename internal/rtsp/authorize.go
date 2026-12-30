package rtsp

import (
	"encoding/base64"
	"strings"
	"sync/atomic"

	"github.com/AlexxIT/go2rtc/pkg/rtsp"
	"github.com/AlexxIT/go2rtc/pkg/tcp"
)

// Reader is what the authorizer allows a login. An empty Tag refuses it.
type Reader struct {
	Tag        string
	ListenOnly bool
}

// Authorizer decides a login other than the configured one: for reading the
// named stream, or with an empty stream for the login alone.
type Authorizer func(user, pass, stream string) Reader

var authorizer atomic.Pointer[Authorizer]

func SetAuthorizer(fn Authorizer) {
	authorizer.Store(&fn)
}

// authorizeFunc checks the logins of one connection that the authorizer
// decides. Such a login only reads: the first DESCRIBE names the stream of the
// connection, so it is the one the authorizer is asked about.
func authorizeFunc(conn *rtsp.Conn) func(req *tcp.Request) bool {
	var login string
	var reading bool

	return func(req *tcp.Request) bool {
		header := req.Header.Get("Authorization")
		if login != "" && header != login {
			return false
		}

		switch req.Method {
		case rtsp.MethodAnnounce, rtsp.MethodRecord:
			return false

		case rtsp.MethodDescribe:
			if reading {
				return true
			}
			name := streamName(req)
			if name == "" {
				return false
			}
			reader := askAuthorizer(header, name)
			if reader.Tag == "" {
				return false
			}
			login, reading = header, true
			conn.Tag, conn.ListenOnly = reader.Tag, reader.ListenOnly
			return true

		default:
			if login != "" {
				return true
			}
			if askAuthorizer(header, "").Tag == "" {
				return false
			}
			login = header
			return true
		}
	}
}

func askAuthorizer(header, stream string) Reader {
	fn := authorizer.Load()
	if fn == nil {
		return Reader{}
	}
	user, pass, ok := basicLogin(header)
	if !ok {
		return Reader{}
	}
	return (*fn)(user, pass, stream)
}

func basicLogin(header string) (user, pass string, ok bool) {
	encoded, ok := strings.CutPrefix(header, "Basic ")
	if !ok {
		return "", "", false
	}
	b, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", "", false
	}
	return strings.Cut(string(b), ":")
}

// streamName is the name tcpHandler attaches the connection to
func streamName(req *tcp.Request) string {
	if req.URL == nil || len(req.URL.Path) == 0 {
		return ""
	}
	return req.URL.Path[1:]
}
