package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
)

// readBody reads a bounded management request body.
func readBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	if r.Body == nil {
		return nil, newAPIError(http.StatusBadRequest, "invalid_json_body")
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxManagementBodyBytes))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return nil, maxErr
		}
		return nil, newAPIError(http.StatusBadRequest, "invalid_json_body")
	}
	return body, nil
}

// decodeStrict decodes exactly one JSON value with unknown fields rejected and
// no trailing data.
func decodeStrict[T any](w http.ResponseWriter, r *http.Request) (T, error) {
	var value T
	body, err := readBody(w, r)
	if err != nil {
		return value, err
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return value, newAPIError(http.StatusBadRequest, "invalid_json_body")
	}
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&value); err != nil {
		return value, newAPIError(http.StatusBadRequest, "invalid_json_body")
	}
	var extra json.RawMessage
	if err := decoder.Decode(&extra); err != io.EOF {
		return value, newAPIError(http.StatusBadRequest, "invalid_json_body")
	}
	return value, nil
}
