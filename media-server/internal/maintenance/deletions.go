package maintenance

import (
	"context"
	"errors"
	"time"
)

const deletionBatch = 500

var deletionBackoff = []time.Duration{
	time.Minute,
	5 * time.Minute,
	30 * time.Minute,
	2 * time.Hour,
	12 * time.Hour,
	24 * time.Hour,
}

func backoff(attempts int) time.Duration {
	if attempts < 0 {
		attempts = 0
	}
	if attempts >= len(deletionBackoff) {
		return deletionBackoff[len(deletionBackoff)-1]
	}
	return deletionBackoff[attempts]
}

// DrainFileDeletions retries durable unlink intents. The hash lock plus a
// blob-row re-check prevent deleting bytes that a concurrent ingest reused.
func DrainFileDeletions(ctx context.Context, deps Deps) (removed int, failed int, err error) {
	items, err := deps.DB.ListDueFileDeletions(ctx, deletionBatch)
	if err != nil {
		return 0, 0, err
	}
	errs := []error{}
	for _, item := range items {
		unlock := deps.Locks.Lock(item.BlobID)
		blob, lookupErr := deps.DB.GetBlob(ctx, item.BlobID)
		if lookupErr != nil {
			unlock()
			failed++
			errs = append(errs, lookupErr)
			continue
		}
		if blob != nil {
			// The hash was re-ingested after the metadata purge; the active
			// file belongs to the new blob row, so cancel the unlink.
			if completeErr := deps.DB.CompleteFileDeletion(ctx, item.Path); completeErr != nil {
				failed++
				errs = append(errs, completeErr)
			}
			unlock()
			continue
		}
		absolute, pathErr := deps.Storage.AbsPath(item.Path)
		if pathErr == nil {
			pathErr = deps.removeAndSync(absolute)
		}
		if pathErr != nil {
			failed++
			if deps.Logger != nil {
				deps.Logger.Warn("file deletion failed", "path", item.Path, "blobId", item.BlobID, "err", pathErr)
			}
			next := time.Now().Add(backoff(item.Attempts))
			if failErr := deps.DB.FailFileDeletion(ctx, item.Path, pathErr.Error(), next); failErr != nil {
				errs = append(errs, failErr)
			}
			unlock()
			continue
		}
		if completeErr := deps.DB.CompleteFileDeletion(ctx, item.Path); completeErr != nil {
			errs = append(errs, completeErr)
			unlock()
			continue
		}
		removed++
		unlock()
	}
	return removed, failed, errors.Join(errs...)
}
