package cui

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/AlexxIT/go2rtc/internal/api/ws"
	"github.com/AlexxIT/go2rtc/internal/rtsp"
	"github.com/stretchr/testify/require"
)

func recordingTransport() (*ws.Transport, chan *ws.Message) {
	written := make(chan *ws.Message, 10)
	tr := &ws.Transport{}
	tr.OnWrite(func(msg any) error {
		if m, ok := msg.(*ws.Message); ok {
			written <- m
		}
		return nil
	})
	return tr, written
}

func useAuthorizerKey(t *testing.T, key string) {
	before, timeout := authorizerKey, authorizeTimeout
	authorizerKey, authorizeTimeout = key, 200*time.Millisecond
	t.Cleanup(func() {
		authorizerKey, authorizeTimeout = before, timeout
		authMu.Lock()
		authTr = nil
		authMu.Unlock()
	})
}

func answer(t *testing.T, tr *ws.Transport, request *ws.Message, value map[string]any) {
	b, err := json.Marshal(request.Value)
	require.NoError(t, err)
	var asked struct {
		ID uint64 `json:"id"`
	}
	require.NoError(t, json.Unmarshal(b, &asked))
	value["id"] = asked.ID
	require.NoError(t, answerAuthorize(tr, &ws.Message{Type: "cui/authorized", Value: value}))
}

func TestOnlyTheKeyMakesTheAuthorizer(t *testing.T) {
	useAuthorizerKey(t, "")
	tr, _ := recordingTransport()
	require.ErrorIs(t, serveAuthorizer(tr, &ws.Message{Value: ""}), errWrongKey)

	useAuthorizerKey(t, "key")
	require.ErrorIs(t, serveAuthorizer(tr, &ws.Message{Value: "other"}), errWrongKey)
	require.Empty(t, authorizeLogin("tok", "pass", "cam").Tag)
	require.NoError(t, serveAuthorizer(tr, &ws.Message{Value: "key"}))
}

func TestAuthorizerAnswersTheLogin(t *testing.T) {
	useAuthorizerKey(t, "key")
	tr, written := recordingTransport()
	require.NoError(t, serveAuthorizer(tr, &ws.Message{Value: "key"}))
	other, _ := recordingTransport()

	result := make(chan rtsp.Reader, 1)
	go func() { result <- authorizeLogin("tok", "pass", "cam") }()

	request := <-written
	require.Equal(t, "cui/authorize", request.Type)
	require.Equal(t, "tok", request.Value.(map[string]any)["user"])
	require.Equal(t, "cam", request.Value.(map[string]any)["stream"])

	answer(t, other, request, map[string]any{"tag": "rtsp:forged"})
	answer(t, tr, request, map[string]any{"tag": "rtsp:tok"})
	require.Equal(t, rtsp.Reader{Tag: "rtsp:tok"}, <-result)

	go func() { result <- authorizeLogin("tok", "pass", "cam") }()
	answer(t, tr, <-written, map[string]any{"tag": "rtsp:tok", "listen_only": true})
	require.Equal(t, rtsp.Reader{Tag: "rtsp:tok", ListenOnly: true}, <-result)

	// no answer refuses the login
	require.Empty(t, authorizeLogin("tok", "pass", "cam"))
	<-written

	tr.Close()
	require.Empty(t, authorizeLogin("tok", "pass", "cam"))
	require.Empty(t, written)
}
