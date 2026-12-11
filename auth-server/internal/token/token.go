// Package token owns opaque credential generation and hashing. Signed
// access/capability JWTs live in internal/jwt; this package never holds a
// signing secret.
package token

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"strings"
)

func encode(value []byte) string {
	return base64.RawURLEncoding.EncodeToString(value)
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

// GenerateOpaqueToken returns a 256-bit bearer token (session or account).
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
