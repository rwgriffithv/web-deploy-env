package maintenance

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/storage"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/store"
)

// protectedDurablePaths returns every durable path referenced by current DB
// metadata plus live pending publication intents and queued deletion intents.
func protectedDurablePaths(ctx context.Context, deps Deps) (map[string]bool, error) {
	protected := map[string]bool{}
	blobs, err := deps.DB.ListAllBlobs(ctx)
	if err != nil {
		return nil, err
	}
	for _, blob := range blobs {
		if blob.OriginalPath != "" {
			protected[blob.OriginalPath] = true
		}
	}
	derivativePaths, err := deps.DB.ListDerivativeReferencePaths(ctx)
	if err != nil {
		return nil, err
	}
	for path := range derivativePaths {
		protected[path] = true
	}
	publishing, err := deps.DB.ListProtectedPublicationPaths(ctx, 60*time.Second)
	if err != nil {
		return nil, err
	}
	for path := range publishing {
		protected[path] = true
	}
	deleting, err := deps.DB.ListFileDeletionPaths(ctx)
	if err != nil {
		return nil, err
	}
	for path := range deleting {
		protected[path] = true
	}
	return protected, nil
}

func hasActiveHold(ctx context.Context, deps Deps) bool {
	count, err := deps.DB.CountActiveBackupHolds(ctx)
	return err != nil || count > 0
}

