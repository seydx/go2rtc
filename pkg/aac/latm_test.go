package aac

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"testing"

	"github.com/AlexxIT/go2rtc/pkg/bits"
	"github.com/AlexxIT/go2rtc/pkg/core"
	"github.com/pion/rtp"
	"github.com/stretchr/testify/require"
)

// muxConfig writes a StreamMuxConfig of audioMuxVersion 1 around the
// AudioSpecificConfig asc (16 bits)
func muxConfig(asc uint16, frameLengthType, otherDataPresent byte) string {
	wr := bits.NewWriter(nil)
	wr.WriteBit(1)          // audioMuxVersion
	wr.WriteBit(0)          // audioMuxVersionA
	wr.WriteBits8(0, 2)     // bytesForValue
	wr.WriteBits8(0xFF, 8)  // taraBufferFullness
	wr.WriteBit(1)          // allStreamsSameTimeFraming
	wr.WriteBits8(0, 6)     // numSubFrames
	wr.WriteBits8(0, 4)     // numProgram
	wr.WriteBits8(0, 3)     // numLayer
	wr.WriteBits8(0, 2)     // bytesForValue
	wr.WriteBits8(16, 8)    // ascLen
	wr.WriteBits16(asc, 16) // AudioSpecificConfig
	wr.WriteBits8(frameLengthType, 3)
	wr.WriteBits8(0xFF, 8) // latmBufferFullness
	wr.WriteBit(otherDataPresent)
	wr.WriteBit(0) // crcCheckPresent
	return hex.EncodeToString(wr.Bytes())
}

type field struct {
	v uint32
	n byte
}

// muxConfigV0 writes a StreamMuxConfig of audioMuxVersion 0 with the fields
// of the AudioSpecificConfig and returns it with that config
func muxConfigV0(asc ...field) (config, conf string) {
	return muxConfigLayers(0, 0, asc...)
}

func muxConfigLayers(numProgram, numLayer byte, asc ...field) (config, conf string) {
	wr := bits.NewWriter(nil)
	wr.WriteBit(0)      // audioMuxVersion
	wr.WriteBit(1)      // allStreamsSameTimeFraming
	wr.WriteBits8(0, 6) // numSubFrames
	wr.WriteBits8(numProgram, 4)
	wr.WriteBits8(numLayer, 3)
	ascWr := bits.NewWriter(nil)
	for _, f := range asc {
		wr.WriteBits(f.v, f.n)
		ascWr.WriteBits(f.v, f.n)
	}
	wr.WriteBits8(0, 3)    // frameLengthType
	wr.WriteBits8(0xFF, 8) // latmBufferFullness
	wr.WriteBit(0)         // otherDataPresent
	wr.WriteBit(0)         // crcCheckPresent
	return hex.EncodeToString(wr.Bytes()), hex.EncodeToString(ascWr.Bytes())
}

func TestLATMConfigFields(t *testing.T) {
	for name, asc := range map[string][]field{
		// samplingFrequencyIndex 15, the rate follows in 24 bits
		"sampling frequency": {{2, 5}, {0xF, 4}, {48000, 24}, {1, 4}, {0, 1}, {0, 1}, {0, 1}},
		// coreCoderDelay follows dependsOnCoreCoder
		"core coder": {{2, 5}, {3, 4}, {1, 4}, {0, 1}, {1, 1}, {0x1234, 14}, {0, 1}},
		// extensionFlag3 follows extensionFlag
		"extension": {{2, 5}, {3, 4}, {2, 4}, {0, 1}, {0, 1}, {1, 1}, {0, 1}},
	} {
		t.Run(name, func(t *testing.T) {
			config, conf := muxConfigV0(asc...)
			b, err := LATMConfig("cpresent=0;config=" + config)
			require.NoError(t, err)
			require.Equal(t, conf, hex.EncodeToString(b))
		})
	}
}

