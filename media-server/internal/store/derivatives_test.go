package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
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
		Blob:        NewBlob{ID: blobID, Mime: "video/mp4", Ext: "mp4", Size: 100, Kind: KindVideo},
		Asset:       NewAsset{ID: assetID, BlobID: blobID, OriginalName: "clip.mp4", Visibility: VisibilityPublic},
		Transcodes:  transcodes,
		QueueLimits: map[string]int{"video": limit},
	})
}

func TestOpenValidatesCurrentTableShapeWithoutVersionTracking(t *testing.T) {
	dir := t.TempDir()

	// A fresh database initializes the current schema and leaves user_version
	// untouched because the media store no longer tracks schema versions.
	freshPath := filepath.Join(dir, "fresh.db")
	fresh, err := Open(freshPath)
	if err != nil {
		t.Fatalf("fresh open: %v", err)
	}
	var version int
	if err := fresh.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != 0 {
		t.Fatalf("fresh user_version = %d, want 0", version)
	}
	tables := map[string]bool{}
	rows, err := fresh.db.Query(
		`SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'`,
	)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		tables[name] = true
	}
	_ = rows.Close()
	if !tables["upload_sessions"] || tables["upload_grants"] {
		t.Fatalf("fresh tables = %v", tables)
	}
	if err := fresh.Close(); err != nil {
		t.Fatal(err)
	}

	// A current-shape database is accepted even if user_version contains an
	// unrelated value: the guard validates tables, not a version number.
	raw, err := sql.Open("sqlite", "file:"+freshPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec("PRAGMA user_version = 99"); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(freshPath)
	if err != nil {
		t.Fatalf("current-shape reopen: %v", err)
	}
	_ = reopened.Close()

	// Old grant tables are rejected with the fresh-data error.
	oldPath := filepath.Join(dir, "old.db")
	raw, err = sql.Open("sqlite", "file:"+oldPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec("CREATE TABLE upload_grants (jti TEXT PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}
	_ = raw.Close()
	if _, err := Open(oldPath); !errors.Is(err, ErrIncompatibleSchema) {
		t.Fatalf("old shape error = %v", err)
	}

	// A missing required table is rejected.
	missingPath := filepath.Join(dir, "missing.db")
	missing, err := Open(missingPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := missing.db.Exec("DROP TABLE upload_sessions"); err != nil {
		t.Fatal(err)
	}
	_ = missing.Close()
	if _, err := Open(missingPath); !errors.Is(err, ErrIncompatibleSchema) {
		t.Fatalf("missing table error = %v", err)
	}

	// An unexpected extra user table is rejected.
	extraPath := filepath.Join(dir, "extra.db")
	extra, err := Open(extraPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := extra.db.Exec("CREATE TABLE upload_grants (jti TEXT PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}
	_ = extra.Close()
	if _, err := Open(extraPath); !errors.Is(err, ErrIncompatibleSchema) {
		t.Fatalf("extra table error = %v", err)
	}
}

func TestAdmitIngestQueueAdmissionAndAtomicity(t *testing.T) {
	db := openTestStore(t)
	firstHash := "1111111111111111111111111111111111111111111111111111111111111111"
	secondHash := "2222222222222222222222222222222222222222222222222222222222222222"
	firstAsset := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	secondAsset := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	thirdAsset := "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"

	publishedFirst := 0
	row, err := db.AdmitIngest(context.Background(), IngestRequest{
		Blob:        NewBlob{ID: firstHash, Mime: "video/mp4", Ext: "mp4", Size: 100, Kind: KindVideo},
		Asset:       NewAsset{ID: firstAsset, BlobID: firstHash, OriginalName: "a.mp4", Visibility: VisibilityPublic},
		Transcodes:  pendingVideoPlans(),
		QueueLimits: map[string]int{"video": 2},
		Publish:     func() error { publishedFirst++; return nil },
	})
	if err != nil || row == nil || row.ID != firstAsset {
		t.Fatalf("first admission = %+v, %v", row, err)
	}
	if publishedFirst != 1 {
		t.Fatalf("first publish calls = %d", publishedFirst)
	}

	publishedSecond := 0
	_, err = db.AdmitIngest(context.Background(), IngestRequest{
		Blob:        NewBlob{ID: secondHash, Mime: "video/mp4", Ext: "mp4", Size: 100, Kind: KindVideo},
		Asset:       NewAsset{ID: secondAsset, BlobID: secondHash, OriginalName: "b.mp4", Visibility: VisibilityPublic},
		Transcodes:  pendingVideoPlans(),
		QueueLimits: map[string]int{"video": 2},
		Publish:     func() error { publishedSecond++; return nil },
	})
	var queueErr *QueueFullError
	if !errors.As(err, &queueErr) || queueErr.Role != "video" {
		t.Fatalf("second admission error = %v", err)
	}
	if publishedSecond != 0 {
		t.Fatal("rejected admission must not publish files")
	}
	if blob, _ := db.GetBlob(context.Background(), secondHash); blob != nil {
		t.Fatal("rejected admission must not insert a blob")
	}
	if media, _ := db.GetMedia(context.Background(), secondAsset); media != nil {
		t.Fatal("rejected admission must not insert an asset")
	}

	// Re-uploading identical bytes adds an asset but no new pending rows.
	row, err = db.AdmitIngest(context.Background(), IngestRequest{
		Blob:        NewBlob{ID: firstHash, Mime: "video/mp4", Ext: "mp4", Size: 999, Kind: KindVideo},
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

	// Failed rows are reset on identical-byte re-upload, subject to admission.
	for _, variant := range []struct{ v, f string }{{"h264", "mp4"}, {"av1", "webm"}} {
		claimed, err := db.ClaimDerivative(context.Background(), "video", 3)
		if err != nil || claimed == nil {
			t.Fatalf("claim for fail = %+v, %v", claimed, err)
		}
		if err := db.FailDerivative(context.Background(), claimed.ID, *claimed.ClaimToken, "deterministic"); err != nil {
			t.Fatal(err)
		}
		_ = variant
	}
	// Fill the queue with another blob so resetting failed rows would exceed the cap.
	fillHash := secondHash
	fillAsset := secondAsset
	_, err = db.AdmitIngest(context.Background(), IngestRequest{
		Blob:        NewBlob{ID: fillHash, Mime: "video/mp4", Ext: "mp4", Size: 100, Kind: KindVideo},
		Asset:       NewAsset{ID: fillAsset, BlobID: fillHash, OriginalName: "fill.mp4", Visibility: VisibilityPublic},
		Transcodes:  pendingVideoPlans(),
		QueueLimits: map[string]int{"video": 2},
	})
	if err != nil {
		t.Fatalf("fill admission: %v", err)
	}
	_, err = db.AdmitIngest(context.Background(), IngestRequest{
		Blob:        NewBlob{ID: firstHash, Mime: "video/mp4", Ext: "mp4", Size: 100, Kind: KindVideo},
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
		Blob:        NewBlob{ID: firstHash, Mime: "video/mp4", Ext: "mp4", Size: 100, Kind: KindVideo},
		Asset:       NewAsset{ID: "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee", BlobID: firstHash, OriginalName: "reset2.mp4", Visibility: VisibilityPublic},
		Transcodes:  pendingVideoPlans(),
		QueueLimits: map[string]int{"video": 4},
	})
	if err != nil {
		t.Fatalf("reset within cap: %v", err)
	}
	rows, _ = db.ListDerivatives(context.Background(), firstHash)
	for _, row := range rows {
		if row.Status != "pending" || row.Attempts != 0 {
			t.Fatalf("reset row = %+v", row)
		}
	}
}

func TestDerivativeClaimsPublishQuotaAndABA(t *testing.T) {
	db := openTestStore(t)
	hash := "3333333333333333333333333333333333333333333333333333333333333333"
	asset := "1212121212121212121212121212121212121212121212121212121212121212"
	if _, err := admitVideo(t, db, hash, asset, 8, pendingVideoPlans()); err != nil {
		t.Fatal(err)
	}

	// Priority: h264 before av1 within the video class.
	first, err := db.ClaimDerivative(context.Background(), "video", 3)
	if err != nil || first == nil || first.Variant != "h264" || first.Status != "running" || first.Attempts != 1 {
		t.Fatalf("first claim = %+v, %v", first, err)
	}
	second, err := db.ClaimDerivative(context.Background(), "video", 3)
	if err != nil || second == nil || second.Variant != "av1" || second.Attempts != 1 {
		t.Fatalf("second claim = %+v, %v", second, err)
	}
	if third, err := db.ClaimDerivative(context.Background(), "video", 3); err != nil || third != nil {
		t.Fatalf("third claim = %+v, %v", third, err)
	}

	// Wrong claim token cannot publish.
	width, height, duration := 1280, 720, int64(1000)
	size := int64(50)
	err = db.PublishDerivative(context.Background(), PublishDerivativeRequest{
		ID: first.ID, BlobID: hash, ClaimToken: "wrong-token",
		Mime: "video/mp4", Width: &width, Height: &height, DurationMs: &duration, Size: size,
	})
	if !errors.Is(err, ErrDerivativeClaimLost) {
		t.Fatalf("wrong token error = %v", err)
	}
	published := false
	err = db.PublishDerivative(context.Background(), PublishDerivativeRequest{
		ID: first.ID, BlobID: hash, ClaimToken: *first.ClaimToken,
		Mime: "video/mp4", Width: &width, Height: &height, DurationMs: &duration, Size: size,
		MaxTotalBytes: 1000,
		Publish:       func() error { published = true; return nil },
	})
	if err != nil || !published {
		t.Fatalf("publish = %v, published=%v", err, published)
	}
	ready, _ := db.GetDerivative(context.Background(), hash, "h264", "mp4")
	if ready == nil || ready.Status != "ready" || ready.Size == nil || *ready.Size != size ||
		ready.Width == nil || *ready.Width != 1280 || ready.DurationMs == nil || *ready.DurationMs != 1000 {
		t.Fatalf("ready row = %+v", ready)
	}
	// Republishing a ready row is a lost claim.
	err = db.PublishDerivative(context.Background(), PublishDerivativeRequest{
		ID: first.ID, BlobID: hash, ClaimToken: *first.ClaimToken, Size: size,
	})
	if !errors.Is(err, ErrDerivativeClaimLost) {
		t.Fatalf("republish error = %v", err)
	}

	// Quota failure marks the row failed without publishing.
	quotaPublished := false
	err = db.PublishDerivative(context.Background(), PublishDerivativeRequest{
		ID: second.ID, BlobID: hash, ClaimToken: *second.ClaimToken,
		Mime: "video/webm", Size: size, MaxTotalBytes: 100 + size - 1,
		Publish: func() error { quotaPublished = true; return nil },
	})
	if !errors.Is(err, ErrStorageQuotaExceeded) || quotaPublished {
		t.Fatalf("quota publish = %v, published=%v", err, quotaPublished)
	}
	failed, _ := db.GetDerivative(context.Background(), hash, "av1", "webm")
	if failed == nil || failed.Status != "failed" || failed.LastError == nil || *failed.LastError != "quota_exceeded" {
		t.Fatalf("quota failed row = %+v", failed)
	}

	// Purging the blob invalidates an in-flight claim (ABA).
	abaHash := "4444444444444444444444444444444444444444444444444444444444444444"
	abaAsset := "3434343434343434343434343434343434343434343434343434343434343434"
	if _, err := admitVideo(t, db, abaHash, abaAsset, 8, pendingVideoPlans()); err != nil {
		t.Fatal(err)
	}
	claimed, err := db.ClaimDerivative(context.Background(), "video", 3)
	if err != nil || claimed == nil || claimed.BlobID != abaHash {
		t.Fatalf("aba claim = %+v, %v", claimed, err)
	}
	if _, err := db.DeleteUnreferencedAsset(context.Background(), abaAsset); err != nil {
		t.Fatal(err)
	}
	err = db.PublishDerivative(context.Background(), PublishDerivativeRequest{
		ID: claimed.ID, BlobID: abaHash, ClaimToken: *claimed.ClaimToken,
		Mime: "video/mp4", Size: 1,
	})
	if !errors.Is(err, ErrDerivativeClaimLost) {
		t.Fatalf("aba publish error = %v", err)
	}
}

func TestMarkDerivativeMissingClearsVideoOutputMetadata(t *testing.T) {
	db := openTestStore(t)
	hash := "5757575757575757575757575757575757575757575757575757575757575757"
	asset := "5858585858585858585858585858585858585858585858585858585858585858"
	if _, err := admitVideo(t, db, hash, asset, 8, pendingVideoPlans()); err != nil {
		t.Fatal(err)
	}
	claimed, err := db.ClaimDerivative(context.Background(), "video", 3)
	if err != nil || claimed == nil {
		t.Fatalf("claim = %+v, %v", claimed, err)
	}
	width, height, duration := 1280, 720, int64(2000)
	size := int64(50)
	if err := db.PublishDerivative(context.Background(), PublishDerivativeRequest{
		ID: claimed.ID, BlobID: hash, ClaimToken: *claimed.ClaimToken,
		Mime: "video/mp4", Width: &width, Height: &height, DurationMs: &duration, Size: size,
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
		row.DurationMs != nil || row.Size != nil {
		t.Fatalf("missing video row kept output metadata: %+v", row)
	}
}

func TestDerivativeRecoveryMissingAndOutbox(t *testing.T) {
	db := openTestStore(t)
	hash := "5555555555555555555555555555555555555555555555555555555555555555"
	asset := "5656565656565656565656565656565656565656565656565656565656565656"
	width, height := 640, 360
	posterSize := int64(10)
	_, err := db.AdmitIngest(context.Background(), IngestRequest{
		Blob:       NewBlob{ID: hash, Mime: "video/mp4", Ext: "mp4", Size: 100, Kind: KindVideo},
		Asset:      NewAsset{ID: asset, BlobID: hash, OriginalName: "clip.mp4", Visibility: VisibilityPublic},
		Transcodes: pendingVideoPlans(),
		Posters: []NewDerivative{{
			Variant: "poster", Format: "jpg", Role: "poster", Status: "ready",
			Mime: "image/jpeg", Width: &width, Height: &height, Size: &posterSize,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := db.ClaimDerivative(context.Background(), "video", 3)
	if err != nil || claimed == nil {
		t.Fatal(err)
	}
	// Force the second row running at the attempt cap.
	if _, err := db.db.Exec(
		`UPDATE derivatives SET status = 'running', attempts = 3, claim_token = 'x'
		 WHERE blob_id = ? AND variant = 'av1'`, hash,
	); err != nil {
		t.Fatal(err)
	}
	reset, failed, err := db.RecoverInterruptedDerivatives(context.Background(), 3)
	if err != nil || reset != 1 || failed != 1 {
		t.Fatalf("recovery = reset %d failed %d err %v", reset, failed, err)
	}
	first, _ := db.GetDerivative(context.Background(), hash, "h264", "mp4")
	if first.Status != "pending" || first.ClaimToken != nil {
		t.Fatalf("recovered pending row = %+v", first)
	}
	second, _ := db.GetDerivative(context.Background(), hash, "av1", "webm")
	if second.Status != "failed" || second.LastError == nil {
		t.Fatalf("exhausted row = %+v", second)
	}

	ready, _ := db.GetDerivative(context.Background(), hash, "poster", "jpg")
	marked, err := db.MarkDerivativeMissing(context.Background(), ready.ID)
	if err != nil || !marked {
		t.Fatalf("mark missing = %v, %v", marked, err)
	}
	ready, _ = db.GetDerivative(context.Background(), hash, "poster", "jpg")
	if ready.Status != "failed" || ready.LastError == nil || *ready.LastError != "missing file" ||
		ready.Width == nil || *ready.Width != 640 || ready.Height == nil || *ready.Height != 360 || ready.Size != nil {
		t.Fatalf("missing row = %+v", ready)
	}
	marked, _ = db.MarkDerivativeMissing(context.Background(), ready.ID)
	if marked {
		t.Fatal("second mark should be a no-op")
	}

	// Only ready rows own files; pending rows do not enqueue derivative paths.
	counts, err := db.DerivativeStats(context.Background())
	if err != nil || counts.Pending != 1 || counts.Failed != 2 || counts.Bytes != 0 {
		t.Fatalf("stats = %+v, %v", counts, err)
	}
	// Make one derivative ready to verify outbox enqueues only ready files.
	if err := db.UpsertReadyImageDerivative(context.Background(), hash, "poster", "webp", "image/webp", 640, 360, 12); err != nil {
		t.Fatal(err)
	}
	result, err := db.DeleteUnreferencedAsset(context.Background(), asset)
	if err != nil || !result.BlobPurged {
		t.Fatalf("delete = %+v, %v", result, err)
	}
	items, err := db.ListDueFileDeletions(context.Background(), 10)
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
		if item.Kind == "derivative" && filepath.Base(item.Path) != "poster.webp" {
			t.Fatalf("unexpected derivative outbox path = %q", item.Path)
		}
	}
}

func TestPublishImageDerivativeEnforcesQuota(t *testing.T) {
	db := openTestStore(t)
	hash := "6666666666666666666666666666666666666666666666666666666666666666"
	if _, err := db.InsertBlob(context.Background(), NewBlob{
		ID: hash, Mime: "image/png", Ext: "png", Size: 100, Kind: KindImage,
	}); err != nil {
		t.Fatal(err)
	}
	published := false
	err := db.PublishImageDerivative(context.Background(), PublishImageDerivativeRequest{
		BlobID: hash, Variant: "thumb", Format: "jpg", Mime: "image/jpeg",
		Width: 10, Height: 10, Size: 50, MaxTotalBytes: 120,
		Publish: func() error { published = true; return nil },
	})
	if !errors.Is(err, ErrStorageQuotaExceeded) || published {
		t.Fatalf("quota publish = %v published=%v", err, published)
	}
	row, err := db.GetDerivative(context.Background(), hash, "thumb", "jpg")
	if err != nil || row == nil || row.Status != "failed" || row.LastError == nil || *row.LastError != "quota_exceeded" {
		t.Fatalf("quota row = %+v, %v", row, err)
	}
	if err := db.PublishImageDerivative(context.Background(), PublishImageDerivativeRequest{
		BlobID: hash, Variant: "thumb", Format: "jpg", Mime: "image/jpeg",
		Width: 10, Height: 10, Size: 50, MaxTotalBytes: 200,
		Publish: func() error { published = true; return nil },
	}); err != nil || !published {
		t.Fatalf("within quota publish = %v published=%v", err, published)
	}
	row, _ = db.GetDerivative(context.Background(), hash, "thumb", "jpg")
	if row == nil || row.Status != "ready" || row.Size == nil || *row.Size != 50 {
		t.Fatalf("ready image row = %+v", row)
	}
	// Replacement counts only the size delta against the quota.
	if err := db.PublishImageDerivative(context.Background(), PublishImageDerivativeRequest{
		BlobID: hash, Variant: "thumb", Format: "jpg", Mime: "image/jpeg",
		Width: 10, Height: 10, Size: 90, MaxTotalBytes: 200,
		Publish: func() error { return nil },
	}); err != nil {
		t.Fatalf("replacement publish = %v", err)
	}
}
