package store

import (
	"hash/fnv"
	"strings"
)

// Advisory lock key table (single owner for auth-server).
//
// Fixed class keys:
//   - KeyStartup: transaction-scoped startup schema/seed initialization lock
//     (pg_advisory_xact_lock, 30 s lock_timeout, bounded 2 min startup budget).
//   - KeyMaintenanceGC: session-scoped maintenance GC leader lock
//     (immediate pg_try_advisory_lock on the dedicated lock reserve).
//   - KeyKeyLifecycle: session-scoped auth signing-key lifecycle lock used by
//     the one-shot keys CLI (bounded 30 s lock_timeout, dedicated reserve).
//
// Per-object locks use NamespacedKey(class, parts...) with a stable class
// prefix and FNV-1a 64-bit hash. A hash collision is false contention only,
// never correct shared state.
const (
	KeyStartup       int64 = 0x41555448_53544152 // "AUTHSTAR"
	KeyMaintenanceGC int64 = 0x41555448_4d41494e // "AUTHMAIN"
	KeyKeyLifecycle  int64 = 0x41555448_4b455953 // "AUTHKEYS"
)

// Lock classes reserved on the bounded lock reserve (§6.2). The reserve keeps
// two maintenance-class slots and up to six request-class slots.
type LockClass string

const (
	LockClassMaintenance LockClass = "maintenance"
	LockClassRequest     LockClass = "request"
)

// NamespacedKey returns a stable 64-bit advisory key for a lock class and
// object key parts.
func NamespacedKey(class string, parts ...string) int64 {
	hasher := fnv.New64a()
	_, _ = hasher.Write([]byte(class))
	for _, part := range parts {
		_, _ = hasher.Write([]byte{0})
		_, _ = hasher.Write([]byte(part))
	}
	return int64(hasher.Sum64())
}

// GlobalRowLockOrder documents the single global row-lock order applied by
// auth-server store paths:
//
//	settings version row -> settings/limiter rows sorted by (scope, key) ->
//	domain aggregate rows (user/account/client/purpose) -> per-object rows
//	sorted by primary key (sessions/jti/operation rows).
//
// A path that cannot follow this order must not hold two row classes at once.
// Transaction row-lock paths use SET LOCAL lock_timeout = '5s' and
// statement_timeout = '15s' (startup DDL 60s, GC batch 30s).
const GlobalRowLockOrder = "settings_version -> settings/limiter rows sorted by key -> domain aggregate rows -> per-object rows sorted by primary key"

// NamespacedKeyCollisionTestKey is a helper used by tests to assert the
// documented prefix separation between lock classes.
func lockClassPrefix(class string) string {
	return strings.TrimSpace(class)
}
