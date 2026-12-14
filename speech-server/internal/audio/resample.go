package audio

import "math"

const (
	// resampleFactor is 48 kHz / 16 kHz.
	resampleFactor = OpusSampleRate / EngineSampleRate
	// resampleTaps is the length of the anti-alias FIR. A longer filter buys a
	// narrower transition band at linear cost per output sample.
	resampleTaps = 63
	// resampleCutoffHz is just below the 8 kHz output Nyquist, so speech band
	// content passes and everything that would alias is suppressed.
	resampleCutoffHz = 7200.0
)

// Resampler48to16 decimates 48 kHz mono float32 audio to 16 kHz with an
// anti-alias low-pass FIR. It is a streaming filter: Process may be called with
// arbitrary chunk sizes and carries filter history and decimation phase across
// calls. It is not safe for concurrent use; each session owns one.
type Resampler48to16 struct {
	taps  []float32
	ring  []float32
	pos   int
	phase int
}

// NewResampler48to16 builds a resampler with a Blackman-windowed sinc filter
// normalized to unity DC gain.
func NewResampler48to16() *Resampler48to16 {
	return &Resampler48to16{
		taps: lowPassTaps(),
		ring: make([]float32, resampleTaps),
	}
}

// Reset clears the filter history and decimation phase.
func (r *Resampler48to16) Reset() {
	clear(r.ring)
	r.pos = 0
	r.phase = 0
}

// Process converts one chunk of 48 kHz mono samples to 16 kHz mono samples.
// Output length is floor((len(input)+phase)/3); the filter has a group delay of
// (resampleTaps-1)/2 input samples.
func (r *Resampler48to16) Process(input []float32) []float32 {
	if len(input) == 0 {
		return nil
	}
	output := make([]float32, 0, (len(input)+r.phase)/resampleFactor+1)
	for _, sample := range input {
		r.push(sample)
		r.phase++
		if r.phase == resampleFactor {
			r.phase = 0
			output = append(output, r.dot())
		}
	}
	return output
}

func (r *Resampler48to16) push(sample float32) {
	r.ring[r.pos] = sample
	r.pos = (r.pos + 1) % len(r.ring)
}

// dot convolves the ring buffer with the filter. ring[pos] is the oldest
// sample, so index k walks from oldest to newest; the windowed-sinc taps are
// symmetric, so the direction does not change the result.
func (r *Resampler48to16) dot() float32 {
	var sum float32
	for k, coefficient := range r.taps {
		sum += coefficient * r.ring[(r.pos+k)%len(r.ring)]
	}
	return sum
}

func lowPassTaps() []float32 {
	taps := make([]float32, resampleTaps)
	center := float64(resampleTaps-1) / 2
	cutoff := resampleCutoffHz / OpusSampleRate // cycles per input sample
	var sum float64
	for i := range taps {
		offset := float64(i) - center
		sinc := 1.0
		if offset != 0 {
			sinc = math.Sin(2*math.Pi*cutoff*offset) / (2 * math.Pi * cutoff * offset)
		}
		window := 0.42 + 0.5*math.Cos(math.Pi*offset/center) + 0.08*math.Cos(2*math.Pi*offset/center)
		value := 2 * cutoff * sinc * window
		taps[i] = float32(value)
		sum += value
	}
	for i := range taps {
		taps[i] /= float32(sum)
	}
	return taps
}
