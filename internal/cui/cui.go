package cui

import (
	"os"
	"regexp"
	"strings"

	"github.com/AlexxIT/go2rtc/internal/api/ws"
	"github.com/AlexxIT/go2rtc/internal/app"
	"github.com/AlexxIT/go2rtc/internal/rtsp"
	"github.com/AlexxIT/go2rtc/internal/streams"
	"github.com/AlexxIT/go2rtc/pkg/cui"
	"github.com/rs/zerolog"
)

func Init() {
	log = app.GetLogger("cui")

	streams.RedirectFunc("cui", redirectCui)

	ws.HandleFunc("cui/subscribe", subscribe)

	// children of go2rtc (ffmpeg, exec) never need the key
	authorizerKey = os.Getenv("CUI_AUTHORIZER_KEY")
	_ = os.Unsetenv("CUI_AUTHORIZER_KEY")
	if authorizerKey != "" {
		ws.HandleFunc("cui/authorizer", serveAuthorizer)
		ws.HandleFunc("cui/authorized", answerAuthorize)
		rtsp.SetAuthorizer(authorizeLogin)
	}
}

var log zerolog.Logger

var secretQuery = regexp.MustCompile(`(token|secret)=[^&#]*`)

// redirectCui resolves a camera.ui stream to the URL its plugin serves. The
// options on the cui URL describe the source, not the lookup, so they travel
// on to the connection that is actually made.
func redirectCui(rawURL string) (string, error) {
	rawURL, rawQuery, _ := strings.Cut(rawURL, "#")

	client, err := cui.NewClient(rawURL)
	if err != nil {
		return "", err
	}

	location := client.URL
	if rawQuery != "" {
		location += "#" + rawQuery
	}

	log.Debug().Msgf("[cui] new uri=%s", maskQuery(location))

	return location, nil
}

func maskQuery(location string) string {
	return secretQuery.ReplaceAllString(location, "${1}=***")
}
