package aac

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/AlexxIT/go2rtc/pkg/bits"
	"github.com/AlexxIT/go2rtc/pkg/core"
	"github.com/pion/rtp"
)

// MP4A-LATM (RFC 6416) carries AAC in the LATM multiplex of ISO/IEC 14496-3.
// Handled is AAC LC with the StreamMuxConfig out of band (cpresent=0), one
// program with one layer, frames of any length (frameLengthType 0) and no
// other data. A track with another config is left as it is.

// maxLATMElement bounds an audioMuxElement collected from its fragments
const maxLATMElement = 64 * 1024

// LATMToCodec returns the AAC codec (RFC 3640) of an MP4A-LATM track: the
// AudioSpecificConfig from its StreamMuxConfig, the RTP clock and payload
// type of the track, so its packets only need LATMToRTP.
func LATMToCodec(codec *core.Codec) (*core.Codec, error) {
	conf, err := LATMConfig(codec.FmtpLine)
	if err != nil {
		return nil, err
	}

	aac := ConfigToCodec(conf)
	// the AUs follow each other at 1024 samples of the RTP clock
	if aac.ClockRate != codec.ClockRate {
		return nil, fmt.Errorf("latm: sample rate %d differs from the RTP clock %d", aac.ClockRate, codec.ClockRate)
	}
	aac.PayloadType = codec.PayloadType
	return aac, nil
}

// LATMConfig returns the AudioSpecificConfig in the StreamMuxConfig of an
// MP4A-LATM fmtp line
func LATMConfig(fmtp string) ([]byte, error) {
	// RFC 6416 7.3: without cpresent the config is in band
	if cpresent, _ := fmtpValue(fmtp, "cpresent"); cpresent != "0" {
		return nil, errors.New("latm: config in band")
	}

	config, _ := fmtpValue(fmtp, "config")
	b, err := hex.DecodeString(config)
	if err != nil || len(b) == 0 {
		return nil, errors.New("latm: wrong config")
	}

	return streamMuxConfig(bits.NewReader(b))
}

// streamMuxConfig reads StreamMuxConfig() of ISO/IEC 14496-3 1.7.3
func streamMuxConfig(rd *bits.Reader) ([]byte, error) {
	audioMuxVersion := rd.ReadBit()
	if audioMuxVersion == 1 {
		if audioMuxVersionA := rd.ReadBit(); audioMuxVersionA != 0 {
			return nil, errors.New("latm: unsupported audioMuxVersionA")
		}
		_ = latmGetValue(rd) // taraBufferFullness
	}

	if allStreamsSameTimeFraming := rd.ReadBit(); allStreamsSameTimeFraming != 1 {
		return nil, errors.New("latm: unsupported time framing")
	}
	_ = rd.ReadBits8(6) // numSubFrames, each subframe has its own length

	// RFC 6416 4: multiple programs and layers must not be used
	numProgram := rd.ReadBits8(4)
	numLayer := rd.ReadBits8(3)
	if numProgram != 0 || numLayer != 0 {
		return nil, errors.New("latm: unsupported programs or layers")
	}

	conf := bits.NewWriter(nil)
	if audioMuxVersion == 0 {
		if err := audioSpecificConfig(rd, conf); err != nil {
			return nil, err
		}
	} else {
		ascLen := latmGetValue(rd)
		if ascLen == 0 || ascLen > 8*64 {
			return nil, errors.New("latm: wrong config length")
		}
		for range ascLen {
			conf.WriteBit(rd.ReadBit())
		}
		objType, _, channels, _ := DecodeConfig(conf.Bytes())
		if objType != TypeAACLC {
			return nil, fmt.Errorf("latm: unsupported object type %d", objType)
		}
		if channels == 0 {
			return nil, errors.New("latm: unsupported program config element")
		}
	}

	if frameLengthType := rd.ReadBits8(3); frameLengthType != 0 {
		return nil, errors.New("latm: unsupported frame length type")
	}
	_ = rd.ReadUint8() // latmBufferFullness

	if otherDataPresent := rd.ReadBit(); otherDataPresent != 0 {
		return nil, errors.New("latm: unsupported other data")
	}

	if rd.EOF {
		return nil, errors.New("latm: short config")
	}

	return conf.Bytes(), nil
}

