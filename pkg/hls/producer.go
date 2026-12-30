package hls

import (
	"context"
	"io"
	"net/url"

	"github.com/AlexxIT/go2rtc/pkg/mpegts"
)

// OpenURL reads the playlist and its segments with the context of the request that got body
func OpenURL(ctx context.Context, u *url.URL, body io.ReadCloser) (*mpegts.Producer, error) {
	rd, err := NewReader(ctx, u, body)
	if err != nil {
		return nil, err
	}
	prod, err := mpegts.Open(rd)
	if err != nil {
		return nil, err
	}
	prod.FormatName = "hls/mpegts"
	prod.RemoteAddr = u.Host
	return prod, nil
}
