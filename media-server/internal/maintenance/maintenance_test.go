package maintenance

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rwgriffithv/web-deploy-env/media-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/singleflight"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/storage"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/store"
)

const hash = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"

func newDeps(t *testing.T) Deps {
	t.Helper()
	dir := t.TempDir()
	fileStorage := storage.New(filepath.Join(dir, "media"))
	if err := fileStorage.Init(); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(filepath.Join(dir, "media.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	policy, err := settings.New(db, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return Deps{DB: db, Storage: fileStorage, Settings: policy, Flight: &singleflight.Flight{}}
}

func writeStoredFile(t *testing.T, deps Deps, path string, modTime time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, modTime, modTime); err != nil {
		t.Fatal(err)
	}
}

func TestReconcilesOrphanFilesAfterGrace(t *testing.T) {
	deps := newDeps(t)
	original, err := deps.Storage.OriginalPath(hash, "png")
	if err != nil {
		t.Fatal(err)
	}
	variant, err := deps.Storage.VariantPath(hash, "lg", "webp")
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	writeStoredFile(t, deps, original, old)
	writeStoredFile(t, deps, variant, old)

	result, err := RunGC(deps)
	if err != nil {
		t.Fatal(err)
	}
	if result.RemovedOrphanFiles != 2 || result.FailedFiles != 0 {
		t.Fatalf("result = %+v", result)
	}
	if deps.Storage.Exists(original) || deps.Storage.Exists(variant) {
		t.Fatal("orphan files past the grace window must be removed")
	}
}

func TestKeepsLiveBlobAndFreshOrphanFiles(t *testing.T) {
	deps := newDeps(t)
	if _, err := deps.DB.InsertBlob(store.NewBlob{
		ID: hash, Mime: "image/png", Ext: "png", Size: 1, Kind: store.KindImage,
	}); err != nil {
		t.Fatal(err)
	}
	live, err := deps.Storage.OriginalPath(hash, "png")
	if err != nil {
		t.Fatal(err)
	}
	writeStoredFile(t, deps, live, time.Now().Add(-48*time.Hour))

	freshHash := "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"
	fresh, err := deps.Storage.OriginalPath(freshHash, "png")
	if err != nil {
		t.Fatal(err)
	}
	writeStoredFile(t, deps, fresh, time.Now())

	result, err := RunGC(deps)
	if err != nil {
		t.Fatal(err)
	}
	if result.RemovedOrphanFiles != 0 || result.FailedFiles != 0 {
		t.Fatalf("result = %+v", result)
	}
	if !deps.Storage.Exists(live) {
		t.Fatal("files with a live blob row must survive")
	}
	if !deps.Storage.Exists(fresh) {
		t.Fatal("files inside the grace window must survive an in-flight upload")
	}
}

func TestCountsFailedFileRemoval(t *testing.T) {
	deps := newDeps(t)
	if _, err := deps.DB.InsertBlob(store.NewBlob{
		ID: hash, Mime: "image/png", Ext: "png", Size: 1, Kind: store.KindImage,
	}); err != nil {
		t.Fatal(err)
	}
	original, err := deps.Storage.OriginalPath(hash, "png")
	if err != nil {
		t.Fatal(err)
	}
	writeStoredFile(t, deps, original, time.Now())
	if _, err := deps.Settings.Update(map[string]any{"deleted_retention_days": float64(0)}); err != nil {
		t.Fatal(err)
	}
	deps.RemoveFile = func(string) error { return errors.New("permission denied") }

	result, err := RunGC(deps)
	if err != nil {
		t.Fatal(err)
	}
	if result.PurgedBlobs != 1 || result.FailedFiles != 1 || result.RemovedFiles != 0 {
		t.Fatalf("result = %+v", result)
	}
	if !deps.Storage.Exists(original) {
		t.Fatal("the failed unlink must leave the file for reconciliation")
	}

	// A later GC retries and reclaims the leftover once removal succeeds.
	deps.RemoveFile = nil
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(original, old, old); err != nil {
		t.Fatal(err)
	}
	result, err = RunGC(deps)
	if err != nil {
		t.Fatal(err)
	}
	if result.RemovedOrphanFiles != 1 || result.FailedFiles != 0 {
		t.Fatalf("retry result = %+v", result)
	}
	if deps.Storage.Exists(original) {
		t.Fatal("reconciliation must reclaim the leftover file")
	}
}

func TestPurgesSoftDeletedAssetAndOrphanBlob(t *testing.T) {
	deps := newDeps(t)
	if _, err := deps.DB.InsertBlob(store.NewBlob{
		ID: hash, Mime: "image/png", Ext: "png", Size: 1, Kind: store.KindImage,
	}); err != nil {
		t.Fatal(err)
	}
	assetID := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	if _, err := deps.DB.InsertAsset(store.NewAsset{
		ID: assetID, BlobID: hash, OriginalName: "old.png", Visibility: store.VisibilityPublic,
	}); err != nil {
		t.Fatal(err)
	}
	original, err := deps.Storage.OriginalPath(hash, "png")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(original), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(original, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := deps.DB.SoftDelete(assetID); err != nil {
		t.Fatal(err)
	}
	if _, err := deps.Settings.Update(map[string]any{"deleted_retention_days": float64(0)}); err != nil {
		t.Fatal(err)
	}
	result, err := RunGC(deps)
	if err != nil {
		t.Fatal(err)
	}
	if result.PurgedAssets != 1 || result.PurgedBlobs != 1 || result.RemovedFiles != 1 {
		t.Fatalf("result = %+v", result)
	}
	if row, _ := deps.DB.GetMedia(assetID); row != nil {
		t.Fatal("asset should be purged")
	}
	if row, _ := deps.DB.GetBlob(hash); row != nil {
		t.Fatal("blob should be purged")
	}
	if deps.Storage.Exists(original) {
		t.Fatal("file should be removed")
	}
}

func TestKeepsSharedBlobWhenOneAssetExpires(t *testing.T) {
	deps := newDeps(t)
	if _, err := deps.DB.InsertBlob(store.NewBlob{
		ID: hash, Mime: "image/png", Ext: "png", Size: 1, Kind: store.KindImage,
	}); err != nil {
		t.Fatal(err)
	}
	first := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	second := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	for id, visibility := range map[string]store.Visibility{first: store.VisibilityPublic, second: store.VisibilityPrivate} {
		if _, err := deps.DB.InsertAsset(store.NewAsset{
			ID: id, BlobID: hash, OriginalName: "shared.png", Visibility: visibility,
		}); err != nil {
			t.Fatal(err)
		}
	}
	original, err := deps.Storage.OriginalPath(hash, "png")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(original), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(original, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := deps.DB.SoftDelete(first); err != nil {
		t.Fatal(err)
	}
	if _, err := deps.Settings.Update(map[string]any{"deleted_retention_days": float64(0)}); err != nil {
		t.Fatal(err)
	}
	result, err := RunGC(deps)
	if err != nil {
		t.Fatal(err)
	}
	if result.PurgedAssets != 1 || result.PurgedBlobs != 0 || result.RemovedFiles != 0 {
		t.Fatalf("result = %+v", result)
	}
	if row, _ := deps.DB.GetBlob(hash); row == nil {
		t.Fatal("shared blob must survive")
	}
	if row, _ := deps.DB.GetActiveMedia(second); row == nil {
		t.Fatal("remaining asset must stay active")
	}
	if !deps.Storage.Exists(original) {
		t.Fatal("shared bytes must survive")
	}
}

func TestReclaimsOrphanedBlob(t *testing.T) {
	deps := newDeps(t)
	if _, err := deps.DB.InsertBlob(store.NewBlob{
		ID: hash, Mime: "image/png", Ext: "png", Size: 1, Kind: store.KindImage,
	}); err != nil {
		t.Fatal(err)
	}
	original, err := deps.Storage.OriginalPath(hash, "png")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(original), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(original, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := deps.Settings.Update(map[string]any{"deleted_retention_days": float64(0)}); err != nil {
		t.Fatal(err)
	}

	result, err := RunGC(deps)
	if err != nil {
		t.Fatal(err)
	}
	if result.PurgedAssets != 0 || result.PurgedBlobs != 1 || result.RemovedFiles != 1 {
		t.Fatalf("result = %+v", result)
	}
	if row, _ := deps.DB.GetBlob(hash); row != nil {
		t.Fatal("orphaned blob should be purged")
	}
	if deps.Storage.Exists(original) {
		t.Fatal("orphaned bytes should be removed")
	}
}

func TestRunsUploadSweep(t *testing.T) {
	deps := newDeps(t)
	calls := 0
	deps.CleanUpExpiredUploads = func() (int, error) {
		calls++
		return 3, nil
	}
	result, err := RunGC(deps)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 || result.RemovedUploads != 3 {
		t.Fatalf("calls = %d, result = %+v", calls, result)
	}
}

func TestKeepsTusFilesOutOfTempSweep(t *testing.T) {
	deps := newDeps(t)
	tusFile := filepath.Join(deps.Storage.TmpDir(), "tus", "active-upload")
	if err := os.MkdirAll(filepath.Dir(tusFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tusFile, []byte("in progress"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := timeHoursAgo(48)
	if err := os.Chtimes(tusFile, old, old); err != nil {
		t.Fatal(err)
	}
	result, err := RunGC(deps)
	if err != nil {
		t.Fatal(err)
	}
	if result.RemovedTmp != 0 || !deps.Storage.Exists(tusFile) {
		t.Fatalf("result = %+v", result)
	}
}

func TestStartStopsWithContext(t *testing.T) {
	deps := newDeps(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx, cancel := context.WithCancel(context.Background())
	stop := Start(ctx, deps, logger)
	cancel()
	stop()
}

func timeHoursAgo(hours int) (result time.Time) {
	return time.Now().Add(-time.Duration(hours) * time.Hour)
}
