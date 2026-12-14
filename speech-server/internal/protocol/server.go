package protocol

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
)

// ServerEvent is a speech.v1 server event.
type ServerEvent interface {
	MessageType() MessageType
}

// ReadyEvent acknowledges a start, mode switch, reset, or gap and reports the
// active stream configuration.
type ReadyEvent struct {
	Type           MessageType `json:"type"`
	Session        string      `json:"session"`
	Mode           Mode        `json:"mode"`
	Modes          []Mode      `json:"modes"`
	KeywordProfile string      `json:"keywordProfile,omitempty"`
	Codec          Codec       `json:"codec"`
	SampleRate     int         `json:"sampleRate"`
}

// MessageType implements ServerEvent.
func (e ReadyEvent) MessageType() MessageType { return e.Type }

// NewReady builds a ready event.
func NewReady(session string, mode Mode, modes []Mode, keywordProfile string, codec Codec, sampleRate int) ReadyEvent {
	if modes == nil {
		modes = []Mode{}
	}
	return ReadyEvent{
		Type:           TypeReady,
		Session:        session,
		Mode:           mode,
		Modes:          modes,
		KeywordProfile: keywordProfile,
		Codec:          codec,
		SampleRate:     sampleRate,
	}
}

// PartialEvent is a replaceable snapshot of the active STT segment. Text is
// the raw hypothesis after transport hygiene only.
type PartialEvent struct {
	Type    MessageType `json:"type"`
	Text    string      `json:"text"`
	AudioMs int64       `json:"audioMs"`
}

// MessageType implements ServerEvent.
func (e PartialEvent) MessageType() MessageType { return e.Type }

// NewPartial builds a partial event with STT transport hygiene applied.
func NewPartial(text string, audioMs int64) PartialEvent {
	return PartialEvent{Type: TypePartial, Text: SanitizeText(text), AudioMs: audioMs}
}

// FinalEvent is the settled hypothesis for one endpointed segment.
type FinalEvent struct {
	Type    MessageType `json:"type"`
	Text    string      `json:"text"`
	AudioMs int64       `json:"audioMs"`
}

// MessageType implements ServerEvent.
func (e FinalEvent) MessageType() MessageType { return e.Type }

// NewFinal builds a final event with STT transport hygiene applied.
func NewFinal(text string, audioMs int64) FinalEvent {
	return FinalEvent{Type: TypeFinal, Text: SanitizeText(text), AudioMs: audioMs}
}

// KeywordEvent reports a confirmed keyword detection. It is detection-only:
// there is no replacement text or action.
type KeywordEvent struct {
	Type    MessageType `json:"type"`
	Profile string      `json:"profile"`
	ID      string      `json:"id"`
	Phrase  string      `json:"phrase"`
	AudioMs int64       `json:"audioMs"`
}

// MessageType implements ServerEvent.
func (e KeywordEvent) MessageType() MessageType { return e.Type }

// NewKeyword builds a keyword event.
func NewKeyword(profile, id, phrase string, audioMs int64) KeywordEvent {
	return KeywordEvent{Type: TypeKeyword, Profile: profile, ID: id, Phrase: phrase, AudioMs: audioMs}
}

// PongEvent answers a client ping.
type PongEvent struct {
	Type     MessageType `json:"type"`
	ID       int64       `json:"id"`
	ServerMs int64       `json:"serverMs"`
}

// MessageType implements ServerEvent.
func (e PongEvent) MessageType() MessageType { return e.Type }

// NewPong builds a pong event.
func NewPong(id, serverMs int64) PongEvent {
	return PongEvent{Type: TypePong, ID: id, ServerMs: serverMs}
}

// ErrorEvent is a structured session error. Message never echoes audio,
// transcript, TTS input text, or capability tokens.
type ErrorEvent struct {
	Type    MessageType `json:"type"`
	Code    ErrorCode   `json:"code"`
	Message string      `json:"message"`
}

// MessageType implements ServerEvent.
func (e ErrorEvent) MessageType() MessageType { return e.Type }

// NewError builds an error event.
func NewError(code ErrorCode, message string) ErrorEvent {
	return ErrorEvent{Type: TypeError, Code: code, Message: message}
}

// EncodeEvent marshals one server event without HTML escaping.
func EncodeEvent(event ServerEvent) ([]byte, error) {
	if event == nil {
		return nil, errors.New("protocol: nil event")
	}
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(event); err != nil {
		return nil, fmt.Errorf("protocol: encode %s event: %w", event.MessageType(), err)
	}
	return bytes.TrimSuffix(buffer.Bytes(), []byte("\n")), nil
}
