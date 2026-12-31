package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"strings"

	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/validate"
)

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

// decodeObject decodes a JSON object body into T with strict field checking.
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
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		return request, apierr.New(400, "invalid_json_body")
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return request, apierr.New(400, "invalid_json_body")
	}
	return request, nil
}

// asInteger converts a decoded JSON value to int64 with the same integrality
// and range rules the service has always applied.
func asInteger(value any) (int64, bool) {
	var number float64
	switch v := value.(type) {
	case float64:
		number = v
	case json.Number:
		parsed, err := v.Float64()
		if err != nil {
			return 0, false
		}
		number = parsed
	default:
		return 0, false
	}
	if math.IsNaN(number) || math.IsInf(number, 0) || number != math.Trunc(number) {
		return 0, false
	}
	// The largest float64 below 2^63 converts safely; 2^63 itself and anything
	// larger overflow int64, so reject them before converting.
	if number < math.MinInt64 || number >= math.MaxInt64 {
		return 0, false
	}
	return int64(number), true
}

// integerField converts a numeric request field. Quoted values are rejected:
// the service has always required JSON numbers here.
func integerField(field validate.Field[json.Number]) (int64, bool) {
	if field.Quoted() {
		return 0, false
	}
	return asInteger(field.Value())
}
