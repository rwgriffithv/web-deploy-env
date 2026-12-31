// Package jwt adapts the shared authkit JWT primitives to the auth server's
// key manager. Signing authority and private key storage stay in auth.
package jwt

import (
	authkitjwt "github.com/rwgriffithv/web-deploy-env/services/go-authkit/jwt"

	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/keys"
)

var (
	ErrInvalid    = authkitjwt.ErrInvalid
	ErrUnknownKID = authkitjwt.ErrUnknownKID
)

type Header = authkitjwt.Header
type Claims = authkitjwt.Claims
type VerifyOptions = authkitjwt.VerifyOptions

func Sign(manager *keys.Manager, header Header, claims Claims) (string, error) {
	return authkitjwt.Sign(manager, header, claims)
}

func Verify(manager *keys.Manager, raw string, options VerifyOptions) (*Claims, error) {
	return authkitjwt.Verify(manager, raw, options)
}

func NewID() string {
	return authkitjwt.NewID()
}
