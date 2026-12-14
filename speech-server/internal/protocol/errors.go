package protocol

import (
	"errors"
	"fmt"
	"slices"
)

// ErrorCode is a stable speech.v1 error code. Codes are part of the wire
// contract; messages are not.
type ErrorCode string

const (
	// ErrorCodeBadMessage covers malformed JSON, unknown types, bad versions,
	// invalid modes, missing or extra fields, and invalid control values.
	ErrorCodeBadMessage ErrorCode = "bad_message"
	// ErrorCodeUnsupportedCodec covers an unknown codec or a codec/rate pair
	// the server does not accept.
	ErrorCodeUnsupportedCodec ErrorCode = "unsupported_codec"
	// ErrorCodeModeNotAllowed means the requested mode is not authorized by a
	// presented capability.
	ErrorCodeModeNotAllowed ErrorCode = "mode_not_allowed"
	// ErrorCodePurposeNotAllowed means a presented purpose cannot be used on
	// this endpoint.
	ErrorCodePurposeNotAllowed ErrorCode = "purpose_not_allowed"
	// ErrorCodeKeywordProfileRequired means a speech_kws capability is present
	// but the start message omitted keywordProfile.
	ErrorCodeKeywordProfileRequired ErrorCode = "keyword_profile_required"
	// ErrorCodeKeywordProfileNotAllowed means keywordProfile was sent on an
	// STT-only connection.
	ErrorCodeKeywordProfileNotAllowed ErrorCode = "keyword_profile_not_allowed"
	// ErrorCodeNoKeywordProfile means no configured profile can serve KWS.
	ErrorCodeNoKeywordProfile ErrorCode = "no_keyword_profile"
	// ErrorCodeUnknownKeywordProfile means the requested profile does not
	// exist.
	ErrorCodeUnknownKeywordProfile ErrorCode = "unknown_keyword_profile"
	// ErrorCodeProfileDisabled means the profile exists but is disabled.
	ErrorCodeProfileDisabled ErrorCode = "profile_disabled"
	// ErrorCodeProfileMismatch means the start profile differs from the
	// speech_kws claim.
	ErrorCodeProfileMismatch ErrorCode = "profile_mismatch"
	// ErrorCodeCapabilityExpired means the session cap passed.
	ErrorCodeCapabilityExpired ErrorCode = "capability_expired"
	// ErrorCodeCapabilityInUse means a presented JTI is active elsewhere.
	ErrorCodeCapabilityInUse ErrorCode = "capability_in_use"
	// ErrorCodeFrameTooLarge covers oversized text and binary frames.
	ErrorCodeFrameTooLarge ErrorCode = "frame_too_large"
	// ErrorCodeQueueOverflow means the bounded event queue is full.
	ErrorCodeQueueOverflow ErrorCode = "queue_overflow"
	// ErrorCodeIdleTimeout means no client frame arrived in time.
	ErrorCodeIdleTimeout ErrorCode = "idle_timeout"
	// ErrorCodeSessionLimit means a global or per-subject cap is reached.
	ErrorCodeSessionLimit ErrorCode = "session_limit"
	// ErrorCodeDurationLimit means the session cap expired.
	ErrorCodeDurationLimit ErrorCode = "duration_limit"
	// ErrorCodeRateLimited means a mode-switch or request rate limit hit.
	ErrorCodeRateLimited ErrorCode = "rate_limited"
)

var errorCodes = []ErrorCode{
	ErrorCodeBadMessage,
	ErrorCodeUnsupportedCodec,
	ErrorCodeModeNotAllowed,
	ErrorCodePurposeNotAllowed,
	ErrorCodeKeywordProfileRequired,
	ErrorCodeKeywordProfileNotAllowed,
	ErrorCodeNoKeywordProfile,
	ErrorCodeUnknownKeywordProfile,
	ErrorCodeProfileDisabled,
	ErrorCodeProfileMismatch,
	ErrorCodeCapabilityExpired,
	ErrorCodeCapabilityInUse,
	ErrorCodeFrameTooLarge,
	ErrorCodeQueueOverflow,
	ErrorCodeIdleTimeout,
	ErrorCodeSessionLimit,
	ErrorCodeDurationLimit,
	ErrorCodeRateLimited,
}

// AllErrorCodes returns every stable speech.v1 error code.
func AllErrorCodes() []ErrorCode {
	return append([]ErrorCode(nil), errorCodes...)
}

// Valid reports whether the code is a speech.v1 error code.
func (c ErrorCode) Valid() bool {
	return slices.Contains(errorCodes, c)
}

// ValidationError is a protocol validation failure carrying the stable code the
// session layer should send to the client.
type ValidationError struct {
	Code ErrorCode
	Err  error
}

// Error implements error.
func (e *ValidationError) Error() string {
	if e.Err == nil {
		return string(e.Code)
	}
	return string(e.Code) + ": " + e.Err.Error()
}

// Unwrap returns the underlying cause.
func (e *ValidationError) Unwrap() error { return e.Err }

// ErrorCodeOf returns the stable code for err. Errors that do not carry a code
// are treated as bad_message.
func ErrorCodeOf(err error) ErrorCode {
	var validation *ValidationError
	if errors.As(err, &validation) && validation.Code.Valid() {
		return validation.Code
	}
	return ErrorCodeBadMessage
}

func badMessage(format string, args ...any) error {
	return &ValidationError{Code: ErrorCodeBadMessage, Err: fmt.Errorf(format, args...)}
}

func codedError(code ErrorCode, format string, args ...any) error {
	return &ValidationError{Code: code, Err: fmt.Errorf(format, args...)}
}
