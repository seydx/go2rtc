package core

import (
	"fmt"
	"net/url"
	"testing"

	"github.com/pion/sdp/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSDP(t *testing.T) {
	medias := []*Media{{
		Kind: KindAudio, Direction: DirectionSendonly,
		Codecs: []*Codec{
			{Name: CodecPCMU, ClockRate: 8000},
		},
	}}

	data, err := MarshalSDP("go2rtc/1.0.0", medias)
	assert.Empty(t, err)

	sd := &sdp.SessionDescription{}
	err = sd.Unmarshal(data)
	assert.Empty(t, err)
}

func TestParseQuery(t *testing.T) {
	u, _ := url.Parse("rtsp://localhost:8554/camera1")
	medias := ParseQuery(u.Query())
	assert.Nil(t, medias)

	for _, rawULR := range []string{
		"rtsp://localhost:8554/camera1?video",
		"rtsp://localhost:8554/camera1?video=copy",
		"rtsp://localhost:8554/camera1?video=any",
	} {
		u, _ = url.Parse(rawULR)
		medias = ParseQuery(u.Query())
		assert.Equal(t, []*Media{
			{Kind: KindVideo, Direction: DirectionSendonly, Codecs: []*Codec{{Name: CodecAny}}},
		}, medias)
	}
}

// A consumer asking for audio=aac got no audio of an AAC camera at 48 kHz:
// the codec had the rate and channels go2rtc offers for a backchannel.
// A consumer takes any rate and channels it doesn't name.
func TestParseQueryCodecs(t *testing.T) {
	for query, codecs := range map[string][]*Codec{
		"audio=aac":          {{Name: CodecAAC}},
		"audio=pcma,opus":    {{Name: CodecPCMA}, {Name: CodecOpus}},
		"audio=mp3":          {{Name: CodecMP3}},
		"audio=aac/16000":    {{Name: CodecAAC, ClockRate: 16000}},
		"audio=opus/48000/2": {{Name: CodecOpus, ClockRate: 48000, Channels: 2}},
		"video=mjpeg":        {{Name: CodecJPEG}},
	} {
		t.Run(query, func(t *testing.T) {
			medias := ParseQuery(url.Values{query[:5]: {query[6:]}})
			require.Len(t, medias, 1)
			require.Equal(t, codecs, medias[0].Codecs)
		})
	}

	camera := &Media{Kind: KindAudio, Direction: DirectionRecvonly, Codecs: []*Codec{{Name: CodecAAC, ClockRate: 48000, Channels: 1}}}
	match := func(query string) bool {
		codec, _ := camera.MatchMedia(ParseQuery(url.Values{"audio": {query}})[0])
		return codec != nil
	}
	require.True(t, match("aac"))
	require.True(t, match("aac/48000"))
	require.False(t, match("aac/16000"))
}

// A codec go2rtc offers (backchannel, microphone) needs a rate and payload type
func TestParseQueryCodec(t *testing.T) {
	require.Equal(t, &Codec{Name: CodecPCMA, ClockRate: 8000, PayloadType: 8}, ParseQueryCodec("pcma"))
	require.Equal(t, &Codec{Name: CodecOpus, ClockRate: 48000, Channels: 2, PayloadType: 111}, ParseQueryCodec("opus"))
	require.Equal(t, &Codec{Name: CodecPCMU, ClockRate: 16000}, ParseQueryCodec("pcmu/16000"))
}

func TestClone(t *testing.T) {
	media1 := &Media{
		Kind:      KindVideo,
		Direction: DirectionRecvonly,
		Codecs: []*Codec{
			{Name: CodecPCMU, ClockRate: 8000},
		},
	}
	media2 := media1.Clone()

	p1 := fmt.Sprintf("%p", media1)
	p2 := fmt.Sprintf("%p", media2)
	require.NotEqualValues(t, p1, p2)

	p3 := fmt.Sprintf("%p", media1.Codecs[0])
	p4 := fmt.Sprintf("%p", media2.Codecs[0])
	require.NotEqualValues(t, p3, p4)
}
