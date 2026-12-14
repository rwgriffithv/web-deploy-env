package tts

// frameBuffer accumulates resampled audio and emits fixed-size frames. The
// final partial frame is zero-padded by Flush so every transport frame has the
// same duration.
type frameBuffer struct {
	size    int
	samples []float32
}

func newFrameBuffer(size int) *frameBuffer {
	return &frameBuffer{size: size}
}

func (f *frameBuffer) Write(input []float32, emit func([]float32) error) error {
	f.samples = append(f.samples, input...)
	for len(f.samples) >= f.size {
		if err := emit(f.samples[:f.size]); err != nil {
			return err
		}
		f.samples = f.samples[f.size:]
	}
	return nil
}

func (f *frameBuffer) Flush(emit func([]float32) error) error {
	if len(f.samples) == 0 {
		return nil
	}
	frame := make([]float32, f.size)
	copy(frame, f.samples)
	f.samples = nil
	return emit(frame)
}
