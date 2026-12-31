package maintenance

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/singleflight"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/storage"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/store"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/testdb"
)

const (
	hash      = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	assetID   = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	secondID  = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	freshHash = "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"
	missingID = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
)

var oldStamp = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)

func newDeps(t *testing.T) Deps {
	t.Helper()
	dir := t.TempDir()
	fileStorage := storage.New(filepath.Join(dir, "media", "data"), filepath.Join(dir, "media", "tmp"))
	if err := fileStorage.Init(); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(context.Background(), store.DBConfig{URL: testdb.DSN(t)})
	if err != nil {
		t.Fatal(err)
	}
	db.SetDeletionPlanner(fileStorage)
	t.Cleanup(func() { _ = db.Close() })
	policy, err := settings.New(context.Background(), db, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return Deps{
		DB:       db,
		Storage:  fileStorage,
		Settings: policy,
		Flight:   &singleflight.Flight{},
		Locks:    storage.NewHashLocks(),
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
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

func insertBlob(t *testing.T, deps Deps) {
	t.Helper()
	if _, err := deps.DB.InsertBlob(context.Background(), store.NewBlob{
		ID: hash, Mime: "image/png", Ext: "png", Size: 1, Kind: store.KindImage,
	}); err != nil {
		t.Fatal(err)
	}
}

func insertAsset(t *testing.T, deps Deps, id string) {
	t.Helper()
	if _, err := deps.DB.InsertAsset(context.Background(), store.NewAsset{
		ID: id, BlobID: hash, OriginalName: "asset.png", Visibility: store.VisibilityPublic,
	}); err != nil {
		t.Fatal(err)
	}
	if err := deps.DB.BackdateAssetUnreferenced(context.Background(), id, oldStamp); err != nil {
		t.Fatal(err)
	}
}

func TestReconcilesOrphanFilesAfterGrace(t *testing.T) {
	deps := newDeps(t)
	original, err := deps.Storage.OriginalPath(hash, "png")
	if err != nil {
		t.Fatal(err)
	}
	variant, err := deps.Storage.DerivativePath(hash, "lg", "webp")
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	writeStoredFile(t, deps, original, old)
	writeStoredFile(t, deps, variant, old)

	result, err := RunGC(context.Background(), deps)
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
	insertBlob(t, deps)
	live, err := deps.Storage.OriginalPath(hash, "png")
	if err != nil {
		t.Fatal(err)
	}
	writeStoredFile(t, deps, live, time.Now().Add(-48*time.Hour))

	fresh, err := deps.Storage.OriginalPath(freshHash, "png")
	if err != nil {
		t.Fatal(err)
	}
	writeStoredFile(t, deps, fresh, time.Now())

	result, err := RunGC(context.Background(), deps)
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
	original, err := deps.Storage.OriginalPath(hash, "png")
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	writeStoredFile(t, deps, original, old)
	deps.RemoveFile = func(string) error { return errors.New("permission denied") }

	result, err := RunGC(context.Background(), deps)
	if err != nil {
		t.Fatal(err)
	}
	if result.RemovedOrphanFiles != 0 || result.FailedFiles != 1 {
		t.Fatalf("result = %+v", result)
	}
	if !deps.Storage.Exists(original) {
		t.Fatal("a failed unlink must leave the file for the next sweep")
	}

	deps.RemoveFile = nil
	result, err = RunGC(context.Background(), deps)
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

func TestPurgesUnreferencedAssetAndOrphanBlob(t *testing.T) {
	deps := newDeps(t)
	insertBlob(t, deps)
	insertAsset(t, deps, assetID)
	original, err := deps.Storage.OriginalPath(hash, "png")
	if err != nil {
		t.Fatal(err)
	}
	writeStoredFile(t, deps, original, time.Now())

	result, err := RunGC(context.Background(), deps)
	if err != nil {
		t.Fatal(err)
	}
	if result.PurgedAssets != 1 || result.PurgedBlobs != 1 || result.RemovedFiles != 1 {
		t.Fatalf("result = %+v", result)
	}
	if row, _ := deps.DB.GetMedia(context.Background(), assetID); row != nil {
		t.Fatal("asset should be purged")
	}
	if row, _ := deps.DB.GetBlob(context.Background(), hash); row != nil {
		t.Fatal("blob should be purged")
	}
	if deps.Storage.Exists(original) {
		t.Fatal("file should be removed through the outbox")
	}
}

func TestKeepsSharedBlobWhenOneAssetExpires(t *testing.T) {
	deps := newDeps(t)
	insertBlob(t, deps)
	insertAsset(t, deps, assetID)
	insertAsset(t, deps, secondID)
	if _, _, err := deps.DB.PutReference(context.Background(), store.NewReference{
		Namespace: "app", Key: "live", AssetID: secondID, Payload: []byte(`{}`),
	}); err != nil {
		t.Fatal(err)
	}
	original, err := deps.Storage.OriginalPath(hash, "png")
	if err != nil {
		t.Fatal(err)
	}
	writeStoredFile(t, deps, original, time.Now())

	result, err := RunGC(context.Background(), deps)
	if err != nil {
		t.Fatal(err)
	}
	if result.PurgedAssets != 1 || result.PurgedBlobs != 0 || result.RemovedFiles != 0 {
		t.Fatalf("result = %+v", result)
	}
	if row, _ := deps.DB.GetBlob(context.Background(), hash); row == nil {
		t.Fatal("shared blob must survive")
	}
	if live, _ := deps.DB.GetReferencedMedia(context.Background(), secondID); live == nil {
		t.Fatal("referenced asset must stay live")
	}
	if !deps.Storage.Exists(original) {
		t.Fatal("shared bytes must survive")
	}
}

func TestReclaimsOrphanedBlob(t *testing.T) {
	deps := newDeps(t)
	insertBlob(t, deps)
	if err := deps.DB.BackdateBlobCreated(context.Background(), hash, oldStamp); err != nil {
		t.Fatal(err)
	}
	original, err := deps.Storage.OriginalPath(hash, "png")
	if err != nil {
		t.Fatal(err)
	}
	writeStoredFile(t, deps, original, time.Now())

	result, err := RunGC(context.Background(), deps)
	if err != nil {
		t.Fatal(err)
	}
	if result.PurgedAssets != 0 || result.PurgedBlobs != 1 || result.RemovedFiles != 1 {
		t.Fatalf("result = %+v", result)
	}
	if row, _ := deps.DB.GetBlob(context.Background(), hash); row != nil {
		t.Fatal("orphaned blob should be purged")
	}
	if deps.Storage.Exists(original) {
		t.Fatal("orphaned bytes should be removed")
	}
}

func TestRunsUploadSweep(t *testing.T) {
	deps := newDeps(t)
	calls := 0
	deps.SweepUploads = func(context.Context) (int, error) {
		calls++
		return 3, nil
	}
	result, err := RunGC(context.Background(), deps)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 || result.RemovedUploads != 3 {
		t.Fatalf("calls = %d, result = %+v", calls, result)
	}
}

func TestTaskFailureDoesNotStopOthers(t *testing.T) {
	deps := newDeps(t)
	deps.SweepUploads = func(context.Context) (int, error) {
		return 0, errors.New("tus unavailable")
	}
	stale := deps.Storage.CreateTempPath(".upload")
	if err := os.WriteFile(stale, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}
	result, err := RunGC(context.Background(), deps)
	if err == nil {
		t.Fatal("joined error should be returned")
	}
	if result.RemovedTmp != 1 {
		t.Fatalf("other tasks must still run: %+v", result)
	}
	if deps.Storage.Exists(stale) {
		t.Fatal("temp sweep should have removed the stale file")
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
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(tusFile, old, old); err != nil {
		t.Fatal(err)
	}
	result, err := RunGC(context.Background(), deps)
	if err != nil {
		t.Fatal(err)
	}
	if result.RemovedTmp != 0 || !deps.Storage.Exists(tusFile) {
		t.Fatalf("result = %+v", result)
	}
}

func TestDiagnoseMissingFilesDoesNotDeleteMetadata(t *testing.T) {
	deps := newDeps(t)
	insertBlob(t, deps)
	if _, err := deps.DB.InsertAsset(context.Background(), store.NewAsset{
		ID: missingID, BlobID: hash, OriginalName: "missing.png", Visibility: store.VisibilityPublic,
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := deps.DB.PutReference(context.Background(), store.NewReference{
		Namespace: "app", Key: "missing", AssetID: missingID, Payload: []byte(`{}`),
	}); err != nil {
		t.Fatal(err)
	}
	result, err := RunGC(context.Background(), deps)
	if err != nil {
		t.Fatal(err)
	}
	if result.MissingFiles != 1 {
		t.Fatalf("missing = %d, result = %+v", result.MissingFiles, result)
	}
	if row, _ := deps.DB.GetReferencedMedia(context.Background(), missingID); row == nil {
		t.Fatal("diagnostic must never delete metadata")
	}
}

func TestFileDeletionWorkerCancelsReusedHash(t *testing.T) {
	deps := newDeps(t)
	insertBlob(t, deps)
	insertAsset(t, deps, assetID)
	// Purge metadata first, leaving an outbox row.
	if _, err := deps.DB.DeleteUnreferencedAsset(context.Background(), assetID); err != nil {
		t.Fatal(err)
	}
	original, _ := deps.Storage.OriginalPath(hash, "png")
	writeStoredFile(t, deps, original, time.Now())
	// A new ingest recreated the same hash before the worker ran.
	if _, err := deps.DB.AdmitIngest(context.Background(), store.IngestRequest{
		Blob: store.NewBlob{
			ID: hash, Mime: "image/png", Ext: "png", Size: 1, Kind: store.KindImage,
		},
		Asset: store.NewAsset{
			ID: secondID, BlobID: hash, OriginalName: "reused.png", Visibility: store.VisibilityPublic,
		},
	}); err != nil {
		t.Fatal(err)
	}
	removed, failed, err := DrainFileDeletions(context.Background(), deps)
	if err != nil || removed != 0 || failed != 0 {
		t.Fatalf("drain = %d/%d, %v", removed, failed, err)
	}
	if !deps.Storage.Exists(original) {
		t.Fatal("a re-ingested hash must not be unlinked")
	}
	if pending, _ := deps.DB.CountFileDeletions(context.Background()); pending != 0 {
		t.Fatal("reused-hash outbox row should be cancelled")
	}
}

func TestFileDeletionWorkerRetries(t *testing.T) {
	deps := newDeps(t)
	insertBlob(t, deps)
	insertAsset(t, deps, assetID)
	if _, err := deps.DB.DeleteUnreferencedAsset(context.Background(), assetID); err != nil {
		t.Fatal(err)
	}
	original, _ := deps.Storage.OriginalPath(hash, "png")
	writeStoredFile(t, deps, original, time.Now())
	deps.RemoveFile = func(string) error { return errors.New("busy") }

	removed, failed, err := DrainFileDeletions(context.Background(), deps)
	if err != nil || removed != 0 || failed != 1 {
		t.Fatalf("drain = %d/%d, %v", removed, failed, err)
	}
	if items, _ := deps.DB.ListDueFileDeletions(context.Background(), 10); len(items) != 0 {
		t.Fatalf("failed item must back off: %v", items)
	}
	if pending, _ := deps.DB.CountFileDeletions(context.Background()); pending != 1 {
		t.Fatal("failed item must remain durable")
	}
}

func TestStartDrainsOutboxEvenWhenGCIsDisabled(t *testing.T) {
	deps := newDeps(t)
	insertBlob(t, deps)
	insertAsset(t, deps, assetID)
	if _, err := deps.DB.DeleteUnreferencedAsset(context.Background(), assetID); err != nil {
		t.Fatal(err)
	}
	original, _ := deps.Storage.OriginalPath(hash, "png")
	writeStoredFile(t, deps, original, time.Now())
	if _, err := deps.Settings.Update(context.Background(), settings.Patch{"gc_interval_hours": json.RawMessage("0")}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	runner := Start(ctx, deps, deps.Logger)
	defer func() {
		cancel()
		runner.Stop()
	}()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if !deps.Storage.Exists(original) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the deletion worker must drain even when gc_interval_hours=0")
}

func TestStartStopsWithContext(t *testing.T) {
	deps := newDeps(t)
	ctx, cancel := context.WithCancel(context.Background())
	runner := Start(ctx, deps, deps.Logger)
	cancel()
	runner.Stop()
}

func admitTerminalSession(
	t *testing.T,
	deps Deps,
	uploadID, jti string,
	terminalAt time.Time,
) {
	t.Helper()
	if _, err := deps.DB.AdmitUploadSession(context.Background(), store.UploadAdmissionRequest{
		UploadID: uploadID, GrantJTI: &jti, Principal: "user:retention",
		DeclaredBytes: 10, MaxPrincipalSessions: 10, MaxTotalSessions: 10,
		Expiration: time.Hour, Now: terminalAt.Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	if changed, err := deps.DB.TransitionActiveUploadSession(
		context.Background(), uploadID, store.UploadCompleted, terminalAt,
	); err != nil || !changed {
		t.Fatalf("terminal transition = %v, %v", changed, err)
	}
}

func TestSweepSessionsUsesMaxRetentionOrBindingWindow(t *testing.T) {
	deps := newDeps(t)
	deps.AuthClockSkewSeconds = 7200
	if _, err := deps.Settings.Update(context.Background(), settings.Patch{
		"upload_session_retention_hours": json.RawMessage("1"),
	}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()

	kept := "upload-kept"
	admitTerminalSession(t, deps, kept, "jti-kept", now.Add(-2*time.Hour))
	removed := "upload-removed"
	admitTerminalSession(t, deps, removed, "jti-removed", now.Add(-3*time.Hour-10*time.Second))

	count, err := SweepSessions(context.Background(), deps)
	if err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("removed sessions = %d", count)
	}
	if session, _ := deps.DB.GetUploadSession(context.Background(), kept); session == nil {
		t.Fatal("session inside max(retention, ttl+skew)+1s was removed")
	}
	if session, _ := deps.DB.GetUploadSession(context.Background(), removed); session != nil {
		t.Fatal("session past max(retention, ttl+skew)+1s was kept")
	}
}

func TestSweepSessionsKeepsActiveRows(t *testing.T) {
	deps := newDeps(t)
	now := time.Now().UTC()
	active := "upload-active"
	if _, err := deps.DB.AdmitUploadSession(context.Background(), store.UploadAdmissionRequest{
		UploadID: active, GrantJTI: nil, Principal: "service:management",
		DeclaredBytes: 0, MaxPrincipalSessions: 4, MaxTotalSessions: 128,
		Expiration: time.Hour, Now: now.Add(-30 * 24 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	count, err := SweepSessions(context.Background(), deps)
	if err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("removed sessions = %d", count)
	}
	if session, _ := deps.DB.GetUploadSession(context.Background(), active); session == nil {
		t.Fatal("active session was removed by retention")
	}
}

func TestRunGCReportsSessionAndUploadRemovals(t *testing.T) {
	deps := newDeps(t)
	now := time.Now().UTC()
	admitTerminalSession(t, deps, "upload-old", "jti-old", now.Add(-30*24*time.Hour))
	deps.SweepUploads = func(context.Context) (int, error) { return 2, nil }

	result, err := RunGC(context.Background(), deps)
	if err != nil {
		t.Fatal(err)
	}
	if result.RemovedSessions != 1 || result.RemovedUploads != 2 {
		t.Fatalf("result = %+v", result)
	}
}

func TestWorkerRunsUploadSweepWithoutWaitingForGC(t *testing.T) {
	deps := newDeps(t)
	calls := make(chan struct{}, 1)
	deps.SweepUploads = func(context.Context) (int, error) {
		select {
		case calls <- struct{}{}:
		default:
		}
		return 0, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	runner := Start(ctx, deps, deps.Logger)
	defer func() {
		cancel()
		runner.Stop()
	}()
	select {
	case <-calls:
	case <-time.After(2 * time.Second):
		t.Fatal("worker loop did not run the upload sweep at startup")
	}
}
