package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/rwgriffithv/web-deploy-env/message-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/message-server/internal/config"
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

// decodeStrict reads exactly one JSON object into target, rejecting unknown
// fields, wrong types, trailing data, and non-object top-level values as
// invalid_json_body.
func decodeStrict[T any](w http.ResponseWriter, r *http.Request, target *T) error {
	body, err := readBody(w, r)
	if err != nil {
		return err
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return apierr.New(400, "invalid_json_body")
	}
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return apierr.New(400, "invalid_json_body")
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return apierr.New(400, "invalid_json_body")
	}
	return nil
}

// decodeObjectMap decodes one JSON object into a map. Keys are validated by
// the domain layer (admin settings), while syntax and trailing data stay
// strict.
func decodeObjectMap(w http.ResponseWriter, r *http.Request) (map[string]any, error) {
	body, err := readBody(w, r)
	if err != nil {
		return nil, err
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, apierr.New(400, "invalid_json_body")
	}
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	var target map[string]any
	if err := decoder.Decode(&target); err != nil {
		return nil, apierr.New(400, "invalid_json_body")
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, apierr.New(400, "invalid_json_body")
	}
	if target == nil {
		target = map[string]any{}
	}
	return target, nil
}
