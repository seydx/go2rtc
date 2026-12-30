package cui

import (
	"crypto/subtle"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/AlexxIT/go2rtc/internal/api/ws"
	"github.com/AlexxIT/go2rtc/internal/rtsp"
)

var authorizeTimeout = 5 * time.Second

// the key camera.ui started this process with, only its own connection knows it
var authorizerKey string

var (
	authMu      sync.Mutex
	authTr      *ws.Transport
	authPending = map[uint64]chan rtsp.Reader{}
	authSeq     atomic.Uint64
)

var errWrongKey = errors.New("wrong key")

// serveAuthorizer makes the connection that presents the key the one that
// decides the RTSP logins go2rtc does not know
func serveAuthorizer(tr *ws.Transport, msg *ws.Message) error {
	if authorizerKey == "" || subtle.ConstantTimeCompare([]byte(msg.String()), []byte(authorizerKey)) != 1 {
		return errWrongKey
	}

	authMu.Lock()
	authTr = tr
	authMu.Unlock()

	tr.OnClose(func() {
		authMu.Lock()
		if authTr == tr {
			authTr = nil
		}
		authMu.Unlock()
	})
	return nil
}

func authorizeLogin(user, pass, stream string) rtsp.Reader {
	id := authSeq.Add(1)
	reply := make(chan rtsp.Reader, 1)

	authMu.Lock()
	tr := authTr
	if tr != nil {
		authPending[id] = reply
	}
	authMu.Unlock()

	if tr == nil {
		return rtsp.Reader{}
	}

	defer func() {
		authMu.Lock()
		delete(authPending, id)
		authMu.Unlock()
	}()

	tr.Write(&ws.Message{Type: "cui/authorize", Value: map[string]any{"id": id, "user": user, "pass": pass, "stream": stream}})

	select {
	case reader := <-reply:
		return reader
	case <-time.After(authorizeTimeout):
		log.Warn().Str("stream", stream).Msg("[cui] no answer to an RTSP login")
		return rtsp.Reader{}
	}
}

func answerAuthorize(tr *ws.Transport, msg *ws.Message) error {
	var answer struct {
		ID         uint64 `json:"id"`
		Tag        string `json:"tag"`
		ListenOnly bool   `json:"listen_only"`
	}
	if err := msg.Unmarshal(&answer); err != nil {
		return err
	}

	authMu.Lock()
	defer authMu.Unlock()
	if tr != authTr {
		return nil
	}
	if reply, ok := authPending[answer.ID]; ok {
		select {
		case reply <- rtsp.Reader{Tag: answer.Tag, ListenOnly: answer.ListenOnly}:
		default:
		}
	}
	return nil
}
