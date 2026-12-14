package audio

import (
	"math"
	"testing"
)

func synthesisTone(frequency, amplitude float64, samples int) []float32 {
	out := make([]float32, samples)
	for i := range out {
		out[i] = float32(amplitude * math.Sin(2*math.Pi*frequency*float64(i)/synthesisInputRate))
	}
	return out
}

func TestSynthesisResamplerLength(t *testing.T) {
	resampler, err := NewSynthesisResampler()
	if err != nil {
		t.Fatal(err)
	}
	input := synthesisTone(1000, 0.5, synthesisInputRate)
	output := append(resampler.Process(input), resampler.Flush()...)
	want := synthesisInputRate * synthesisOutputRate / synthesisInputRate
	if diff := len(output) - want; diff < -1 || diff > 1 {
		t.Fatalf("got %d samples, want about %d", len(output), want)
	}
}

func TestSynthesisResamplerDCGain(t *testing.T) {
	resampler, err := NewSynthesisResampler()
	if err != nil {
		t.Fatal(err)
	}
	input := make([]float32, synthesisInputRate)
	for i := range input {
		input[i] = 0.5
	}
	output := append(resampler.Process(input), resampler.Flush()...)
	// Ignore the edge transients; the interior must preserve the DC level.
	interior := output[1000 : len(output)-1000]
	for i, sample := range interior {
		if math.Abs(float64(sample)-0.5) > 0.001 {
			t.Fatalf("interior sample %d = %f, want 0.5", i, sample)
		}
	}
}

func TestSynthesisResamplerPassesInBandTone(t *testing.T) {
	resampler, err := NewSynthesisResampler()
	if err != nil {
		t.Fatal(err)
	}
	input := synthesisTone(1000, 0.5, synthesisInputRate/2)
	output := append(resampler.Process(input), resampler.Flush()...)
	got := rms(output[2000 : len(output)-2000])
	want := rms(input[500 : len(input)-500])
	if math.Abs(got-want)/want > 0.10 {
		t.Fatalf("in-band RMS = %.5f, want %.5f (+/-10%%)", got, want)
	}
}

func TestSynthesisResamplerAttenuatesStopbandTone(t *testing.T) {
	pass := func() float64 {
		resampler, err := NewSynthesisResampler()
		if err != nil {
			t.Fatal(err)
		}
		input := synthesisTone(1000, 0.5, synthesisInputRate/2)
		output := append(resampler.Process(input), resampler.Flush()...)
		return rms(output[2000 : len(output)-2000])
	}
	stop := func() float64 {
		resampler, err := NewSynthesisResampler()
		if err != nil {
			t.Fatal(err)
		}
		input := synthesisTone(10900, 0.5, synthesisInputRate/2)
		output := append(resampler.Process(input), resampler.Flush()...)
		return rms(output[2000 : len(output)-2000])
	}
	passRMS := pass()
	stopRMS := stop()
	// The approved design requires at least 50 dB of stopband suppression;
	// the 10.9 kHz probe sits just below the input Nyquist.
	if stopRMS > passRMS*0.003 {
		t.Fatalf("10.9 kHz RMS = %.6f, want < 0.3%% of in-band RMS %.6f",
			stopRMS, passRMS)
	}
}

func TestSynthesisResamplerChunkingMatchesSingleCall(t *testing.T) {
	input := synthesisTone(440, 0.3, 10000)
	single, err := NewSynthesisResampler()
	if err != nil {
		t.Fatal(err)
	}
	want := append(single.Process(input), single.Flush()...)

	chunked, err := NewSynthesisResampler()
	if err != nil {
		t.Fatal(err)
	}
	var got []float32
	for start := 0; start < len(input); start += 997 {
		end := start + 997
		if end > len(input) {
			end = len(input)
		}
		got = append(got, chunked.Process(input[start:end])...)
	}
	got = append(got, chunked.Flush()...)

	if len(got) != len(want) {
		t.Fatalf("chunked length = %d, want %d", len(got), len(want))
	}
	for i := range want {
		if math.Abs(float64(got[i]-want[i])) > 1e-5 {
			t.Fatalf("sample %d = %f, want %f", i, got[i], want[i])
		}
	}
}

func TestSynthesisResamplerFlushIsIdempotent(t *testing.T) {
	resampler, err := NewSynthesisResampler()
	if err != nil {
		t.Fatal(err)
	}
	resampler.Process(make([]float32, 1000))
	if got := resampler.Flush(); len(got) == 0 {
		t.Fatal("first flush returned no samples")
	}
	if got := resampler.Flush(); len(got) != 0 {
		t.Fatalf("second flush returned %d samples", len(got))
	}
}
