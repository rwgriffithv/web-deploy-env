package audio

import (
	"fmt"
	"math"
	"sync"
)

const (
	synthesisInputRate  = SynthesisInputSampleRate
	synthesisOutputRate = SynthesisOpusSampleRate
	synthesisTaps       = 64
	synthesisCutoff     = 0.45 // cycles per input sample
)

// SynthesisResampler converts the TTS model's 22.05 kHz mono output to 48 kHz.
// It is a streaming rational resampler: Process may be called with arbitrary
// chunk sizes and carries filter history and output phase across calls. Call
// Flush once at end of input to drain the tail. It is not safe for concurrent
// use; each synthesis request owns one.
type SynthesisResampler struct {
	phases  int // output samples per input period (L)
	step    int // input samples per output period (M)
	half    int
	coeffs  [][]float32
	buf     []float32
	base    int // absolute input index of buf[0]
	nextOut int
	totalIn int
}

type synthesisCoefficients struct {
	phases int
	step   int
	coeffs [][]float32
}

var synthesisTable = sync.OnceValues(buildSynthesisCoefficients)

// NewSynthesisResampler builds a resampler for 48 kHz output.
func NewSynthesisResampler() (*SynthesisResampler, error) {
	table, err := synthesisTable()
	if err != nil {
		return nil, err
	}
	return &SynthesisResampler{
		phases: table.phases,
		step:   table.step,
		half:   synthesisTaps / 2,
		coeffs: table.coeffs,
	}, nil
}

func buildSynthesisCoefficients() (synthesisCoefficients, error) {
	g := gcd(synthesisInputRate, synthesisOutputRate)
	step := synthesisInputRate / g
	phases := synthesisOutputRate / g
	if synthesisInputRate*phases != synthesisOutputRate*step {
		return synthesisCoefficients{}, fmt.Errorf(
			"audio: %d -> %d is not an exact rational ratio", synthesisInputRate, synthesisOutputRate)
	}
	table := synthesisCoefficients{
		phases: phases,
		step:   step,
		coeffs: make([][]float32, phases),
	}
	half := float64(synthesisTaps / 2)
	for phase := 0; phase < phases; phase++ {
		fraction := float64(phase) / float64(phases)
		taps := make([]float32, synthesisTaps)
		var sum float64
		for tap := 0; tap < synthesisTaps; tap++ {
			// Input sample k = i - half + 1 + tap for output time i+fraction.
			d := fraction + half - 1 - float64(tap)
			x := 2 * synthesisCutoff * d
			sinc := 1.0
			if x != 0 {
				sinc = math.Sin(math.Pi*x) / (math.Pi * x)
			}
			window := 0.42 + 0.5*math.Cos(math.Pi*d/half) + 0.08*math.Cos(2*math.Pi*d/half)
			value := 2 * synthesisCutoff * sinc * window
			taps[tap] = float32(value)
			sum += value
		}
		if sum == 0 {
			return synthesisCoefficients{}, fmt.Errorf(
				"audio: synthesis filter has zero gain at phase %d", phase)
		}
		for tap := range taps {
			taps[tap] /= float32(sum)
		}
		table.coeffs[phase] = taps
	}
	return table, nil
}

func gcd(a, b int) int {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}

// Process resamples one chunk. It returns the output samples that are safe to
// emit once enough future input is buffered.
func (r *SynthesisResampler) Process(input []float32) []float32 {
	if len(input) == 0 {
		return nil
	}
	r.buf = append(r.buf, input...)
	r.totalIn += len(input)
	return r.compute(false)
}

// Flush drains the filter tail with zero padding and resets the resampler.
func (r *SynthesisResampler) Flush() []float32 {
	out := r.compute(true)
	r.buf = nil
	r.base = 0
	r.nextOut = 0
	r.totalIn = 0
	return out
}

func (r *SynthesisResampler) compute(flush bool) []float32 {
	out := make([]float32, 0, 1024)
	totalOut := 0
	if flush {
		totalOut = r.totalIn * r.phases / r.step
	}
	for {
		num := r.nextOut * r.step
		i := num / r.phases
		phase := num % r.phases
		if flush {
			if r.nextOut >= totalOut {
				break
			}
		} else if i+r.half >= r.base+len(r.buf) {
			break
		}
		coefficients := r.coeffs[phase]
		var sum float32
		for tap, coefficient := range coefficients {
			k := i - r.half + 1 + tap
			index := k - r.base
			if index >= 0 && index < len(r.buf) {
				sum += coefficient * r.buf[index]
			}
		}
		out = append(out, sum)
		r.nextOut++
	}
	if next := r.nextOut*r.step/r.phases - r.half + 1; next > r.base {
		drop := next - r.base
		if drop > len(r.buf) {
			drop = len(r.buf)
		}
		r.buf = append(r.buf[:0], r.buf[drop:]...)
		r.base += drop
	}
	return out
}
