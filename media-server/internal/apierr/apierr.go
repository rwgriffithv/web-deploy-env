// Package apierr defines the HTTP-shaped error the service returns as
// {"error": message} with its status code.
package apierr

type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string { return e.Message }

func New(status int, message string) *Error {
	return &Error{Status: status, Message: message}
}
