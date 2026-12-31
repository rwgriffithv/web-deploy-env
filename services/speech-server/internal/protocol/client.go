package protocol

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"unicode/utf8"
)

// phraseProfilePattern mirrors the phrase-bearing purpose claim schema and the
// phrase profile grammar. Protocol validates the shape; the session layer checks
// existence, enabled state, and the capability claim.
var phraseProfilePattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)

// ClientMessage is a validated speech.v1 client message.
type ClientMessage interface {
	MessageType() MessageType
}

// StartMessage is the first client message. It selects the recognition mode,
// codec, and (for active interrupt/phrases modes) the phrase profile guarding
// that mode's capability claim.
type StartMessage struct {
	Type          MessageType `json:"type"`
	Version       int         `json:"v"`
	Mode          Mode        `json:"mode"`
	PhraseProfile *string     `json:"phraseProfile,omitempty"`
	Codec         Codec       `json:"codec"`
	SampleRate    int         `json:"sampleRate"`
	FrameMs       int         `json:"frameMs"`
}

// MessageType implements ClientMessage.
func (m StartMessage) MessageType() MessageType { return m.Type }

// PhraseProfileID returns the phrase profile and whether the client sent one.
// An explicitly empty profile is rejected during validation.
func (m StartMessage) PhraseProfileID() (string, bool) {
	if m.PhraseProfile == nil {
		return "", false
	}
	return *m.PhraseProfile, true
}

func (m StartMessage) validate() error {
	if m.Type != TypeStart {
		return badMessage("type is %q, want start", m.Type)
	}
	if m.Version != Version {
		return badMessage("unsupported version %d", m.Version)
	}
	if !m.Mode.Valid() {
		return badMessage("invalid mode %q", m.Mode)
	}
	if !m.Codec.Valid() {
		return codedError(ErrorCodeUnsupportedCodec, "unsupported codec %q", m.Codec)
	}
	if !validSampleRate(m.Codec, m.SampleRate) {
		return codedError(ErrorCodeUnsupportedCodec, "%s requires sampleRate %d, got %d", m.Codec, sampleRateFor(m.Codec), m.SampleRate)
	}
	if !validFrameMs(m.Codec, m.FrameMs) {
		return badMessage("frameMs %d is not valid for %s", m.FrameMs, m.Codec)
	}
	if m.PhraseProfile != nil && !phraseProfilePattern.MatchString(*m.PhraseProfile) {
		return badMessage("phraseProfile %q is invalid", *m.PhraseProfile)
	}
	return nil
}

// ModeMessage switches the active recognition mode.
type ModeMessage struct {
	Type MessageType `json:"type"`
	Mode Mode        `json:"mode"`
}

// MessageType implements ClientMessage.
func (m ModeMessage) MessageType() MessageType { return m.Type }

func (m ModeMessage) validate() error {
	if m.Type != TypeMode {
		return badMessage("type is %q, want mode", m.Type)
	}
	if !m.Mode.Valid() {
		return badMessage("invalid mode %q", m.Mode)
	}
	return nil
}

// ResetMessage starts a new empty segment and discards the pending hypothesis.
type ResetMessage struct {
	Type MessageType `json:"type"`
}

// MessageType implements ClientMessage.
func (m ResetMessage) MessageType() MessageType { return m.Type }

func (m ResetMessage) validate() error {
	if m.Type != TypeReset {
		return badMessage("type is %q, want reset", m.Type)
	}
	return nil
}

// GapMessage reports audio the client dropped. The server resets the active
// stream, replies ready, and continues.
type GapMessage struct {
	Type      MessageType `json:"type"`
	DroppedMs int         `json:"droppedMs"`
}

// MessageType implements ClientMessage.
func (m GapMessage) MessageType() MessageType { return m.Type }

func (m GapMessage) validate() error {
	if m.Type != TypeGap {
		return badMessage("type is %q, want gap", m.Type)
	}
	if m.DroppedMs <= 0 || m.DroppedMs > MaxGapDroppedMs {
		return badMessage("droppedMs %d must be between 1 and %d", m.DroppedMs, MaxGapDroppedMs)
	}
	return nil
}

// PingMessage is the application heartbeat. The server answers with pong.
type PingMessage struct {
	Type MessageType `json:"type"`
	ID   *int64      `json:"id"`
}

// MessageType implements ClientMessage.
func (m PingMessage) MessageType() MessageType { return m.Type }

func (m PingMessage) validate() error {
	if m.Type != TypePing {
		return badMessage("type is %q, want ping", m.Type)
	}
	if m.ID == nil {
		return badMessage("ping id is required")
	}
	if *m.ID < 0 {
		return badMessage("ping id %d must not be negative", *m.ID)
	}
	return nil
}

// ParseClientMessage validates and decodes one JSON text frame. Unknown types
// and fields, bad versions, invalid modes, wrong codec/rate/frame pairs,
// oversized frames, and invalid control values are rejected with a stable
// error code.
func ParseClientMessage(frame []byte) (ClientMessage, error) {
	if len(frame) == 0 {
		return nil, badMessage("empty frame")
	}
	if len(frame) > MaxTextFrameBytes {
		return nil, codedError(ErrorCodeFrameTooLarge, "text frame is %d bytes, limit %d", len(frame), MaxTextFrameBytes)
	}
	if !utf8.Valid(frame) {
		return nil, badMessage("frame is not valid UTF-8")
	}
	var envelope struct {
		Type MessageType `json:"type"`
	}
	if err := json.Unmarshal(frame, &envelope); err != nil {
		return nil, badMessage("invalid JSON: %v", err)
	}
	switch envelope.Type {
	case TypeStart:
		var message StartMessage
		if err := decodeStrict(frame, &message); err != nil {
			return nil, badMessage("start: %v", err)
		}
		if err := message.validate(); err != nil {
			return nil, err
		}
		return message, nil
	case TypeMode:
		var message ModeMessage
		if err := decodeStrict(frame, &message); err != nil {
			return nil, badMessage("mode: %v", err)
		}
		if err := message.validate(); err != nil {
			return nil, err
		}
		return message, nil
	case TypeReset:
		var message ResetMessage
		if err := decodeStrict(frame, &message); err != nil {
			return nil, badMessage("reset: %v", err)
		}
		if err := message.validate(); err != nil {
			return nil, err
		}
		return message, nil
	case TypeGap:
		var message GapMessage
		if err := decodeStrict(frame, &message); err != nil {
			return nil, badMessage("gap: %v", err)
		}
		if err := message.validate(); err != nil {
			return nil, err
		}
		return message, nil
	case TypePing:
		var message PingMessage
		if err := decodeStrict(frame, &message); err != nil {
			return nil, badMessage("ping: %v", err)
		}
		if err := message.validate(); err != nil {
			return nil, err
		}
		return message, nil
	default:
		return nil, badMessage("unknown message type %q", envelope.Type)
	}
}

// decodeStrict decodes one JSON value into target, rejecting unknown fields
// and trailing data.
func decodeStrict(frame []byte, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(frame))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return errors.New("trailing data after JSON value")
	}
	return nil
}

func sampleRateFor(codec Codec) int {
	if codec == CodecPCM16 {
		return PCM16SampleRate
	}
	return OpusSampleRate
}
