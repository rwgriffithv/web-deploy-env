//go:build cgo && nolibopusfile

package audio

import (
	"testing"
	"time"
)

func TestOpusEncoderProducesOne20msPacket(t *testing.T) {
	encoder, err := NewOpusEncoder()
	if err != nil {
		t.Fatal(err)
	}
	packet, err := encoder.Encode(make([]float32, SynthesisOpusFrameSamples))
	if err != nil {
		t.Fatal(err)
	}
	if len(packet) == 0 {
		t.Fatal("empty opus packet")
	}
	duration, err := PacketDuration(packet)
	if err != nil {
		t.Fatal(err)
	}
	if duration != 20*time.Millisecond {
		t.Fatalf("packet duration = %s, want 20ms", duration)
	}
	decoder, err := NewOpusDecoder()
	if err != nil {
		t.Fatal(err)
	}
	samples, decodedDuration, err := decoder.Decode(packet)
	if err != nil {
		t.Fatal(err)
	}
	if decodedDuration != 20*time.Millisecond || len(samples) != SynthesisOpusFrameSamples {
		t.Fatalf("decoded %d samples in %s", len(samples), decodedDuration)
	}
}

func TestOpusEncoderRejectsWrongFrameSize(t *testing.T) {
	encoder, err := NewOpusEncoder()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := encoder.Encode(make([]float32, SynthesisOpusFrameSamples-1)); err == nil {
		t.Fatal("expected an error for a short frame")
	}
}
