package aac

import (
	"bytes"
	"encoding/binary"
	"testing"
)

func TestADTSFrameLengths(t *testing.T) {
	frame := []byte{0xff, 0xf1, 0x50, 0x80, 0, 0x1f, 0xfc, 1, 2}
	WriteADTSSize(frame, uint16(len(frame)))
	for _, n := range []uint16{0, 1, 6, 10, 8191} {
		bad := bytes.Clone(frame)
		bad[3] &= 0xfc
		bad[4] = 0
		bad[5] &= 0x1f
		WriteADTSSize(bad, n)
		if ADTStoRTP(bad) != nil || ADTSTimeSize(bad) != 0 {
			t.Fatalf("invalid ADTS size %d accepted", n)
		}
	}
	for _, bad := range [][]byte{frame[:6], append(bytes.Clone(frame), 1), {1, 2, 3, 4, 5, 6, 7}} {
		if ADTSTimeSize(bad) != 0 {
			t.Fatal("invalid ADTS data accepted")
		}
	}
	for _, bad := range [][]byte{frame[:6], {1, 2, 3, 4, 5, 6, 7}} {
		if ADTStoRTP(bad) != nil {
			t.Fatal("invalid ADTS data accepted")
		}
	}
	// the complete frames before the broken rest are kept (a TS packet lost
	// in the PES), the broken rest is dropped
	for _, rest := range [][]byte{{1}, frame[:6], {0xff, 0xf1, 0x50}} {
		b := ADTStoRTP(append(bytes.Clone(frame), rest...))
		if binary.BigEndian.Uint16(b) != 16 || !bytes.Equal(b[4:], frame) {
			t.Fatalf("complete frame not kept: %x", b)
		}
	}
	src := append(bytes.Clone(frame), frame...)
	b := ADTStoRTP(src)
	if len(b) != 6+len(src) || binary.BigEndian.Uint16(b) != 32 || !bytes.Equal(b[6:], src) {
		t.Fatalf("invalid RTP framing: %x", b)
	}
	if ADTSTimeSize(src) != 2*AUTime {
		t.Fatal("incorrect ADTS duration")
	}
	// AU-headers-length names up to 4095 headers, the frames past them are left out
	b = ADTStoRTP(bytes.Repeat(frame, 4096))
	if binary.BigEndian.Uint16(b) != 4095*16 || len(b) != 2+4095*2+4095*len(frame) {
		t.Fatal("AU headers length overflow accepted")
	}
}
