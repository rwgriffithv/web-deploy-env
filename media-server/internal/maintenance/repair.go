package maintenance

import (
	"context"
	"time"

	"github.com/rwgriffithv/web-deploy-env/media-server/internal/storage"
)

// ReconcileFiles is the repair sweep for filesystem leftovers: content-
// addressed files with no blob row that are older than the upload grace. It is
// the only full walk and is safe to run less often than GC.
func ReconcileFiles(ctx context.Context, deps Deps) (removed int, failed int, err error) {
	grace := hours(deps.Settings.Get("orphan_grace_hours"))
	cutoff := time.Now().Add(-grace)
	walkErr := deps.Storage.WalkStoredFiles(ctx, func(file storage.StoredFile) error {
		if file.ModTime.After(cutoff) {
			return nil
		}
		hash, ok := blobHashFromPath(file.Path)
		if !ok {
			return nil
		}
		unlock := deps.Locks.Lock(hash)
		defer unlock()
		blob, lookupErr := deps.DB.GetBlob(ctx, hash)
		if lookupErr != nil {
			failed++
			return lookupErr
		}
		if blob != nil {
			return nil
		}
		if removeErr := deps.removeAndSync(file.Path); removeErr != nil {
			failed++
			return nil
		}
		removed++
		return nil
	})
	if walkErr != nil {
		return removed, failed, walkErr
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
		path, err := deps.Storage.OriginalPath(asset.BlobID, asset.Ext)
		if err != nil {
			continue
		}
		if deps.Storage.Exists(path) {
			continue
		}
		missing++
		if deps.Logger != nil {
			deps.Logger.Warn("live asset is missing its original file",
				"assetId", asset.ID, "blobId", asset.BlobID, "path", path)
		}
	}
	return missing, nil
}
