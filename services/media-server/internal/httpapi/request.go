package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/config"
)

// field records one JSON property: whether it appeared, whether it was null,
// whether it was quoted, and the decoded value. Type mismatches are retained
// instead of aborting the object so handlers can keep their established
// per-field error codes and fallbacks.
type field[T any] struct {
	set    bool
	null   bool
	quoted bool
	value  T
	err    error
}

func (f *field[T]) UnmarshalJSON(data []byte) error {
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
func (f field[T]) Present() bool { return f.set }

// Null reports whether the key appeared with a JSON null.
func (f field[T]) Null() bool { return f.null }

// Valid reports whether the key appeared with a value of the expected type.
func (f field[T]) Valid() bool { return f.set && !f.null && f.err == nil }

// Value returns the decoded value; a zero value comes back when invalid.
func (f field[T]) Value() T { return f.value }

// Any returns the decoded value, or nil when the field is absent, null, or of
// the wrong type. It adapts a typed field to conversion helpers that preserve
// the service's historical fallback behavior.
func (f field[T]) Any() any {
	if !f.Valid() {
		return nil
	}
	return f.value
}

// readBody reads a JSON request body within the service limit. A missing body
// or non-JSON content type returns nil, matching the service's content-type
// dispatch.
func readBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	contentType := r.Header.Get("Content-Type")
	if contentType != "" && !strings.HasPrefix(contentType, "application/json") {
		return nil, nil
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, config.JSONBodyLimit))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return nil, apierr.New(413, "payload_too_large")
		}
		return nil, apierr.New(400, "invalid_json_body")
	}
	return body, nil
}

// decodeObject decodes a JSON object body into T, ignoring unknown fields.
// emptyErr is returned when the body is absent or not an object; nil emptyErr
// treats those bodies as an empty request.
func decodeObject[T any](w http.ResponseWriter, r *http.Request, emptyErr error) (T, error) {
	var request T
	body, err := readBody(w, r)
	if err != nil {
		return request, err
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return request, emptyErr
	}
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	if err := decoder.Decode(&request); err != nil {
		return request, apierr.New(400, "invalid_json_body")
	}
	var extra json.RawMessage
	if err := decoder.Decode(&extra); err != io.EOF {
		return request, apierr.New(400, "invalid_json_body")
	}
	return request, nil
}
