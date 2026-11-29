package rtsp

import (
	"github.com/AlexxIT/go2rtc/pkg/aac"
	"github.com/AlexxIT/go2rtc/pkg/core"
)

// unpackLATM offers the AAC of an MP4A-LATM track (RFC 6416) as the AAC of
// RFC 3640, which the consumers take. A track with a config the repacker
// doesn't handle stays MP4A-LATM. It returns the medias it changed.
func unpackLATM(medias []*core.Media) map[*core.Media]bool {
	var latm map[*core.Media]bool
	for _, media := range medias {
		// only received tracks are repacked (GetTrack), a backchannel gets
		// what its codec says
		if media.Direction != core.DirectionRecvonly {
			continue
		}
		// the packets of a media with more codecs could be any of them
		if len(media.Codecs) != 1 || media.Codecs[0].Name != core.CodecLATM {
			continue
		}
		codec, err := aac.LATMToCodec(media.Codecs[0])
		if err != nil {
			continue
		}
		media.Codecs[0] = codec
		if latm == nil {
			latm = map[*core.Media]bool{}
		}
		latm[media] = true
	}
	return latm
}

// isLATM tells if media, found like SetupMedia does, came as MP4A-LATM
func (c *Conn) isLATM(media *core.Media) bool {
	c.infoMu.Lock()
	defer c.infoMu.Unlock()
	for _, m := range c.Medias {
		if m.Equal(media) {
			return c.latm[m]
		}
	}
	return false
}

// repackLATM has the packets of channel repacked for track
func (c *Conn) repackLATM(channel byte, track *core.Receiver) {
	c.trackMu.Lock()
	if c.latmPay == nil {
		c.latmPay = map[byte]core.HandlerFunc{}
	}
	c.latmPay[channel] = aac.LATMToRTP(track.Input)
	c.trackMu.Unlock()
}
