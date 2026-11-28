package tapo

import (
	"encoding/json"
	"strings"

	"github.com/AlexxIT/go2rtc/pkg/core"
	"github.com/AlexxIT/go2rtc/pkg/mpegts"
)

// probeTimeout bounds how long Dial waits for the first video packet
var probeTimeout = core.ProbeTimeout

func (c *Client) GetMedias() []*core.Media {
	if c.medias == nil {
		video := c.video
		if video == nil {
			video = videoCodecs()
		}
		// built here and not in Dial: the source params come after it
		for _, media := range newMedias(video...) {
			if c.Media != "" && !strings.Contains(c.Media, media.Kind) {
				continue
			}
			if !c.Backchannel && media.Direction == core.DirectionSendonly {
				continue
			}
			c.medias = append(c.medias, media)
		}
	}

	return c.medias
}

func videoCodecs() []*core.Codec {
	return []*core.Codec{
		{Name: core.CodecH264, ClockRate: 90000, PayloadType: core.PayloadTypeRAW},
		{Name: core.CodecH265, ClockRate: 90000, PayloadType: core.PayloadTypeRAW},
	}
}

func newMedias(video ...*core.Codec) []*core.Media {
	// don't know if all Tapo has this capabilities...
	return []*core.Media{
		{
			Kind:      core.KindVideo,
			Direction: core.DirectionRecvonly,
			Codecs:    video,
		},
		{
			Kind:      core.KindAudio,
			Direction: core.DirectionRecvonly,
			Codecs: []*core.Codec{
				{Name: core.CodecPCMA, ClockRate: 8000, PayloadType: 8},
			},
		},
		{
			Kind:      core.KindAudio,
			Direction: core.DirectionSendonly,
			Codecs: []*core.Codec{
				{Name: core.CodecPCMA, ClockRate: 8000, PayloadType: 8},
			},
		},
	}
}

func (c *Client) GetTrack(media *core.Media, codec *core.Codec) (*core.Receiver, error) {
	for _, track := range c.receivers {
		if track.Codec.Match(codec) {
			return track, nil
		}
	}

	if err := c.SetupStream(); err != nil {
		return nil, err
	}

	track := core.NewReceiver(media, codec)
	switch media.Kind {
	case core.KindVideo:
		switch codec.Name {
		case core.CodecH264:
			track.ID = mpegts.StreamTypeH264
		case core.CodecH265:
			track.ID = mpegts.StreamTypeH265
		}
	case core.KindAudio:
		track.ID = mpegts.StreamTypePCMATapo
	}
	c.receivers = append(c.receivers, track)
	return track, nil
}

func (c *Client) Start() error {
	c.stateMu.Lock()
	c.started = true
	c.stateMu.Unlock()

	return c.Handle()
}

func (c *Client) Stop() error {
	for _, receiver := range c.receivers {
		receiver.Close()
	}
	if c.sender != nil {
		c.sender.Close()
	}
	return c.Close()
}

// Interrupt aborts Handle() by closing the underlying TCP connections.
// Receivers and the sender are left attached so the producer's reconnect
// can move children via Replace().
func (c *Client) Interrupt() error {
	return c.Close()
}

func (c *Client) MarshalJSON() ([]byte, error) {
	info := &core.Connection{
		ID:         core.ID(c),
		FormatName: c.url.Scheme,
		Protocol:   "http",
		Medias:     c.medias,
		Recv:       c.recv,
		Receivers:  c.receivers,
		Send:       c.send,
	}
	if c.sender != nil {
		info.Senders = []*core.Sender{c.sender}
	}
	if c.conn1 != nil {
		info.RemoteAddr = c.conn1.RemoteAddr().String()
	}
	return json.Marshal(info)
}
