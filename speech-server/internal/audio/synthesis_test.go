package audio

import "testing"

func TestSynthesisFrameConstants(t *testing.T) {
	if SynthesisOpusSampleRate != 48000 {
		t.Fatalf("rate = %d", SynthesisOpusSampleRate)
	}
	if SynthesisOpusFrameSamples != 960 {
		t.Fatalf("frame samples = %d", SynthesisOpusFrameSamples)
	}
	if SynthesisOpusBitrate != 24000 || SynthesisOpusComplexity != 5 {
		t.Fatalf("opus settings = %d/%d", SynthesisOpusBitrate, SynthesisOpusComplexity)
	}
}
