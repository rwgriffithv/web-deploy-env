// Package maintenance owns the background garbage collection of expired
// media, uploads, grants, and temporary files.
package maintenance

import (
	"context"
	"log/slog"
	"path/filepath"
	"time"

	"github.com/rwgriffithv/web-deploy-env/media-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/singleflight"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/storage"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/store"
)

type GcResult struct {
	PurgedAssets       int   `json:"purgedAssets"`
	PurgedBlobs        int   `json:"purgedBlobs"`
	RemovedFiles       int   `json:"removedFiles"`
	FailedFiles        int   `json:"failedFiles"`
	RemovedOrphanFiles int   `json:"removedOrphanFiles"`
	RemovedGrants      int64 `json:"removedGrants"`
	RemovedUploads     int   `json:"removedUploads"`
	RemovedTmp         int   `json:"removedTmp"`
}

type Deps struct {
	DB                    *store.Store
	Storage               *storage.FileStorage
	Settings              *settings.Store
	Flight                *singleflight.Flight
	CleanUpExpiredUploads func() (int, error)
	// RemoveFile overrides Storage.Remove when set. It exists so tests can
	// inject unlink failures without weakening the production path.
	RemoveFile func(path string) error
}

func (d Deps) removeFile(path string) error {
	if d.RemoveFile != nil {
		return d.RemoveFile(path)
	}
	return d.Storage.Remove(path)
}

func removeStoredFile(deps Deps, path string, files, failed *int) {
	if !deps.Storage.Exists(path) {
		return
	}
	if err := deps.removeFile(path); err != nil {
		*failed++
		return
	}
	*files++
}

func purgeBlob(deps Deps, blob store.BlobRow) (files int, failed int, purged bool, err error) {
	variants, err := deps.DB.ListVariants(blob.ID)
	if err != nil {
		return 0, 0, false, err
	}
	removed, err := deps.DB.DeleteBlobIfOrphaned(blob.ID)
	if err != nil || !removed {
		return 0, 0, false, err
	}
	for _, variant := range variants {
		if path, pathErr := deps.Storage.VariantPath(blob.ID, variant.Variant, variant.Format); pathErr == nil {
			removeStoredFile(deps, path, &files, &failed)
		}
	}
	if path, pathErr := deps.Storage.OriginalPath(blob.ID, blob.Ext); pathErr == nil {
		removeStoredFile(deps, path, &files, &failed)
	}
	return files, failed, true, nil
}

// blobHashFromPath extracts the hash from either layout:
// originals/aa/bb/<hash>.<ext> or derivatives/aa/bb/<hash>/<variant>.<format>.
func blobHashFromPath(path string) (string, bool) {
	base := filepath.Base(path)
	if len(base) >= 64 && storage.IsValidHash(base[:64]) {
		return base[:64], true
	}
	dir := filepath.Base(filepath.Dir(path))
	if storage.IsValidHash(dir) {
		return dir, true
	}
	return "", false
}

// reconcileOrphanFiles removes content-addressed files whose blob row no
// longer exists and whose mtime is older than the grace window. The age check
// protects the short window in Ingest between writing the original and
// inserting the blob row. This is the retry path for unlink failures after the
// row is gone.
func reconcileOrphanFiles(deps Deps, grace time.Duration) (removed int, failed int, err error) {
	files, err := deps.Storage.StoredFiles()
	if err != nil {
		return 0, 0, err
	}
	cutoff := time.Now().Add(-grace)
	for _, file := range files {
		if file.ModTime.After(cutoff) {
			continue
		}
		hash, ok := blobHashFromPath(file.Path)
		if !ok {
			continue
		}
		blob, err := deps.DB.GetBlob(hash)
		if err != nil {
			return removed, failed, err
		}
		if blob != nil {
			continue
		}
		if err := deps.removeFile(file.Path); err != nil {
			failed++
			continue
		}
		removed++
	}
	return removed, failed, nil
}

func RunGC(deps Deps) (GcResult, error) {
	retention := deps.Settings.Get("deleted_retention_days")
	deleted, err := deps.DB.ListDeletedMediaOlderThan(retention)
	if err != nil {
		return GcResult{}, err
	}
	result := GcResult{}
	for _, asset := range deleted {
		removed, err := deps.DB.DeleteAsset(asset.ID)
		if err != nil {
			return GcResult{}, err
		}
		if !removed {
			continue
		}
		result.PurgedAssets++
		blob, err := deps.DB.GetBlob(asset.BlobID)
		if err != nil {
			return GcResult{}, err
		}
		if blob == nil {
			continue
		}
		files, failed, purged, err := purgeBlob(deps, *blob)
		if err != nil {
			return GcResult{}, err
		}
		result.RemovedFiles += files
		result.FailedFiles += failed
		if purged {
			result.PurgedBlobs++
		}
	}

	// Clean up blobs orphaned by a failed upload between the blob insert and
	// the asset insert. The age filter avoids racing an in-flight upload.
	orphans, err := deps.DB.ListOrphanedBlobsOlderThan(retention)
	if err != nil {
		return GcResult{}, err
	}
	for _, blob := range orphans {
		files, failed, purged, err := purgeBlob(deps, blob)
		if err != nil {
			return GcResult{}, err
		}
		result.RemovedFiles += files
		result.FailedFiles += failed
		if purged {
			result.PurgedBlobs++
		}
	}

	// Retry filesystem leftovers after the blob row is gone, and reclaim files
	// from older inconsistencies. The grace window keeps in-flight uploads
	// safe even when deleted_retention_days is 0.
	grace := time.Duration(deps.Settings.Get("orphan_file_grace_hours")) * time.Hour
	orphanFiles, failedFiles, err := reconcileOrphanFiles(deps, grace)
	if err != nil {
		return GcResult{}, err
	}
	result.RemovedOrphanFiles += orphanFiles
	result.FailedFiles += failedFiles

	grants, err := deps.DB.CleanupUploadGrants(7)
	if err != nil {
		return GcResult{}, err
	}
	uploads := 0
	if deps.CleanUpExpiredUploads != nil {
		uploads, err = deps.CleanUpExpiredUploads()
		if err != nil {
			return GcResult{}, err
		}
	}
	tmp, err := deps.Storage.RemoveStaleTempFiles(24 * time.Hour)
	if err != nil {
		return GcResult{}, err
	}
	result.RemovedGrants = grants
	result.RemovedUploads = uploads
	result.RemovedTmp = tmp
	return result, nil
}

const startupDelay = time.Minute

// Start runs GC once shortly after boot and then on the configured interval
// (0 disables it). It returns a stop function.
func Start(ctx context.Context, deps Deps, logger *slog.Logger) func() {
	ctx, cancel := context.WithCancel(ctx)
	go func() {
		timer := time.NewTimer(startupDelay)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
			}
			hours := deps.Settings.Get("gc_interval_hours")
			if hours <= 0 {
				return
			}
			result, err := singleflight.Run(deps.Flight, func() (GcResult, error) { return RunGC(deps) })
			if err != nil {
				logger.Warn("maintenance gc skipped", "err", err)
			} else {
				logger.Info("maintenance gc complete",
					"purgedAssets", result.PurgedAssets,
					"purgedBlobs", result.PurgedBlobs,
					"removedFiles", result.RemovedFiles,
					"failedFiles", result.FailedFiles,
					"removedOrphanFiles", result.RemovedOrphanFiles,
					"removedGrants", result.RemovedGrants,
					"removedUploads", result.RemovedUploads,
					"removedTmp", result.RemovedTmp,
				)
			}
			timer.Reset(time.Duration(hours) * time.Hour)
		}
	}()
	return cancel
}
