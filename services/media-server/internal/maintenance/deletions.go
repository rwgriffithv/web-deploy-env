package maintenance

import (
	"context"
	"errors"
	"os"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/store"
)

const (
	deletionBatch = 100
	deletionLease = 60 * time.Second
	gateWait      = 5 * time.Second
	ownerID       = "media-maintenance"
)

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

// drainClaimed handles one bounded batch while holding the shared cleanup gate.
// stop reports that an active backup hold interrupted the batch so the caller
// must not re-claim and spin on the same rows.
func drainClaimed(
	ctx context.Context,
	deps Deps,
	items []store.FileDeletion,
	runToken string,
) (removed int, failed int, stop bool, err error) {
	errs := []error{}
	for index, item := range items {
		if ctx.Err() != nil {
			errs = append(errs, ctx.Err())
			stop = true
			break
		}
		if !runTokenLive(ctx, deps, runToken) {
			errs = append(errs, store.ErrMaintenanceClaimLost)
			stop = true
			break
		}
		if item.ClaimToken == nil || *item.ClaimToken == "" {
			continue
		}
		token := *item.ClaimToken
		eligibility, checkErr := deps.DB.CheckDeletionEligibility(ctx, item.Path, token)
		if checkErr != nil {
			failed++
			errs = append(errs, checkErr)
			continue
		}
		if !eligibility.TokenLive {
			continue
		}
		if eligibility.ActiveHold {
			// Backup hold became active mid-batch: release every remaining
			// claim without unlinking and stop this drain pass.
			for _, remaining := range items[index:] {
				if remaining.ClaimToken != nil && *remaining.ClaimToken != "" {
					_ = deps.DB.ReleaseFileDeletionClaim(ctx, remaining.Path, *remaining.ClaimToken)
				}
			}
			failed++
			stop = true
			break
		}
		if eligibility.ReferenceLive {
			// Unexpected live reference: cancel the deletion intent safely.
			if _, completeErr := deps.DB.CompleteFileDeletion(ctx, item.Path, token); completeErr != nil {
				failed++
				errs = append(errs, completeErr)
			}
			continue
		}
		absolute, pathErr := deps.Storage.AbsPath(item.Path)
		if pathErr == nil {
			if _, statErr := os.Stat(absolute); errors.Is(statErr, os.ErrNotExist) {
				pathErr = nil
			} else {
				pathErr = deps.removeAndSync(absolute)
			}
		}
		if pathErr != nil {
			failed++
			_, _ = deps.DB.FailFileDeletionBackoff(ctx, item.Path, token, pathErr.Error(), backoff(item.Attempts))
			continue
		}
		completed, completeErr := deps.DB.CompleteFileDeletion(ctx, item.Path, token)
		if completeErr != nil {
			failed++
			errs = append(errs, completeErr)
			continue
		}
		if completed {
			removed++
		}
	}
	return removed, failed, stop, errors.Join(errs...)
}

// DrainFileDeletions claims bounded batches, acquires the shared cleanup gate
// for each batch, rechecks token/holds/references immediately before every
// unlink, and completes with token-fenced CAS.
func DrainFileDeletions(ctx context.Context, deps Deps, runToken string) (removed int, failed int, err error) {
	if deps.DB == nil || deps.DB.Locks() == nil {
		return 0, 0, errors.New("cleanup gate lock is unavailable")
	}
	totalRemoved, totalFailed := 0, 0
	errs := []error{}
	for {
		if ctx.Err() != nil {
			errs = append(errs, ctx.Err())
			break
		}
		if !runTokenLive(ctx, deps, runToken) {
			errs = append(errs, store.ErrMaintenanceClaimLost)
			break
		}
		items, claimErr := deps.DB.ClaimFileDeletions(ctx, ownerID, deletionBatch, deletionLease)
		if claimErr != nil {
			errs = append(errs, claimErr)
			break
		}
		if len(items) == 0 {
			break
		}
		gateCtx, gateCancel := context.WithTimeout(ctx, gateWait)
		gate, gateErr := deps.DB.Locks().AcquireShared(
			gateCtx, store.LockClassMaintenance, store.CleanupGateLockKey, gateWait,
		)
		gateCancel()
		if gateErr != nil {
			// Release claims so another pass can retry after the gate frees.
			for _, item := range items {
				if item.ClaimToken != nil {
					_ = deps.DB.ReleaseFileDeletionClaim(ctx, item.Path, *item.ClaimToken)
				}
			}
			errs = append(errs, gateErr)
			break
		}
		// Bound batch work to 30s under the gate.
		batchCtx, batchCancel := context.WithTimeout(ctx, 30*time.Second)
		batchRemoved, batchFailed, stop, batchErr := drainClaimed(batchCtx, deps, items, runToken)
		batchCancel()
		_ = gate.Release()
		totalRemoved += batchRemoved
		totalFailed += batchFailed
		if batchErr != nil {
			errs = append(errs, batchErr)
		}
		if stop || len(items) < deletionBatch {
			break
		}
	}
	return totalRemoved, totalFailed, errors.Join(errs...)
}
