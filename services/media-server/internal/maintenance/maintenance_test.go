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

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/singleflight"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/storage"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/store"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/testdb"
)

const (
	hash       = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	assetID    = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	secondID   = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	freshHash  = "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"
	missingID  = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	queuedHash = "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
	spareHash  = "9999999999999999999999999999999999999999999999999999999999999999"

	pathToken        = "0123456789abcdef0123456789abcdef"
	posterPathToken  = "fedcba9876543210fedcba9876543210"
	liveRunTokenText = "live-test-run-token"
)

var oldStamp = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)

func newDeps(t *testing.T) Deps {
	t.Helper()
	dsn := testdb.DSN(t)
	return newDepsWithDSN(t, dsn, "maintenance-test")
}

func newDepsWithDSN(t *testing.T, dsn, instanceID string) Deps {
	t.Helper()
	dir := t.TempDir()
	fileStorage := storage.New(filepath.Join(dir, "media", "data"), filepath.Join(dir, "media", "tmp"))
	if err := fileStorage.Init(); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(context.Background(), store.DBConfig{URL: dsn, InstanceID: instanceID})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	policy, err := settings.New(context.Background(), db, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(policy.Close)
	return Deps{
		DB:       db,
		Storage:  fileStorage,
		Settings: policy,
		Flight:   &singleflight.Flight{},
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

func originalRel(t *testing.T, deps Deps, blobID, ext string) string {
	t.Helper()
	rel, err := deps.Storage.OriginalTokenPath(blobID, ext, pathToken)
	if err != nil {
		t.Fatal(err)
	}
	return rel
}

func derivativePaths(t *testing.T, deps Deps, blobID, variant, format, token string) (string, string) {
	t.Helper()
	staged, published, err := deps.Storage.DerivativeTokenPaths(blobID, variant, format, token)
	if err != nil {
		t.Fatal(err)
	}
	return staged, published
}

func absDataPath(t *testing.T, deps Deps, rel string) string {
	t.Helper()
	path, err := deps.Storage.AbsDataPath(rel)
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func absTmpPath(t *testing.T, deps Deps, rel string) string {
	t.Helper()
	path, err := deps.Storage.AbsTmpPath(rel)
	if err != nil {
		t.Fatal(err)
	}
	return path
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

func writeDurableFile(t *testing.T, deps Deps, rel string, modTime time.Time) string {
	t.Helper()
	path := absDataPath(t, deps, rel)
	writeStoredFile(t, deps, path, modTime)
	return path
}

func insertBlobRow(t *testing.T, deps Deps, id, ext string, kind store.MediaKind) *store.BlobRow {
	t.Helper()
	rel := originalRel(t, deps, id, ext)
	blob, err := deps.DB.InsertBlob(context.Background(), store.NewBlob{
		ID: id, Mime: "image/png", Ext: ext, Size: 1, Kind: kind, OriginalPath: rel,
	})
	if err != nil {
		t.Fatal(err)
	}
	return blob
}

func insertBlob(t *testing.T, deps Deps) *store.BlobRow {
	t.Helper()
	return insertBlobRow(t, deps, hash, "png", store.KindImage)
}

func insertAssetFor(t *testing.T, deps Deps, id, blobID string) {
	t.Helper()
	if _, err := deps.DB.InsertAsset(context.Background(), store.NewAsset{
		ID: id, BlobID: blobID, OriginalName: "asset.png", Visibility: store.VisibilityPublic,
	}); err != nil {
		t.Fatal(err)
	}
	if err := deps.DB.BackdateAssetUnreferenced(context.Background(), id, oldStamp); err != nil {
		t.Fatal(err)
	}
}

func insertAsset(t *testing.T, deps Deps, id string) {
	t.Helper()
	insertAssetFor(t, deps, id, hash)
}

func insertVideoBlob(t *testing.T, deps Deps, id string) (string, string) {
	t.Helper()
	original := originalRel(t, deps, id, "mp4")
	_, poster := derivativePaths(t, deps, id, "poster", "jpg", posterPathToken)
	width, height := 640, 360
	size := int64(10)
	if _, err := deps.DB.AdmitIngest(context.Background(), store.IngestRequest{
		Blob: store.NewBlob{
			ID: id, Mime: "video/mp4", Ext: "mp4", Size: 100,
			Kind: store.KindVideo, OriginalPath: original,
		},
		Asset: store.NewAsset{
			ID: assetID, BlobID: id, OriginalName: "clip.mp4", Visibility: store.VisibilityPublic,
		},
		Transcodes: []store.NewDerivative{
			{Variant: "h264", Format: "mp4", Role: "video", Status: "pending", Mime: "video/mp4"},
		},
		Posters: []store.NewDerivative{{
			Variant: "poster", Format: "jpg", Role: "poster", Status: "ready",
			Mime: "image/jpeg", Width: &width, Height: &height, Size: &size,
			PublishedPath: &poster,
		}},
	}); err != nil {
		t.Fatal(err)
	}
	return original, poster
}

func ageFileDeletions(t *testing.T, deps Deps) {
	t.Helper()
	if _, err := deps.DB.DB().ExecContext(context.Background(),
		`UPDATE file_deletions
		 SET created_at = clock_timestamp() - interval '2 minutes',
		     next_attempt_at = clock_timestamp() - interval '1 second'`); err != nil {
		t.Fatal(err)
	}
}

func liveRunToken(t *testing.T, deps Deps) string {
	t.Helper()
	ctx := context.Background()
	if _, err := deps.DB.GetMaintenanceStatus(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := deps.DB.DB().ExecContext(ctx,
		`UPDATE maintenance_status
		 SET owner = 'test', run_id = 'test-run', claim_token = $1,
		     lease_expires_at = clock_timestamp() + interval '1 hour',
		     updated_at = clock_timestamp()
		 WHERE id = 1`, liveRunTokenText); err != nil {
		t.Fatal(err)
	}
	return liveRunTokenText
}

func admitUploadSession(t *testing.T, deps Deps, uploadID, idempotencyKey string) {
	t.Helper()
	ctx := context.Background()
	now, err := deps.DB.Now(ctx)
	if err != nil {
		t.Fatal(err)
	}
	session, created, err := deps.DB.AdmitUploadSession(ctx, store.UploadAdmissionRequest{
		UploadID:             uploadID,
		IdempotencyKey:       idempotencyKey,
		Principal:            "user:maintenance",
		CapabilityIssuer:     "issuer",
		CapabilitySubject:    "subject:maintenance",
		DeclaredBytes:        10,
		Filename:             "file.png",
		Visibility:           store.VisibilityPublic,
		Kind:                 store.KindImage,
		ChunkSize:            5,
		SessionTTL:           time.Hour,
		FinishMaxDuration:    30 * time.Minute,
		CapabilityExpiresAt:  now.Add(48 * time.Hour),
		MaxPrincipalSessions: 10,
		MaxTotalSessions:     20,
	})
	if err != nil || session == nil || !created {
		t.Fatalf("admit upload session %s = %+v, %v, %v", uploadID, session, created, err)
	}
}

func updateSessionTiming(
	t *testing.T,
	deps Deps,
	uploadID string,
	state store.UploadState,
	updatedAgo, capabilityAgo time.Duration,
) {
	t.Helper()
	if _, err := deps.DB.DB().ExecContext(context.Background(),
		`UPDATE upload_sessions
		 SET state = $2,
		     updated_at = clock_timestamp() - make_interval(secs => $3),
		     capability_expires_at = clock_timestamp() - make_interval(secs => $4)
		 WHERE upload_id = $1`,
		uploadID, string(state), updatedAgo.Seconds(), capabilityAgo.Seconds(),
	); err != nil {
		t.Fatal(err)
	}
}

func TestReconcilesOrphanFilesAfterGrace(t *testing.T) {
	deps := newDeps(t)
	originalRelPath := originalRel(t, deps, hash, "png")
	_, variantRel := derivativePaths(t, deps, hash, "lg", "webp", posterPathToken)
	old := time.Now().Add(-48 * time.Hour)
	original := writeDurableFile(t, deps, originalRelPath, old)
	variant := writeDurableFile(t, deps, variantRel, old)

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
	blob := insertBlob(t, deps)
	live := absDataPath(t, deps, blob.OriginalPath)
	writeStoredFile(t, deps, live, time.Now().Add(-48*time.Hour))

	freshRel := originalRel(t, deps, freshHash, "png")
	fresh := writeDurableFile(t, deps, freshRel, time.Now())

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
	original := writeDurableFile(t, deps, originalRel(t, deps, hash, "png"), time.Now().Add(-48*time.Hour))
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
	blob := insertBlob(t, deps)
	insertAsset(t, deps, assetID)
	original := absDataPath(t, deps, blob.OriginalPath)
	writeStoredFile(t, deps, original, time.Now())

	result, err := RunGC(context.Background(), deps)
	if err != nil {
		t.Fatal(err)
	}
	if result.PurgedAssets != 1 || result.PurgedBlobs != 1 || result.RemovedFiles != 0 {
		t.Fatalf("result = %+v", result)
	}
	if row, _ := deps.DB.GetMedia(context.Background(), assetID); row != nil {
		t.Fatal("asset should be purged")
	}
	if row, _ := deps.DB.GetBlob(context.Background(), hash); row != nil {
		t.Fatal("blob should be purged")
	}
	if !deps.Storage.Exists(original) {
		t.Fatal("newly enqueued file deletion must wait out the 30s claim grace")
	}

	ageFileDeletions(t, deps)
	removed, failed, err := DrainFileDeletions(context.Background(), deps, "")
	if err != nil || removed != 1 || failed != 0 {
		t.Fatalf("drain = %d/%d, %v", removed, failed, err)
	}
	if deps.Storage.Exists(original) {
		t.Fatal("file should be removed through the outbox")
	}
}

func TestKeepsSharedBlobWhenOneAssetExpires(t *testing.T) {
	deps := newDeps(t)
	blob := insertBlob(t, deps)
	insertAsset(t, deps, assetID)
	insertAsset(t, deps, secondID)
	if _, _, err := deps.DB.PutReference(context.Background(), store.NewReference{
		Namespace: "app", Key: "live", AssetID: secondID, Payload: []byte(`{}`),
	}); err != nil {
		t.Fatal(err)
	}
	original := absDataPath(t, deps, blob.OriginalPath)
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
	blob := insertBlob(t, deps)
	if err := deps.DB.BackdateBlobCreated(context.Background(), hash, oldStamp); err != nil {
		t.Fatal(err)
	}
	original := absDataPath(t, deps, blob.OriginalPath)
	writeStoredFile(t, deps, original, time.Now())

	result, err := RunGC(context.Background(), deps)
	if err != nil {
		t.Fatal(err)
	}
	if result.PurgedAssets != 0 || result.PurgedBlobs != 1 || result.RemovedFiles != 0 {
		t.Fatalf("result = %+v", result)
	}
	if row, _ := deps.DB.GetBlob(context.Background(), hash); row != nil {
		t.Fatal("orphaned blob should be purged")
	}
	if !deps.Storage.Exists(original) {
		t.Fatal("orphaned bytes remain until the outbox claim grace passes")
	}

	ageFileDeletions(t, deps)
	removed, failed, err := DrainFileDeletions(context.Background(), deps, "")
	if err != nil || removed != 1 || failed != 0 {
		t.Fatalf("drain = %d/%d, %v", removed, failed, err)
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
		return 0, errors.New("upload sweep unavailable")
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

func TestSweepTempProtectsLiveUploadAndCommittedChunks(t *testing.T) {
	deps := newDeps(t)
	runToken := liveRunToken(t, deps)
	old := time.Now().Add(-48 * time.Hour)

	admitUploadSession(t, deps, "upload-live", "idem-live")
	liveRel, err := deps.Storage.UploadTempRel("upload-live", pathToken)
	if err != nil {
		t.Fatal(err)
	}
	liveAbs := absTmpPath(t, deps, liveRel)
	writeStoredFile(t, deps, liveAbs, old)

	admitUploadSession(t, deps, "upload-terminal", "idem-terminal")
	updateSessionTiming(t, deps, "upload-terminal", store.UploadCompleted, 0, 0)
	chunkRel, err := deps.Storage.UploadScratchRel("upload-terminal", posterPathToken)
	if err != nil {
		t.Fatal(err)
	}
	chunkAbs := absTmpPath(t, deps, chunkRel)
	writeStoredFile(t, deps, chunkAbs, old)
	if _, err := deps.DB.DB().ExecContext(context.Background(),
		`INSERT INTO upload_chunks (upload_id, chunk_offset, length, sha256, file_name, claim_token)
		 VALUES ($1, 0, 4, $2, $3, $4)`,
		"upload-terminal", hash, chunkRel, "claim-token"); err != nil {
		t.Fatal(err)
	}

	staleUpload := absTmpPath(t, deps, "uploads/not-live/stale.tmp")
	writeStoredFile(t, deps, staleUpload, old)
	staleRoot := deps.Storage.CreateTempPath(".upload")
	writeStoredFile(t, deps, staleRoot, old)

	removed, failed, err := SweepTemp(context.Background(), deps, runToken)
	if err != nil || failed != 0 || removed != 2 {
		t.Fatalf("sweep temp = %d/%d, %v", removed, failed, err)
	}
	if !deps.Storage.Exists(liveAbs) {
		t.Fatal("live upload session scratch must survive")
	}
	if !deps.Storage.Exists(chunkAbs) {
		t.Fatal("committed upload chunk file must survive")
	}
	if deps.Storage.Exists(staleUpload) || deps.Storage.Exists(staleRoot) {
		t.Fatal("stale scratch files must be removed")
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
	blob := insertBlob(t, deps)
	insertAsset(t, deps, assetID)
	// Purge metadata first, leaving an outbox row.
	if _, err := deps.DB.DeleteUnreferencedAsset(context.Background(), assetID); err != nil {
		t.Fatal(err)
	}
	original := absDataPath(t, deps, blob.OriginalPath)
	writeStoredFile(t, deps, original, time.Now())
	// A new ingest recreated the same hash before the worker ran.
	if _, err := deps.DB.AdmitIngest(context.Background(), store.IngestRequest{
		Blob: store.NewBlob{
			ID: hash, Mime: "image/png", Ext: "png", Size: 1,
			Kind: store.KindImage, OriginalPath: blob.OriginalPath,
		},
		Asset: store.NewAsset{
			ID: secondID, BlobID: hash, OriginalName: "reused.png", Visibility: store.VisibilityPublic,
		},
	}); err != nil {
		t.Fatal(err)
	}
	ageFileDeletions(t, deps)
	removed, failed, err := DrainFileDeletions(context.Background(), deps, "")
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
	blob := insertBlob(t, deps)
	insertAsset(t, deps, assetID)
	if _, err := deps.DB.DeleteUnreferencedAsset(context.Background(), assetID); err != nil {
		t.Fatal(err)
	}
	original := absDataPath(t, deps, blob.OriginalPath)
	writeStoredFile(t, deps, original, time.Now())
	ageFileDeletions(t, deps)
	deps.RemoveFile = func(string) error { return errors.New("busy") }

	removed, failed, err := DrainFileDeletions(context.Background(), deps, "")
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
	blob := insertBlob(t, deps)
	insertAsset(t, deps, assetID)
	if _, err := deps.DB.DeleteUnreferencedAsset(context.Background(), assetID); err != nil {
		t.Fatal(err)
	}
	original := absDataPath(t, deps, blob.OriginalPath)
	writeStoredFile(t, deps, original, time.Now())
	ageFileDeletions(t, deps)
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

func TestRunGCRemovesOnlyEligibleTerminalUploadSessions(t *testing.T) {
	deps := newDeps(t)
	deps.UploadTerminalRetention = time.Hour

	admitUploadSession(t, deps, "upload-active", "idem-active")
	admitUploadSession(t, deps, "upload-old", "idem-old")
	admitUploadSession(t, deps, "upload-fresh", "idem-fresh")
	admitUploadSession(t, deps, "upload-capability-live", "idem-capability-live")

	updateSessionTiming(t, deps, "upload-old", store.UploadCompleted, 2*time.Hour, 2*time.Hour)
	updateSessionTiming(t, deps, "upload-fresh", store.UploadCompleted, 0, 2*time.Hour)
	updateSessionTiming(t, deps, "upload-capability-live", store.UploadCompleted, 2*time.Hour, -2*time.Hour)

	result, err := RunGC(context.Background(), deps)
	if err != nil {
		t.Fatal(err)
	}
	if result.RemovedSessions != 1 {
		t.Fatalf("removed sessions = %d, result = %+v", result.RemovedSessions, result)
	}
	if session, _ := deps.DB.GetUploadSession(context.Background(), "upload-old"); session != nil {
		t.Fatal("terminal session past retention and capability expiry was kept")
	}
	for _, kept := range []string{"upload-active", "upload-fresh", "upload-capability-live"} {
		if session, _ := deps.DB.GetUploadSession(context.Background(), kept); session == nil {
			t.Fatalf("ineligible session %s was removed", kept)
		}
	}
}

func TestRunGCReportsSessionAndUploadRemovals(t *testing.T) {
	deps := newDeps(t)
	deps.UploadTerminalRetention = time.Hour
	admitUploadSession(t, deps, "upload-old", "idem-old")
	updateSessionTiming(t, deps, "upload-old", store.UploadCompleted, 2*time.Hour, 2*time.Hour)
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

func TestRunGCStatusAndFailureReporting(t *testing.T) {
	deps := newDeps(t)
	ctx := context.Background()
	if _, err := RunGC(ctx, deps); err != nil {
		t.Fatal(err)
	}
	row, err := deps.DB.GetMaintenanceStatus(ctx)
	if err != nil || row == nil {
		t.Fatalf("status = %+v, %v", row, err)
	}
	if row.Runs != 1 || row.Failures != 0 || row.LastError != "" ||
		row.LastRunAt == nil || row.LastSuccessAt == nil || row.ClaimToken != "" {
		t.Fatalf("status after success = %+v", row)
	}
	runner := &Runner{deps: deps}
	status := runner.Status(ctx)
	if status.Runs != 1 || status.Failures != 0 || status.LastError != "" ||
		status.LastRunAt == nil || status.LastSuccessAt == nil {
		t.Fatalf("runner status after success = %+v", status)
	}

	deps.SweepUploads = func(context.Context) (int, error) {
		return 0, errors.New("sweep failed")
	}
	if _, err := RunGC(ctx, deps); err == nil {
		t.Fatal("RunGC should report the task failure")
	}
	row, err = deps.DB.GetMaintenanceStatus(ctx)
	if err != nil || row == nil {
		t.Fatalf("status = %+v, %v", row, err)
	}
	if row.Runs != 2 || row.Failures != 1 || row.LastError == "" || row.LastSuccessAt == nil {
		t.Fatalf("status after failure = %+v", row)
	}
	status = runner.Status(ctx)
	if status.Runs != 2 || status.Failures != 1 || status.LastError == "" {
		t.Fatalf("runner status after failure = %+v", status)
	}
}

func TestLeaderAcquisitionReturnsAlreadyRunning(t *testing.T) {
	deps := newDeps(t)
	ctx := context.Background()
	held, err := deps.DB.Locks().TryAcquire(ctx, store.LockClassMaintenance, store.GCLeaderLockKey)
	if err != nil {
		t.Fatal(err)
	}
	_, err = RunGC(ctx, deps)
	var apiErr *apierr.Error
	if !errors.As(err, &apiErr) || apiErr.Status != 409 || apiErr.Message != "already_running" {
		t.Fatalf("RunGC while leader lock held = %v", err)
	}
	if err := held.Release(); err != nil {
		t.Fatal(err)
	}
	if _, err := RunGC(ctx, deps); err != nil {
		t.Fatalf("RunGC after leader lock release: %v", err)
	}
}

func TestStaleStatusRunIsReconciled(t *testing.T) {
	deps := newDeps(t)
	ctx := context.Background()
	if _, err := deps.DB.GetMaintenanceStatus(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := deps.DB.DB().ExecContext(ctx,
		`UPDATE maintenance_status
		 SET owner = 'dead-owner', run_id = 'stale-run', claim_token = 'stale-token',
		     holder_instance_id = '', holder_backend_pid = NULL,
		     holder_backend_start = NULL,
		     lease_expires_at = clock_timestamp() - interval '1 minute',
		     heartbeat_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	if _, err := RunGC(ctx, deps); err != nil {
		t.Fatal(err)
	}
	row, err := deps.DB.GetMaintenanceStatus(ctx)
	if err != nil || row == nil {
		t.Fatalf("status = %+v, %v", row, err)
	}
	if row.Runs != 1 || row.Failures != 1 || row.ClaimToken != "" {
		t.Fatalf("stale status should be counted as one interrupted run: %+v", row)
	}
}

func TestStaleLeaderBackendIsEvicted(t *testing.T) {
	dsn := testdb.DSN(t)
	deps := newDepsWithDSN(t, dsn, "maintenance-primary")
	ctx := context.Background()

	other, err := store.NewLockManager(dsn, 8, "stale-replica")
	if err != nil {
		t.Fatal(err)
	}
	held, err := other.TryAcquire(ctx, store.LockClassMaintenance, store.GCLeaderLockKey)
	if err != nil {
		other.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		held.Poison()
		_ = held.Release()
		other.Close()
	})
	holder, err := store.HolderFromLock(ctx, held)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := deps.DB.GetMaintenanceStatus(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := deps.DB.DB().ExecContext(ctx,
		`UPDATE maintenance_status
		 SET owner = $1, run_id = 'stale-run', claim_token = 'stale-token',
		     holder_instance_id = $2, holder_backend_pid = $3,
		     holder_backend_start = $4,
		     lease_expires_at = clock_timestamp() - interval '1 minute',
		     heartbeat_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE id = 1`,
		holder.InstanceID, holder.InstanceID, holder.BackendPID, holder.BackendStart); err != nil {
		t.Fatal(err)
	}
	if _, err := RunGC(ctx, deps); err != nil {
		t.Fatalf("RunGC after stale leader eviction: %v", err)
	}
	row, err := deps.DB.GetMaintenanceStatus(ctx)
	if err != nil || row == nil {
		t.Fatalf("status = %+v, %v", row, err)
	}
	if row.Runs != 1 || row.Failures < 1 || row.ClaimToken != "" {
		t.Fatalf("stale leader status = %+v", row)
	}
}

func TestRunTokenFenceRejectsStaleAndExpiredTokens(t *testing.T) {
	deps := newDeps(t)
	ctx := context.Background()
	old := time.Now().Add(-48 * time.Hour)
	orphan := writeDurableFile(t, deps, originalRel(t, deps, hash, "png"), old)
	tmpRel := "uploads/stale-session/stale.tmp"
	tmp := absTmpPath(t, deps, tmpRel)
	writeStoredFile(t, deps, tmp, old)

	if _, err := deps.DB.GetMaintenanceStatus(ctx); err != nil {
		t.Fatal(err)
	}
	setStatus := func(token, leaseSQL string) {
		t.Helper()
		if _, err := deps.DB.DB().ExecContext(ctx,
			`UPDATE maintenance_status
			 SET owner = 'test', run_id = 'run', claim_token = $1,
			     lease_expires_at = `+leaseSQL+`, updated_at = clock_timestamp()
			 WHERE id = 1`, token); err != nil {
			t.Fatal(err)
		}
	}

	setStatus("live-token", "clock_timestamp() + interval '1 hour'")
	removed, failed, err := ReconcileFiles(ctx, deps, "stale-token")
	if !errors.Is(err, store.ErrMaintenanceClaimLost) || removed != 0 || failed != 0 {
		t.Fatalf("stale token reconcile = %d/%d, %v", removed, failed, err)
	}
	if !deps.Storage.Exists(orphan) {
		t.Fatal("stale run token must not remove durable files")
	}
	removed, failed, err = SweepTemp(ctx, deps, "stale-token")
	if !errors.Is(err, store.ErrMaintenanceClaimLost) || removed != 0 || failed != 0 {
		t.Fatalf("stale token temp sweep = %d/%d, %v", removed, failed, err)
	}
	if !deps.Storage.Exists(tmp) {
		t.Fatal("stale run token must not remove scratch files")
	}

	setStatus("expired-token", "clock_timestamp() - interval '1 minute'")
	removed, failed, err = ReconcileFiles(ctx, deps, "expired-token")
	if !errors.Is(err, store.ErrMaintenanceClaimLost) || removed != 0 || failed != 0 {
		t.Fatalf("expired token reconcile = %d/%d, %v", removed, failed, err)
	}
	if !deps.Storage.Exists(orphan) {
		t.Fatal("expired run token must not remove durable files")
	}

	setStatus("live-token", "clock_timestamp() + interval '1 hour'")
	removed, failed, err = ReconcileFiles(ctx, deps, "live-token")
	if err != nil || removed != 1 || failed != 0 {
		t.Fatalf("live token reconcile = %d/%d, %v", removed, failed, err)
	}
	if deps.Storage.Exists(orphan) {
		t.Fatal("live run token should remove the orphan")
	}
	removed, failed, err = SweepTemp(ctx, deps, "live-token")
	if err != nil || removed != 1 || failed != 0 {
		t.Fatalf("live token temp sweep = %d/%d, %v", removed, failed, err)
	}
	if deps.Storage.Exists(tmp) {
		t.Fatal("live run token should remove the stale scratch file")
	}
}

func TestReconcileProtectsPendingPublicationStagedDerivativeAndQueuedDeletion(t *testing.T) {
	deps := newDeps(t)
	ctx := context.Background()
	runToken := liveRunToken(t, deps)
	old := time.Now().Add(-48 * time.Hour)

	pubRel := originalRel(t, deps, freshHash, "png")
	if err := deps.DB.CreatePendingPublication(ctx, pubRel, "publication-owner", "ingest", time.Minute); err != nil {
		t.Fatal(err)
	}
	publication := writeDurableFile(t, deps, pubRel, old)

	insertVideoBlob(t, deps, hash)
	claimed, err := deps.DB.ClaimDerivativeForOwner(
		ctx, "video", 5, "worker-1", time.Minute,
		func(blobID, claimToken, variant, format string) (string, string, error) {
			return deps.Storage.DerivativeTokenPaths(blobID, variant, format, claimToken)
		},
	)
	if err != nil || claimed == nil || claimed.StagedPath == nil || claimed.PublishedPath == nil {
		t.Fatalf("claim derivative = %+v, %v", claimed, err)
	}
	staged := writeDurableFile(t, deps, *claimed.StagedPath, old)
	published := writeDurableFile(t, deps, *claimed.PublishedPath, old)

	queuedBlob := insertBlobRow(t, deps, queuedHash, "png", store.KindImage)
	insertAssetFor(t, deps, secondID, queuedHash)
	if _, err := deps.DB.DeleteUnreferencedAsset(ctx, secondID); err != nil {
		t.Fatal(err)
	}
	queued := writeDurableFile(t, deps, queuedBlob.OriginalPath, old)

	orphan := writeDurableFile(t, deps, originalRel(t, deps, spareHash, "png"), old)

	removed, failed, err := ReconcileFiles(ctx, deps, runToken)
	if err != nil || failed != 0 || removed != 1 {
		t.Fatalf("reconcile = %d/%d, %v", removed, failed, err)
	}
	for name, path := range map[string]string{
		"pending publication":  publication,
		"staged derivative":    staged,
		"published derivative": published,
		"queued deletion":      queued,
	} {
		if !deps.Storage.Exists(path) {
			t.Fatalf("protected %s file was removed: %s", name, path)
		}
	}
	if deps.Storage.Exists(orphan) {
		t.Fatal("unprotected orphan file should be removed")
	}
}

func TestBackupHoldSkipsOrphanReconcileAndTempSweep(t *testing.T) {
	deps := newDeps(t)
	ctx := context.Background()
	runToken := liveRunToken(t, deps)
	old := time.Now().Add(-48 * time.Hour)
	durable := writeDurableFile(t, deps, originalRel(t, deps, hash, "png"), old)
	tmp := absTmpPath(t, deps, "uploads/stale/hold.tmp")
	writeStoredFile(t, deps, tmp, old)

	if _, err := deps.DB.AcquireBackupHold(ctx, "hold-1", "backup-test", time.Minute); err != nil {
		t.Fatal(err)
	}
	removed, failed, err := ReconcileFiles(ctx, deps, runToken)
	if err != nil || removed != 0 || failed != 0 {
		t.Fatalf("reconcile under hold = %d/%d, %v", removed, failed, err)
	}
	if !deps.Storage.Exists(durable) {
		t.Fatal("backup hold must block durable orphan removal")
	}
	removed, failed, err = SweepTemp(ctx, deps, runToken)
	if err != nil || removed != 0 || failed != 0 {
		t.Fatalf("temp sweep under hold = %d/%d, %v", removed, failed, err)
	}
	if !deps.Storage.Exists(tmp) {
		t.Fatal("backup hold must block scratch cleanup")
	}

	released, err := deps.DB.ReleaseBackupHold(ctx, "hold-1", "backup-test")
	if err != nil || !released {
		t.Fatalf("release hold = %v, %v", released, err)
	}
	removed, failed, err = ReconcileFiles(ctx, deps, runToken)
	if err != nil || removed != 1 || failed != 0 {
		t.Fatalf("reconcile after hold release = %d/%d, %v", removed, failed, err)
	}
	removed, failed, err = SweepTemp(ctx, deps, runToken)
	if err != nil || removed != 1 || failed != 0 {
		t.Fatalf("temp sweep after hold release = %d/%d, %v", removed, failed, err)
	}
	if deps.Storage.Exists(durable) || deps.Storage.Exists(tmp) {
		t.Fatal("files should be removed after the backup hold is released")
	}
}

func TestDrainFileDeletionsRespectsBackupHold(t *testing.T) {
	deps := newDeps(t)
	ctx := context.Background()
	blob := insertBlob(t, deps)
	insertAsset(t, deps, assetID)
	if _, err := deps.DB.DeleteUnreferencedAsset(ctx, assetID); err != nil {
		t.Fatal(err)
	}
	original := absDataPath(t, deps, blob.OriginalPath)
	writeStoredFile(t, deps, original, time.Now())
	ageFileDeletions(t, deps)

	if _, err := deps.DB.AcquireBackupHold(ctx, "hold-2", "backup-test", time.Minute); err != nil {
		t.Fatal(err)
	}
	removed, failed, err := DrainFileDeletions(ctx, deps, "")
	if err != nil || removed != 0 || failed != 1 {
		t.Fatalf("drain under hold = %d/%d, %v", removed, failed, err)
	}
	if !deps.Storage.Exists(original) {
		t.Fatal("backup hold must prevent unlink")
	}
	if pending, _ := deps.DB.CountFileDeletions(ctx); pending != 1 {
		t.Fatal("deletion intent must remain after hold skip")
	}
	if due, _ := deps.DB.ListDueFileDeletions(ctx, 10); len(due) != 1 {
		t.Fatalf("claim should be released for retry after hold: %+v", due)
	}

	if _, err := deps.DB.ReleaseBackupHold(ctx, "hold-2", "backup-test"); err != nil {
		t.Fatal(err)
	}
	removed, failed, err = DrainFileDeletions(ctx, deps, "")
	if err != nil || removed != 1 || failed != 0 {
		t.Fatalf("drain after hold release = %d/%d, %v", removed, failed, err)
	}
	if deps.Storage.Exists(original) {
		t.Fatal("file should be removed after the hold is released")
	}
	if pending, _ := deps.DB.CountFileDeletions(ctx); pending != 0 {
		t.Fatal("deletion intent should be completed")
	}
}

func TestCleanupGateSharedAndExclusive(t *testing.T) {
	deps := newDeps(t)
	ctx := context.Background()
	runToken := liveRunToken(t, deps)
	old := time.Now().Add(-48 * time.Hour)

	shared, err := deps.DB.Locks().AcquireShared(ctx, store.LockClassMaintenance, store.CleanupGateLockKey, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	first := writeDurableFile(t, deps, originalRel(t, deps, hash, "png"), old)
	removed, failed, err := ReconcileFiles(ctx, deps, runToken)
	if err != nil || removed != 1 || failed != 0 {
		_ = shared.Release()
		t.Fatalf("reconcile under shared gate = %d/%d, %v", removed, failed, err)
	}
	if deps.Storage.Exists(first) {
		_ = shared.Release()
		t.Fatal("shared cleanup gate should allow cleanup batches")
	}
	if err := shared.Release(); err != nil {
		t.Fatal(err)
	}

	exclusive, err := deps.DB.Locks().Acquire(ctx, store.LockClassMaintenance, store.CleanupGateLockKey, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	second := writeDurableFile(t, deps, originalRel(t, deps, freshHash, "png"), old)
	blockedCtx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	removed, failed, err = ReconcileFiles(blockedCtx, deps, runToken)
	cancel()
	if err == nil || removed != 0 || failed != 0 {
		_ = exclusive.Release()
		t.Fatalf("reconcile under exclusive gate = %d/%d, %v", removed, failed, err)
	}
	if !deps.Storage.Exists(second) {
		_ = exclusive.Release()
		t.Fatal("exclusive cleanup gate must block unlink")
	}
	if err := exclusive.Release(); err != nil {
		t.Fatal(err)
	}
	removed, failed, err = ReconcileFiles(ctx, deps, runToken)
	if err != nil || removed != 1 || failed != 0 {
		t.Fatalf("reconcile after exclusive gate release = %d/%d, %v", removed, failed, err)
	}
	if deps.Storage.Exists(second) {
		t.Fatal("file should be removed after the exclusive gate is released")
	}
}
