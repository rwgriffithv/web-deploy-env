package maintenance

import (
	"context"
	"path/filepath"
	"strings"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/derivatives"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/storage"
)

func storedRelativeParts(baseDir, fullPath string) ([]string, bool) {
	rel, err := filepath.Rel(baseDir, fullPath)
	if err != nil || filepath.IsAbs(rel) {
		return nil, false
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return nil, false
		}
	}
	return parts, true
}

func canonicalDerivativeHash(baseDir, fullPath string) (string, bool) {
	parts, ok := storedRelativeParts(baseDir, fullPath)
	if !ok || len(parts) != 5 || parts[0] != "derivatives" {
		return "", false
	}
	hash := parts[3]
	if !storage.IsValidHash(hash) || parts[1] != hash[:2] || parts[2] != hash[2:4] {
		return "", false
	}
	return hash, true
}

func validStoredExtension(ext string) bool {
	if len(ext) < 1 || len(ext) > 16 {
		return false
	}
	for _, char := range ext {
		if (char < 'a' || char > 'z') && (char < '0' || char > '9') {
			return false
		}
	}
	return true
}

func canonicalOriginalIdentity(baseDir, fullPath string) (hash, ext string, ok bool) {
	parts, ok := storedRelativeParts(baseDir, fullPath)
	if !ok || len(parts) != 4 || parts[0] != "originals" {
		return "", "", false
	}
	base := parts[3]
	if len(base) < 66 || base[64] != '.' {
		return "", "", false
	}
	hash = base[:64]
	ext = base[65:]
	if !storage.IsValidHash(hash) || parts[1] != hash[:2] || parts[2] != hash[2:4] ||
		!validStoredExtension(ext) {
		return "", "", false
	}
	return hash, ext, true
}

// ReconcileFiles is the repair sweep for filesystem leftovers: originals with
// no matching blob row older than the upload grace, and derivative files not
// owned by a ready row in the canonical storage layout. It is the only full
// walk and is safe to run less often than GC.
func ReconcileFiles(ctx context.Context, deps Deps) (removed int, failed int, err error) {
	grace := hours(deps.Settings.Get("orphan_grace_hours"))
	cutoff := time.Now().Add(-grace)
	baseDir := deps.Storage.BaseDir()
	walkErr := deps.Storage.WalkStoredFiles(ctx, func(file storage.StoredFile) error {
		if file.Derivative {
			hash, pathOK := canonicalDerivativeHash(baseDir, file.Path)
			if !pathOK {
				if removeErr := deps.removeAndSync(file.Path); removeErr != nil {
					failed++
				} else {
					removed++
				}
				return nil
			}
			parsed, parsedOK := derivatives.ParseDerivativeFile(filepath.Base(file.Path))
			if !parsedOK {
				if removeErr := deps.removeAndSync(file.Path); removeErr != nil {
					failed++
				} else {
					removed++
				}
				return nil
			}
			unlock := deps.Locks.Lock(hash)
			blob, lookupErr := deps.DB.GetBlob(ctx, hash)
			if lookupErr != nil {
				failed++
				unlock()
				return lookupErr
			}
			owned := false
			if blob != nil {
				row, rowErr := deps.DB.GetDerivative(ctx, hash, parsed.Variant, parsed.Format)
				if rowErr != nil {
					failed++
					unlock()
					return rowErr
				}
				if row != nil && row.Status == "ready" && row.Role == string(parsed.Role) {
					owned = true
				}
			}
			if owned {
				unlock()
				return nil
			}
			removeErr := deps.removeAndSync(file.Path)
			unlock()
			if removeErr != nil {
				failed++
				return nil
			}
			removed++
			return nil
		}
		if file.ModTime.After(cutoff) {
			return nil
		}
		hash, ext, pathOK := canonicalOriginalIdentity(baseDir, file.Path)
		if !pathOK {
			if removeErr := deps.removeAndSync(file.Path); removeErr != nil {
				failed++
			} else {
				removed++
			}
			return nil
		}
		unlock := deps.Locks.Lock(hash)
		defer unlock()
		blob, lookupErr := deps.DB.GetBlob(ctx, hash)
		if lookupErr != nil {
			failed++
			return lookupErr
		}
		if blob != nil && blob.Ext == ext {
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

// DiagnoseMissingDerivatives marks ready derivative rows whose output file is
// absent as failed. A later read can regenerate images; video/audio rows wait
// for the approved identical-byte re-upload reset path. It never deletes blob
// metadata.
func DiagnoseMissingDerivatives(ctx context.Context, deps Deps) (int, error) {
	rows, err := deps.DB.ListReadyDerivatives(ctx)
	if err != nil {
		return 0, err
	}
	missing := 0
	for _, row := range rows {
		path, err := deps.Storage.DerivativePath(row.BlobID, row.Variant, row.Format)
		if err != nil {
			continue
		}
		if deps.Storage.Exists(path) {
			continue
		}
		unlock := deps.Locks.Lock(row.BlobID)
		if deps.Storage.Exists(path) {
			unlock()
			continue
		}
		marked, markErr := deps.DB.MarkDerivativeMissing(ctx, row.ID)
		unlock()
		if markErr != nil {
			return missing, markErr
		}
		if marked {
			missing++
			if deps.Logger != nil {
				deps.Logger.Warn("ready derivative is missing its file; marked failed",
					"blobId", row.BlobID, "variant", row.Variant, "format", row.Format, "path", path)
			}
		}
	}
	return missing, nil
}
