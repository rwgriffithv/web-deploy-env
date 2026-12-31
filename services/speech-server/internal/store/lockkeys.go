package store

// Advisory lock keys are 64-bit signed PostgreSQL advisory lock identifiers.
//
// Fixed key table:
//
//	0x5350454543480001  keyStartup         Startup schema + first-boot seed initialization.
//	0x5350454543480002  keyGCLeader        Periodic bounded cleanup leader (limiter rows, expired claims).
//
// Speech currently needs no per-object advisory locks. A hash collision, when
// per-object locks are introduced, is false contention only and never changes
// correctness.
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
