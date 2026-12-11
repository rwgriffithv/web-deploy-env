// Capability verification, not a local issuer, authenticates private reads and
// uploads. This package keeps only the deployment management credential.
package token

import (
	"crypto/hmac"
	"net/http"
	"regexp"

	"github.com/rwgriffithv/web-deploy-env/media-server/internal/apierr"
)

var bearerPattern = regexp.MustCompile(`^Bearer\s+(.+)$`)

func BearerToken(header string) string {
	match := bearerPattern.FindStringSubmatch(header)
	if match == nil {
		return ""
	}
	return match[1]
}

// SafeEqual compares two credentials without leaking their length through
// early exit.
func SafeEqual(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	return hmac.Equal([]byte(a), []byte(b))
}

// RequireAPIToken authenticates the shared service token for the management API.
func RequireAPIToken(r *http.Request, configured string) error {
	if configured == "" {
		return ErrAPITokenNotConfigured
	}
	if !SafeEqual(BearerToken(r.Header.Get("Authorization")), configured) {
		return ErrUnauthorized
	}
	return nil
}

var (
	ErrAPITokenNotConfigured = apierr.New(503, "api_token_not_configured")
	ErrUnauthorized          = apierr.New(401, "unauthorized")
)