// RFC 6416 4: an AAC LC config with more programs or layers is no config of
// one stream
func TestLATMConfigLayers(t *testing.T) {
	lc := []field{{2, 5}, {3, 4}, {1, 4}, {0, 1}, {0, 1}, {0, 1}}
	for _, tc := range []struct{ programs, layers byte }{{0, 1}, {1, 0}} {
		config, _ := muxConfigLayers(tc.programs, tc.layers, lc...)
		_, err := LATMConfig("cpresent=0;config=" + config)
		require.Error(t, err, tc)
	}
}

func TestLATMConfig(t *testing.T) {
	// channelConfiguration 0, the channels come in a program_config_element
	pce, _ := muxConfigV0(field{2, 5}, field{6, 4}, field{0, 4}, field{0, 1}, field{0, 1}, field{0, 1})

	for _, tc := range []struct {
		name string
		fmtp string
		asc  string // empty for a config left as MP4A-LATM
	}{
		// RFC 6416 7.4.1.3, 64 kbit/s AAC LC stereo at 24 kHz
		{name: "rfc 6416 aac lc", fmtp: "profile-level-id=1; bitrate=64000; cpresent=0; object=2; config=400026203fc0", asc: "1310"},
		// ffmpeg -rtpflags latm, mono at 48 and 16 kHz
		{name: "ffmpeg 48k", fmtp: "profile-level-id=41;cpresent=0;config=400023103fc0", asc: "1188"},
		{name: "ffmpeg 16k", fmtp: "profile-level-id=40;cpresent=0;config=400028103fc0", asc: "1408"},
		{name: "names any case", fmtp: "CPresent=0; Config=400023103fc0", asc: "1188"},
		{name: "audioMuxVersion 1", fmtp: "cpresent=0;config=" + muxConfig(0x1188, 0, 0), asc: "1188"},

		// RFC 6416 7.4.1.1: the config comes in band
		{name: "in band", fmtp: "object=2; cpresent=1"},
		// RFC 6416 7.3: cpresent defaults to 1
		{name: "cpresent missing", fmtp: "config=400023103fc0"},
		{name: "config missing", fmtp: "cpresent=0"},
		{name: "config not hex", fmtp: "cpresent=0;config=40002x"},
		{name: "config short", fmtp: "cpresent=0;config=4000"},
		// RFC 6416 7.4.1.2, CELP
		{name: "celp", fmtp: "profile-level-id=9; object=8; cpresent=0; config=40008B18388380"},
		// RFC 6416 7.4.1.5, SBR signaled explicitly
		{name: "explicit sbr", fmtp: "profile-level-id=44; bitrate=64000; cpresent=0; config=40005623101fe0; SBR-enabled=1"},
		// RFC 6416 7.4.1.8, MPEG Surround in a second layer
		{name: "two layers", fmtp: "profile-level-id=1; bitrate=64000; cpresent=0; SBR-enabled=1; config=8FF8004192B11880FF0DDE3699F2408C00536C02313CF3CE0FF0"},
		{name: "fixed frame length", fmtp: "cpresent=0;config=" + muxConfig(0x1188, 1, 0)},
		{name: "other data", fmtp: "cpresent=0;config=" + muxConfig(0x1188, 0, 1)},
		{name: "program config element", fmtp: "cpresent=0;config=" + pce},
		{name: "program config element, audioMuxVersion 1", fmtp: "cpresent=0;config=" + muxConfig(0x1300, 0, 0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			asc, err := LATMConfig(tc.fmtp)
			if tc.asc == "" {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.asc, hex.EncodeToString(asc))
		})
	}
}

func TestLATMToCodec(t *testing.T) {
	latm := &core.Codec{Name: core.CodecLATM, ClockRate: 48000, Channels: 1, PayloadType: 97, FmtpLine: "profile-level-id=41;cpresent=0;config=400023103fc0"}

	codec, err := LATMToCodec(latm)
	require.NoError(t, err)
	require.Equal(t, &core.Codec{Name: core.CodecAAC, ClockRate: 48000, Channels: 1, PayloadType: 97, FmtpLine: FMTP + "1188"}, codec)

	// RFC 6416 7.3: the clock defaults to 90000, the AUs would not follow
	// each other at 1024 of it
	latm.ClockRate = 90000
	_, err = LATMToCodec(latm)
	require.Error(t, err)
}

