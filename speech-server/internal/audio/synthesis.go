package audio

// Synthesis output contracts. The TTS engine emits 22.05 kHz mono float32;
// these constants define the transport frames the client receives.
const (
	// SynthesisInputSampleRate is the Piper/VITS model output rate. The
	// resampler converts it to the Opus transport rate.
	SynthesisInputSampleRate = 22050
	// SynthesisOpusSampleRate is the Opus output rate.
	SynthesisOpusSampleRate = 48000
	// SynthesisFrameDuration is the only synthesis frame duration.
	SynthesisFrameDuration = 20 // milliseconds
	// SynthesisOpusFrameSamples is one 20 ms frame at 48 kHz.
	SynthesisOpusFrameSamples = SynthesisOpusSampleRate / 1000 * SynthesisFrameDuration
	// SynthesisOpusBitrate is the mono speech bitrate pinned by the addendum.
	SynthesisOpusBitrate = 24000
	// SynthesisOpusComplexity balances encoding cost and quality.
	SynthesisOpusComplexity = 5
)
