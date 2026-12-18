// Package token authenticates the shared backend service credential. Capability
// routes use go-authkit verification in authcap and never fall back to this.
package token

import (
	"crypto/hmac"
	"net/http"
	"strings"

	"github.com/rwgriffithv/web-deploy-env/message-server/internal/apierr"
)

func BearerToken(header string) string {
	fields := strings.Fields(header)
	if len(fields) != 2 || fields[0] != "Bearer" {
		return ""
	}
	return fields[1]
}

// SafeEqual compares two credentials in constant time with crypto/hmac.
func SafeEqual(a, b string) bool {
	return hmac.Equal([]byte(a), []byte(b))
}

// RequireAPIToken authenticates the shared service token for internal/admin
// routes. An unset configured token fails closed.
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