// latmElement is an audioMuxElement with one subframe of each unit
func latmElement(units ...[]byte) []byte {
	var b []byte
	for _, unit := range units {
		size := len(unit)
		for ; size >= 255; size -= 255 {
			b = append(b, 255)
		}
		b = append(b, byte(size))
		b = append(b, unit...)
	}
	return b
}

func unit(size int, fill byte) []byte {
	return bytes.Repeat([]byte{fill}, size)
}

type repacked struct {
	packets []*rtp.Packet
	units   [][]byte
}

func repack(t *testing.T, packets ...*rtp.Packet) *repacked {
	t.Helper()
	r := &repacked{}
	depay := RTPDepay(func(packet *rtp.Packet) {
		r.units = append(r.units, packet.Payload)
	})
	pay := LATMToRTP(func(packet *rtp.Packet) {
		r.packets = append(r.packets, packet)
		depay(packet)
	})
	for _, packet := range packets {
		pay(packet)
	}
	return r
}

func latmRTP(seq uint16, ts uint32, marker bool, payload []byte) *rtp.Packet {
	return &rtp.Packet{
		Header:  rtp.Header{Version: 2, PayloadType: 97, SequenceNumber: seq, Timestamp: ts, Marker: marker, SSRC: 1},
		Payload: payload,
	}
}

func TestLATMToRTP(t *testing.T) {
	t.Run("one subframe", func(t *testing.T) {
		au := unit(200, 1)
		r := repack(t, latmRTP(10, 1000, true, latmElement(au)))

		require.Len(t, r.packets, 1)
		p := r.packets[0]
		require.Equal(t, rtp.Header{Version: 2, PayloadType: 97, SequenceNumber: 10, Timestamp: 1000, Marker: true, SSRC: 1}, p.Header)
		// AU-headers-length 16 bits, size 200 and index 0, then the AU
		require.Equal(t, append([]byte{0x00, 0x10, 200 >> 5, 200 << 3 & 0xFF}, au...), p.Payload)
		require.Equal(t, [][]byte{au}, r.units)
	})

	t.Run("length over 255", func(t *testing.T) {
		au := unit(555, 2) // PayloadLengthInfo 255, 255, 45
		r := repack(t, latmRTP(1, 0, true, latmElement(au)))
		require.Equal(t, [][]byte{au}, r.units)
	})

	t.Run("length of 255", func(t *testing.T) {
		au := unit(255, 3) // PayloadLengthInfo 255, 0
		r := repack(t, latmRTP(1, 0, true, latmElement(au)))
		require.Equal(t, [][]byte{au}, r.units)
	})

	t.Run("subframes", func(t *testing.T) {
		// numSubFrames 1, or two audioMuxElements in the packet
		a, b := unit(100, 4), unit(300, 5)
		r := repack(t, latmRTP(1, 0, true, latmElement(a, b)))

		require.Len(t, r.packets, 1)
		require.Equal(t, []byte{0x00, 0x20, 100 >> 5, 100 << 3 & 0xFF, 300 >> 5, 300 << 3 & 0xFF}, r.packets[0].Payload[:6])
		require.Equal(t, [][]byte{a, b}, r.units)
	})

	t.Run("fragments", func(t *testing.T) {
		au := unit(3000, 6)
		element := latmElement(au)
		r := repack(t,
			latmRTP(7, 500, false, element[:1000]),
			latmRTP(8, 500, false, element[1000:2000]),
			latmRTP(9, 500, true, element[2000:]),
		)

		require.Len(t, r.packets, 1)
		require.Equal(t, uint16(9), r.packets[0].SequenceNumber)
		require.Equal(t, uint32(500), r.packets[0].Timestamp)
		require.Equal(t, [][]byte{au}, r.units)
	})

	t.Run("lost fragment", func(t *testing.T) {
		a, b := unit(3000, 7), unit(100, 8)
		element := latmElement(a)
		r := repack(t,
			latmRTP(1, 0, false, element[:1000]),
			// 2 is lost
			latmRTP(3, 0, true, element[2000:]),
			latmRTP(4, 1024, true, latmElement(b)),
		)
		require.Equal(t, [][]byte{b}, r.units)
	})

	t.Run("lost fragment between subframes", func(t *testing.T) {
		// the lengths still add up, the AU after the gap would take the
		// time of the lost one
		a, c, d := unit(100, 15), unit(100, 17), unit(100, 18)
		r := repack(t,
			latmRTP(1, 0, false, latmElement(a)),
			// 2 with the subframe between is lost
			latmRTP(3, 0, true, latmElement(c)),
			latmRTP(4, 3072, true, latmElement(d)),
		)
		require.Equal(t, [][]byte{d}, r.units)
	})

	t.Run("lost last fragment", func(t *testing.T) {
		a, b := unit(3000, 9), unit(100, 10)
		element := latmElement(a)
		r := repack(t,
			latmRTP(1, 0, false, element[:1000]),
			// 2 with the marker is lost, the next element starts
			latmRTP(3, 1024, true, latmElement(b)),
		)
		require.Equal(t, [][]byte{b}, r.units)
	})

	t.Run("lost element", func(t *testing.T) {
		// a whole element lost between two is no damage
		a, b := unit(100, 11), unit(100, 12)
		r := repack(t,
			latmRTP(1, 0, true, latmElement(a)),
			latmRTP(3, 2048, true, latmElement(b)),
		)
		require.Equal(t, [][]byte{a, b}, r.units)
	})

	t.Run("wrong length", func(t *testing.T) {
		a, b := unit(100, 13), unit(100, 14)
		damaged := latmElement(a)
		damaged[0] = 150 // more than the element holds
		r := repack(t,
			latmRTP(1, 0, true, damaged),
			latmRTP(2, 1024, true, append(latmElement(a), 0)), // a subframe of size 0
			latmRTP(3, 2048, true, latmElement(b)),
		)
		require.Equal(t, [][]byte{b}, r.units)
	})
}

