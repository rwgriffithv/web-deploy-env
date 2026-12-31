// Package validate parses request bodies with the same rules and error
// codes as the TypeScript service.
package validate

import (
	"encoding/json"
	"errors"
	"regexp"
	"strings"

	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/apierr"
)

var (
	usernamePattern = regexp.MustCompile(`^[A-Za-z0-9._@+-]{3,254}$`)
	purposePattern  = regexp.MustCompile(`^[a-z][a-z0-9_]{2,63}$`)
)

// Field records one JSON property: whether it appeared, whether it was null,
// whether it was quoted, and the decoded value. Type mismatches are retained
// instead of aborting the object so handlers can return the same per-field
// error code they always have.
type Field[T any] struct {
	set    bool
	null   bool
	quoted bool
	value  T
	err    error
}

func (f *Field[T]) UnmarshalJSON(data []byte) error {
	f.set = true
	f.quoted = len(data) > 0 && data[0] == '"'
	if string(data) == "null" {
		f.null = true
		return nil
	}
	err := json.Unmarshal(data, &f.value)
	var typeErr *json.UnmarshalTypeError
	if err != nil && !errors.As(err, &typeErr) {
		return err
	}
	f.err = err
	return nil
}

// Present reports whether the key appeared, even with a null value.
func (f Field[T]) Present() bool { return f.set }

// Null reports whether the key appeared with a JSON null.
func (f Field[T]) Null() bool { return f.null }

// Quoted reports whether the raw value was a JSON string.
func (f Field[T]) Quoted() bool { return f.quoted }

// Valid reports whether the key appeared with a value of the expected type.
func (f Field[T]) Valid() bool { return f.set && !f.null && f.err == nil }

// Value returns the decoded value; a zero value comes back when invalid.
func (f Field[T]) Value() T { return f.value }

// String requires a present, non-blank string within the length limit.
func String(field Field[string], name string, maxLength int) (string, error) {
	if !field.Valid() || strings.TrimSpace(field.Value()) == "" {
		return "", apierr.Required(name)
	}
	value := field.Value()
	if len(value) > maxLength {
		return "", apierr.TooLong(name)
	}
	return value, nil
}

// Username accepts email-shaped values: username is the only login
// identifier.
func Username(field Field[string]) (string, error) {
	raw, err := String(field, "username", 254)
	if err != nil {
		return "", err
	}
	username := strings.TrimSpace(raw)
	if !usernamePattern.MatchString(username) {
		return "", apierr.New(400, "invalid_username")
	}
	return username, nil
}

// Password requires a present, non-empty string within the length limits.
func Password(field Field[string], name string, minLength int) (string, error) {
	if !field.Valid() || field.Value() == "" {
		return "", apierr.Required(name)
	}
	value := field.Value()
	if len(value) > 1024 {
		return "", apierr.TooLong(name)
	}
	if len(value) < minLength {
		return "", apierr.New(400, "password_too_short")
	}
	return value, nil
}

// Purpose accepts app-defined labels and enforces only their format; the
// meaning is the app's.
func Purpose(field Field[string]) (string, error) {
	raw, err := String(field, "purpose", 64)
	if err != nil {
		return "", err
	}
	purpose := strings.TrimSpace(raw)
	if !purposePattern.MatchString(purpose) {
		return "", apierr.New(400, "invalid_purpose")
	}
	return purpose, nil
}

// Boolean accepts a missing field as fallback and rejects null or wrong-typed
// values instead of silently treating them as false.
func Boolean(field Field[bool], name string, fallback bool) (bool, error) {
	if !field.Present() {
		return fallback, nil
	}
	if !field.Valid() {
		return false, apierr.New(400, "invalid_"+name)
	}
	return field.Value(), nil
}
