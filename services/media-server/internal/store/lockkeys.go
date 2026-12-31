package store

import (
	"hash/fnv"
	"strings"
)

// Advisory-lock key table (single owner for every media-service lock key):
//
// | Class prefix      | Scope                         | Key derivation                         |
// | ----------------- | ----------------------------- | -------------------------------------- |
// | startup           | schema + first-boot seed gate | fixed FNV-1a 64("startup")             |
// | gc-leader         | periodic/manual GC leader     | fixed FNV-1a 64("gc-leader")           |
// | cleanup-gate      | backup-hold vs unlink batches | fixed FNV-1a 64("cleanup-gate")        |
// | upload            | per-upload advisory lock      | FNV-1a 64("upload:" + upload_id)       |
// | content           | per-content SHA-256 lifecycle | FNV-1a 64("content:" + sha256)         |
// | upload-admission  | global/subject admission gate | FNV-1a 64("upload-admission:" + scope) |
// | maintenance-status| maintenance status transition | FNV-1a 64("maintenance-status")        |
//
// Fixed keys are reserved for singleton class locks and use namespaced 64-bit
// FNV-1a hashes for per-object locks. Hash collisions are treated only as
// benign false contention, never as correctness failures.
//
// Global row-lock order (every store transaction that touches more than one
// row class must follow this order; a path that cannot follow it must not hold
// two row classes at once):
//
//	settings version row (settings_version id=1)
//	-> limiter rows sorted by (scope, key)
//	-> domain aggregate rows (global upload cap -> subject cap)
//	-> per-object rows sorted by primary key
//
// Row-lock transactions set SET LOCAL lock_timeout='5s' and
// statement_timeout='15s' (startup DDL 60s, GC batches 30s). Advisory locks
// are acquired through the bounded lock reserve, never the query pool.
const (
	lockPrefixStartup          = "startup"
	lockPrefixGCLeader         = "gc-leader"
	lockPrefixCleanupGate      = "cleanup-gate"
	lockPrefixUpload           = "upload"
	lockPrefixContent          = "content"
	lockPrefixUploadAdmission  = "upload-admission"
	lockPrefixMaintenanceState = "maintenance-status"
)

// Fixed class lock keys.
var (
	StartupLockKey           = FixedLockKey(lockPrefixStartup)
	GCLeaderLockKey          = FixedLockKey(lockPrefixGCLeader)
	CleanupGateLockKey       = FixedLockKey(lockPrefixCleanupGate)
	MaintenanceStatusLockKey = FixedLockKey(lockPrefixMaintenanceState)
)

// FixedLockKey derives the stable 64-bit advisory key for a fixed class.
func FixedLockKey(name string) int64 {
	return hash64(name)
}

// UploadLockKey returns the per-upload advisory lock key.
func UploadLockKey(uploadID string) int64 {
	return ObjectLockKey(lockPrefixUpload, uploadID)
}

// ContentLockKey returns the per-content-hash advisory lock key.
func ContentLockKey(hash string) int64 {
	return ObjectLockKey(lockPrefixContent, strings.ToLower(hash))
}

// UploadAdmissionLockKey returns the admission ordering lock key for a scope
// ("global" or "subject:<principal>").
func UploadAdmissionLockKey(scope string) int64 {
	return ObjectLockKey(lockPrefixUploadAdmission, scope)
}

// ObjectLockKey derives a namespaced 64-bit lock key.
func ObjectLockKey(class, object string) int64 {
	return hash64(class + ":" + object)
}

func hash64(value string) int64 {
	digest := fnv.New64a()
	_, _ = digest.Write([]byte(value))
	return int64(digest.Sum64())
}
