package tapo

import (
	"errors"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/AlexxIT/go2rtc/pkg/core"
	"github.com/AlexxIT/go2rtc/pkg/mpegts"
	"github.com/stretchr/testify/require"
)

// cameraStream muxes one audio part followed by video frames of videoType
// into tapo multipart parts
func cameraStream(videoType byte, frames int) string {
	mux := mpegts.NewMuxer()
	audio := mux.AddTrack(mpegts.StreamTypePCMATapo, 8000)
	video := mux.AddTrack(videoType, mpegts.ClockRate)

	nalu := []byte{0, 0, 0, 4, 0x65, 0x88, 0x84, 0x00}
	if videoType == mpegts.StreamTypeH265 {
		nalu = []byte{0, 0, 0, 4, 0x26, 0x01, 0xAF, 0x09}
	}

	part := func(body []byte) string {
		return testBoundary + fmt.Sprintf("Content-Type: video/mp2t\r\nContent-Length: %d\r\n\r\n", len(body)) + string(body) + "\r\n"
	}

	stream := part(append(mux.GetHeader(), mux.GetPayload(audio, 0, make([]byte, 160))...))
	for i := 0; i < frames; i++ {
		stream += part(append(mux.GetHeader(), mux.GetPayload(video, uint32(i*3000), nalu)...))
	}
	return stream
}

// probedClient runs the codec probe against a camera sending stream. The
// stream request is already answered, so SetupStream sends nothing.
func probedClient(t *testing.T, stream string) (*Client, error) {
	t.Helper()
	clientSide, camSide := net.Pipe()
	c := &Client{conn1: clientSide, decrypt: func(b []byte) ([]byte, error) { return b, nil }, session1: "test"}
	t.Cleanup(func() { _ = c.Close(); _ = camSide.Close() })

	go func() {
		_, _ = camSide.Write([]byte(stream))
		// camera keeps the connection open
	}()

	return c, c.probe()
}

func anyVideoTrack(t *testing.T, c *Client) *core.Receiver {
	t.Helper()
	video := c.GetMedias()[0]
	anyVideo := &core.Media{Kind: core.KindVideo, Direction: core.DirectionSendonly, Codecs: []*core.Codec{{Name: core.CodecAny}}}
	codec, _ := video.MatchMedia(anyVideo)
	require.NotNil(t, codec)
	track, err := c.GetTrack(video, codec)
	require.NoError(t, err)
	return track
}

func receivedPackets(receiver *core.Receiver) int {
	_, packets := receiver.Stats()
	return packets
}

// A consumer taking any video codec (the preload's video=ANY) is matched with
// the first listed one, so the list may only hold what the camera sends.
func TestProbeOffersTheCodecTheCameraSends(t *testing.T) {
	for _, tc := range []struct {
		name       string
		streamType byte
		codec      string
	}{
		{name: "h265", streamType: mpegts.StreamTypeH265, codec: core.CodecH265},
		{name: "h264", streamType: mpegts.StreamTypeH264, codec: core.CodecH264},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := probedClient(t, cameraStream(tc.streamType, 5))
			require.NoError(t, err)

			codecs := c.GetMedias()[0].Codecs
			require.Len(t, codecs, 1)
			require.Equal(t, tc.codec, codecs[0].Name)

			track := anyVideoTrack(t, c)
			require.Equal(t, tc.codec, track.Codec.Name)

			go func() { _ = c.Handle() }()

			// the first frame was read by the probe, Handle must still deliver it
			require.Eventually(t, func() bool { return receivedPackets(track) == 5 }, 2*time.Second, 20*time.Millisecond)
		})
	}
}

func TestProbeWithoutVideoKeepsBothCodecs(t *testing.T) {
	timeout := probeTimeout
	probeTimeout = 200 * time.Millisecond
	t.Cleanup(func() { probeTimeout = timeout })

	c, err := probedClient(t, cameraStream(mpegts.StreamTypeH264, 0))
	require.NoError(t, err, "a camera that is slow to send video is not a failed dial")

	var names []string
	for _, codec := range c.GetMedias()[0].Codecs {
		names = append(names, codec.Name)
	}
	require.Equal(t, []string{core.CodecH264, core.CodecH265}, names)
}

