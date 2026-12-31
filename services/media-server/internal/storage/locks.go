package storage

import (
	"hash/fnv"
	"sync"
)

// HashLocks serializes lifecycle operations for one content hash. Ingest,
// purge, the deletion worker, and variant generation take the same lock so a
// hash can never be written and reclaimed at the same time.
type HashLocks struct {
	shards [64]sync.Mutex
}

func NewHashLocks() *HashLocks { return &HashLocks{} }

func (l *HashLocks) shard(hash string) *sync.Mutex {
	digest := fnv.New32a()
	_, _ = digest.Write([]byte(hash))
	return &l.shards[digest.Sum32()%uint32(len(l.shards))]
}

// Lock blocks until the hash is exclusively held and returns its unlock.
func (l *HashLocks) Lock(hash string) func() {
	mu := l.shard(hash)
	mu.Lock()
	return mu.Unlock
}
