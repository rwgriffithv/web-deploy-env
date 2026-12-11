// Package capability adapts the shared claim-schema primitives to auth's
// purpose store and mints/verifies the capability JWT profile.
package capability

import (
	"context"
	"fmt"
	"time"

	authkitcap "github.com/rwgriffithv/web-deploy-env/go-authkit/capability"

	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/jwt"
	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/keys"
	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/store"
)

const (
	maxClaimBytes      = authkitcap.MaxClaimBytes
	maxClaimProperties = authkitcap.MaxClaimProperties
)

type Property = authkitcap.Property
type Schema = authkitcap.Schema

func ParseSchema(raw string) (*Schema, error) {
	return authkitcap.ParseSchema(raw)
}

func ValidateSchema(schema *Schema) error {
	return authkitcap.ValidateSchema(schema)
}

func ValidateClaims(schema *Schema, claims map[string]any) error {
	return authkitcap.ValidateClaims(schema, claims)
}

type MintInput struct {
	Purpose   *store.CapabilityPurpose
	ClientID  string
	Subject   string
	SessionID string
	Claims    map[string]any
	TTL       *int
	MaxTTL    int
	Issuer    string
	Manager   *keys.Manager
	Now       time.Time
}

type Minted struct {
	Token     string `json:"token"`
	JTI       string `json:"jti"`
	ExpiresAt int64  `json:"expiresAt"`
	Purpose   string `json:"purpose"`
	Audience  string `json:"audience"`
	Subject   string `json:"sub"`
}

func Mint(ctx context.Context, db *store.Store, input MintInput) (*Minted, error) {
	if input.Purpose == nil || !input.Purpose.Enabled {
		return nil, apierr.New(400, "unknown_purpose")
	}
	schema, err := ParseSchema(input.Purpose.ClaimSchema)
	if err != nil {
		return nil, fmt.Errorf("invalid stored claim schema: %w", err)
	}
	if err := ValidateClaims(schema, input.Claims); err != nil {
		return nil, apierr.New(400, "invalid_claims: "+err.Error())
	}
	ttl := input.Purpose.DefaultTTLSeconds
	if input.TTL != nil {
		ttl = *input.TTL
	}
	if ttl < 1 || ttl > input.Purpose.MaxTTLSeconds || ttl > input.MaxTTL {
		return nil, apierr.New(400, "invalid_ttl")
	}
	issuedAt := input.Now.Unix()
	claims := jwt.Claims{
		Issuer:    input.Issuer,
		Subject:   input.Subject,
		Audience:  input.Purpose.Audience,
		ClientID:  input.ClientID,
		SessionID: input.SessionID,
		Purpose:   input.Purpose.Name,
		TokenUse:  "capability",
		JTI:       jwt.NewID(),
		IssuedAt:  issuedAt,
		NotBefore: issuedAt,
		ExpiresAt: issuedAt + int64(ttl),
		Claims:    input.Claims,
	}
	signed, err := jwt.Sign(input.Manager, jwt.Header{Typ: "cap+jwt"}, claims)
	if err != nil {
		return nil, err
	}
	_ = ctx
	_ = db
	return &Minted{
		Token:     signed,
		JTI:       claims.JTI,
		ExpiresAt: claims.ExpiresAt,
		Purpose:   claims.Purpose,
		Audience:  claims.Audience,
		Subject:   claims.Subject,
	}, nil
}

func Verify(manager *keys.Manager, raw, issuer, audience, purpose string, now time.Time, leeway int64) (*jwt.Claims, error) {
	return jwt.Verify(manager, raw, jwt.VerifyOptions{
		Issuer:   issuer,
		Audience: audience,
		Purpose:  purpose,
		TokenUse: "capability",
		Typ:      "cap+jwt",
		Leeway:   leeway,
		Now:      now,
	})
}
