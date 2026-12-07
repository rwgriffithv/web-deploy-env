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
	PurgedMedia    int   `json:"purgedMedia"`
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

func RunGC(deps Deps) (GcResult, error) {
	deleted, err := deps.DB.ListDeletedMediaOlderThan(deps.Settings.Get("deleted_retention_days"))
	if err != nil {
		return GcResult{}, err
	}
	removedFiles := 0
	for _, media := range deleted {
		variants, err := deps.DB.DeleteVariants(media.ID)
		if err != nil {
			return GcResult{}, err
		}
		for _, variant := range variants {
			if path, err := deps.Storage.VariantPath(media.ID, variant.Variant, variant.Format); err == nil {
				_ = deps.Storage.Remove(path)
				removedFiles++
			}
		}
		if path, err := deps.Storage.OriginalPath(media.ID, media.Ext); err == nil {
			_ = deps.Storage.Remove(path)
			removedFiles++
		}
		if err := deps.DB.DeleteMedia(media.ID); err != nil {
			return GcResult{}, err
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
	return GcResult{
		PurgedMedia:    len(deleted),
		RemovedFiles:   removedFiles,
		RemovedGrants:  grants,
		RemovedUploads: uploads,
		RemovedTmp:     tmp,
	}, nil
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
					"purgedMedia", result.PurgedMedia,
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
