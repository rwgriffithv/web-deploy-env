// Package jwt implements the small JWS profile used by auth tokens. It signs
// and verifies EdDSA JWTs with strict header, claim, and time checks.
package jwt

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/keys"
)

var ErrInvalid = errors.New("invalid token")

type Header struct {
	Alg string `json:"alg"`
	KID string `json:"kid"`
	Typ string `json:"typ"`
}

type Claims struct {
	Issuer    string         `json:"iss"`
	Subject   string         `json:"sub"`
	Audience  string         `json:"aud"`
	Scope     string         `json:"scope,omitempty"`
	ClientID  string         `json:"client_id,omitempty"`
	SessionID string         `json:"sid,omitempty"`
	Purpose   string         `json:"purpose,omitempty"`
	TokenUse  string         `json:"token_use"`
	JTI       string         `json:"jti"`
	IssuedAt  int64          `json:"iat"`
	NotBefore int64          `json:"nbf"`
	ExpiresAt int64          `json:"exp"`
	Claims    map[string]any `json:"claims,omitempty"`
}

type VerifyOptions struct {
	Issuer   string
	Audience string
	Purpose  string
	TokenUse string
	Typ      string
	Leeway   int64
	Now      time.Time
}

func encode(value []byte) string {
	return base64.RawURLEncoding.EncodeToString(value)
}

func Sign(manager *keys.Manager, header Header, claims Claims) (string, error) {
	kid, private, err := manager.Active()
	if err != nil {
		return "", err
	}
	header.Alg = "EdDSA"
	header.KID = kid
	if header.Typ == "" {
		header.Typ = "JWT"
	}
	headerJSON, err := json.Marshal(header)
	if err != nil {
		return "", err
	}
	claimsJSON, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	signingInput := encode(headerJSON) + "." + encode(claimsJSON)
	signature := ed25519.Sign(private, []byte(signingInput))
	return signingInput + "." + encode(signature), nil
}

func Verify(manager *keys.Manager, raw string, options VerifyOptions) (*Claims, error) {
	parts := strings.Split(raw, ".")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return nil, ErrInvalid
	}
	headerJSON, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, ErrInvalid
	}
	var header Header
	if err := json.Unmarshal(headerJSON, &header); err != nil || header.Alg != "EdDSA" || header.KID == "" {
		return nil, ErrInvalid
	}
	if options.Typ != "" && header.Typ != options.Typ {
		return nil, ErrInvalid
	}
	public, ok := manager.PublicKey(header.KID)
	if !ok {
		return nil, ErrInvalid
	}
	signature, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || !ed25519.Verify(public, []byte(parts[0]+"."+parts[1]), signature) {
		return nil, ErrInvalid
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, ErrInvalid
	}
	var claims Claims
	if err := json.Unmarshal(payload, &claims); err != nil {
		return nil, ErrInvalid
	}
	now := options.Now
	if now.IsZero() {
		now = time.Now()
	}
	nowUnix := now.Unix()
	leeway := options.Leeway
	if leeway < 0 {
		leeway = 0
	}
	if claims.TokenUse == "" || claims.JTI == "" || claims.Subject == "" ||
		claims.ExpiresAt <= 0 || claims.IssuedAt <= 0 ||
		claims.ExpiresAt <= claims.IssuedAt ||
		claims.ExpiresAt <= nowUnix-leeway ||
		claims.NotBefore > nowUnix+leeway ||
		claims.IssuedAt > nowUnix+leeway {
		return nil, ErrInvalid
	}
	if options.Issuer != "" && claims.Issuer != options.Issuer {
		return nil, ErrInvalid
	}
	if options.TokenUse != "" && claims.TokenUse != options.TokenUse {
		return nil, ErrInvalid
	}
	if options.Audience != "" && claims.Audience != options.Audience {
		return nil, ErrInvalid
	}
	if options.Purpose != "" && claims.Purpose != options.Purpose {
		return nil, ErrInvalid
	}
	if claims.Claims == nil {
		claims.Claims = map[string]any{}
	}
	return &claims, nil
}

// NewID returns a random RFC 4122 v4 UUID for jti/sid values.
func NewID() string {
	return randomUUID()
}

func randomUUID() string {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		panic(err)
	}
	buf[6] = (buf[6] & 0x0f) | 0x40
	buf[8] = (buf[8] & 0x3f) | 0x80
	return strings.Join([]string{
		hex.EncodeToString(buf[0:4]),
		hex.EncodeToString(buf[4:6]),
		hex.EncodeToString(buf[6:8]),
		hex.EncodeToString(buf[8:10]),
		hex.EncodeToString(buf[10:16]),
	}, "-")
}
