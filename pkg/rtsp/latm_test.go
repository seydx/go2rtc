package rtsp

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	"github.com/AlexxIT/go2rtc/pkg/aac"
	"github.com/AlexxIT/go2rtc/pkg/core"
	"github.com/AlexxIT/go2rtc/pkg/tcp"
	"github.com/pion/rtp"
	"github.com/stretchr/testify/require"
)

// the SDP of ffmpeg -rtpflags latm for AAC LC mono at 48 kHz
const latmSDP = "v=0\r\no=- 0 0 IN IP4 127.0.0.1\r\ns=No Name\r\nt=0 0\r\n" +
	"m=audio 0 RTP/AVP 97\r\na=rtpmap:97 MP4A-LATM/48000/1\r\n" +
	"a=fmtp:97 profile-level-id=41;cpresent=0;config=400023103fc0\r\na=control:streamid=0\r\n"

// latmUnits are two AUs, the second in two fragments
var latmUnits = [][]byte{bytes.Repeat([]byte{1}, 300), bytes.Repeat([]byte{2}, 600)}

// latmInterleaved returns the interleaved MP4A-LATM packets of latmUnits
func latmInterleaved(t *testing.T) []byte {
	t.Helper()
	element := func(unit []byte) []byte {
		b := bytes.Repeat([]byte{255}, len(unit)/255)
		return append(append(b, byte(len(unit)%255)), unit...)
	}
	second := element(latmUnits[1])

	var b []byte
	for i, payload := range [][]byte{element(latmUnits[0]), second[:200], second[200:]} {
		packet := rtp.Packet{
			Header:  rtp.Header{Version: 2, PayloadType: 97, SequenceNumber: uint16(100 + i), Timestamp: uint32(min(i, 1) * 1024), Marker: i != 1, SSRC: 1},
			Payload: payload,
		}
		raw, err := packet.Marshal()
		require.NoError(t, err)
		b = append(b, '$', 0, 0, 0)
		binary.BigEndian.PutUint16(b[len(b)-2:], uint16(len(raw)))
		b = append(b, raw...)
	}
	return b
}

// receiveUnits collects the AAC units the track delivers
func receiveUnits(media *core.Media, track *core.Receiver) <-chan []byte {
	units := make(chan []byte, 10)
	sender := core.NewSender(media, track.Codec)
	sender.Handler = aac.RTPDepay(func(packet *rtp.Packet) {
		units <- packet.Payload
	})
	sender.WithParent(track).Start()
	return units
}

func requireUnits(t *testing.T, units <-chan []byte) {
	t.Helper()
	for _, unit := range latmUnits {
		select {
		case b := <-units:
			require.Equal(t, unit, b)
		case <-time.After(5 * time.Second):
			t.Fatal("no unit")
		}
	}
}

var latmCodec = &core.Codec{Name: core.CodecAAC, ClockRate: 48000, Channels: 1, PayloadType: 97, FmtpLine: aac.FMTP + "1188"}

// A camera sending AAC as MP4A-LATM had no audio in a recording, a consumer
// asking for AAC never matched it. The track is AAC of RFC 3640 now.
func TestClientLATM(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		rd := bufio.NewReader(conn)
		for {
			req, err := tcp.ReadRequest(rd)
			if err != nil {
				return
			}
			res := "RTSP/1.0 200 OK\r\nCSeq: " + req.Header.Get("CSeq") + "\r\n"
			switch req.Method {
			case MethodDescribe:
				res += fmt.Sprintf("Content-Type: application/sdp\r\nContent-Length: %d\r\n\r\n%s", len(latmSDP), latmSDP)
			case MethodSetup:
				res += "Transport: RTP/AVP/TCP;unicast;interleaved=0-1\r\nSession: 12345678\r\n\r\n"
			case MethodPlay:
				res += "Session: 12345678\r\n\r\n" + string(latmInterleaved(t))
			default:
				res += "\r\n"
			}
			if _, err = io.WriteString(conn, res); err != nil {
				return
			}
		}
	}()

	c := NewClient("rtsp://" + ln.Addr().String() + "/stream")
	require.NoError(t, c.Dial())
	require.NoError(t, c.Describe())
	t.Cleanup(func() { _ = c.Stop() })

	media := c.GetMedias()[0]
	require.Equal(t, []*core.Codec{latmCodec}, media.Codecs)

	track, err := c.GetTrack(media, media.Codecs[0])
	require.NoError(t, err)
	units := receiveUnits(media, track)

	go func() { _ = c.Start() }()
	requireUnits(t, units)
}

// The same for a publisher, ex. ffmpeg -rtpflags latm -f rtsp
func TestServerLATM(t *testing.T) {
	server, client := net.Pipe()
	require.NoError(t, client.SetDeadline(time.Now().Add(5*time.Second)))
	t.Cleanup(func() { _ = client.Close() })

	c := NewServer(server)
	accepted := make(chan error, 1)
	go func() { accepted <- c.Accept() }()

	rd := bufio.NewReader(client)
	for i, req := range []string{
		fmt.Sprintf("ANNOUNCE rtsp://127.0.0.1:8554/cam RTSP/1.0\r\nCSeq: 1\r\nContent-Type: application/sdp\r\nContent-Length: %d\r\n\r\n%s", len(latmSDP), latmSDP),
		"SETUP rtsp://127.0.0.1:8554/cam/streamid=0 RTSP/1.0\r\nCSeq: 2\r\nTransport: RTP/AVP/TCP;unicast;interleaved=0-1;mode=record\r\n\r\n",
		"RECORD rtsp://127.0.0.1:8554/cam RTSP/1.0\r\nCSeq: 3\r\n\r\n",
	} {
		_, err := io.WriteString(client, req)
		require.NoError(t, err)
		res, err := tcp.ReadResponse(rd)
		require.NoError(t, err)
		require.Equal(t, 200, res.StatusCode, i)
	}
	require.NoError(t, <-accepted)

	media := c.GetMedias()[0]
	require.Equal(t, []*core.Codec{latmCodec}, media.Codecs)
	receivers, _ := c.tracks()
	require.Len(t, receivers, 1)
	units := receiveUnits(media, receivers[0])

	go func() { _ = c.Handle() }()
	_, err := client.Write(latmInterleaved(t))
	require.NoError(t, err)
	requireUnits(t, units)
}

// A config the repacker doesn't handle leaves the track as it was, so does a
// media with another codec its packets could be of, and a backchannel: the
// camera takes MP4A-LATM there, not the AAC of RFC 3640
func TestLATMStays(t *testing.T) {
	for name, media := range map[string]string{
		"in band":      "m=audio 0 RTP/AVP 96\r\na=rtpmap:96 MP4A-LATM/90000\r\na=fmtp:96 object=2; cpresent=1\r\n",
		"other codecs": "m=audio 0 RTP/AVP 97 0\r\na=rtpmap:97 MP4A-LATM/48000/1\r\na=fmtp:97 cpresent=0;config=400023103fc0\r\na=rtpmap:0 PCMU/8000\r\n",
		"backchannel":  "m=audio 0 RTP/AVP 97\r\na=rtpmap:97 MP4A-LATM/48000/1\r\na=fmtp:97 cpresent=0;config=400023103fc0\r\na=sendonly\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			medias, err := UnmarshalSDP([]byte("v=0\r\no=- 0 0 IN IP4 127.0.0.1\r\ns=-\r\nt=0 0\r\n" + media))
			require.NoError(t, err)

			require.Nil(t, unpackLATM(medias))
			require.Equal(t, core.CodecLATM, medias[0].Codecs[0].Name)
		})
	}
}
