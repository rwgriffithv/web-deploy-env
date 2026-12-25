// Package password hashes and verifies credentials with Argon2id. The stored
// format is the standard PHC string, so algorithm parameters travel with each
// hash and a later cost increase can rehash on successful login.
package password

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"strconv"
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

var strictRawStdBase64 = base64.RawStdEncoding.Strict()

func parse(stored string) (params, []byte, []byte, bool) {
	parts := strings.Split(stored, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" {
		return params{}, nil, nil, false
	}
	if parts[2] != fmt.Sprintf("v=%d", argon2.Version) {
		return params{}, nil, nil, false
	}
	fields := strings.Split(parts[3], ",")
	if len(fields) != 3 ||
		!strings.HasPrefix(fields[0], "m=") ||
		!strings.HasPrefix(fields[1], "t=") ||
		!strings.HasPrefix(fields[2], "p=") {
		return params{}, nil, nil, false
	}
	mem, ok := parseCanonicalUint(fields[0][len("m="):], 32)
	if !ok {
		return params{}, nil, nil, false
	}
	iter, ok := parseCanonicalUint(fields[1][len("t="):], 32)
	if !ok {
		return params{}, nil, nil, false
	}
	parallel, ok := parseCanonicalUint(fields[2][len("p="):], 8)
	if !ok {
		return params{}, nil, nil, false
	}
	info := params{memory: uint32(mem), iterations: uint32(iter), parallelism: uint8(parallel)}
	// Bound stored parameters so a corrupt row cannot turn verification into a
	// memory or CPU denial of service.
	if info.memory < 8*1024 || info.memory > 64*1024 ||
		info.iterations < 1 || info.iterations > 10 ||
		info.parallelism < 1 || info.parallelism > 16 {
		return params{}, nil, nil, false
	}
	salt, ok := parseCanonicalBase64(parts[4], 8, 64)
	if !ok {
		return params{}, nil, nil, false
	}
	expected, ok := parseCanonicalBase64(parts[5], 16, 64)
	if !ok {
		return params{}, nil, nil, false
	}
	return info, salt, expected, true
}

func parseCanonicalUint(raw string, bitSize int) (uint64, bool) {
	if raw == "" || (len(raw) > 1 && raw[0] == '0') {
		return 0, false
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return 0, false
		}
	}
	value, err := strconv.ParseUint(raw, 10, bitSize)
	return value, err == nil
}

func parseCanonicalBase64(raw string, minLength, maxLength int) ([]byte, bool) {
	decoded, err := strictRawStdBase64.DecodeString(raw)
	if err != nil || len(decoded) < minLength || len(decoded) > maxLength {
		return nil, false
	}
	if base64.RawStdEncoding.EncodeToString(decoded) != raw {
		return nil, false
	}
	return decoded, true
}
