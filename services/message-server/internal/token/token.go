// Package token authenticates the shared backend service credential. Capability
// routes use go-authkit verification in authcap and never fall back to this.
package token

import (
	"net/http"

	"github.com/rwgriffithv/web-deploy-env/services/go-authkit/httpauth"

	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/apierr"
)

// RequireAPIToken authenticates the shared service token for internal/admin
// routes using the shared HTTP credential parser. An unset configured token
// fails closed.
func RequireAPIToken(r *http.Request, configured string) error {
	if configured == "" {
		return ErrAPITokenNotConfigured
	}
	value, result := httpauth.ParseAuthorization(r.Header, "Bearer")
	if result != httpauth.OK || !httpauth.EqualSecret(value, configured) {
		return ErrUnauthorized
	}
	return nil
}

var (
	ErrAPITokenNotConfigured = apierr.New(503, "api_token_not_configured")
	ErrUnauthorized          = apierr.New(401, "unauthorized")
)
