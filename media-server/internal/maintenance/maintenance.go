// Package maintenance owns the background garbage collection of expired
// media, uploads, grants, and temporary files.
package maintenance

import (
	"context"
	"log/slog"
	"time"

	"github.com/rwgriffithv/web-deploy-env/media-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/singleflight"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/storage"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/store"
)

type GcResult struct {
	PurgedAssets   int   `json:"purgedAssets"`
	PurgedBlobs    int   `json:"purgedBlobs"`
	RemovedFiles   int   `json:"removedFiles"`
	RemovedGrants  int64 `json:"removedGrants"`
	RemovedUploads int   `json:"removedUploads"`
	RemovedTmp     int   `json:"removedTmp"`
}

type Deps struct {
	DB                    *store.Store
	Storage               *storage.FileStorage
	Settings              *settings.Store
	Flight                *singleflight.Flight
	CleanUpExpiredUploads func() (int, error)
}

func purgeBlob(deps Deps, blob store.BlobRow) (files int, purged bool, err error) {
	variants, err := deps.DB.ListVariants(blob.ID)
	if err != nil {
		return 0, false, err
	}
	removed, err := deps.DB.DeleteBlobIfOrphaned(blob.ID)
	if err != nil || !removed {
		return 0, false, err
	}
	for _, variant := range variants {
		if path, pathErr := deps.Storage.VariantPath(blob.ID, variant.Variant, variant.Format); pathErr == nil {
			if deps.Storage.Exists(path) {
				_ = deps.Storage.Remove(path)
				files++
			}
		}
	}
	if path, pathErr := deps.Storage.OriginalPath(blob.ID, blob.Ext); pathErr == nil {
		if deps.Storage.Exists(path) {
			_ = deps.Storage.Remove(path)
			files++
		}
	}
	return files, true, nil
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
		files, purged, err := purgeBlob(deps, *blob)
		if err != nil {
			return GcResult{}, err
		}
		result.RemovedFiles += files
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
		files, purged, err := purgeBlob(deps, blob)
		if err != nil {
			return GcResult{}, err
		}
		result.RemovedFiles += files
		if purged {
			result.PurgedBlobs++
		}
	}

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
