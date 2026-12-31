package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/testdb"
)

const testHash = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
const testAsset = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
const secondAsset = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"

func testHolder() FinishLeaseHolder {
	return FinishLeaseHolder{
		InstanceID:   "test-instance",
		BackendPID:   4242,
		BackendStart: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
	}
}

func testPathFn(blobID, token, variant, format string) (string, string, error) {
	staged := fmt.Sprintf("derivatives/%s/%s.%s.%s.staged", blobID, variant, format, token)
	published := fmt.Sprintf("derivatives/%s/%s.%s.%s", blobID, variant, format, token)
	return staged, published, nil
}

func backdateFileDeletions(t *testing.T, db *Store) {
	t.Helper()
	if _, err := db.db.Exec(
		`UPDATE file_deletions SET created_at = clock_timestamp() - interval '2 minutes'`,
	); err != nil {
		t.Fatal(err)
	}
}

func openTestStore(t *testing.T) *Store {
	t.Helper()
	db, err := Open(context.Background(), DBConfig{
		URL:        testdb.DSN(t),
		InstanceID: "test-instance",
	})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func intPtr(value int) *int { return &value }

func insertAsset(t *testing.T, db *Store, id, visibility string) *MediaRow {
	t.Helper()
	if _, err := db.InsertBlob(context.Background(), NewBlob{
		ID: testHash, Mime: "image/png", Ext: "png", Size: 123,
		Width: intPtr(10), Height: intPtr(20), Kind: KindImage,
		OriginalPath: "originals/" + testHash + ".token.png",
	}); err != nil {
		t.Fatal(err)
	}
	row, err := db.InsertAsset(context.Background(), NewAsset{
		ID: id, BlobID: testHash, OriginalName: "photo.png", Visibility: Visibility(visibility),
	})
	if err != nil {
		t.Fatal(err)
	}
	return row
}

func reference(t *testing.T, db *Store, namespace, key, assetID string) *Reference {
	t.Helper()
	ref, _, err := db.PutReference(context.Background(), NewReference{
		Namespace: namespace,
		Key:       key,
		AssetID:   assetID,
		Payload:   []byte(`{"label":"test"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	return ref
}

func markImageDerivativeReady(t *testing.T, db *Store, blobID, variant, format, mime string, size int64) *DerivativeRow {
	t.Helper()
	row, _, err := db.EnsureAndClaimImageDerivative(
		context.Background(), blobID, variant, format, mime,
		"test-worker", 5, time.Minute, testPathFn,
	)
	if err != nil || row == nil || row.Status != "running" || row.ClaimToken == nil {
		t.Fatalf("claim image derivative = %+v, %v", row, err)
	}
	width, height := 10, 10
	if err := db.MarkDerivativeReady(context.Background(), MarkDerivativeReadyRequest{
		ID: row.ID, BlobID: blobID, ClaimToken: *row.ClaimToken, Mime: mime,
		Width: &width, Height: &height, Size: size,
		SHA256: strings.Repeat("a", 64),
	}); err != nil {
		t.Fatalf("mark image derivative ready: %v", err)
	}
	ready, err := db.GetDerivative(context.Background(), blobID, variant, format)
	if err != nil || ready == nil {
		t.Fatalf("ready image derivative = %+v, %v", ready, err)
	}
	return ready
}

func TestStoreHonorsCanceledContext(t *testing.T) {
	db := openTestStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := db.GetBlob(ctx, testHash); !errors.Is(err, context.Canceled) {
		t.Fatalf("GetBlob error = %v, want context.Canceled", err)
	}
	if db.Ping(ctx) {
		t.Fatal("Ping with a canceled context succeeded")
	}
	if err := db.SetSettings(ctx, map[string]string{"rate_limit_public": "10"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("SetSettings error = %v, want context.Canceled", err)
	}
	if value, err := db.GetSetting(context.Background(), "rate_limit_public"); err != nil || value != nil {
		t.Fatalf("canceled SetSettings wrote a row: value=%v err=%v", value, err)
	}
}

func TestInsertReadListRequiresReference(t *testing.T) {
	db := openTestStore(t)
	row := insertAsset(t, db, testAsset, "public")
	if row.ID != testAsset || row.BlobID != testHash || row.Width == nil || *row.Width != 10 {
		t.Fatalf("unexpected row: %+v", row)
	}
	if row.Referenced {
		t.Fatal("a new upload starts unreferenced")
	}
	if live, _ := db.GetReferencedMedia(context.Background(), testAsset); live != nil {
		t.Fatal("an unreferenced asset must not be readable")
	}
	if items, err := db.ListMedia(context.Background(), ListOptions{Limit: 10, Offset: 0}); err != nil || len(items) != 0 {
		t.Fatalf("list before reference: %v, %v", items, err)
	}

	reference(t, db, "app", "home", testAsset)
	live, err := db.GetReferencedMedia(context.Background(), testAsset)
	if err != nil || live == nil || !live.Referenced || live.OriginalName != "photo.png" {
		t.Fatalf("referenced media: %+v, %v", live, err)
	}
	items, err := db.ListMedia(context.Background(), ListOptions{Limit: 10, Offset: 0})
	if err != nil || len(items) != 1 {
		t.Fatalf("list after reference: %v, %v", items, err)
	}
	items, err = db.ListMedia(context.Background(), ListOptions{Limit: 10, Offset: 0, Visibility: VisibilityPrivate})
	if err != nil || len(items) != 0 {
		t.Fatalf("private list: %v, %v", items, err)
	}
}

func TestBlobIsIdempotentAndAssetsAreDistinct(t *testing.T) {
	db := openTestStore(t)
	first, err := db.InsertBlob(context.Background(), NewBlob{
		ID: testHash, Mime: "image/png", Ext: "png", Size: 123,
		Width: intPtr(10), Height: intPtr(20), Kind: KindImage,
		OriginalPath: "originals/" + testHash + ".first.png",
	})
	if err != nil {
		t.Fatal(err)
	}
	second, err := db.InsertBlob(context.Background(), NewBlob{
		ID: testHash, Mime: "image/png", Ext: "png", Size: 999,
		Width: intPtr(1), Height: intPtr(1), Kind: KindImage,
		OriginalPath: "originals/" + testHash + ".second.png",
	})
	if err != nil {
		t.Fatal(err)
	}
	if second.Size != first.Size || second.Width == nil || *second.Width != 10 ||
		second.OriginalPath != first.OriginalPath {
		t.Fatalf("duplicate blob changed the row: %+v", second)
	}

	public, err := db.InsertAsset(context.Background(), NewAsset{
		ID: testAsset, BlobID: testHash, OriginalName: "public.png", Visibility: VisibilityPublic,
	})
	if err != nil {
		t.Fatal(err)
	}
	private, err := db.InsertAsset(context.Background(), NewAsset{
		ID: secondAsset, BlobID: testHash, OriginalName: "private.png", Visibility: VisibilityPrivate,
	})
	if err != nil {
		t.Fatal(err)
	}
	if public.ID == private.ID || public.BlobID != private.BlobID {
		t.Fatalf("assets should be distinct instances: %+v / %+v", public, private)
	}
	if public.Visibility != VisibilityPublic || private.Visibility != VisibilityPrivate {
		t.Fatalf("visibility changed: %+v / %+v", public, private)
	}
}

func TestDerivatives(t *testing.T) {
	db := openTestStore(t)
	if _, err := db.InsertBlob(context.Background(), NewBlob{
		ID: testHash, Mime: "image/png", Ext: "png", Size: 10, Kind: KindImage,
		OriginalPath: "originals/" + testHash + ".token.png",
	}); err != nil {
		t.Fatal(err)
	}
	_ = markImageDerivativeReady(t, db, testHash, "thumb", "webp", "image/webp", 42)
	row, err := db.GetDerivative(context.Background(), testHash, "thumb", "webp")
	if err != nil || row == nil || row.Size == nil || *row.Size != 42 {
		t.Fatalf("derivative: %+v, %v", row, err)
	}
	if row.Role != "image" || row.Status != "ready" || row.Mime != "image/webp" ||
		row.PublishedPath == nil || *row.PublishedPath == "" {
		t.Fatalf("derivative identity = %+v", row)
	}
	items, err := db.ListDerivatives(context.Background(), testHash)
	if err != nil || len(items) != 1 {
		t.Fatalf("list derivatives: %v, %v", items, err)
	}
}

func TestReferenceReplacementIsAtomicPerAsset(t *testing.T) {
	db := openTestStore(t)
	insertAsset(t, db, testAsset, "public")
	if _, err := db.InsertAsset(context.Background(), NewAsset{
		ID: secondAsset, BlobID: testHash, OriginalName: "second.png", Visibility: VisibilityPublic,
	}); err != nil {
		t.Fatal(err)
	}
	reference(t, db, "app", "home", testAsset)
	reference(t, db, "app", "admin", testAsset)

	// Moving "home" must not unreference testAsset because "admin" still uses it.
	ref, _, err := db.PutReference(context.Background(), NewReference{
		Namespace: "app", Key: "home", AssetID: secondAsset, Payload: []byte(`{}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if ref.AssetID != secondAsset {
		t.Fatalf("reference was not moved: %+v", ref)
	}
	first, _ := db.GetMedia(context.Background(), testAsset)
	if first == nil || !first.Referenced {
		t.Fatalf("shared asset was unreferenced: %+v", first)
	}
	second, _ := db.GetMedia(context.Background(), secondAsset)
	if second == nil || !second.Referenced {
		t.Fatalf("new target was not referenced: %+v", second)
	}

	// Moving the last reference away unreferences the old asset.
	reference(t, db, "app", "admin", secondAsset)
	first, _ = db.GetMedia(context.Background(), testAsset)
	if first == nil || first.Referenced || first.UnreferencedAt == nil {
		t.Fatalf("old asset should be unreferenced: %+v", first)
	}

	// Re-adding a reference restores it within retention.
	reference(t, db, "app", "restored", testAsset)
	first, _ = db.GetMedia(context.Background(), testAsset)
	if first == nil || !first.Referenced || first.UnreferencedAt != nil {
		t.Fatalf("asset should be restored: %+v", first)
	}
	if first.ReferencedAt == nil {
		t.Fatal("referenced_at must record the first reference")
	}
}

func TestDeleteReferenceIsIdempotent(t *testing.T) {
	db := openTestStore(t)
	insertAsset(t, db, testAsset, "public")
	reference(t, db, "app", "home", testAsset)

	removed, err := db.DeleteReference(context.Background(), "app", "home")
	if err != nil || !removed {
		t.Fatalf("delete reference: %v, %v", removed, err)
	}
	if live, _ := db.GetReferencedMedia(context.Background(), testAsset); live != nil {
		t.Fatal("removing the last reference must hide the asset")
	}
	removed, err = db.DeleteReference(context.Background(), "app", "home")
	if err != nil || removed {
		t.Fatalf("second delete should be a no-op: %v, %v", removed, err)
	}
	if ref, _, err := db.GetReference(context.Background(), "app", "home"); err != nil || ref != nil {
		t.Fatalf("missing reference: %+v, %v", ref, err)
	}
}

func TestDeleteUnreferencedAssetGuardsReferences(t *testing.T) {
	db := openTestStore(t)
	insertAsset(t, db, testAsset, "public")
	reference(t, db, "app", "home", testAsset)

	if _, err := db.DeleteUnreferencedAsset(context.Background(), testAsset); !errors.Is(err, ErrAssetReferenced) {
		t.Fatalf("referenced delete error = %v", err)
	}
	if row, _ := db.GetMedia(context.Background(), testAsset); row == nil {
		t.Fatal("a referenced asset must not be deleted")
	}

	if _, err := db.DeleteReference(context.Background(), "app", "home"); err != nil {
		t.Fatal(err)
	}
	result, err := db.DeleteUnreferencedAsset(context.Background(), testAsset)
	if err != nil || !result.AssetRemoved || !result.BlobPurged {
		t.Fatalf("delete result = %+v, %v", result, err)
	}
	if row, _ := db.GetMedia(context.Background(), testAsset); row != nil {
		t.Fatal("asset should be purged")
	}
	if row, _ := db.GetBlob(context.Background(), testHash); row != nil {
		t.Fatal("orphan blob should be purged")
	}
	pending, err := db.CountFileDeletions(context.Background())
	if err != nil || pending != 1 {
		t.Fatalf("outbox rows = %d, %v", pending, err)
	}
}

func TestDeleteUnreferencedAssetEnqueuesDerivativeFiles(t *testing.T) {
	db := openTestStore(t)
	insertAsset(t, db, testAsset, "public")
	ready := markImageDerivativeReady(t, db, testHash, "poster", "webp", "image/webp", 10)
	result, err := db.DeleteUnreferencedAsset(context.Background(), testAsset)
	if err != nil || !result.BlobPurged {
		t.Fatalf("delete = %+v, %v", result, err)
	}
	backdateFileDeletions(t, db)
	items, err := db.ListDueFileDeletions(context.Background(), 10)
	if err != nil || len(items) != 2 {
		t.Fatalf("outbox = %+v, %v", items, err)
	}
	paths := map[string]bool{}
	for _, item := range items {
		paths[filepath.Clean(item.Path)] = true
	}
	if !paths[filepath.Clean("originals/"+testHash+".token.png")] {
		t.Fatalf("original not enqueued: %v", paths)
	}
	if ready.PublishedPath == nil || !paths[filepath.Clean(*ready.PublishedPath)] {
		t.Fatalf("poster not enqueued: %v (published=%v)", paths, ready.PublishedPath)
	}
}

func TestDeleteUnreferencedAssetKeepsSharedBlob(t *testing.T) {
	db := openTestStore(t)
	insertAsset(t, db, testAsset, "public")
	if _, err := db.InsertAsset(context.Background(), NewAsset{
		ID: secondAsset, BlobID: testHash, OriginalName: "second.png", Visibility: VisibilityPublic,
	}); err != nil {
		t.Fatal(err)
	}
	result, err := db.DeleteUnreferencedAsset(context.Background(), testAsset)
	if err != nil || !result.AssetRemoved || result.BlobPurged {
		t.Fatalf("delete result = %+v, %v", result, err)
	}
	if row, _ := db.GetBlob(context.Background(), testHash); row == nil {
		t.Fatal("shared blob must survive")
	}
	if pending, _ := db.CountFileDeletions(context.Background()); pending != 0 {
		t.Fatal("shared bytes must not be enqueued for deletion")
	}
}

func TestIngestAdmissionTransactionRollsBackBlob(t *testing.T) {
	db := openTestStore(t)
	_, err := db.AdmitIngest(context.Background(), IngestRequest{
		Blob: NewBlob{
			ID: testHash, Mime: "image/png", Ext: "png", Size: 1, Kind: KindImage,
			OriginalPath: "originals/" + testHash + ".token.png",
		},
		Asset: NewAsset{
			ID: testAsset, BlobID: testHash, OriginalName: "bad.png", Visibility: Visibility("bogus"),
		},
	})
	if err == nil {
		t.Fatal("invalid visibility should fail the asset insert")
	}
	if blob, _ := db.GetBlob(context.Background(), testHash); blob != nil {
		t.Fatal("blob insert must roll back with the asset insert")
	}
}

func TestListPurgeableAssetsUsesCorrectWindow(t *testing.T) {
	db := openTestStore(t)
	insertAsset(t, db, testAsset, "public")
	reference(t, db, "app", "home", testAsset)
	if _, err := db.DeleteReference(context.Background(), "app", "home"); err != nil {
		t.Fatal(err)
	}
	if err := db.BackdateAssetUnreferenced(context.Background(), testAsset, time.Now().Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	// Previously referenced: still inside 30-day retention.
	rows, err := db.ListPurgeableAssets(context.Background(), time.Hour, 30*24*time.Hour, 10)
	if err != nil || len(rows) != 0 {
		t.Fatalf("retained rows = %v, %v", rows, err)
	}
	// Retention zero makes it eligible.
	rows, err = db.ListPurgeableAssets(context.Background(), time.Hour, 0, 10)
	if err != nil || len(rows) != 1 || rows[0].ID != testAsset {
		t.Fatalf("purgeable rows = %v, %v", rows, err)
	}

	orphan := "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
	if _, err := db.InsertAsset(context.Background(), NewAsset{
		ID: orphan, BlobID: testHash, OriginalName: "orphan.png", Visibility: VisibilityPublic,
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.BackdateAssetUnreferenced(context.Background(), orphan, time.Now().Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	// Never referenced: uses the upload grace, not the 30-day retention.
	rows, err = db.ListPurgeableAssets(context.Background(), time.Hour, 30*24*time.Hour, 10)
	if err != nil || len(rows) != 1 || rows[0].ID != orphan {
		t.Fatalf("orphan grace rows = %v, %v", rows, err)
	}
}

func TestFileDeletionOutboxLifecycle(t *testing.T) {
	db := openTestStore(t)
	insertAsset(t, db, testAsset, "public")
	result, err := db.DeleteUnreferencedAsset(context.Background(), testAsset)
	if err != nil || !result.BlobPurged {
		t.Fatalf("delete = %+v, %v", result, err)
	}
	if due, err := db.ListDueFileDeletions(context.Background(), 10); err != nil || len(due) != 0 {
		t.Fatalf("fresh deletions must respect the 30s grace: %v, %v", due, err)
	}
	backdateFileDeletions(t, db)
	items, err := db.ListDueFileDeletions(context.Background(), 10)
	if err != nil || len(items) != 1 {
		t.Fatalf("outbox = %v, %v", items, err)
	}
	item := items[0]
	if item.Kind != "original" || item.BlobID != testHash {
		t.Fatalf("outbox item = %+v", item)
	}
	claimed, err := db.ClaimFileDeletions(context.Background(), "worker", 10, time.Minute)
	if err != nil || len(claimed) != 1 || claimed[0].ClaimToken == nil {
		t.Fatalf("claimed = %+v, %v", claimed, err)
	}
	token := *claimed[0].ClaimToken
	if ok, err := db.RenewFileDeletionClaim(context.Background(), item.Path, "wrong", "worker", time.Minute); err != nil || ok {
		t.Fatalf("renew wrong token = %v, %v", ok, err)
	}
	if ok, err := db.RenewFileDeletionClaim(context.Background(), item.Path, token, "worker", time.Minute); err != nil || !ok {
		t.Fatalf("renew = %v, %v", ok, err)
	}
	if ok, err := db.CompleteFileDeletion(context.Background(), item.Path, "wrong"); err != nil || ok {
		t.Fatalf("complete wrong token = %v, %v", ok, err)
	}
	if ok, err := db.FailFileDeletionBackoff(context.Background(), item.Path, token, "permission denied", time.Hour); err != nil || !ok {
		t.Fatalf("fail backoff = %v, %v", ok, err)
	}
	if due, _ := db.ListDueFileDeletions(context.Background(), 10); len(due) != 0 {
		t.Fatalf("failed item should wait for backoff: %v", due)
	}
	if _, err := db.db.Exec(
		`UPDATE file_deletions SET next_attempt_at = clock_timestamp() - interval '1 second' WHERE path = $1`,
		item.Path,
	); err != nil {
		t.Fatal(err)
	}
	claimed, err = db.ClaimFileDeletions(context.Background(), "worker", 10, time.Minute)
	if err != nil || len(claimed) != 1 || claimed[0].ClaimToken == nil {
		t.Fatalf("reclaimed = %+v, %v", claimed, err)
	}
	token = *claimed[0].ClaimToken
	if ok, err := db.CompleteFileDeletion(context.Background(), item.Path, token); err != nil || !ok {
		t.Fatalf("complete = %v, %v", ok, err)
	}
	if pending, _ := db.CountFileDeletions(context.Background()); pending != 0 {
		t.Fatal("completed row should be removed")
	}
}

func TestConcurrentReferenceReplacementConverges(t *testing.T) {
	db := openTestStore(t)
	insertAsset(t, db, testAsset, "public")
	if _, err := db.InsertAsset(context.Background(), NewAsset{
		ID: secondAsset, BlobID: testHash, OriginalName: "second.png", Visibility: VisibilityPublic,
	}); err != nil {
		t.Fatal(err)
	}
	ids := []string{testAsset, secondAsset}
	var wg sync.WaitGroup
	for index := 0; index < 40; index++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			_, _, err := db.PutReference(context.Background(), NewReference{
				Namespace: "app",
				Key:       "shared",
				AssetID:   ids[index%2],
				Payload:   []byte(`{}`),
			})
			if err != nil {
				t.Errorf("put reference: %v", err)
			}
		}(index)
	}
	wg.Wait()

	ref, _, err := db.GetReference(context.Background(), "app", "shared")
	if err != nil || ref == nil {
		t.Fatalf("final reference = %+v, %v", ref, err)
	}
	target, _ := db.GetMedia(context.Background(), ref.AssetID)
	if target == nil || !target.Referenced {
		t.Fatalf("final target must be referenced: %+v", target)
	}
	otherID := testAsset
	if ref.AssetID == testAsset {
		otherID = secondAsset
	}
	other, _ := db.GetMedia(context.Background(), otherID)
	if other == nil {
		t.Fatal("losing asset must still exist")
	}
	if other.Referenced {
		t.Fatal("losing asset must be unreferenced when no other reference uses it")
	}
}

func TestSettingsAndCounters(t *testing.T) {
	db := openTestStore(t)
	if value, err := db.GetSetting(context.Background(), "missing"); err != nil || value != nil {
		t.Fatalf("missing setting = %v, %v", value, err)
	}
	if err := db.SetSetting(context.Background(), "rate_limit_public", "100"); err != nil {
		t.Fatal(err)
	}
	if value, err := db.GetSetting(context.Background(), "rate_limit_public"); err != nil || value == nil || *value != "100" {
		t.Fatalf("setting = %v, %v", value, err)
	}
	if err := db.SetSetting(context.Background(), "rate_limit_public", "200"); err != nil {
		t.Fatal(err)
	}
	if value, err := db.GetSetting(context.Background(), "rate_limit_public"); err != nil || value == nil || *value != "200" {
		t.Fatalf("setting overwrite = %v, %v", value, err)
	}
	insertAsset(t, db, testAsset, "public")
	markImageDerivativeReady(t, db, testHash, "sm", "jpg", "image/jpeg", 7)
	usage, err := db.UsageBytes(context.Background())
	if err != nil || usage != 130 {
		t.Fatalf("usage = %d, %v", usage, err)
	}
	media, variantCount, err := db.CountMedia(context.Background())
	if err != nil || media != 1 || variantCount != 1 {
		t.Fatalf("counts = %d/%d, %v", media, variantCount, err)
	}
	referenced, err := db.CountReferencedAssets(context.Background())
	if err != nil || referenced != 0 {
		t.Fatalf("referenced before ref = %d, %v", referenced, err)
	}
	reference(t, db, "app", "home", testAsset)
	referenced, err = db.CountReferencedAssets(context.Background())
	if err != nil || referenced != 1 {
		t.Fatalf("referenced after ref = %d, %v", referenced, err)
	}
}

func TestListOrphanedBlobsOlderThan(t *testing.T) {
	db := openTestStore(t)
	if _, err := db.InsertBlob(context.Background(), NewBlob{
		ID: testHash, Mime: "image/png", Ext: "png", Size: 10, Kind: KindImage,
		OriginalPath: "originals/" + testHash + ".token.png",
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.BackdateBlobCreated(context.Background(), testHash, time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	rows, err := db.ListOrphanedBlobsOlderThan(context.Background(), 0)
	if err != nil || len(rows) != 1 || rows[0].ID != testHash {
		t.Fatalf("orphans = %v, %v", rows, err)
	}
}