// The source params (#media=, #backchannel=0) are set on the client after
// Dial, the probe has run by then: the medias honor them all the same and
// keep the probed codec (#2533).
func TestGetMediasSourceParams(t *testing.T) {
	type media struct{ kind, direction string }
	video := media{core.KindVideo, core.DirectionRecvonly}
	audio := media{core.KindAudio, core.DirectionRecvonly}
	talk := media{core.KindAudio, core.DirectionSendonly}

	for _, tc := range []struct {
		name        string
		media       string
		backchannel bool
		medias      []media
	}{
		{name: "default", backchannel: true, medias: []media{video, audio, talk}},
		{name: "media=video", media: "video", backchannel: true, medias: []media{video}},
		{name: "media=audio", media: "audio", backchannel: true, medias: []media{audio, talk}},
		{name: "backchannel=0", medias: []media{video, audio}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := probedClient(t, cameraStream(mpegts.StreamTypeH265, 5))
			require.NoError(t, err)
			c.Media, c.Backchannel = tc.media, tc.backchannel

			var medias []media
			for _, m := range c.GetMedias() {
				medias = append(medias, media{m.Kind, m.Direction})
				if m.Kind == core.KindVideo {
					require.Len(t, m.Codecs, 1)
					require.Equal(t, core.CodecH265, m.Codecs[0].Name)
				}
			}
			require.Equal(t, tc.medias, medias)
		})
	}
}

func TestProbeFailsWhenTheCameraClosesTheStream(t *testing.T) {
	clientSide, camSide := net.Pipe()
	c := &Client{conn1: clientSide, decrypt: func(b []byte) ([]byte, error) { return b, nil }, session1: "test"}
	t.Cleanup(func() { _ = c.Close() })

	_ = camSide.Close()
	require.Error(t, c.probe())
}

// A body that doesn't decrypt is no stream (#2765): the probe ends with the
// error instead of demuxing garbage until its timeout.
func TestProbeStopsAtABodyThatDoesNotDecrypt(t *testing.T) {
	clientSide, camSide := net.Pipe()
	invalid := errors.New("tapo: invalid encryption")
	c := &Client{conn1: clientSide, decrypt: func([]byte) ([]byte, error) { return nil, invalid }, session1: "test"}
	t.Cleanup(func() { _ = c.Close(); _ = camSide.Close() })

	go func() { _, _ = camSide.Write([]byte(cameraStream(mpegts.StreamTypeH264, 1))) }()

	// garbage would have it read on, up to the probe's deadline
	_ = clientSide.SetReadDeadline(time.Now().Add(time.Second))
	c.rd = core.NewReadBuffer(c.conn1)
	_, err := c.probeVideo()
	require.ErrorIs(t, err, invalid)
}

// A negative Content-Length ends the probe as it ends Handle: make panicked
// on it and took the process down.
func TestProbeNegativeContentLength(t *testing.T) {
	clientSide, camSide := net.Pipe()
	c := &Client{conn1: clientSide, decrypt: func(b []byte) ([]byte, error) { return b, nil }, session1: "test"}
	t.Cleanup(func() { _ = c.Close(); _ = camSide.Close() })

	go func() {
		_, _ = camSide.Write([]byte(testBoundary + "Content-Type: video/mp2t\r\nContent-Length: -1\r\n\r\n\r\n"))
	}()

	_ = clientSide.SetReadDeadline(time.Now().Add(time.Second))
	c.rd = core.NewReadBuffer(c.conn1)
	var err error
	require.NotPanics(t, func() { _, err = c.probeVideo() })
	require.EqualError(t, err, "invalid Content-Length")
}

// A part bigger than any frame is neither allocated nor waited for: the probe
// ends at once, Handle fails on the part.
func TestProbeOversizedPart(t *testing.T) {
	timeout := probeTimeout
	probeTimeout = 5 * time.Second
	t.Cleanup(func() { probeTimeout = timeout })

	stream := testBoundary + fmt.Sprintf("Content-Type: video/mp2t\r\nContent-Length: %d\r\n\r\n", maxPartSize+1)
	start := time.Now()
	c, err := probedClient(t, stream)
	require.NoError(t, err)
	require.Less(t, time.Since(start), time.Second)
	require.Empty(t, c.video)

	require.ErrorContains(t, c.Handle(), "Content-Length exceeds")
}
