package h264

import (
	"bytes"
	"testing"
)

func TestDecodeConfigMissingPPSCount(t *testing.T) {
	for _, b := range [][]byte{
		{1, 0x42, 0, 0x1f, 0xff, 0xe0},
		{1, 0x42, 0, 0x1f, 0xff, 0xe1, 0, 1, 0x67},
	} {
		_, _, pps := DecodeConfig(b)
		if pps != nil {
			t.Fatal("unexpected PPS")
		}
	}
}

func TestEncodeConfigSizes(t *testing.T) {
	sps := []byte{0x67, 0x42, 0x00, 0x0a, 0xf8, 0x41, 0xa2}
	if conf := EncodeConfig(sps, make([]byte, 0xFFFF)); len(conf) != 5+3+len(sps)+3+0xFFFF {
		t.Fatalf("wrong size %d", len(conf))
	}
	for _, sets := range [][2][]byte{{sps[:3], {0x68}}, {make([]byte, 0x10000), {0x68}}, {sps, make([]byte, 0x10000)}} {
		if conf := EncodeConfig(sets[0], sets[1]); conf != nil {
			t.Fatalf("expected no config for sizes %d and %d", len(sets[0]), len(sets[1]))
		}
	}
}

func TestDecodeSPSRejectsLongPOCCycle(t *testing.T) {
	// pic_order_cnt_type 1 with 65535 offsets, then a 16x16 picture
	sps := []byte{0x67, 0x42, 0x00, 0x1e, 0xd3, 0x00, 0x00, 0x80, 0x00, 0x7f}
	sps = append(sps, bytes.Repeat([]byte{0xff}, 8191)...)
	sps = append(sps, 0xbc, 0x80)
	if s := DecodeSPS(sps); s != nil {
		t.Fatalf("expected no SPS, got %dx%d", s.Width(), s.Height())
	}
}
