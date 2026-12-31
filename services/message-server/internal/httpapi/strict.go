package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"

	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/moderation"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/store"
)

// readFields reads a strict JSON object, rejects duplicate keys, and returns
// raw values for presence-strict field validation.
func readFields(w http.ResponseWriter, r *http.Request) (map[string]json.RawMessage, error) {
	body, err := readBody(w, r)
	if err != nil {
		return nil, err
	}
	return parseStrictFields(body)
}

// parseStrictFields parses one JSON object from already-read bounded bytes,
// rejecting duplicate keys and trailing data.
func parseStrictFields(body []byte) (map[string]json.RawMessage, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, apierr.New(400, "invalid_json_body")
	}
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return nil, apierr.New(400, "invalid_json_body")
	}
	fields := map[string]json.RawMessage{}
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return nil, apierr.New(400, "invalid_json_body")
		}
		key, ok := keyToken.(string)
		if !ok {
			return nil, apierr.New(400, "invalid_json_body")
		}
		if _, exists := fields[key]; exists {
			return nil, apierr.New(400, "invalid_request")
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, apierr.New(400, "invalid_json_body")
		}
		fields[key] = value
	}
	token, err = decoder.Token()
	if err != nil || token != json.Delim('}') {
		return nil, apierr.New(400, "invalid_json_body")
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, apierr.New(400, "invalid_json_body")
	}
	return fields, nil
}

func rejectUnknownFields(fields map[string]json.RawMessage, allowed ...string) error {
	set := make(map[string]bool, len(allowed))
	for _, key := range allowed {
		set[key] = true
	}
	for key := range fields {
		if !set[key] {
			return apierr.New(400, "invalid_request")
		}
	}
	return nil
}

func isJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func parseFieldString(raw json.RawMessage) (string, error) {
	if len(bytes.TrimSpace(raw)) == 0 || isJSONNull(raw) {
		return "", apierr.New(400, "invalid_request")
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", apierr.New(400, "invalid_request")
	}
	return value, nil
}

func requiredStringField(fields map[string]json.RawMessage, key string) (string, error) {
	raw, present := fields[key]
	if !present {
		return "", apierr.New(400, "invalid_request")
	}
	return parseFieldString(raw)
}

func optionalStringField(fields map[string]json.RawMessage, key string) (*string, error) {
	raw, present := fields[key]
	if !present {
		return nil, nil
	}
	value, err := parseFieldString(raw)
	if err != nil {
		return nil, err
	}
	return &value, nil
}

// parseCapabilityModerationText enforces the send-route moderationText
// contract: plaintext/managed require a bounded UTF-8 string; e2ee forbids the
// field entirely. The value is never persisted or logged.
func parseCapabilityModerationText(fields map[string]json.RawMessage, protection string) (string, error) {
	raw, present := fields["moderationText"]
	if protection == store.ContentProtectionE2EE {
		if present {
			return "", apierr.New(400, "invalid_request")
		}
		return "", nil
	}
	if !present {
		return "", apierr.New(400, "invalid_request")
	}
	value, err := parseFieldString(raw)
	if err != nil || !moderation.ValidateText(value) {
		return "", apierr.New(400, "invalid_request")
	}
	return value, nil
}

func requiredBoolField(fields map[string]json.RawMessage, key string) (bool, error) {
	raw, present := fields[key]
	if !present || isJSONNull(raw) {
		return false, apierr.New(400, "invalid_request")
	}
	var value bool
	if err := json.Unmarshal(raw, &value); err != nil {
		return false, apierr.New(400, "invalid_request")
	}
	return value, nil
}

func requiredIntField(fields map[string]json.RawMessage, key string) (int, error) {
	raw, present := fields[key]
	if !present {
		return 0, apierr.New(400, "invalid_request")
	}
	value, err := parseStrictInt64(raw)
	if err != nil || value < -2147483648 || value > 2147483647 {
		return 0, apierr.New(400, "invalid_request")
	}
	return int(value), nil
}

// parseStrictInt64 accepts only an unquoted JSON integer token. json.Number
// decoding alone would also accept a quoted numeric string.
func parseStrictInt64(raw json.RawMessage) (int64, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || isJSONNull(trimmed) ||
		(trimmed[0] != '-' && (trimmed[0] < '0' || trimmed[0] > '9')) {
		return 0, apierr.New(400, "invalid_request")
	}
	var number json.Number
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	decoder.UseNumber()
	if err := decoder.Decode(&number); err != nil {
		return 0, apierr.New(400, "invalid_request")
	}
	return number.Int64()
}

func stringArrayField(raw json.RawMessage) ([]string, error) {
	if len(bytes.TrimSpace(raw)) == 0 || isJSONNull(raw) {
		return nil, apierr.New(400, "invalid_request")
	}
	var values []string
	if err := json.Unmarshal(raw, &values); err != nil || values == nil {
		return nil, apierr.New(400, "invalid_request")
	}
	return values, nil
}

func queryValues(r *http.Request, allowed ...string) (url.Values, error) {
	values := r.URL.Query()
	set := make(map[string]bool, len(allowed))
	for _, key := range allowed {
		set[key] = true
	}
	for key, list := range values {
		if !set[key] || len(list) != 1 {
			return nil, apierr.New(400, "invalid_request")
		}
	}
	return values, nil
}

func parseIncludeContent(values url.Values) (bool, error) {
	raw := values.Get("includeContent")
	switch raw {
	case "", "false":
		return false, nil
	case "true":
		return true, nil
	default:
		return false, apierr.New(400, "invalid_request")
	}
}

func parsePositiveLimit(raw string, fallback, max int) (int, error) {
	if raw == "" {
		return fallback, nil
	}
	value, err := strconvAtoiStrict(raw)
	if err != nil || value < 1 || value > max {
		return 0, apierr.New(400, "invalid_request")
	}
	return value, nil
}

func strconvAtoiStrict(raw string) (int, error) {
	return strconv.Atoi(raw)
}
