package httpapi

import (
	"crypto/hmac"
	"net/http"
	"regexp"
)

var bearerPattern = regexp.MustCompile(`^Bearer\s+(.+)$`)

// apiError is an HTTP-shaped error rendered as {"error": code}.
type apiError struct {
	Status int
	Code   string
}

func (e *apiError) Error() string { return e.Code }

func newAPIError(status int, code string) *apiError {
	return &apiError{Status: status, Code: code}
}

// bearerToken extracts the credential from an Authorization header.
func bearerToken(header string) string {
	match := bearerPattern.FindStringSubmatch(header)
	if match == nil {
		return ""
	}
	return match[1]
}

// safeEqual compares credentials without an early exit on content. Length is
// checked first, matching the media service.
func safeEqual(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	return hmac.Equal([]byte(a), []byte(b))
}

// requireAPIToken authenticates the management API. An unconfigured token
// disables management with 503; a wrong or missing credential is 401.
func requireAPIToken(r *http.Request, configured string) error {
	if configured == "" {
		return newAPIError(http.StatusServiceUnavailable, "api_token_not_configured")
	}
	if !safeEqual(bearerToken(r.Header.Get("Authorization")), configured) {
		return newAPIError(http.StatusUnauthorized, "unauthorized")
	}
	return nil
}
