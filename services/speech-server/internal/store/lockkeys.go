package store

import (
	"crypto/sha256"
	"encoding/binary"
)

// Advisory lock keys are 64-bit signed PostgreSQL advisory lock identifiers.
//
// Fixed key table:
//
//	0x5350454543480001  keyStartup         Startup schema + first-boot seed initialization.
//	0x5350454543480002  keyGCLeader        Periodic bounded cleanup leader (limiter rows, expired claims).
//
// Per-object lock keys use namespacedKey(class, object): a SHA-256 digest of
// the class prefix and stable object identity truncated to 63 bits. Speech
// currently needs no per-object advisory locks; the helper and collision test
// keep the namespace contract ready for future object locks. A hash collision
// is false contention only and never changes correctness.
//
// Global row-lock order (must be followed by every transaction that holds more
// than one row lock; paths that cannot follow this order must not hold two row
// classes at once):
//
//  1. settings_version row (id = 1)
//  2. limiter rows (rate_limit_buckets) sorted by (scope, key)
//  3. global session cap row (session_cap_global id = 1)
//  4. subject session cap row (session_cap_subjects subject)
//  5. capability claim rows (capability_claims) sorted by jti
//  6. settings / phrase_profiles rows sorted by primary key
//
// Write transactions in this package lock rows in this order. Admission claims
// never touch settings rows; settings writes never touch limiter or claim rows.
const (
	keyStartup  int64 = 0x5350454543480001
	keyGCLeader int64 = 0x5350454543480002
)

// Lock key aliases for tests and callers in this module.
const (
	LockKeyStartup  = keyStartup
	LockKeyGCLeader = keyGCLeader
)

// namespacedKey hashes a lock class prefix and stable object key into the
// per-object advisory-lock namespace. The high bit is cleared so the value is
// a non-negative int64 accepted by pg_advisory_lock.
func namespacedKey(class, object string) int64 {
	sum := sha256.Sum256([]byte(class + "\x00" + object))
	return int64(binary.BigEndian.Uint64(sum[:8]) & 0x7fffffffffffffff)
}
