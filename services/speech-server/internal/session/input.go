package session

import (
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/audio"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/protocol"
)

// Kind is the input discriminator. Control and audio share one ordered queue,
// so a mode change can never overtake the audio submitted before it.
type Kind uint8

const (
	// InputAudio is one binary audio frame.
	InputAudio Kind = iota + 1
	// InputMode switches the active recognition mode.
	InputMode
	// InputReset starts a new empty segment.
	InputReset
	// InputGap reports audio the client dropped.
	InputGap
	// InputPing is the application heartbeat.
	InputPing
)

// Input is one ordered client input. Submit is non-blocking; the decoder loop
// consumes inputs in submission order.
type Input struct {
	Kind Kind

	// Audio is the binary frame for InputAudio.
	Audio []byte
	// Mode is the target mode for InputMode.
	Mode protocol.Mode
	// DroppedMs is the client's dropped-audio report for InputGap.
	DroppedMs int
	// PingID is echoed by the pong for InputPing.
	PingID int64
	// SubmittedAt times the ping for the reported serverMs latency. It is set
	// by PingInput and ignored by every other kind.
	SubmittedAt time.Time

	// audioMs is the queued-audio budget this input consumes. Submit sets it
	// for InputAudio; it is zero for control inputs.
	audioMs int64
}

// AudioInput builds a binary-audio input. The frame is not copied; the caller
// must not reuse it before the decoder loop consumes it.
func AudioInput(frame []byte) Input { return Input{Kind: InputAudio, Audio: frame} }

// ModeInput builds a mode-switch input.
func ModeInput(mode protocol.Mode) Input { return Input{Kind: InputMode, Mode: mode} }

// ResetInput builds a reset input.
func ResetInput() Input { return Input{Kind: InputReset} }

// GapInput builds a dropped-audio report.
func GapInput(droppedMs int) Input { return Input{Kind: InputGap, DroppedMs: droppedMs} }

// PingInput builds a heartbeat input.
func PingInput(id int64) Input { return Input{Kind: InputPing, PingID: id, SubmittedAt: time.Now()} }

// validate checks one input against the session's pinned codec and frame limit
// before it enters the queue.
func (i Input) validate(codec protocol.Codec, maxFrameBytes int) error {
	switch i.Kind {
	case InputAudio:
		if len(i.Audio) == 0 {
			return coded(protocol.ErrorCodeBadMessage, "audio frame is empty")
		}
		if len(i.Audio) > maxFrameBytes {
			return coded(protocol.ErrorCodeFrameTooLarge, "audio frame is %d bytes, limit %d", len(i.Audio), maxFrameBytes)
		}
		if codec == protocol.CodecPCM16 && len(i.Audio) != audio.PCM16FrameBytes {
			return coded(protocol.ErrorCodeBadMessage, "pcm16 frame is %d bytes, want %d", len(i.Audio), audio.PCM16FrameBytes)
		}
	case InputMode:
		if !i.Mode.Valid() {
			return coded(protocol.ErrorCodeBadMessage, "invalid mode %q", i.Mode)
		}
	case InputReset:
	case InputGap:
		if i.DroppedMs <= 0 || i.DroppedMs > protocol.MaxGapDroppedMs {
			return coded(protocol.ErrorCodeBadMessage, "droppedMs %d must be between 1 and %d", i.DroppedMs, protocol.MaxGapDroppedMs)
		}
	case InputPing:
		if i.PingID < 0 {
			return coded(protocol.ErrorCodeBadMessage, "ping id %d must not be negative", i.PingID)
		}
	default:
		return coded(protocol.ErrorCodeBadMessage, "unknown input kind %d", i.Kind)
	}
	return nil
}
