package maintenance

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/store"
)

func insertVideoBlob(t *testing.T, deps Deps, id string) {
	t.Helper()
	width, height := 640, 360
	size := int64(10)
	if _, err := deps.DB.AdmitIngest(context.Background(), store.IngestRequest{
		Blob: store.NewBlob{ID: id, Mime: "video/mp4", Ext: "mp4", Size: 100, Kind: store.KindVideo},
		Asset: store.NewAsset{
			ID: assetID, BlobID: id, OriginalName: "clip.mp4", Visibility: store.VisibilityPublic,
		},
		Transcodes: []store.NewDerivative{
			{Variant: "h264", Format: "mp4", Role: "video", Status: "pending", Mime: "video/mp4"},
		},
		Posters: []store.NewDerivative{{
			Variant: "poster", Format: "jpg", Role: "poster", Status: "ready",
			Mime: "image/jpeg", Width: &width, Height: &height, Size: &size,
		}},
	}); err != nil {
		t.Fatal(err)
	}
}

func TestReconcileKeepsReadyDerivativeAndRemovesUnowned(t *testing.T) {
	deps := newDeps(t)
	insertVideoBlob(t, deps, hash)

	readyPath, err := deps.Storage.DerivativePath(hash, "poster", "jpg")
	if err != nil {
		t.Fatal(err)
	}
	writeStoredFile(t, deps, readyPath, time.Now().Add(-48*time.Hour))

	// Pending derivative rows own no files, so a stray file at that name is an orphan.
	pendingPath, err := deps.Storage.DerivativePath(hash, "h264", "mp4")
	if err != nil {
		t.Fatal(err)
	}
	writeStoredFile(t, deps, pendingPath, time.Now())

	// Unowned file for a hash with no blob.
	orphanPath, err := deps.Storage.DerivativePath(freshHash, "poster", "webp")
	if err != nil {
		t.Fatal(err)
	}
	writeStoredFile(t, deps, orphanPath, time.Now())

	// Bad derivative filename is removed immediately.
	invalidDir := filepath.Join(deps.Storage.BaseDir(), "derivatives", "zz")
	if err := os.MkdirAll(invalidDir, 0o755); err != nil {
		t.Fatal(err)
	}
	invalidPath := filepath.Join(invalidDir, "not-allowed.bin")
	if err := os.WriteFile(invalidPath, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	removed, failed, err := ReconcileFiles(context.Background(), deps)
	if err != nil || failed != 0 {
		t.Fatalf("reconcile = removed %d failed %d err %v", removed, failed, err)
	}
	if removed != 3 {
		t.Fatalf("removed = %d, want 3", removed)
	}
	if !deps.Storage.Exists(readyPath) {
		t.Fatal("ready derivative file must survive")
	}
	for _, path := range []string{pendingPath, orphanPath, invalidPath} {
		if deps.Storage.Exists(path) {
			t.Fatalf("orphan derivative file survived: %s", path)
		}
	}
}

func TestReconcileValidatesOriginalLayoutAndExtension(t *testing.T) {
	deps := newDeps(t)
	insertBlob(t, deps)
	old := time.Now().Add(-48 * time.Hour)

	correctPath, err := deps.Storage.OriginalPath(hash, "png")
	if err != nil {
		t.Fatal(err)
	}
	writeStoredFile(t, deps, correctPath, old)

	wrongExtPath, err := deps.Storage.OriginalPath(hash, "jpg")
	if err != nil {
		t.Fatal(err)
	}
	writeStoredFile(t, deps, wrongExtPath, old)

	wrongShardPath := filepath.Join(deps.Storage.BaseDir(), "originals", "aa", "bb", hash+".png")
	writeStoredFile(t, deps, wrongShardPath, old)

	removed, failed, err := ReconcileFiles(context.Background(), deps)
	if err != nil || failed != 0 {
		t.Fatalf("reconcile = removed %d failed %d err %v", removed, failed, err)
	}
	if removed != 2 {
		t.Fatalf("removed = %d, want 2", removed)
	}
	if !deps.Storage.Exists(correctPath) {
		t.Fatal("canonical original with matching blob extension must survive")
	}
	for _, path := range []string{wrongExtPath, wrongShardPath} {
		if deps.Storage.Exists(path) {
			t.Fatalf("invalid original survived: %s", path)
		}
	}
}

func TestReconcileValidatesDerivativeLayoutAndHashDirectory(t *testing.T) {
	deps := newDeps(t)
	insertVideoBlob(t, deps, hash)

	readyPath, err := deps.Storage.DerivativePath(hash, "poster", "jpg")
	if err != nil {
		t.Fatal(err)
	}
	writeStoredFile(t, deps, readyPath, time.Now())

	// A ready file for a configured variant whose name happens to look like a
	// 64-hex hash must resolve its blob from the parent hash directory.
	hexVariant := "a" + strings.Repeat("0", 63)
	if err := deps.DB.UpsertReadyImageDerivative(
		context.Background(), hash, hexVariant, "jpg", "image/jpeg", 10, 10, 5,
	); err != nil {
		t.Fatal(err)
	}
	hexVariantPath, err := deps.Storage.DerivativePath(hash, hexVariant, "jpg")
	if err != nil {
		t.Fatal(err)
	}
	writeStoredFile(t, deps, hexVariantPath, time.Now())

	// Wrong shard directories are invalid even when the hash directory matches.
	wrongShardPath := filepath.Join(deps.Storage.BaseDir(), "derivatives", "aa", "bb", hash, "poster.jpg")
	writeStoredFile(t, deps, wrongShardPath, time.Now())

	removed, failed, err := ReconcileFiles(context.Background(), deps)
	if err != nil || failed != 0 {
		t.Fatalf("reconcile = removed %d failed %d err %v", removed, failed, err)
	}
	if removed != 1 {
		t.Fatalf("removed = %d, want 1", removed)
	}
	for _, path := range []string{readyPath, hexVariantPath} {
		if !deps.Storage.Exists(path) {
			t.Fatalf("owned canonical derivative removed: %s", path)
		}
	}
	if deps.Storage.Exists(wrongShardPath) {
		t.Fatal("wrongly sharded derivative must be removed")
	}
}

func TestDiagnoseMissingDerivativeMarksFailed(t *testing.T) {
	deps := newDeps(t)
	insertVideoBlob(t, deps, hash)

	result, err := RunGC(context.Background(), deps)
	if err != nil {
		t.Fatal(err)
	}
	if result.MissingFiles != 1 {
		t.Fatalf("missing files = %d, result = %+v", result.MissingFiles, result)
	}
	row, err := deps.DB.GetDerivative(context.Background(), hash, "poster", "jpg")
	if err != nil || row == nil || row.Status != "failed" || row.LastError == nil || *row.LastError != "missing file" {
		t.Fatalf("poster row = %+v, %v", row, err)
	}
	// Blob metadata survives diagnostics entirely.
	if blob, _ := deps.DB.GetBlob(context.Background(), hash); blob == nil {
		t.Fatal("diagnostics must not delete blob metadata")
	}
}

func TestPurgeEnqueuesAndDrainsDerivativeDeletion(t *testing.T) {
	deps := newDeps(t)
	insertVideoBlob(t, deps, hash)
	readyPath, err := deps.Storage.DerivativePath(hash, "poster", "jpg")
	if err != nil {
		t.Fatal(err)
	}
	writeStoredFile(t, deps, readyPath, time.Now())
	original, _ := deps.Storage.OriginalPath(hash, "mp4")
	writeStoredFile(t, deps, original, time.Now())

	if _, err := deps.DB.DeleteUnreferencedAsset(context.Background(), assetID); err != nil {
		t.Fatal(err)
	}
	items, err := deps.DB.ListDueFileDeletions(context.Background(), 10)
	if err != nil || len(items) != 2 {
		t.Fatalf("outbox = %+v, %v", items, err)
	}
	// A pending derivative row owns no file. The ready poster does.
	sawDerivative := false
	for _, item := range items {
		if item.Kind == "derivative" {
			sawDerivative = true
		}
	}
	if !sawDerivative {
		t.Fatalf("missing derivative outbox row: %+v", items)
	}

	removed, failed, err := DrainFileDeletions(context.Background(), deps)
	if err != nil || removed != 2 || failed != 0 {
		t.Fatalf("drain = %d/%d, %v", removed, failed, err)
	}
	if deps.Storage.Exists(readyPath) || deps.Storage.Exists(original) {
		t.Fatal("ready derivative and original files must be unlinked")
	}
	if pending, _ := deps.DB.CountFileDeletions(context.Background()); pending != 0 {
		t.Fatal("outbox rows should be completed")
	}
}
