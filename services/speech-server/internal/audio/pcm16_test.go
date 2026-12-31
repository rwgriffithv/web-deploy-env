package audio

import (
	"encoding/binary"
	"testing"
)

func TestDecodePCM16BoundaryValues(t *testing.T) {
	frame := make([]byte, PCM16FrameBytes)
	minimum := int16(-32768)
	maximum := int16(32767)
	binary.LittleEndian.PutUint16(frame[0:], uint16(minimum))
	binary.LittleEndian.PutUint16(frame[2:], uint16(maximum))
	samples, err := DecodePCM16(frame)
	if err != nil {
		t.Fatalf("DecodePCM16: %v", err)
	}
	if samples[0] != -1 {
		t.Fatalf("minimum sample = %v, want -1", samples[0])
	}
	if want := float32(32767) / 32768; samples[1] != want {
		t.Fatalf("maximum sample = %v, want %v", samples[1], want)
	}
}
