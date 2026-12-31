package audio

import (
	"encoding/binary"
	"errors"
	"math"
	"testing"
)

func TestDecodePCM16AcceptsOne20msFrame(t *testing.T) {
	frame := make([]byte, PCM16FrameBytes)
	for i := 0; i < PCM16FrameBytes/2; i++ {
		binary.LittleEndian.PutUint16(frame[2*i:], uint16(int16(i-160)))
	}
	samples, err := DecodePCM16(frame)
	if err != nil {
		t.Fatalf("DecodePCM16: %v", err)
	}
	if len(samples) != PCM16FrameBytes/2 {
		t.Fatalf("got %d samples, want %d", len(samples), PCM16FrameBytes/2)
	}
	if want := float32(int16(-160)) / 32768; samples[0] != want {
		t.Fatalf("sample 0 = %v, want %v", samples[0], want)
	}
	if want := float32(int16(159)) / 32768; samples[len(samples)-1] != want {
		t.Fatalf("last sample = %v, want %v", samples[len(samples)-1], want)
	}
}

func TestDecodePCM16RejectsWrongSize(t *testing.T) {
	for _, size := range []int{0, PCM16FrameBytes - 2, PCM16FrameBytes + 2, PCM16FrameBytes * 2} {
		if _, err := DecodePCM16(make([]byte, size)); !errors.Is(err, ErrInvalidPCM16Frame) {
			t.Fatalf("size %d: err = %v, want ErrInvalidPCM16Frame", size, err)
		}
	}
}

func TestResamplerOutputLength(t *testing.T) {
	resampler := NewResampler48to16()
	input := make([]float32, 4800)                         // 100 ms at 48 kHz
	if got := len(resampler.Process(input)); got != 1600 { // 100 ms at 16 kHz
		t.Fatalf("single chunk: got %d samples, want 1600", got)
	}

	resampler.Reset()
	total := 0
	for remaining := 4800; remaining > 0; {
		chunk := 640
		if remaining < chunk {
			chunk = remaining
		}
		total += len(resampler.Process(make([]float32, chunk)))
		remaining -= chunk
	}
	if total != 1600 {
		t.Fatalf("streamed chunks: got %d samples, want 1600", total)
	}
}

func TestResamplerPassesInBandTone(t *testing.T) {
	const (
		frequency = 1000.0
		amplitude = 0.5
		samples   = OpusSampleRate / 2
	)
	input := tone(frequency, amplitude, samples)
	output := NewResampler48to16().Process(input)
	if len(output) != samples/resampleFactor {
		t.Fatalf("got %d samples, want %d", len(output), samples/resampleFactor)
	}
	got := rms(output[200:])
	want := rms(input[600:])
	if math.Abs(got-want)/want > 0.05 {
		t.Fatalf("in-band tone RMS = %.5f, want %.5f (+/-5%%)", got, want)
	}
}

func TestResamplerSuppressesOutOfBandTone(t *testing.T) {
	const (
		amplitude = 0.5
		samples   = OpusSampleRate / 2
	)
	passOutput := NewResampler48to16().Process(tone(1000, amplitude, samples))
	stopOutput := NewResampler48to16().Process(tone(12000, amplitude, samples))
	passRMS := rms(passOutput[200:])
	stopRMS := rms(stopOutput[200:])
	if stopRMS > passRMS*0.01 {
		t.Fatalf("12 kHz RMS = %.6f, want < 1%% of in-band RMS %.6f", stopRMS, passRMS)
	}
}

func TestResamplerImpulseResponseIsBounded(t *testing.T) {
	const impulseAt = 1000
	input := make([]float32, 2000)
	input[impulseAt] = 1
	output := NewResampler48to16().Process(input)
	if len(output) != len(input)/resampleFactor {
		t.Fatalf("got %d samples, want %d", len(output), len(input)/resampleFactor)
	}
	first, last := -1, -1
	for i, sample := range output {
		if sample != 0 {
			if first < 0 {
				first = i
			}
			last = i
		}
	}
	if first < 0 {
		t.Fatal("impulse produced no output")
	}
	// The FIR support maps to at most resampleTaps/resampleFactor + 1 output
	// samples around the impulse's group delay.
	if span := last - first + 1; span > resampleTaps/resampleFactor+1 {
		t.Fatalf("impulse response spans %d samples, want <= %d", span, resampleTaps/resampleFactor+1)
	}
}

func TestResamplerChunkingMatchesSingleCall(t *testing.T) {
	input := tone(440, 0.3, 960)
	single := NewResampler48to16().Process(input)

	chunked := NewResampler48to16()
	var streamed []float32
	for start := 0; start < len(input); start += 100 {
		end := min(start+100, len(input))
		streamed = append(streamed, chunked.Process(input[start:end])...)
	}
	if len(streamed) != len(single) {
		t.Fatalf("chunked length %d != single length %d", len(streamed), len(single))
	}
	for i := range single {
		if streamed[i] != single[i] {
			t.Fatalf("sample %d: chunked %v != single %v", i, streamed[i], single[i])
		}
	}
}

func tone(frequency, amplitude float64, samples int) []float32 {
	out := make([]float32, samples)
	for i := range out {
		out[i] = float32(amplitude * math.Sin(2*math.Pi*frequency*float64(i)/OpusSampleRate))
	}
	return out
}

func rms(samples []float32) float64 {
	var sum float64
	for _, sample := range samples {
		sum += float64(sample) * float64(sample)
	}
	return math.Sqrt(sum / float64(len(samples)))
}