// audioSpecificConfig copies AudioSpecificConfig() of AAC LC from rd to wr,
// ISO/IEC 14496-3 1.6.2.1 and 4.4.1 GASpecificConfig(). LATM version 0 gives
// no length for it, so it is read up to its end.
func audioSpecificConfig(rd *bits.Reader, wr *bits.Writer) error {
	copyBits := func(n byte) uint32 {
		v := rd.ReadBits(n)
		wr.WriteBits(v, n)
		return v
	}

	if objType := copyBits(5); objType != TypeAACLC {
		return fmt.Errorf("latm: unsupported object type %d", objType)
	}
	if samplingFrequencyIndex := copyBits(4); samplingFrequencyIndex == 0xF {
		copyBits(24) // samplingFrequency
	}
	if channelConfiguration := copyBits(4); channelConfiguration == 0 {
		return errors.New("latm: unsupported program config element")
	}

	copyBits(1) // frameLengthFlag
	if dependsOnCoreCoder := copyBits(1); dependsOnCoreCoder == 1 {
		copyBits(14) // coreCoderDelay
	}
	if extensionFlag := copyBits(1); extensionFlag == 1 {
		copyBits(1) // extensionFlag3
	}

	return nil
}

// latmGetValue reads LatmGetValue() of ISO/IEC 14496-3 1.7.3
func latmGetValue(rd *bits.Reader) (value uint32) {
	bytesForValue := rd.ReadBits8(2)
	for i := byte(0); i <= bytesForValue; i++ {
		value = value<<8 | uint32(rd.ReadUint8())
	}
	return
}

func fmtpValue(fmtp, key string) (string, bool) {
	for param := range strings.SplitSeq(fmtp, ";") {
		k, v, ok := strings.Cut(strings.TrimSpace(param), "=")
		// RFC 6416 7.3: parameter names are case-insensitive
		if ok && strings.EqualFold(k, key) {
			return strings.TrimSpace(v), true
		}
	}
	return "", false
}

// LATMToRTP repacks MP4A-LATM packets (RFC 6416, config out of band) into the
// AAC packets of RFC 3640: the subframes of each audioMuxElement become AUs
// with a header of 13 bit size and 3 bit index (AAC-hbr).
//
// An audioMuxElement fragmented over packets is collected up to the packet
// with the marker, its fragments share its timestamp. One with a lost
// fragment, or with lengths that don't add up, is damaged and dropped.
func LATMToRTP(handler core.HandlerFunc) core.HandlerFunc {
	var element []byte
	var timestamp uint32
	var next uint16
	var open, damaged bool

	return func(packet *rtp.Packet) {
		if open && packet.Timestamp == timestamp {
			if packet.SequenceNumber != next {
				damaged = true // a fragment in between is lost
			}
		} else {
			// a new element, an open one lost its last fragment
			element = element[:0]
			timestamp = packet.Timestamp
			damaged = false
		}

		open = true
		next = packet.SequenceNumber + 1

		if !damaged {
			element = append(element, packet.Payload...)
			damaged = len(element) > maxLATMElement
		}

		if !packet.Marker {
			return
		}
		open = false

		if damaged {
			return
		}

		payload := latmToAUs(element)
		if payload == nil {
			return
		}

		clone := rtp.Packet{Header: packet.Header, Payload: payload}
		handler(&clone)
	}
}

// latmToAUs returns the RFC 3640 payload of audioMuxElements, nil when their
// subframe lengths don't match their size
func latmToAUs(element []byte) []byte {
	var units [][]byte
	for b := element; len(b) > 0; {
		// PayloadLengthInfo() for frameLengthType 0
		var size int
		for {
			if len(b) == 0 {
				return nil
			}
			tmp := b[0]
			b = b[1:]
			size += int(tmp)
			if tmp != 255 {
				break
			}
		}

		// no AU is empty, its size has 13 bits
		if size == 0 || size > len(b) || size > 0x1FFF {
			return nil
		}
		units = append(units, b[:size])
		b = b[size:]
	}

	n := len(units)
	if n == 0 {
		return nil
	}

	payload := make([]byte, 2+2*n, 2+2*n+len(element))
	binary.BigEndian.PutUint16(payload, uint16(16*n)) // AU-headers-length in bits
	for i, unit := range units {
		binary.BigEndian.PutUint16(payload[2+2*i:], uint16(len(unit)<<3)) // AU-index 0
	}
	for _, unit := range units {
		payload = append(payload, unit...)
	}
	return payload
}
