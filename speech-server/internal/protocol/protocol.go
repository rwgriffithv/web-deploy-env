// Package protocol owns the speech.v1 recognition wire contract: client
// messages, server events, stable error codes, and the raw STT text contract.
// It applies transport hygiene only. Punctuation, casing, inverse text
// normalization, replacements, and spoken-command interpretation are app
// policy and are never implemented here.
package protocol

const (
	// Version is the speech.v1 protocol version carried by the start message.
	Version = 1
	// Subprotocol is the only WebSocket subprotocol the server echoes.
	Subprotocol = "speech.v1"
	// BearerPrefix prefixes each capability token in the subprotocol list.
	BearerPrefix = "bearer."
	// MaxTextFrameBytes caps one JSON text frame.
	MaxTextFrameBytes = 8192
	// MaxGapDroppedMs caps the dropped-audio report in a gap control. A
	// session's own duration is bounded by the capability contract's maximum
	// session length, so a larger report cannot be truthful.
	MaxGapDroppedMs = 3600 * 1000
)

// MessageType is the speech.v1 message discriminator.
type MessageType string

// Client message types.
const (
	TypeStart MessageType = "start"
	TypeMode  MessageType = "mode"
	TypeReset MessageType = "reset"
	TypeGap   MessageType = "gap"
	TypePing  MessageType = "ping"
)

// Server event types.
const (
	TypeReady   MessageType = "ready"
	TypePartial MessageType = "partial"
	TypeFinal   MessageType = "final"
	TypePhrase  MessageType = "phrase"
	TypePong    MessageType = "pong"
	TypeError   MessageType = "error"
)

// Mode is the active recognition mode. Exactly one mode is active per
// connection.
type Mode string

const (
	// ModeSTT streams partial and final raw transcription.
	ModeSTT Mode = "stt"
	// ModeInterrupt streams confirmed phrase events from one profile.
	ModeInterrupt Mode = "interrupt"
	// ModePhrases streams partial/final transcription and detection-only
	// phrase matches on finalized text.
	ModePhrases Mode = "phrases"
)

// Valid reports whether the mode is a speech.v1 recognition mode.
func (m Mode) Valid() bool { return m == ModeSTT || m == ModeInterrupt || m == ModePhrases }

// Codec is the audio encoding of the client stream.
type Codec string

const (
	// CodecOpus is 48 kHz mono Opus with 10-120 ms packets.
	CodecOpus Codec = "opus"
	// CodecPCM16 is 16 kHz mono PCM16 in exactly 20 ms frames.
	CodecPCM16 Codec = "pcm16"
)

// Valid reports whether the codec is a speech.v1 input codec.
func (c Codec) Valid() bool { return c == CodecOpus || c == CodecPCM16 }

// Sample rates required by each codec. The 48 kHz -> 16 kHz conversion for the
// engines is internal/audio's job.
const (
	OpusSampleRate  = 48000
	PCM16SampleRate = 16000
)

// validFrameMs reports whether frameMs is legal for the codec. frameMs is
// advisory for Opus; PCM16 has exactly one legal frame size.
func validFrameMs(codec Codec, frameMs int) bool {
	switch codec {
	case CodecOpus:
		switch frameMs {
		case 10, 20, 40, 60, 120:
			return true
		}
		return false
	case CodecPCM16:
		return frameMs == 20
	default:
		return false
	}
}

// validSampleRate reports whether sampleRate matches the codec.
func validSampleRate(codec Codec, sampleRate int) bool {
	switch codec {
	case CodecOpus:
		return sampleRate == OpusSampleRate
	case CodecPCM16:
		return sampleRate == PCM16SampleRate
	default:
		return false
	}
}
