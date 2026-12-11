// Package password hashes and verifies credentials with Argon2id. The stored
// format is the standard PHC string, so algorithm parameters travel with each
// hash and a later cost increase can rehash on successful login.
package password

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"strings"

	"golang.org/x/crypto/argon2"
)

const (
	saltLength = 16
	keyLength  = 32

	// OWASP's Argon2id baseline: 19 MiB, two passes, one lane.
	memoryKiB   = 19 * 1024
	iterations  = 2
	parallelism = 1
)

func Hash(value string) (string, error) {
	salt := make([]byte, saltLength)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key := argon2.IDKey([]byte(value), salt, iterations, memoryKiB, parallelism, keyLength)
	return fmt.Sprintf(
		"$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version,
		memoryKiB,
		iterations,
		parallelism,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(key),
	), nil
}

func Verify(value, stored string) bool {
	params, salt, expected, ok := parse(stored)
	if !ok {
		return false
	}
	actual := argon2.IDKey([]byte(value), salt, params.iterations, params.memory, params.parallelism, uint32(len(expected)))
	return subtle.ConstantTimeCompare(actual, expected) == 1
}

// NeedsRehash reports whether stored is malformed or uses different parameters
// than Hash currently produces.
func NeedsRehash(stored string) bool {
	params, salt, key, ok := parse(stored)
	if !ok {
		return true
	}
	return params.memory != memoryKiB ||
		params.iterations != iterations ||
		params.parallelism != parallelism ||
		len(salt) != saltLength ||
		len(key) != keyLength
}

type params struct {
	memory      uint32
	iterations  uint32
	parallelism uint8
}

func parse(stored string) (params, []byte, []byte, bool) {
	parts := strings.Split(stored, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" {
		return params{}, nil, nil, false
	}
	var version int
	if _, err := fmt.Sscanf(parts[2], "v=%d", &version); err != nil || version != argon2.Version {
		return params{}, nil, nil, false
	}
	var info params
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &info.memory, &info.iterations, &info.parallelism); err != nil {
		return params{}, nil, nil, false
	}
	// Bound stored parameters so a corrupt row cannot turn verification into a
	// memory or CPU denial of service.
	if info.memory < 8*1024 || info.memory > 64*1024 ||
		info.iterations < 1 || info.iterations > 10 ||
		info.parallelism < 1 || info.parallelism > 16 {
		return params{}, nil, nil, false
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil || len(salt) < 8 || len(salt) > 64 {
		return params{}, nil, nil, false
	}
	expected, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil || len(expected) < 16 || len(expected) > 64 {
		return params{}, nil, nil, false
	}
	return info, salt, expected, true
}
