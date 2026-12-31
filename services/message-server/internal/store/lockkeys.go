package store

import (
	"hash/fnv"
	"strings"
)

// Advisory-lock key table (single owner for every message-service lock key):
//
// | Class prefix | Scope                         | Key derivation                         |
// | ------------ | ----------------------------- | -------------------------------------- |
// | startup      | schema + first-boot seed gate | fixed FNV-1a 64("startup")             |
// | gc-leader    | periodic/manual GC leader     | fixed FNV-1a 64("gc-leader")           |
// | admin        | per-object admin locks        | FNV-1a 64("admin:" + object_id)        |
//
// Fixed keys are reserved for singleton class locks; per-object locks use
// namespaced 64-bit FNV-1a hashes. Collisions are benign false contention.
//
// Global row-lock order (every store transaction touching more than one row
// class must follow this order; a path that cannot follow it must not hold two
// row classes at once):
//
//	settings version row (settings_version id=1)
//	-> limiter rows sorted by (scope, bucket_key)
//	-> domain aggregate rows (global send cap -> subject cap)
//	-> per-object rows sorted by primary key
//
// Row-lock transactions set SET LOCAL lock_timeout='5s' and
// statement_timeout='15s' (startup DDL 60s, GC batches 30s). Long-lived session
// advisory locks use the bounded lock reserve (2 maintenance/GC/startup slots
// + up to 6 request slots), never the query pool, and validate on acquire that
// the backend holds no advisory locks.
const (
	lockPrefixStartup  = "startup"
	lockPrefixGCLeader = "gc-leader"
	lockPrefixAdmin    = "admin"
)

var (
	// StartupLockKey serializes schema DDL and first-boot seeds across replicas.
	StartupLockKey = FixedLockKey(lockPrefixStartup)
	// GCLeaderLockKey serializes periodic and manual GC leaders across replicas.
	GCLeaderLockKey = FixedLockKey(lockPrefixGCLeader)
)

// FixedLockKey derives a stable 64-bit advisory key for a fixed class.
func FixedLockKey(name string) int64 { return hash64(name) }

// ObjectLockKey derives a namespaced 64-bit advisory key for per-object locks.
func ObjectLockKey(class, object string) int64 { return hash64(class + ":" + object) }

// AdminLockKey returns the per-object admin lock key.
func AdminLockKey(object string) int64 {
	return ObjectLockKey(lockPrefixAdmin, strings.TrimSpace(object))
}

func hash64(value string) int64 {
	digest := fnv.New64a()
	_, _ = digest.Write([]byte(value))
	return int64(digest.Sum64())
}
