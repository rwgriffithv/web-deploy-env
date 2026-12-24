// Package jwt implements the small EdDSA JWS profile used by auth tokens.
// It deliberately has no key storage: callers provide a key source or signer.
package jwt

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

var (
	// ErrInvalid is returned for every malformed or unacceptable token.
	ErrInvalid = errors.New("invalid token")
	// ErrUnknownKID wraps ErrInvalid and lets a verifier refresh its key set.
	ErrUnknownKID = fmt.Errorf("%w: unknown key id", ErrInvalid)
)

const defaultMaxTokenBytes = 8192

var kidPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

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
	Issuer        string
	Audience      string
	Purpose       string
	TokenUse      string
	Typ           string
	Leeway        int64
	Now           time.Time
	MaxTokenBytes int
}

// KeySource supplies public keys by kid. It must not use token-supplied URLs
// or embedded keys.
type KeySource interface {
	PublicKey(kid string) (ed25519.PublicKey, bool)
}

// Signer supplies the active signing key and its kid.
type Signer interface {
	Active() (string, ed25519.PrivateKey, error)
}

func encode(value []byte) string {
	return base64.RawURLEncoding.EncodeToString(value)
}

func Sign(signer Signer, header Header, claims Claims) (string, error) {
	kid, private, err := signer.Active()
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

func Verify(source KeySource, raw string, options VerifyOptions) (*Claims, error) {
	maxBytes := options.MaxTokenBytes
	if maxBytes <= 0 {
		maxBytes = defaultMaxTokenBytes
	}
	if len(raw) == 0 || len(raw) > maxBytes {
		return nil, ErrInvalid
	}
	parts := strings.Split(raw, ".")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return nil, ErrInvalid
	}
	headerJSON, err := decodeSegment(parts[0])
	if err != nil {
		return nil, err
	}
	if err := rejectUnsafeHeaderFields(headerJSON); err != nil {
		return nil, err
	}
	var header Header
	if err := json.Unmarshal(headerJSON, &header); err != nil ||
		header.Alg != "EdDSA" ||
		!kidPattern.MatchString(header.KID) {
		return nil, ErrInvalid
	}
	if options.Typ != "" && header.Typ != options.Typ {
		return nil, ErrInvalid
	}
	public, ok := source.PublicKey(header.KID)
	if !ok || len(public) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("%w: %s", ErrUnknownKID, header.KID)
	}
	signature, err := decodeSegment(parts[2])
	if err != nil || len(signature) != ed25519.SignatureSize ||
		!ed25519.Verify(public, []byte(parts[0]+"."+parts[1]), signature) {
		return nil, ErrInvalid
	}
	payload, err := decodeSegment(parts[1])
	if err != nil {
		return nil, err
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
		claims.ExpiresAt <= 0 || claims.IssuedAt <= 0 || claims.NotBefore <= 0 ||
		claims.ExpiresAt <= claims.IssuedAt ||
		claims.ExpiresAt <= nowUnix-leeway ||
		claims.NotBefore > nowUnix+leeway ||
		claims.IssuedAt > nowUnix+leeway {
		return nil, ErrInvalid
	}
	if options.Issuer != "" && trimIssuer(claims.Issuer) != trimIssuer(options.Issuer) {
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

func decodeSegment(segment string) ([]byte, error) {
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(segment)
	if err != nil {
		return nil, ErrInvalid
	}
	// Re-encoding enforces the canonical unpadded form (zero trailing bits and
	// no ignored newlines).
	if base64.RawURLEncoding.EncodeToString(decoded) != segment {
		return nil, ErrInvalid
	}
	return decoded, nil
}

func trimIssuer(value string) string {
	return strings.TrimRight(value, "/")
}

func rejectUnsafeHeaderFields(raw []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return ErrInvalid
	}
	for _, name := range []string{"jku", "x5u", "jwk", "crit", "enc"} {
		if _, present := fields[name]; present {
			return ErrInvalid
		}
	}
	return nil
}

// NewID returns a random RFC 4122 v4 UUID for jti/sid values.
func NewID() string {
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
