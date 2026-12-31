// Package origin owns public-origin validation and canonicalization for
// deployment services and credential issuers.
package origin

import (
	"fmt"
	"net/url"
	"strings"
)

// ErrInvalid reports a value that is not an absolute http(s) origin without a
// path, query, fragment, or userinfo.
var ErrInvalid = fmt.Errorf("must be an absolute http(s) origin with no path, query, or fragment")

// Normalize validates raw as an absolute http(s) origin and returns its
// canonical URL.origin form: lowercase scheme and host, no trailing slash, and
// no explicit default port.
func Normalize(raw string) (string, error) {
	raw = strings.TrimRight(strings.TrimSpace(raw), "/")
	if raw == "" {
		return "", fmt.Errorf("origin is required")
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return "", ErrInvalid
	}
	return FromURL(parsed)
}

// FromURL validates parsed as an http(s) origin and returns its canonical
// URL.origin form. A nil URL is invalid.
func FromURL(parsed *url.URL) (string, error) {
	if parsed == nil || (parsed.Scheme != "http" && parsed.Scheme != "https") ||
		parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.ForceQuery ||
		parsed.Fragment != "" || (parsed.Path != "" && parsed.Path != "/") {
		return "", ErrInvalid
	}
	return canonical(parsed.Scheme, parsed.Host), nil
}

func canonical(scheme, host string) string {
	scheme = strings.ToLower(scheme)
	host = strings.ToLower(host)
	if (scheme == "http" && strings.HasSuffix(host, ":80")) ||
		(scheme == "https" && strings.HasSuffix(host, ":443")) {
		host = host[:strings.LastIndex(host, ":")]
	}
	return scheme + "://" + host
}