// Configs come from the network, none panics the parser and one it takes is
// AAC LC with channels
func FuzzLATMConfig(f *testing.F) {
	for _, config := range []string{
		"400023103fc0", "400026203fc0", "40005623101fe0", "4001d613101fe0",
		"8FF8004192B11880FF0DDE3699F2408C00536C02313CF3CE0FF0", muxConfig(0x1188, 0, 0),
	} {
		b, err := hex.DecodeString(config)
		require.NoError(f, err)
		f.Add(b)
	}

	f.Fuzz(func(t *testing.T, config []byte) {
		conf, err := LATMConfig("cpresent=0;config=" + hex.EncodeToString(config))
		if err != nil {
			return
		}
		objType, _, channels, _ := DecodeConfig(conf)
		require.Equal(t, byte(TypeAACLC), objType)
		require.NotZero(t, channels)
	})
}

// Packets come from the network, none panics the repacker and each payload it
// gives is AAC of RFC 3640 with AUs that fill it
func FuzzLATMToRTP(f *testing.F) {
	element := latmElement(unit(100, 1), unit(300, 2))
	f.Add(element[:50], element[50:], false, false)
	f.Add(latmElement(unit(255, 3)), latmElement(unit(555, 4)), true, false)
	f.Add(element[:50], element[50:], false, true)

	f.Fuzz(func(t *testing.T, first, second []byte, marker, gap bool) {
		var payloads [][]byte
		pay := LATMToRTP(func(packet *rtp.Packet) {
			payloads = append(payloads, packet.Payload)
		})
		seq := uint16(1)
		if gap {
			seq = 2
		}
		pay(latmRTP(0, 0, marker, first))
		pay(latmRTP(seq, 0, true, second))

		for _, b := range payloads {
			n := int(binary.BigEndian.Uint16(b)) / 16
			require.NotZero(t, n)
			size := 2 + 2*n
			for i := range n {
				au := binary.BigEndian.Uint16(b[2+2*i:])
				require.Zero(t, au&7) // AU-index
				size += int(au >> 3)
			}
			require.Equal(t, len(b), size)
		}
	})
}
