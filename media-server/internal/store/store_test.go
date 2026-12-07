package store

import (
	"path/filepath"
	"testing"
)

const testHash = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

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

func TestInsertReadList(t *testing.T) {
	db := openTestStore(t)
	row, err := db.InsertMedia(NewMedia{
		ID: testHash, OriginalName: "photo.png", Mime: "image/png", Ext: "png",
		Size: 123, Width: intPtr(10), Height: intPtr(20), Kind: KindImage, Visibility: VisibilityPublic,
	})
	if err != nil {
		t.Fatal(err)
	}
	if row.ID != testHash || row.Width == nil || *row.Width != 10 {
		t.Fatalf("unexpected row: %+v", row)
	}
	active, err := db.GetActiveMedia(testHash)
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

func TestInsertIsIdempotent(t *testing.T) {
	db := openTestStore(t)
	first, err := db.InsertMedia(NewMedia{
		ID: testHash, OriginalName: "photo.png", Mime: "image/png", Ext: "png",
		Size: 123, Width: intPtr(10), Height: intPtr(20), Kind: KindImage, Visibility: VisibilityPublic,
	})
	if err != nil {
		t.Fatal(err)
	}
	second, err := db.InsertMedia(NewMedia{
		ID: testHash, OriginalName: "other.png", Mime: "image/png", Ext: "png",
		Size: 999, Width: intPtr(1), Height: intPtr(1), Kind: KindImage, Visibility: VisibilityPrivate,
	})
	if err != nil {
		t.Fatal(err)
	}
	if second.OriginalName != first.OriginalName || second.Visibility != VisibilityPublic {
		t.Fatalf("duplicate insert changed the row: %+v", second)
	}
}

func TestVariants(t *testing.T) {
	db := openTestStore(t)
	if _, err := db.InsertMedia(NewMedia{
		ID: testHash, OriginalName: "photo.png", Mime: "image/png", Ext: "png",
		Size: 10, Kind: KindImage, Visibility: VisibilityPublic,
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertVariant(VariantRow{MediaID: testHash, Variant: "thumb", Format: "webp", Width: 32, Height: 16, Size: 42}); err != nil {
		t.Fatal(err)
	}
	row, err := db.GetVariant(testHash, "thumb", "webp")
	if err != nil || row == nil || row.Size != 42 {
		t.Fatalf("variant: %+v, %v", row, err)
	}
	stale, err := db.DeleteVariants(testHash)
	if err != nil || len(stale) != 1 {
		t.Fatalf("delete variants: %v, %v", stale, err)
	}
	row, err = db.GetVariant(testHash, "thumb", "webp")
	if err != nil || row != nil {
		t.Fatalf("variant should be gone: %+v, %v", row, err)
	}
}

func TestSoftDeleteReviveAndPurge(t *testing.T) {
	db := openTestStore(t)
	if _, err := db.InsertMedia(NewMedia{
		ID: testHash, OriginalName: "photo.png", Mime: "image/png", Ext: "png",
		Size: 10, Kind: KindImage, Visibility: VisibilityPrivate,
	}); err != nil {
		t.Fatal(err)
	}
	changed, err := db.SoftDelete(testHash)
	if err != nil || !changed {
		t.Fatalf("soft delete: %v, %v", changed, err)
	}
	if active, _ := db.GetActiveMedia(testHash); active != nil {
		t.Fatal("soft-deleted row should not be active")
	}
	revived, err := db.ReviveMedia(testHash, VisibilityPublic)
	if err != nil || revived == nil || revived.Visibility != VisibilityPublic || revived.DeletedAt != nil {
		t.Fatalf("revive: %+v, %v", revived, err)
	}
	if _, err := db.DeleteVariants(testHash); err != nil {
		t.Fatal(err)
	}
	if err := db.DeleteMedia(testHash); err != nil {
		t.Fatal(err)
	}
	if row, _ := db.GetMedia(testHash); row != nil {
		t.Fatal("row should be purged")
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
	if _, err := db.InsertMedia(NewMedia{
		ID: testHash, OriginalName: "photo.png", Mime: "image/png", Ext: "png",
		Size: 5, Kind: KindImage, Visibility: VisibilityPublic,
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertVariant(VariantRow{MediaID: testHash, Variant: "sm", Format: "jpg", Width: 1, Height: 1, Size: 7}); err != nil {
		t.Fatal(err)
	}
	usage, err := db.UsageBytes()
	if err != nil || usage != 12 {
		t.Fatalf("usage = %d, %v", usage, err)
	}
	media, variantCount, err := db.CountMedia()
	if err != nil || media != 1 || variantCount != 1 {
		t.Fatalf("counts = %d/%d, %v", media, variantCount, err)
	}
}

func TestListDeletedMediaOlderThan(t *testing.T) {
	db := openTestStore(t)
	if _, err := db.InsertMedia(NewMedia{
		ID: testHash, OriginalName: "old.png", Mime: "image/png", Ext: "png",
		Size: 1, Kind: KindImage, Visibility: VisibilityPublic,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SoftDelete(testHash); err != nil {
		t.Fatal(err)
	}
	rows, err := db.ListDeletedMediaOlderThan(0)
	if err != nil || len(rows) != 1 || rows[0].ID != testHash {
		t.Fatalf("deleted rows = %v, %v", rows, err)
	}
	if rows, err := db.ListDeletedMediaOlderThan(30); err != nil || len(rows) != 0 {
		t.Fatalf("retained rows = %v, %v", rows, err)
	}
}
