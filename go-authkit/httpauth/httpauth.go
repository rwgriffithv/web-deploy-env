// Package httpauth owns HTTP credential parsing and constant-time secret
// comparison shared by the backend services. Scheme syntax follows RFC 7235
// with ASCII SP/HTAB OWS and opaque visible-ASCII credentials.
package httpauth

import (
	"crypto/hmac"
	"net/http"
	"strings"
)

// Result classifies an Authorization header for one expected scheme.
type Result int

const (
	// NoMatch means the header is absent or uses a different scheme.
	NoMatch Result = iota
	// Malformed means the header matched the scheme but violated syntax.
	Malformed
	// OK means a valid credential was extracted.
	OK
)

// ParseAuthorization extracts a single credential for scheme from header.
// Multiple Authorization field values are malformed. Leading/trailing ASCII
// SP/HTAB OWS is trimmed; the scheme matches case-insensitively; the credential
// must be a non-empty visible-ASCII opaque value.
func ParseAuthorization(header http.Header, scheme string) (string, Result) {
	values := header.Values("Authorization")
	if len(values) == 0 {
		return "", NoMatch
	}
	if len(values) != 1 {
		return "", Malformed
	}
	raw := trimOWS(values[0])
	if raw == "" {
		return "", NoMatch
	}
	separator := strings.IndexAny(raw, " \t")
	if separator == -1 {
		if !visibleASCII(raw) {
			return "", Malformed
		}
		if !strings.EqualFold(raw, scheme) {
			return "", NoMatch
		}
		return "", Malformed
	}
	headerScheme := raw[:separator]
	if !visibleASCII(headerScheme) {
		return "", Malformed
	}
	if !strings.EqualFold(headerScheme, scheme) {
		return "", NoMatch
	}
	rest := raw[separator:]
	index := 0
	for index < len(rest) && (rest[index] == ' ' || rest[index] == '\t') {
		index++
	}
	credential := rest[index:]
	if !visibleASCII(credential) {
		return "", Malformed
	}
	return credential, OK
}

// EqualSecret compares two credentials in constant time.
func EqualSecret(a, b string) bool {
	return hmac.Equal([]byte(a), []byte(b))
}

func trimOWS(value string) string {
	return strings.Trim(value, " \t")
}

func visibleASCII(value string) bool {
	if value == "" {
		return false
	}
	for index := 0; index < len(value); index++ {
		if value[index] < 0x21 || value[index] > 0x7e {
			return false
		}
	}
	return true
}
