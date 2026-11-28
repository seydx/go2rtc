package creds

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func isolateTestSecrets(t *testing.T) {
	t.Helper()

	// Secrets are process-wide, restore them after each test.
	secretsMu.Lock()
	saved := secrets
	secrets = nil
	secretsReplacer = nil
	secretsMu.Unlock()

	t.Cleanup(func() {
		secretsMu.Lock()
		secrets = saved
		secretsReplacer = nil
		secretsMu.Unlock()
	})
}

func TestStringOverlappingSecrets(t *testing.T) {
	isolateTestSecrets(t)

	// the shorter secret is added first, without sorting it would be replaced first
	AddSecret("secret")
	AddSecret("secret-token")

	s := SecretString("http://192.168.1.123/api?key=secret-token")
	require.Equal(t, "http://192.168.1.123/api?key=***", s)
}

func TestString(t *testing.T) {
	isolateTestSecrets(t)

	AddSecret("admin")
	AddSecret("pa$$word")

	// userinfo is masked as a whole, registered or not
	s := SecretString("rtsp://admin:pa$$word@192.168.1.123/stream1")
	require.Equal(t, "rtsp://***@192.168.1.123/stream1", s)

	// outside userinfo only the registered secrets are masked
	s = SecretString("rtsp://192.168.1.123/stream1?user=admin&password=pa$$word")
	require.Equal(t, "rtsp://192.168.1.123/stream1?user=***&password=***", s)

	s = SecretString("http://192.168.1.123/cgi?user=admin&pwd=pa$$word")
	require.Equal(t, "http://192.168.1.123/cgi?user=***&pwd=***", s)
}

// The log chain of internal/app: a secret in a line split the event, the
// console writer failed to decode the first part and the line was lost.
func TestSecretWriterKeepsEventWhole(t *testing.T) {
	isolateTestSecrets(t)

	AddSecret("WHOLE-EVENT-SECRET")

	var errs []error
	zerolog.ErrorHandler = func(err error) { errs = append(errs, err) }
	t.Cleanup(func() { zerolog.ErrorHandler = nil })

	var console, memory bytes.Buffer
	logger := zerolog.New(SecretWriter(zerolog.MultiLevelWriter(&zerolog.ConsoleWriter{Out: &console, NoColor: true}, &memory)))
	logger.Info().Msg("start producer url=http://cam/snap?token=WHOLE-EVENT-SECRET&ch=1")

	require.Empty(t, errs)
	require.Contains(t, console.String(), "start producer url=http://cam/snap?token=***&ch=1")

	var event map[string]any
	require.NoError(t, json.Unmarshal(memory.Bytes(), &event))
	require.Equal(t, "start producer url=http://cam/snap?token=***&ch=1", event["message"])
}

func TestStripUserinfo(t *testing.T) {
	isolateTestSecrets(t)

	s := `streams:
  test:
    - ffmpeg:rtsp://username:password@10.1.2.3:554/stream1
    - ffmpeg:rtsp://10.1.2.3:554/stream1@#video=copy
`
	s = SecretString(s)
	require.Equal(t, `streams:
  test:
    - ffmpeg:rtsp://***@10.1.2.3:554/stream1
    - ffmpeg:rtsp://10.1.2.3:554/stream1@#video=copy
`, s)
}

type recordWriter struct {
	writes []string
}

func (r *recordWriter) Write(b []byte) (int, error) {
	r.writes = append(r.writes, string(b))
	return len(b), nil
}

func TestSecretWriterSingleWrite(t *testing.T) {
	isolateTestSecrets(t)

	AddSecret("pa$$word")

	rec := &recordWriter{}
	w := SecretWriter(rec)

	b := []byte(`{"level":"info","message":"url rtsp://admin:pa$$word@host/stream token pa$$word end"}` + "\n")
	n, err := w.Write(b)

	require.NoError(t, err)
	require.Equal(t, len(b), n)

	// zerolog expects exactly one complete event per Write call.
	require.Equal(t, []string{
		`{"level":"info","message":"url rtsp://***@host/stream token *** end"}` + "\n",
	}, rec.writes)
}

func TestSecretWriterZerolog(t *testing.T) {
	isolateTestSecrets(t)

	AddSecret("pa$$word")

	var out bytes.Buffer
	console := zerolog.ConsoleWriter{Out: &out, NoColor: true}
	logger := zerolog.New(SecretWriter(console))

	logger.Info().Str("token", "pa$$word").Msg("secret pa$$word in message")

	require.Contains(t, out.String(), "secret *** in message")
	require.Contains(t, out.String(), "token=***")
	require.NotContains(t, out.String(), "pa$$word")
}

func TestSecretResponse(t *testing.T) {
	isolateTestSecrets(t)

	AddSecret("pa$$word")

	rec := httptest.NewRecorder()
	b := []byte("pa$$word pa$$word")

	n, err := SecretResponse(rec).Write(b)

	require.NoError(t, err)

	// Write must return the original input length, not the masked length.
	require.Equal(t, len(b), n)
	require.Equal(t, "*** ***", rec.Body.String())
}
