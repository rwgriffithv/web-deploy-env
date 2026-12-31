// Capability verification, not a local issuer, authenticates private reads and
// uploads. This package keeps only the deployment management credential.
package token

import (
	"net/http"

	"github.com/rwgriffithv/web-deploy-env/services/go-authkit/httpauth"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/apierr"
)

// RequireAPIToken authenticates the shared service token for the management API.
func RequireAPIToken(r *http.Request, configured string) error {
	if configured == "" {
		return ErrAPITokenNotConfigured
	}
	raw, result := httpauth.ParseAuthorization(r.Header, "Bearer")
	if result != httpauth.OK || !httpauth.EqualSecret(raw, configured) {
		return ErrUnauthorized
	}
	return nil
}

var (
	ErrAPITokenNotConfigured = apierr.New(503, "api_token_not_configured")
	ErrUnauthorized          = apierr.New(401, "unauthorized")
)
