package store

import (
	"path/filepath"
	"testing"
)

const testHash = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
const testAsset = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
const secondAsset = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"

func openTestStore(t *testing.T) *Store {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "media.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func intPtr(value int) *int { return &value }

func insertAsset(t *testing.T, db *Store, id, visibility string) *MediaRow {
	t.Helper()
	if _, err := db.InsertBlob(NewBlob{
		ID: testHash, Mime: "image/png", Ext: "png", Size: 123,
		Width: intPtr(10), Height: intPtr(20), Kind: KindImage,
	}); err != nil {
		t.Fatal(err)
	}
	row, err := db.InsertAsset(NewAsset{
		ID: id, BlobID: testHash, OriginalName: "photo.png", Visibility: Visibility(visibility),
	})
	if err != nil {
		t.Fatal(err)
	}
	return row
}

func TestInsertReadList(t *testing.T) {
	db := openTestStore(t)
	row := insertAsset(t, db, testAsset, "public")
	if row.ID != testAsset || row.BlobID != testHash || row.Width == nil || *row.Width != 10 {
		t.Fatalf("unexpected row: %+v", row)
	}
	active, err := db.GetActiveMedia(testAsset)
	if err != nil || active == nil || active.OriginalName != "photo.png" {
		t.Fatalf("active media: %+v, %v", active, err)
	}
	items, err := db.ListMedia(ListOptions{Limit: 10, Offset: 0})
	if err != nil || len(items) != 1 {
		t.Fatalf("list: %v, %v", items, err)
	}
	items, err = db.ListMedia(ListOptions{Limit: 10, Offset: 0, Visibility: VisibilityPrivate})
	if err != nil || len(items) != 0 {
		t.Fatalf("private list: %v, %v", items, err)
	}
}

func TestBlobIsIdempotentAndAssetsAreDistinct(t *testing.T) {
	db := openTestStore(t)
	first, err := db.InsertBlob(NewBlob{
		ID: testHash, Mime: "image/png", Ext: "png", Size: 123,
		Width: intPtr(10), Height: intPtr(20), Kind: KindImage,
	})
	if err != nil {
		t.Fatal(err)
	}
	second, err := db.InsertBlob(NewBlob{
		ID: testHash, Mime: "image/png", Ext: "png", Size: 999,
		Width: intPtr(1), Height: intPtr(1), Kind: KindImage,
	})
	if err != nil {
		t.Fatal(err)
	}
	if second.Size != first.Size || second.Width == nil || *second.Width != 10 {
		t.Fatalf("duplicate blob changed the row: %+v", second)
	}

	public, err := db.InsertAsset(NewAsset{
		ID: testAsset, BlobID: testHash, OriginalName: "public.png", Visibility: VisibilityPublic,
	})
	if err != nil {
		t.Fatal(err)
	}
	private, err := db.InsertAsset(NewAsset{
		ID: secondAsset, BlobID: testHash, OriginalName: "private.png", Visibility: VisibilityPrivate,
	})
	if err != nil {
		t.Fatal(err)
	}
	if public.ID == private.ID || public.BlobID != private.BlobID {
		t.Fatalf("assets should be distinct references: %+v / %+v", public, private)
	}
	if public.Visibility != VisibilityPublic || private.Visibility != VisibilityPrivate {
		t.Fatalf("visibility changed: %+v / %+v", public, private)
	}
}

func TestVariants(t *testing.T) {
	db := openTestStore(t)
	if _, err := db.InsertBlob(NewBlob{
		ID: testHash, Mime: "image/png", Ext: "png", Size: 10, Kind: KindImage,
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertVariant(VariantRow{BlobID: testHash, Variant: "thumb", Format: "webp", Width: 32, Height: 16, Size: 42}); err != nil {
		t.Fatal(err)
	}
	row, err := db.GetVariant(testHash, "thumb", "webp")
	if err != nil || row == nil || row.Size != 42 {
		t.Fatalf("variant: %+v, %v", row, err)
	}
	items, err := db.ListVariants(testHash)
	if err != nil || len(items) != 1 {
		t.Fatalf("list variants: %v, %v", items, err)
	}
}

func TestSoftDeleteAndOrphanPurge(t *testing.T) {
	db := openTestStore(t)
	insertAsset(t, db, testAsset, "private")
	changed, err := db.SoftDelete(testAsset)
	if err != nil || !changed {
		t.Fatalf("soft delete: %v, %v", changed, err)
	}
	if active, _ := db.GetActiveMedia(testAsset); active != nil {
		t.Fatal("soft-deleted row should not be active")
	}
	if blob, _ := db.GetBlob(testHash); blob == nil {
		t.Fatal("blob must survive a soft-deleted asset")
	}
	if removed, err := db.DeleteAsset(testAsset); err != nil || !removed {
		t.Fatalf("delete asset: %v, %v", removed, err)
	}
	if removed, err := db.DeleteBlobIfOrphaned(testHash); err != nil || !removed {
		t.Fatalf("orphan delete: %v, %v", removed, err)
	}
	if row, _ := db.GetBlob(testHash); row != nil {
		t.Fatal("blob should be purged")
	}
}

func TestSharedBlobSurvivesOneAssetDelete(t *testing.T) {
	db := openTestStore(t)
	insertAsset(t, db, testAsset, "public")
	if _, err := db.InsertAsset(NewAsset{
		ID: secondAsset, BlobID: testHash, OriginalName: "second.png", Visibility: VisibilityPrivate,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DeleteAsset(testAsset); err != nil {
		t.Fatal(err)
	}
	if removed, err := db.DeleteBlobIfOrphaned(testHash); err != nil || removed {
		t.Fatalf("shared blob must survive: %v, %v", removed, err)
	}
	if _, err := db.DeleteAsset(secondAsset); err != nil {
		t.Fatal(err)
	}
	if removed, err := db.DeleteBlobIfOrphaned(testHash); err != nil || !removed {
		t.Fatalf("orphan blob should be removed: %v, %v", removed, err)
	}
}

func TestUploadGrants(t *testing.T) {
	db := openTestStore(t)
	claimed, err := db.ClaimUploadGrant("jti-1", "upload-1")
	if err != nil || !claimed {
		t.Fatalf("claim: %v, %v", claimed, err)
	}
	again, err := db.ClaimUploadGrant("jti-1", "upload-2")
	if err != nil || again {
		t.Fatalf("second claim should fail: %v, %v", again, err)
	}
	bound, found, err := db.GetUploadGrant("jti-1")
	if err != nil || !found || bound != "upload-1" {
		t.Fatalf("get grant: %q, %v, %v", bound, found, err)
	}
	if _, found, _ := db.GetUploadGrant("missing"); found {
		t.Fatal("missing grant reported found")
	}
	if _, err := db.db.Exec("UPDATE upload_grants SET created_at = '2000-01-01T00:00:00.000Z'"); err != nil {
		t.Fatal(err)
	}
	removed, err := db.CleanupUploadGrants(7)
	if err != nil || removed != 1 {
		t.Fatalf("cleanup: %d, %v", removed, err)
	}
}

func TestSettingsAndCounters(t *testing.T) {
	db := openTestStore(t)
	if db.GetSetting("missing") != nil {
		t.Fatal("missing setting should be nil")
	}
	if err := db.SetSetting("rate_limit_public", "100"); err != nil {
		t.Fatal(err)
	}
	if value := db.GetSetting("rate_limit_public"); value == nil || *value != "100" {
		t.Fatalf("setting = %v", value)
	}
	if err := db.SetSetting("rate_limit_public", "200"); err != nil {
		t.Fatal(err)
	}
	if value := db.GetSetting("rate_limit_public"); value == nil || *value != "200" {
		t.Fatalf("setting overwrite = %v", value)
	}
	insertAsset(t, db, testAsset, "public")
	if err := db.UpsertVariant(VariantRow{BlobID: testHash, Variant: "sm", Format: "jpg", Width: 1, Height: 1, Size: 7}); err != nil {
		t.Fatal(err)
	}
	usage, err := db.UsageBytes()
	if err != nil || usage != 130 {
		t.Fatalf("usage = %d, %v", usage, err)
	}
	media, variantCount, err := db.CountMedia()
	if err != nil || media != 1 || variantCount != 1 {
		t.Fatalf("counts = %d/%d, %v", media, variantCount, err)
	}
}

func TestListDeletedMediaOlderThan(t *testing.T) {
	db := openTestStore(t)
	insertAsset(t, db, testAsset, "public")
	if _, err := db.SoftDelete(testAsset); err != nil {
		t.Fatal(err)
	}
	rows, err := db.ListDeletedMediaOlderThan(0)
	if err != nil || len(rows) != 1 || rows[0].ID != testAsset {
		t.Fatalf("deleted rows = %v, %v", rows, err)
	}
	if rows, err := db.ListDeletedMediaOlderThan(30); err != nil || len(rows) != 0 {
		t.Fatalf("retained rows = %v, %v", rows, err)
	}
}

func TestListOrphanedBlobsOlderThan(t *testing.T) {
	db := openTestStore(t)
	if _, err := db.InsertBlob(NewBlob{
		ID: testHash, Mime: "image/png", Ext: "png", Size: 10, Kind: KindImage,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.Exec("UPDATE blobs SET created_at = '2000-01-01T00:00:00.000Z'"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.ListOrphanedBlobsOlderThan(0)
	if err != nil || len(rows) != 1 || rows[0].ID != testHash {
		t.Fatalf("orphans = %v, %v", rows, err)
	}
}
