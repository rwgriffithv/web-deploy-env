// Package password hashes and verifies credentials in the `salt:hash` scrypt
// format shared with the TypeScript implementation and operator seed tooling.
package password

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"strings"

	"golang.org/x/crypto/scrypt"
)

const (
	saltLength = 32
	keyLength  = 64
	// Node's crypto.scryptSync defaults, which the TS service relies on.
	scryptN = 16384
	scryptR = 8
	scryptP = 1
)

func Hash(value string) (string, error) {
	saltBytes := make([]byte, saltLength)
	if _, err := rand.Read(saltBytes); err != nil {
		return "", err
	}
	// The TS implementation passes the base64 salt *string* to scrypt, so the
	// salt bytes hashed here are the base64 characters, not the decoded salt.
	salt := base64.StdEncoding.EncodeToString(saltBytes)
	key, err := scrypt.Key([]byte(value), []byte(salt), scryptN, scryptR, scryptP, keyLength)
	if err != nil {
		return "", err
	}
	return salt + ":" + base64.StdEncoding.EncodeToString(key), nil
}

func Verify(value, stored string) bool {
	colon := strings.IndexByte(stored, ':')
	if colon < 0 {
		return false
	}
	salt := stored[:colon]
	expected, err := base64.StdEncoding.DecodeString(stored[colon+1:])
	if err != nil {
		return false
	}
	actual, err := scrypt.Key([]byte(value), []byte(salt), scryptN, scryptR, scryptP, keyLength)
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(actual, expected) == 1
}
