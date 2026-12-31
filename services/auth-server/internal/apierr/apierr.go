// Package apierr defines the HTTP-shaped error the service returns as
// {"error": message} with its status code.
package apierr

import "fmt"

type Error struct {
	Status     int
	Message    string
	RetryAfter int
}

func (e *Error) Error() string {
	return e.Message
}

func New(status int, message string) *Error {
	return &Error{Status: status, Message: message}
}

func NewRetryAfter(status int, message string, retryAfter int) *Error {
	if retryAfter < 1 {
		retryAfter = 1
	}
	return &Error{Status: status, Message: message, RetryAfter: retryAfter}
}

func Required(field string) *Error {
	return New(400, fmt.Sprintf("%s_required", field))
}

func TooLong(field string) *Error {
	return New(400, fmt.Sprintf("%s_too_long", field))
}
