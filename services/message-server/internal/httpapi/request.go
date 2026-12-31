package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/config"
)

// readBody enforces the JSON content type and the 1 MiB body limit. It returns
// raw bytes for strict decoding.
func readBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	contentType := r.Header.Get("Content-Type")
	if contentType == "" {
		return nil, apierr.New(415, "unsupported_media_type")
	}
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil || !strings.EqualFold(mediaType, "application/json") {
		return nil, apierr.New(415, "unsupported_media_type")
	}
	if r.Body == nil {
		return nil, apierr.New(400, "invalid_json_body")
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, config.JSONBodyLimit))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return nil, apierr.New(413, "payload_too_large")
		}
		return nil, apierr.New(400, "invalid_json_body")
	}
	if !utf8.Valid(body) {
		return nil, apierr.New(400, "invalid_json_body")
	}
	return body, nil
}

// requireEmptyBody rejects any request body bytes on routes that take no body.
func requireEmptyBody(w http.ResponseWriter, r *http.Request) error {
	if r.ContentLength == 0 || r.Body == nil {
		return nil
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1))
	if err != nil || len(body) != 0 {
		return apierr.New(400, "invalid_request")
	}
	return nil
}

// decodeObjectMap decodes one strict JSON object into a map. Syntax, trailing
// data, and duplicate keys are rejected; setting keys and values are validated
// by the domain layer (admin settings).
func decodeObjectMap(w http.ResponseWriter, r *http.Request) (map[string]any, error) {
	body, err := readBody(w, r)
	if err != nil {
		return nil, err
	}
	fields, err := parseStrictFields(body)
	if err != nil {
		return nil, err
	}
	target := make(map[string]any, len(fields))
	for key, raw := range fields {
		var value any
		if err := json.Unmarshal(raw, &value); err != nil {
			return nil, apierr.New(400, "invalid_json_body")
		}
		target[key] = value
	}
	return target, nil
}
