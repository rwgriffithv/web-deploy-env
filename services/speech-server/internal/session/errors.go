package session

import (
	"errors"
	"fmt"

	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/protocol"
)

var (
	// ErrClosed reports a Submit after the session stopped.
	ErrClosed = errors.New("session closed")
	// ErrQueueFull is the queue-overflow sentinel returned by Submit when the
	// bounded input queue is full. The HTTP layer maps it to the
	// queue_overflow protocol code and closes the connection; audio is never
	// queued without bound.
	ErrQueueFull = errors.New("session input queue full")
)

// Error is a session failure carrying the stable speech.v1 code the HTTP layer
// sends to the client. The wrapped error is for local diagnosis only and is
// never put on the wire.
type Error struct {
	Code protocol.ErrorCode
	Err  error
}

// Error implements error.
func (e *Error) Error() string {
	if e.Err == nil {
		return string(e.Code)
	}
	return string(e.Code) + ": " + e.Err.Error()
}

// Unwrap returns the underlying cause.
func (e *Error) Unwrap() error { return e.Err }

func coded(code protocol.ErrorCode, format string, args ...any) error {
	return &Error{Code: code, Err: fmt.Errorf(format, args...)}
}

// CodeOf maps err to the stable speech.v1 error code. ErrQueueFull maps to
// queue_overflow; a coded session error keeps its code; anything else is a
// bad_message. It returns the empty code for a nil error.
func CodeOf(err error) protocol.ErrorCode {
	if err == nil {
		return ""
	}
	if errors.Is(err, ErrQueueFull) {
		return protocol.ErrorCodeQueueOverflow
	}
	if errors.Is(err, ErrClosed) {
		return protocol.ErrorCodeBadMessage
	}
	var sessionErr *Error
	if errors.As(err, &sessionErr) && sessionErr.Code.Valid() {
		return sessionErr.Code
	}
	return protocol.ErrorCodeBadMessage
}

// messageFor returns a short client-facing message for a stable code. Error
// messages are not part of the wire contract and never echo audio,
// transcripts, profile phrases, or capability tokens.
func messageFor(code protocol.ErrorCode) string {
	switch code {
	case protocol.ErrorCodeBadMessage:
		return "the message could not be processed"
	case protocol.ErrorCodeModeNotAllowed:
		return "the requested mode is not authorized by the presented capabilities"
	case protocol.ErrorCodeRateLimited:
		return "the session exceeded a rate limit"
	case protocol.ErrorCodeIdleTimeout:
		return "the session was idle for too long"
	case protocol.ErrorCodeDurationLimit:
		return "the session reached its maximum duration"
	case protocol.ErrorCodeCapabilityExpired:
		return "the presented capability expired"
	case protocol.ErrorCodeQueueOverflow:
		return "the session queue overflowed"
	default:
		return string(code)
	}
}
