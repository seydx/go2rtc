package webrtc

import (
	"fmt"

	"github.com/AlexxIT/go2rtc/pkg/core"
	"github.com/pion/webrtc/v4"
)

func (c *Conn) GetTrack(media *core.Media, codec *core.Codec) (*core.Receiver, error) {
	core.Assert(media.Direction == core.DirectionRecvonly)

	// GetTrack can be called concurrently by a consumer and OnTrack.
	// Serialize receiver lookup and creation to avoid duplicate receivers.
	c.receiverMu.Lock()
	defer c.receiverMu.Unlock()

	// The remote may answer one media with several payload types and then
	// transmit on one that is not the first (Google Nest/SDM, #2480). The
	// consumers that attached before the first RTP packet are wired to the
	// receiver of the first one: a compatible codec (same name, clock rate
	// and channels) reuses it. Its codec stays, the consumers read it.
	receivers, senders := c.Tracks()
	for _, track := range receivers {
		if track.Codec.Match(codec) {
			return track, nil
		}
	}

	switch c.Mode {
	case core.ModePassiveConsumer: // backchannel from browser
		mimeType := MimeType(codec)
		if mimeType == "" {
			return nil, fmt.Errorf("webrtc: unsupported codec %s", codec.Name)
		}

		// set codec for consumer recv track so remote peer should send media with this codec
		params := []webrtc.RTPCodecParameters{{
			RTPCodecCapability: webrtc.RTPCodecCapability{
				MimeType:  mimeType,
				ClockRate: codec.ClockRate,
				Channels:  uint16(codec.Channels),
			},
			PayloadType: 0, // don't know if this necessary
		}}

		// keep codec of the already sending track on this transceiver
		// (sendonly => sendrecv after renegotiation)
		for _, sender := range senders {
			if sender.Media.ID != media.ID || sender.Codec.Match(codec) {
				continue
			}

			if mimeType = MimeType(sender.Codec); mimeType == "" {
				continue
			}

			params = append(params, webrtc.RTPCodecParameters{
				RTPCodecCapability: webrtc.RTPCodecCapability{
					MimeType:  mimeType,
					ClockRate: sender.Codec.ClockRate,
					Channels:  uint16(sender.Codec.Channels),
				},
				PayloadType: webrtc.PayloadType(sender.Codec.PayloadType),
			})
		}

		tr := c.getTranseiver(media.ID)
		if tr == nil {
			return nil, fmt.Errorf("webrtc: no transceiver for MID %s", media.ID)
		}

		_ = tr.SetCodecPreferences(params)

	case core.ModePassiveProducer, core.ModeActiveProducer:
		// Passive producers: OBS Studio via WHIP or Browser
		// Active producers: go2rtc as WebRTC client or WebTorrent

	default:
		panic(core.Caller())
	}

	track := core.NewReceiver(media, codec)
	c.infoMu.Lock()
	c.Receivers = append(c.Receivers, track)
	c.infoMu.Unlock()
	return track, nil
}

func (c *Conn) Start() error {
	c.closed.Wait()
	return nil
}
