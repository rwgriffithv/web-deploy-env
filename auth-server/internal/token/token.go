// Package token mints and verifies the service's credentials: HMAC-signed
// access tokens and opaque refresh/account tokens stored only as digests.
package token

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"
)

type Claims struct {
	Typ      string  `json:"typ"`
	Sub      string  `json:"sub"`
	Username string  `json:"username"`
	Name     string  `json:"name"`
	TV       float64 `json:"tv"`
	Fam      string  `json:"fam"`
	Jti      string  `json:"jti"`
	Iat      float64 `json:"iat"`
	Exp      float64 `json:"exp"`
}

type UserClaims struct {
	Sub      string
	Username string
	Name     string
	TV       int
}

func encode(value []byte) string {
	return base64.RawURLEncoding.EncodeToString(value)
}

func hmacSum(secret, value string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(value))
	return base64.URLEncoding.WithPadding(base64.NoPadding).EncodeToString(mac.Sum(nil))
}

// SafeEqual compares two strings in constant time, refusing length mismatches.
func SafeEqual(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	return hmac.Equal([]byte(a), []byte(b))
}

func NewJTI() string {
	return RandomHex(16)
}

// RandomHex returns n random bytes as lowercase hex.
func RandomHex(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		panic(err) // the OS CSPRNG is required for every credential here
	}
	return hex.EncodeToString(buf)
}

// NewUUID returns a random RFC 4122 v4 UUID.
func NewUUID() string {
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

func CreateAccessToken(secret string, user UserClaims, ttlSeconds int64, familyID string, now time.Time) (string, int64) {
	issuedAt := now.Unix()
	expiresAt := issuedAt + ttlSeconds
	claims := Claims{
		Typ:      "access",
		Sub:      user.Sub,
		Username: user.Username,
		Name:     user.Name,
		TV:       float64(user.TV),
		Fam:      familyID,
		Jti:      NewJTI(),
		Iat:      float64(issuedAt),
		Exp:      float64(expiresAt),
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		panic(err) // a struct of strings and numbers cannot fail to marshal
	}
	encoded := encode(payload)
	return encoded + "." + hmacSum(secret, encoded), expiresAt
}

// VerifyAccessToken validates signature and expiry and returns the claims.
// It mirrors the TS checks: a correctly signed token must carry the access
// type, string claims, a non-empty family, and an unexpired exp.
func VerifyAccessToken(secret, raw string, now time.Time) (*Claims, bool) {
	parts := strings.Split(raw, ".")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return nil, false
	}
	if !SafeEqual(hmacSum(secret, parts[0]), parts[1]) {
		return nil, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, false
	}
	var fields map[string]any
	if err := json.Unmarshal(payload, &fields); err != nil || fields == nil {
		return nil, false
	}
	claims := Claims{}
	if v, ok := fields["typ"].(string); ok {
		claims.Typ = v
	}
	if v, ok := fields["sub"].(string); ok {
		claims.Sub = v
	}
	if v, ok := fields["username"].(string); ok {
		claims.Username = v
	}
	if v, ok := fields["name"].(string); ok {
		claims.Name = v
	}
	if v, ok := fields["fam"].(string); ok {
		claims.Fam = v
	}
	if v, ok := fields["jti"].(string); ok {
		claims.Jti = v
	}
	claims.TV, _ = fields["tv"].(float64)
	claims.Iat, _ = fields["iat"].(float64)
	claims.Exp, _ = fields["exp"].(float64)
	_, hasTV := fields["tv"].(float64)
	_, hasExp := fields["exp"].(float64)
	if claims.Typ != "access" ||
		!isString(fields, "sub") || !isString(fields, "username") || !isString(fields, "name") ||
		!hasTV || !hasExp || !isString(fields, "fam") || claims.Fam == "" ||
		!isString(fields, "jti") ||
		claims.Exp <= float64(now.Unix()) {
		return nil, false
	}
	return &claims, true
}

func isString(fields map[string]any, key string) bool {
	_, ok := fields[key].(string)
	return ok
}

// GenerateOpaqueToken returns a 256-bit bearer token (refresh or account).
func GenerateOpaqueToken() string {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		panic(err)
	}
	return encode(buf)
}

// HashOpaque returns the hex SHA-256 digest stored for opaque tokens.
func HashOpaque(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}