func runTokenLive(ctx context.Context, deps Deps, runToken string) bool {
	if runToken == "" {
		return true
	}
	var ok bool
	err := deps.DB.DB().QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM maintenance_status
		 WHERE id = 1 AND claim_token = $1
		   AND lease_expires_at > clock_timestamp())`, runToken,
	).Scan(&ok)
	return err == nil && ok
}

// ReconcileFiles removes unreferenced token-named durable files after the DB
// orphan grace under the cleanup gate in bounded batches. Protected paths are
// every DB-referenced original/derivative/staged path, pending publications,
// queued deletions, and any unexpired backup hold aborts deletion.
func ReconcileFiles(ctx context.Context, deps Deps, runToken string) (removed int, failed int, err error) {
	protected, err := protectedDurablePaths(ctx, deps)
	if err != nil {
		return 0, 0, err
	}
	now, err := deps.DB.Now(ctx)
	if err != nil {
		return 0, 0, err
	}
	grace := hours(deps.Settings.Get("orphan_grace_hours"))
	if grace <= 0 {
		grace = 24 * time.Hour
	}
	cutoff := now.Add(-grace)
	candidates := []string{}
	walkErr := deps.Storage.WalkStoredFiles(ctx, func(file storage.StoredFile) error {
		if protected[file.RelPath] {
			return nil
		}
		if file.ModTime.After(cutoff) {
			return nil
		}
		candidates = append(candidates, file.RelPath)
		return nil
	})
	if walkErr != nil {
		return 0, 0, walkErr
	}
	return removeBatches(ctx, deps, candidates, runToken, func() (int, int) { return removed, failed })
}

func removeBatches(
	ctx context.Context,
	deps Deps,
	candidates []string,
	runToken string,
	current func() (int, int),
) (int, int, error) {
	removed, failed := current()
	var errs []error
	for start := 0; start < len(candidates); start += 100 {
		if ctx.Err() != nil {
			errs = append(errs, ctx.Err())
			break
		}
		gateCtx, gateCancel := context.WithTimeout(ctx, gateWait)
		gate, gateErr := deps.DB.Locks().AcquireShared(
			gateCtx, store.LockClassMaintenance, store.CleanupGateLockKey, gateWait,
		)
		gateCancel()
		if gateErr != nil {
			errs = append(errs, gateErr)
			break
		}
		batch := candidates[start:min(start+100, len(candidates))]
		batchCtx, batchCancel := context.WithTimeout(ctx, 30*time.Second)
		stop := false
		for _, rel := range batch {
			if batchCtx.Err() != nil {
				errs = append(errs, batchCtx.Err())
				stop = true
				break
			}
			if !runTokenLive(batchCtx, deps, runToken) {
				errs = append(errs, store.ErrMaintenanceClaimLost)
				stop = true
				break
			}
			if hasActiveHold(batchCtx, deps) {
				stop = true
				break
			}
			protected, protectErr := deps.DB.DurablePathProtected(batchCtx, rel)
			if protectErr != nil {
				failed++
				errs = append(errs, protectErr)
				continue
			}
			if protected {
				continue
			}
			absolute, pathErr := deps.Storage.AbsDataPath(rel)
			if pathErr == nil {
				pathErr = deps.removeAndSync(absolute)
			}
			if pathErr != nil {
				failed++
				continue
			}
			removed++
		}
		batchCancel()
		_ = gate.Release()
		if stop {
			break
		}
	}
	return removed, failed, errors.Join(errs...)
}

// SweepTemp removes old uncommitted scratch entries under the cleanup gate.
// Protected: committed upload chunk files, terminal-session retention paths,
// live upload session directories, and anything inside pending publications.
func SweepTemp(ctx context.Context, deps Deps, runToken string) (removed int, failed int, err error) {
	now, err := deps.DB.Now(ctx)
	if err != nil {
		return 0, 0, err
	}
	cutoff := now.Add(-scratchGrace)
	chunkFiles, err := deps.DB.ListUploadChunkFileNames(ctx)
	if err != nil {
		return 0, 0, err
	}
	protectedPrefixes := map[string]bool{}
	for _, file := range chunkFiles {
		protectedPrefixes[file] = true
	}
	live, err := deps.DB.ListLiveUploadSessions(ctx)
	if err != nil {
		return 0, 0, err
	}
	for _, session := range live {
		protectedPrefixes[filepath.ToSlash(filepath.Join("uploads", session.UploadID))+"/"] = true
	}
	candidates := []string{}
	walkErr := deps.Storage.WalkScratchFiles(ctx, func(relPath, fullPath string, modTime time.Time, isDir bool) error {
		slash := filepath.ToSlash(relPath)
		if protectedPrefixes[slash] {
			return nil
		}
		for prefix := range protectedPrefixes {
			if strings.HasSuffix(prefix, "/") && strings.HasPrefix(slash, prefix) {
				return nil
			}
		}
		if isDir {
			return nil
		}
		if modTime.After(cutoff) {
			return nil
		}
		candidates = append(candidates, slash)
		return nil
	})
	if walkErr != nil {
		return 0, 0, walkErr
	}
	// Scratch paths remove relative to tmp root.
	for start := 0; start < len(candidates); start += 100 {
		if ctx.Err() != nil {
			return removed, failed, ctx.Err()
		}
		gateCtx, gateCancel := context.WithTimeout(ctx, gateWait)
		gate, gateErr := deps.DB.Locks().AcquireShared(
			gateCtx, store.LockClassMaintenance, store.CleanupGateLockKey, gateWait,
		)
		gateCancel()
		if gateErr != nil {
			return removed, failed, gateErr
		}
		batch := candidates[start:min(start+100, len(candidates))]
		batchCtx, batchCancel := context.WithTimeout(ctx, 30*time.Second)
		stop := false
		for _, rel := range batch {
			if batchCtx.Err() != nil {
				batchCancel()
				_ = gate.Release()
				return removed, failed, batchCtx.Err()
			}
			if !runTokenLive(batchCtx, deps, runToken) {
				batchCancel()
				_ = gate.Release()
				return removed, failed, store.ErrMaintenanceClaimLost
			}
			if hasActiveHold(batchCtx, deps) {
				stop = true
				break
			}
			protected, protectErr := deps.DB.ScratchPathProtected(batchCtx, rel)
			if protectErr != nil {
				failed++
				continue
			}
			if protected {
				continue
			}
			absolute, pathErr := deps.Storage.AbsTmpPath(rel)
			if pathErr == nil {
				pathErr = deps.removeAndSync(absolute)
			}
			if pathErr != nil {
				failed++
				continue
			}
			removed++
		}
		batchCancel()
		_ = gate.Release()
		if stop {
			break
		}
	}
	return removed, failed, nil
}

// DiagnoseMissingFiles reports live assets whose original file is absent. It
// never deletes metadata: a transient mount failure must not destroy data.
func DiagnoseMissingFiles(ctx context.Context, deps Deps) (int, error) {
	assets, err := deps.DB.ListReferencedAssets(ctx)
	if err != nil {
		return 0, err
	}
	missing := 0
	for _, asset := range assets {
		blob, blobErr := deps.DB.GetBlob(ctx, asset.BlobID)
		if blobErr != nil {
			return missing, blobErr
		}
		if blob == nil {
			missing++
			continue
		}
		absolute, pathErr := deps.Storage.AbsDataPath(blob.OriginalPath)
		if pathErr != nil || !deps.Storage.Exists(absolute) {
			missing++
			if deps.Logger != nil {
				deps.Logger.Warn("live asset is missing its original file",
					"assetId", asset.ID, "blobId", asset.BlobID, "path", blob.OriginalPath)
			}
		}
	}
	return missing, nil
}

// DiagnoseMissingDerivatives marks ready derivative rows whose published file
// is absent as failed. Reconcile never deletes metadata.
func DiagnoseMissingDerivatives(ctx context.Context, deps Deps) (int, error) {
	rows, err := deps.DB.ListReadyDerivatives(ctx)
	if err != nil {
		return 0, err
	}
	missing := 0
	for _, row := range rows {
		if row.PublishedPath == nil || *row.PublishedPath == "" {
			marked, markErr := deps.DB.MarkDerivativeMissing(ctx, row.ID)
			if markErr != nil {
				return missing, markErr
			}
			if marked {
				missing++
			}
			continue
		}
		absolute, pathErr := deps.Storage.AbsDataPath(*row.PublishedPath)
		if pathErr == nil && deps.Storage.Exists(absolute) {
			continue
		}
		marked, markErr := deps.DB.MarkDerivativeMissing(ctx, row.ID)
		if markErr != nil {
			return missing, markErr
		}
		if marked {
			missing++
			if deps.Logger != nil {
				deps.Logger.Warn("ready derivative is missing its file; marked failed",
					"blobId", row.BlobID, "variant", row.Variant, "format", row.Format,
					"path", *row.PublishedPath)
			}
		}
	}
	// Ready rows missing published_path are also fail-closed findings.
	stale, err := deps.DB.ListMissingReadyDerivatives(ctx)
	if err != nil {
		return missing, err
	}
	for _, row := range stale {
		marked, markErr := deps.DB.MarkDerivativeMissing(ctx, row.ID)
		if markErr != nil {
			return missing, markErr
		}
		if marked {
			missing++
		}
	}
	return missing, nil
}

var _ = os.ErrNotExist
