package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/testdb"
)

func pendingVideoPlans() []NewDerivative {
	opus, aac := "opus", "aac"
	av1, h264 := "av1", "h264"
	return []NewDerivative{
		{Variant: "av1", Format: "webm", Role: "video", Status: "pending", Mime: "video/webm", VideoCodec: &av1, AudioCodec: &opus},
		{Variant: "h264", Format: "mp4", Role: "video", Status: "pending", Mime: "video/mp4", VideoCodec: &h264, AudioCodec: &aac},
	}
}

func admitVideo(t *testing.T, db *Store, blobID, assetID string, limit int, transcodes []NewDerivative) (*MediaRow, error) {
	t.Helper()
	return db.AdmitIngest(context.Background(), IngestRequest{
		Blob: NewBlob{
			ID: blobID, Mime: "video/mp4", Ext: "mp4", Size: 100, Kind: KindVideo,
			OriginalPath: "originals/" + blobID + ".token.mp4",
		},
		Asset:       NewAsset{ID: assetID, BlobID: blobID, OriginalName: "clip.mp4", Visibility: VisibilityPublic},
		Transcodes:  transcodes,
		QueueLimits: map[string]int{"video": limit},
	})
}

func TestOpenInitializesCurrentSchemaIdempotently(t *testing.T) {
	dsn := testdb.DSN(t)
	for attempt := range 2 {
		s, err := Open(context.Background(), DBConfig{URL: dsn})
		if err != nil {
			t.Fatalf("open %d: %v", attempt, err)
		}
		rows, err := s.db.Query(`SELECT table_name FROM information_schema.tables WHERE table_schema = current_schema()`)
		if err != nil {
			t.Fatal(err)
		}
		tables := map[string]bool{}
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				t.Fatal(err)
			}
			tables[name] = true
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{
			"asset_refs", "assets", "backup_holds", "blobs", "derivatives",
			"file_deletions", "maintenance_status", "pending_publications",
			"rate_limits", "reference_tags", "settings", "settings_version",
			"tags", "upload_byte_rates", "upload_chunks", "upload_leases",
			"upload_sessions",
		} {
			if !tables[name] {
				t.Fatalf("open %d missing table %s: %v", attempt, name, tables)
			}
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAdmitIngestQueueAdmissionAndAtomicity(t *testing.T) {
	db := openTestStore(t)
	firstHash := "1111111111111111111111111111111111111111111111111111111111111111"
	secondHash := "2222222222222222222222222222222222222222222222222222222222222222"
	firstAsset := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	secondAsset := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	thirdAsset := "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"

	row, err := db.AdmitIngest(context.Background(), IngestRequest{
		Blob: NewBlob{
			ID: firstHash, Mime: "video/mp4", Ext: "mp4", Size: 100, Kind: KindVideo,
			OriginalPath: "originals/" + firstHash + ".token.mp4",
		},
		Asset:       NewAsset{ID: firstAsset, BlobID: firstHash, OriginalName: "a.mp4", Visibility: VisibilityPublic},
		Transcodes:  pendingVideoPlans(),
		QueueLimits: map[string]int{"video": 2},
	})
	if err != nil || row == nil || row.ID != firstAsset {
		t.Fatalf("first admission = %+v, %v", row, err)
	}

	_, err = db.AdmitIngest(context.Background(), IngestRequest{
		Blob: NewBlob{
			ID: secondHash, Mime: "video/mp4", Ext: "mp4", Size: 100, Kind: KindVideo,
			OriginalPath: "originals/" + secondHash + ".token.mp4",
		},
		Asset:       NewAsset{ID: secondAsset, BlobID: secondHash, OriginalName: "b.mp4", Visibility: VisibilityPublic},
		Transcodes:  pendingVideoPlans(),
		QueueLimits: map[string]int{"video": 2},
	})
	var queueErr *QueueFullError
	if !errors.As(err, &queueErr) || queueErr.Role != "video" {
		t.Fatalf("second admission error = %v", err)
	}
	if blob, _ := db.GetBlob(context.Background(), secondHash); blob != nil {
		t.Fatal("rejected admission must not insert a blob")
	}
	if media, _ := db.GetMedia(context.Background(), secondAsset); media != nil {
		t.Fatal("rejected admission must not insert an asset")
	}
	if rows, _ := db.ListDerivatives(context.Background(), secondHash); len(rows) != 0 {
		t.Fatalf("rejected admission must not insert derivatives: %+v", rows)
	}

	// Re-uploading identical bytes adds an asset but no new pending rows.
	row, err = db.AdmitIngest(context.Background(), IngestRequest{
		Blob: NewBlob{
			ID: firstHash, Mime: "video/mp4", Ext: "mp4", Size: 999, Kind: KindVideo,
			OriginalPath: "originals/" + firstHash + ".ignored.mp4",
		},
		Asset:       NewAsset{ID: thirdAsset, BlobID: firstHash, OriginalName: "dup.mp4", Visibility: VisibilityPublic},
		Transcodes:  pendingVideoPlans(),
		QueueLimits: map[string]int{"video": 2},
	})
	if err != nil || row == nil {
		t.Fatalf("duplicate admission = %+v, %v", row, err)
	}
	rows, err := db.ListDerivatives(context.Background(), firstHash)
	if err != nil || len(rows) != 2 {
		t.Fatalf("duplicate derivative rows = %+v, %v", rows, err)
	}

	// Fail both rows so a re-upload would reset them.
	for range 2 {
		claimed, claimErr := db.ClaimDerivativeForOwner(
			context.Background(), "video", 3, "worker", time.Minute, testPathFn,
		)
		if claimErr != nil || claimed == nil || claimed.ClaimToken == nil {
			t.Fatalf("claim for fail = %+v, %v", claimed, claimErr)
		}
		if err := db.FailDerivative(context.Background(), claimed.ID, *claimed.ClaimToken, "deterministic"); err != nil {
			t.Fatal(err)
		}
	}
	// Fill the queue with another blob so resetting failed rows would exceed the cap.
	_, err = db.AdmitIngest(context.Background(), IngestRequest{
		Blob: NewBlob{
			ID: secondHash, Mime: "video/mp4", Ext: "mp4", Size: 100, Kind: KindVideo,
			OriginalPath: "originals/" + secondHash + ".token.mp4",
		},
		Asset:       NewAsset{ID: secondAsset, BlobID: secondHash, OriginalName: "fill.mp4", Visibility: VisibilityPublic},
		Transcodes:  pendingVideoPlans(),
		QueueLimits: map[string]int{"video": 2},
	})
	if err != nil {
		t.Fatalf("fill admission: %v", err)
	}
	_, err = db.AdmitIngest(context.Background(), IngestRequest{
		Blob: NewBlob{
			ID: firstHash, Mime: "video/mp4", Ext: "mp4", Size: 100, Kind: KindVideo,
			OriginalPath: "originals/" + firstHash + ".token.mp4",
		},
		Asset:       NewAsset{ID: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd", BlobID: firstHash, OriginalName: "reset.mp4", Visibility: VisibilityPublic},
		Transcodes:  pendingVideoPlans(),
		QueueLimits: map[string]int{"video": 2},
	})
	if !errors.As(err, &queueErr) {
		t.Fatalf("reset over cap error = %v", err)
	}
	rows, _ = db.ListDerivatives(context.Background(), firstHash)
	for _, row := range rows {
		if row.Status != "failed" {
			t.Fatalf("failed row changed during rejected reset: %+v", row)
		}
	}
	// Raising the cap allows the reset with fresh attempts.
	_, err = db.AdmitIngest(context.Background(), IngestRequest{
		Blob: NewBlob{
			ID: firstHash, Mime: "video/mp4", Ext: "mp4", Size: 100, Kind: KindVideo,
			OriginalPath: "originals/" + firstHash + ".token.mp4",
		},
		Asset:       NewAsset{ID: "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee", BlobID: firstHash, OriginalName: "reset2.mp4", Visibility: VisibilityPublic},
		Transcodes:  pendingVideoPlans(),
		QueueLimits: map[string]int{"video": 4},
	})
	if err != nil {
		t.Fatalf("reset within cap: %v", err)
	}
	rows, _ = db.ListDerivatives(context.Background(), firstHash)
	for _, row := range rows {
		if row.Status != "pending" || row.Attempts != 0 || row.FailedAt != nil || row.ClaimToken != nil {
			t.Fatalf("reset row = %+v", row)
		}
	}
}

func TestAdmitIngestConcurrentIdenticalBlobQueuesSupersededOriginals(t *testing.T) {
	db := openTestStore(t)
	ctx := context.Background()
	hash := strings.Repeat("7", 64)
	const workers = 12
	start := make(chan struct{})
	origPaths := make([]string, workers)
	tokens := make([]string, workers)
	for index := 0; index < workers; index++ {
		origPaths[index] = fmt.Sprintf("originals/%s/token-%02d.png", hash, index)
		tokens[index] = fmt.Sprintf("ingesttoken%02d", index)
		if err := db.CreatePendingPublication(
			ctx, origPaths[index], tokens[index], "ingest", time.Minute,
		); err != nil {
			t.Fatalf("pending publication %d: %v", index, err)
		}
	}
	errs := make(chan error, workers)
	var wait sync.WaitGroup
	for index := 0; index < workers; index++ {
		index := index
		wait.Add(1)
		go func() {
			defer wait.Done()
			<-start
			_, err := db.AdmitIngest(ctx, IngestRequest{
				Blob: NewBlob{
					ID: hash, Mime: "image/png", Ext: "png", Size: 64, Kind: KindImage,
					OriginalPath: origPaths[index],
				},
				Asset: NewAsset{
					ID: fmt.Sprintf("%064x", index+1), BlobID: hash,
					OriginalName: fmt.Sprintf("dup-%d.png", index), Visibility: VisibilityPublic,
				},
				PendingPaths:         []string{origPaths[index]},
				PublicationToken:     tokens[index],
				PublicationOperation: "ingest",
			})
			if err != nil {
				errs <- err
			}
		}()
	}
	close(start)
	wait.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent admission failed: %v", err)
	}

	blob, err := db.GetBlob(ctx, hash)
	if err != nil || blob == nil {
		t.Fatalf("blob = %+v, %v", blob, err)
	}
	var assetCount int
	if err := db.DB().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM assets WHERE blob_id = $1`, hash,
	).Scan(&assetCount); err != nil {
		t.Fatal(err)
	}
	if assetCount != workers {
		t.Fatalf("asset count = %d, want %d", assetCount, workers)
	}
	deletions, err := db.ListFileDeletionPaths(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(deletions) != workers-1 {
		t.Fatalf("queued deletions = %d, want %d: %v", len(deletions), workers-1, deletions)
	}
	if deletions[blob.OriginalPath] {
		t.Fatalf("committed original %q must not be queued for deletion", blob.OriginalPath)
	}
	for _, path := range origPaths {
		if path == blob.OriginalPath {
			continue
		}
		if !deletions[path] {
			t.Fatalf("superseded original %q was not queued for deletion", path)
		}
	}
	pending, err := db.ListPendingPublications(ctx)
	if err != nil || len(pending) != 0 {
		t.Fatalf("pending publications = %+v, %v", pending, err)
	}
}

func TestDerivativeClaimsPublishQuotaAndABA(t *testing.T) {
	db := openTestStore(t)
	ctx := context.Background()
	hash := "3333333333333333333333333333333333333333333333333333333333333333"
	asset := "1212121212121212121212121212121212121212121212121212121212121212"
	if _, err := admitVideo(t, db, hash, asset, 8, pendingVideoPlans()); err != nil {
		t.Fatal(err)
	}

	// Priority: h264 before av1 within the video class; attempts increment on claim.
	first, err := db.ClaimDerivativeForOwner(ctx, "video", 3, "worker-a", time.Minute, testPathFn)
	if err != nil || first == nil || first.Variant != "h264" || first.Status != "running" ||
		first.Attempts != 1 || first.ClaimToken == nil || first.PublishedPath == nil || first.StagedPath == nil {
		t.Fatalf("first claim = %+v, %v", first, err)
	}
	second, err := db.ClaimDerivativeForOwner(ctx, "video", 3, "worker-a", time.Minute, testPathFn)
	if err != nil || second == nil || second.Variant != "av1" || second.Attempts != 1 {
		t.Fatalf("second claim = %+v, %v", second, err)
	}
	if third, err := db.ClaimDerivativeForOwner(ctx, "video", 3, "worker-a", time.Minute, testPathFn); err != nil || third != nil {
		t.Fatalf("third claim = %+v, %v", third, err)
	}

	// Wrong claim token cannot publish.
	width, height, duration := 1280, 720, int64(1000)
	size := int64(50)
	sha := strings.Repeat("b", 64)
	err = db.MarkDerivativeReady(ctx, MarkDerivativeReadyRequest{
		ID: first.ID, BlobID: hash, ClaimToken: "wrong-token",
		Mime: "video/mp4", Width: &width, Height: &height, DurationMs: &duration, Size: size, SHA256: sha,
	})
	if !errors.Is(err, ErrDerivativeClaimLost) {
		t.Fatalf("wrong token error = %v", err)
	}
	err = db.MarkDerivativeReady(ctx, MarkDerivativeReadyRequest{
		ID: first.ID, BlobID: hash, ClaimToken: *first.ClaimToken,
		Mime: "video/mp4", Width: &width, Height: &height, DurationMs: &duration,
		Size: size, SHA256: sha, MaxTotalBytes: 1000,
	})
	if err != nil {
		t.Fatalf("publish = %v", err)
	}
	ready, _ := db.GetDerivative(ctx, hash, "h264", "mp4")
	if ready == nil || ready.Status != "ready" || ready.Size == nil || *ready.Size != size ||
		ready.Width == nil || *ready.Width != 1280 || ready.DurationMs == nil || *ready.DurationMs != 1000 ||
		ready.PublishedPath == nil || *ready.PublishedPath == "" || ready.ClaimToken != nil ||
		ready.StagedPath != nil {
		t.Fatalf("ready row = %+v", ready)
	}
	// Republishing a ready row is a lost claim.
	if err := db.MarkDerivativeReady(ctx, MarkDerivativeReadyRequest{
		ID: first.ID, BlobID: hash, ClaimToken: *first.ClaimToken,
		Mime: "video/mp4", Size: size, SHA256: sha,
	}); !errors.Is(err, ErrDerivativeClaimLost) {
		t.Fatalf("republish error = %v", err)
	}

	// Quota failure marks the row failed without keeping the reserved path.
	err = db.MarkDerivativeReady(ctx, MarkDerivativeReadyRequest{
		ID: second.ID, BlobID: hash, ClaimToken: *second.ClaimToken,
		Mime: "video/webm", Size: size, SHA256: sha, MaxTotalBytes: 100 + size - 1,
	})
	if !errors.Is(err, ErrStorageQuotaExceeded) {
		t.Fatalf("quota publish = %v", err)
	}
	failed, _ := db.GetDerivative(ctx, hash, "av1", "webm")
	if failed == nil || failed.Status != "failed" || failed.LastError == nil ||
		*failed.LastError != "quota_exceeded" || failed.FailedAt == nil ||
		failed.PublishedPath != nil || failed.StagedPath != nil || failed.ClaimToken != nil {
		t.Fatalf("quota failed row = %+v", failed)
	}

	// Purging the blob invalidates an in-flight claim (ABA).
	abaHash := "4444444444444444444444444444444444444444444444444444444444444444"
	abaAsset := "3434343434343434343434343434343434343434343434343434343434343434"
	if _, err := admitVideo(t, db, abaHash, abaAsset, 8, pendingVideoPlans()); err != nil {
		t.Fatal(err)
	}
	claimed, err := db.ClaimDerivativeForOwner(ctx, "video", 3, "worker-a", time.Minute, testPathFn)
	if err != nil || claimed == nil || claimed.BlobID != abaHash {
		t.Fatalf("aba claim = %+v, %v", claimed, err)
	}
	if _, err := db.DeleteUnreferencedAsset(ctx, abaAsset); err != nil {
		t.Fatal(err)
	}
	err = db.MarkDerivativeReady(ctx, MarkDerivativeReadyRequest{
		ID: claimed.ID, BlobID: abaHash, ClaimToken: *claimed.ClaimToken,
		Mime: "video/mp4", Size: 1, SHA256: sha,
	})
	if !errors.Is(err, ErrDerivativeClaimLost) {
		t.Fatalf("aba publish error = %v", err)
	}
}

func TestDerivativeClaimLeaseReclaimAndAttemptCap(t *testing.T) {
	db := openTestStore(t)
	ctx := context.Background()
	hash := "4747474747474747474747474747474747474747474747474747474747474747"
	asset := "4848484848484848484848484848484848484848484848484848484848484848"
	if _, err := admitVideo(t, db, hash, asset, 8, pendingVideoPlans()[1:]); err != nil {
		t.Fatal(err)
	}
	first, err := db.ClaimDerivativeForOwner(ctx, "video", 2, "worker-a", time.Minute, testPathFn)
	if err != nil || first == nil || first.Attempts != 1 || first.ClaimToken == nil {
		t.Fatalf("first claim = %+v, %v", first, err)
	}
	// A live lease on the only row blocks re-claiming it.
	if blocked, err := db.ClaimDerivativeForOwner(ctx, "video", 2, "worker-b", time.Minute, testPathFn); err != nil || blocked != nil {
		t.Fatalf("live lease claim = %+v, %v", blocked, err)
	}
	if ok, err := db.HeartbeatDerivativeClaim(ctx, first.ID, *first.ClaimToken, time.Minute); err != nil || !ok {
		t.Fatalf("heartbeat = %v, %v", ok, err)
	}
	if _, err := db.db.Exec(
		`UPDATE derivatives SET lease_expires_at = clock_timestamp() - interval '1 second' WHERE id = $1`,
		first.ID,
	); err != nil {
		t.Fatal(err)
	}
	second, err := db.ClaimDerivativeForOwner(ctx, "video", 2, "worker-b", time.Minute, testPathFn)
	if err != nil || second == nil || second.ID != first.ID || second.Attempts != 2 ||
		second.ClaimToken == nil || *second.ClaimToken == *first.ClaimToken {
		t.Fatalf("takeover claim = %+v, %v", second, err)
	}
	if ok, err := db.HeartbeatDerivativeClaim(ctx, first.ID, *first.ClaimToken, time.Minute); err != nil || ok {
		t.Fatalf("stale heartbeat = %v, %v", ok, err)
	}
	if ok, err := db.ReleaseDerivativeClaim(ctx, first.ID, *first.ClaimToken); err != nil || ok {
		t.Fatalf("stale release = %v, %v", ok, err)
	}
	// Expire again and verify the attempt cap makes the row terminal failed.
	if _, err := db.db.Exec(
		`UPDATE derivatives SET lease_expires_at = clock_timestamp() - interval '1 second' WHERE id = $1`,
		first.ID,
	); err != nil {
		t.Fatal(err)
	}
	if capped, err := db.ClaimDerivativeForOwner(ctx, "video", 2, "worker-c", time.Minute, testPathFn); err != nil || capped != nil {
		t.Fatalf("capped claim = %+v, %v", capped, err)
	}
	row, _ := db.GetDerivative(ctx, hash, "h264", "mp4")
	if row == nil || row.Status != "failed" || row.FailedAt == nil ||
		row.LastError == nil || *row.LastError != "retry limit reached" ||
		row.ClaimToken != nil || row.StagedPath != nil || row.PublishedPath != nil {
		t.Fatalf("capped row = %+v", row)
	}
}

func TestFailDerivativeClaimReturnsToPendingUntilCap(t *testing.T) {
	db := openTestStore(t)
	ctx := context.Background()
	hash := "4949494949494949494949494949494949494949494949494949494949494949"
	asset := "5050505050505050505050505050505050505050505050505050505050505050"
	if _, err := admitVideo(t, db, hash, asset, 8, pendingVideoPlans()[1:]); err != nil {
		t.Fatal(err)
	}
	first, err := db.ClaimDerivativeForOwner(ctx, "video", 2, "worker", time.Minute, testPathFn)
	if err != nil || first == nil || first.ClaimToken == nil {
		t.Fatalf("first claim = %+v, %v", first, err)
	}
	terminal, err := db.FailDerivativeClaim(ctx, first.ID, *first.ClaimToken, "transient", 2)
	if err != nil || terminal {
		t.Fatalf("first failure = terminal %v, err %v", terminal, err)
	}
	row, _ := db.GetDerivative(ctx, hash, "h264", "mp4")
	if row == nil || row.Status != "pending" || row.LastError == nil || *row.LastError != "transient" ||
		row.ClaimToken != nil || row.PublishedPath != nil {
		t.Fatalf("pending retry row = %+v", row)
	}
	// Simulate elapsed backoff, then claim and fail at the cap.
	if _, err := db.db.Exec(
		`UPDATE derivatives SET updated_at = clock_timestamp() - interval '2 hours' WHERE id = $1`, first.ID,
	); err != nil {
		t.Fatal(err)
	}
	second, err := db.ClaimDerivativeForOwner(ctx, "video", 2, "worker", time.Minute, testPathFn)
	if err != nil || second == nil || second.Attempts != 2 || second.ClaimToken == nil {
		t.Fatalf("second claim = %+v, %v", second, err)
	}
	terminal, err = db.FailDerivativeClaim(ctx, second.ID, *second.ClaimToken, "still broken", 2)
	if err != nil || !terminal {
		t.Fatalf("second failure = terminal %v, err %v", terminal, err)
	}
	row, _ = db.GetDerivative(ctx, hash, "h264", "mp4")
	if row == nil || row.Status != "failed" || row.FailedAt == nil ||
		row.LastError == nil || *row.LastError != "still broken" || row.ClaimToken != nil {
		t.Fatalf("terminal failed row = %+v", row)
	}
}

func TestMarkDerivativeMissingClearsVideoOutputMetadata(t *testing.T) {
	db := openTestStore(t)
	hash := "5757575757575757575757575757575757575757575757575757575757575757"
	asset := "5858585858585858585858585858585858585858585858585858585858585858"
	if _, err := admitVideo(t, db, hash, asset, 8, pendingVideoPlans()); err != nil {
		t.Fatal(err)
	}
	claimed, err := db.ClaimDerivativeForOwner(
		context.Background(), "video", 3, "worker", time.Minute, testPathFn,
	)
	if err != nil || claimed == nil || claimed.ClaimToken == nil {
		t.Fatalf("claim = %+v, %v", claimed, err)
	}
	width, height, duration := 1280, 720, int64(2000)
	size := int64(50)
	if err := db.MarkDerivativeReady(context.Background(), MarkDerivativeReadyRequest{
		ID: claimed.ID, BlobID: hash, ClaimToken: *claimed.ClaimToken,
		Mime: "video/mp4", Width: &width, Height: &height, DurationMs: &duration,
		Size: size, SHA256: strings.Repeat("c", 64),
	}); err != nil {
		t.Fatal(err)
	}
	marked, err := db.MarkDerivativeMissing(context.Background(), claimed.ID)
	if err != nil || !marked {
		t.Fatalf("mark missing = %v, %v", marked, err)
	}
	row, err := db.GetDerivative(context.Background(), hash, "h264", "mp4")
	if err != nil || row == nil {
		t.Fatalf("row = %+v, %v", row, err)
	}
	if row.Status != "failed" || row.Width != nil || row.Height != nil ||
		row.DurationMs != nil || row.Size != nil || row.PublishedPath != nil ||
		row.LastError == nil || *row.LastError != "missing file" {
		t.Fatalf("missing video row kept output metadata: %+v", row)
	}
}

func TestDerivativeMissingStatsAndOutbox(t *testing.T) {
	db := openTestStore(t)
	ctx := context.Background()
	hash := "5555555555555555555555555555555555555555555555555555555555555555"
	asset := "5656565656565656565656565656565656565656565656565656565656565656"
	width, height := 640, 360
	posterSize := int64(10)
	posterPath := "derivatives/" + hash + "/poster.token.jpg"
	_, err := db.AdmitIngest(ctx, IngestRequest{
		Blob: NewBlob{
			ID: hash, Mime: "video/mp4", Ext: "mp4", Size: 100, Kind: KindVideo,
			OriginalPath: "originals/" + hash + ".token.mp4",
		},
		Asset:      NewAsset{ID: asset, BlobID: hash, OriginalName: "clip.mp4", Visibility: VisibilityPublic},
		Transcodes: pendingVideoPlans(),
		Posters: []NewDerivative{{
			Variant: "poster", Format: "jpg", Role: "poster", Status: "ready",
			Mime: "image/jpeg", Width: &width, Height: &height, Size: &posterSize,
			PublishedPath: &posterPath, SHA256: stringPointer(strings.Repeat("d", 64)),
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	readyPoster, _ := db.GetDerivative(ctx, hash, "poster", "jpg")
	if readyPoster == nil || readyPoster.Status != "ready" {
		t.Fatalf("poster row = %+v", readyPoster)
	}
	marked, err := db.MarkDerivativeMissing(ctx, readyPoster.ID)
	if err != nil || !marked {
		t.Fatalf("mark missing = %v, %v", marked, err)
	}
	readyPoster, _ = db.GetDerivative(ctx, hash, "poster", "jpg")
	if readyPoster.Status != "failed" || readyPoster.LastError == nil || *readyPoster.LastError != "missing file" ||
		readyPoster.Width == nil || *readyPoster.Width != 640 || readyPoster.Height == nil ||
		*readyPoster.Height != 360 || readyPoster.Size != nil || readyPoster.PublishedPath != nil {
		t.Fatalf("missing row = %+v", readyPoster)
	}
	marked, _ = db.MarkDerivativeMissing(ctx, readyPoster.ID)
	if marked {
		t.Fatal("second mark should be a no-op")
	}

	// Only ready rows own files; pending rows do not enqueue derivative paths.
	counts, err := db.DerivativeStats(ctx)
	if err != nil || counts.Pending != 2 || counts.Failed != 1 || counts.Ready != 0 || counts.Bytes != 0 {
		t.Fatalf("stats = %+v, %v", counts, err)
	}
	// Make one derivative ready to verify outbox enqueues only ready files.
	claimed, err := db.ClaimDerivativeForOwner(ctx, "video", 3, "worker", time.Minute, testPathFn)
	if err != nil || claimed == nil || claimed.ClaimToken == nil {
		t.Fatalf("claim = %+v, %v", claimed, err)
	}
	derivativeSize := int64(12)
	if err := db.MarkDerivativeReady(ctx, MarkDerivativeReadyRequest{
		ID: claimed.ID, BlobID: hash, ClaimToken: *claimed.ClaimToken,
		Mime: "video/mp4", Size: derivativeSize, SHA256: strings.Repeat("e", 64),
	}); err != nil {
		t.Fatal(err)
	}
	readyVideo, _ := db.GetDerivative(ctx, hash, claimed.Variant, claimed.Format)
	if readyVideo == nil || readyVideo.Status != "ready" || readyVideo.PublishedPath == nil {
		t.Fatalf("ready video = %+v", readyVideo)
	}
	result, err := db.DeleteUnreferencedAsset(ctx, asset)
	if err != nil || !result.BlobPurged {
		t.Fatalf("delete = %+v, %v", result, err)
	}
	backdateFileDeletions(t, db)
	items, err := db.ListDueFileDeletions(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]int{}
	for _, item := range items {
		kinds[item.Kind]++
	}
	if kinds["original"] != 1 || kinds["derivative"] != 1 {
		t.Fatalf("outbox kinds = %v (%+v)", kinds, items)
	}
	for _, item := range items {
		if item.Kind == "derivative" && item.Path != *readyVideo.PublishedPath {
			t.Fatalf("unexpected derivative outbox path = %q, want %q", item.Path, *readyVideo.PublishedPath)
		}
	}
}

func TestEnsureAndClaimImageDerivativeAndQuota(t *testing.T) {
	db := openTestStore(t)
	ctx := context.Background()
	hash := "6666666666666666666666666666666666666666666666666666666666666666"
	if _, err := db.InsertBlob(ctx, NewBlob{
		ID: hash, Mime: "image/png", Ext: "png", Size: 100, Kind: KindImage,
		OriginalPath: "originals/" + hash + ".token.png",
	}); err != nil {
		t.Fatal(err)
	}
	first, claimed, err := db.EnsureAndClaimImageDerivative(
		ctx, hash, "thumb", "jpg", "image/jpeg", "worker", 5, time.Minute, testPathFn,
	)
	if err != nil || first == nil || !claimed || first.Status != "running" || first.ClaimToken == nil {
		t.Fatalf("first ensure/claim = %+v, claimed=%v, %v", first, claimed, err)
	}
	// Another poll while the claim is live returns the existing row unchanged
	// and does not claim it again.
	same, claimed, err := db.EnsureAndClaimImageDerivative(
		ctx, hash, "thumb", "jpg", "image/jpeg", "other", 5, time.Minute, testPathFn,
	)
	if err != nil || same == nil || claimed || same.ID != first.ID || same.ClaimToken == nil ||
		*same.ClaimToken != *first.ClaimToken {
		t.Fatalf("live ensure/claim = %+v, claimed=%v, %v", same, claimed, err)
	}
	width, height := 10, 10
	if err := db.MarkDerivativeReady(ctx, MarkDerivativeReadyRequest{
		ID: first.ID, BlobID: hash, ClaimToken: *first.ClaimToken,
		Mime: "image/jpeg", Width: &width, Height: &height, Size: 50,
		SHA256: strings.Repeat("f", 64), MaxTotalBytes: 200,
	}); err != nil {
		t.Fatalf("publish image derivative = %v", err)
	}
	ready, _ := db.GetDerivative(ctx, hash, "thumb", "jpg")
	if ready == nil || ready.Status != "ready" || ready.Size == nil || *ready.Size != 50 {
		t.Fatalf("ready image row = %+v", ready)
	}

	quotaRow, claimed, err := db.EnsureAndClaimImageDerivative(
		ctx, hash, "small", "webp", "image/webp", "worker", 5, time.Minute, testPathFn,
	)
	if err != nil || quotaRow == nil || !claimed || quotaRow.Status != "running" || quotaRow.ClaimToken == nil {
		t.Fatalf("quota claim = %+v, %v", quotaRow, err)
	}
	err = db.MarkDerivativeReady(ctx, MarkDerivativeReadyRequest{
		ID: quotaRow.ID, BlobID: hash, ClaimToken: *quotaRow.ClaimToken,
		Mime: "image/webp", Width: &width, Height: &height, Size: 10,
		SHA256: strings.Repeat("1", 64), MaxTotalBytes: 120,
	})
	if !errors.Is(err, ErrStorageQuotaExceeded) {
		t.Fatalf("quota publish = %v", err)
	}
	failed, _ := db.GetDerivative(ctx, hash, "small", "webp")
	if failed == nil || failed.Status != "failed" || failed.LastError == nil ||
		*failed.LastError != "quota_exceeded" || failed.PublishedPath != nil {
		t.Fatalf("quota row = %+v", failed)
	}
}
