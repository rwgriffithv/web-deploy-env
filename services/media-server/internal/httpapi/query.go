package httpapi

import (
	"bytes"
	"encoding/json"
	"net/url"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/textnorm"
)

// scalarQueryParams are the single-valued query parameters on the strict
// /refs and /tags listing endpoints. Repeating any of them is invalid_query.
var scalarQueryParams = []string{
	"namespace", "prefix", "q", "tag", "visibility", "limit", "offset",
}

func strictQuery(rawQuery string) (url.Values, error) {
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return nil, apierr.New(400, "invalid_query")
	}
	for _, name := range scalarQueryParams {
		if len(values[name]) > 1 {
			return nil, apierr.New(400, "invalid_query")
		}
	}
	return values, nil
}

// normalizedSearchQuery returns the folded substring query, or "" when q is
// absent, empty, or whitespace-only.
func normalizedSearchQuery(values url.Values) (string, error) {
	raw, present := values["q"]
	if !present {
		return "", nil
	}
	normalized, active, err := textnorm.NormalizeQuery(raw[0])
	if err != nil {
		return "", apierr.New(400, "invalid_query")
	}
	if !active {
		return "", nil
	}
	return normalized, nil
}

// decodeStringList decodes an already-validated JSON array of strings while
// rejecting non-string elements such as null that encoding/json would
// otherwise coerce into an empty string.
func decodeStringList(raws []json.RawMessage) ([]string, error) {
	values := make([]string, 0, len(raws))
	for _, raw := range raws {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 || trimmed[0] != '"' {
			return nil, apierr.New(400, "invalid_tags")
		}
		var value string
		if err := json.Unmarshal(trimmed, &value); err != nil {
			return nil, apierr.New(400, "invalid_tags")
		}
		values = append(values, value)
	}
	return values, nil
}
