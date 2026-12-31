package httpapi

import (
	"net/http"

	"github.com/rwgriffithv/web-deploy-env/services/go-authkit/httpauth"
)

// apiError is an HTTP-shaped error rendered as {"error": code}.
type apiError struct {
	Status int
	Code   string
}

func (e *apiError) Error() string { return e.Code }

func newAPIError(status int, code string) *apiError {
	return &apiError{Status: status, Code: code}
}

// bearerCredential extracts the credential from a single Authorization header
// with the shared httpauth semantics. Malformed or absent bearers are both
// authentication failures for the speech HTTP routes.
func bearerCredential(r *http.Request) (string, bool) {
	token, result := httpauth.ParseAuthorization(r.Header, "Bearer")
	if result != httpauth.OK {
		return "", false
	}
	return token, true
}

// requireAPIToken authenticates the management API. An unconfigured token
// disables management with 503; a wrong or missing credential is 401.
func requireAPIToken(r *http.Request, configured string) error {
	if configured == "" {
		return newAPIError(http.StatusServiceUnavailable, "api_token_not_configured")
	}
	token, ok := bearerCredential(r)
	if !ok || !httpauth.EqualSecret(token, configured) {
		return newAPIError(http.StatusUnauthorized, "unauthorized")
	}
	return nil
}
