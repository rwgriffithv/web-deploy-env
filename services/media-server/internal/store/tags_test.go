package store

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
)

func testHashID(n int) string {
	return fmt.Sprintf("%064x", n)
}

func insertNamedAsset(
	t *testing.T,
	db *Store,
	assetID, originalName string,
	kind MediaKind,
	visibility Visibility,
) *MediaRow {
	t.Helper()
	if _, err := db.InsertBlob(context.Background(), NewBlob{
		ID: assetID, Mime: "application/octet-stream", Ext: "bin", Size: 1, Kind: kind,
		OriginalPath: "originals/" + assetID + ".bin",
	}); err != nil {
		t.Fatal(err)
	}
	row, err := db.InsertAsset(context.Background(), NewAsset{
		ID: assetID, BlobID: assetID, OriginalName: originalName, Visibility: visibility,
	})
	if err != nil {
		t.Fatal(err)
	}
	return row
}

func mustCreateTag(t *testing.T, db *Store, namespace, name string) *Tag {
	t.Helper()
	tag, _, err := db.EnsureTag(context.Background(), namespace, name)
	if err != nil {
		t.Fatalf("ensure tag %q: %v", name, err)
	}
	return tag
}

func mustPutReference(t *testing.T, db *Store, namespace, key, assetID string, tags []string) *Reference {
	t.Helper()
	var ref *Reference
	var err error
	if tags == nil {
		ref, _, err = db.PutReference(context.Background(), NewReference{
			Namespace: namespace, Key: key, AssetID: assetID, Payload: []byte(`{}`),
		})
	} else {
		ref, _, err = db.PutReference(context.Background(), NewReference{
			Namespace: namespace, Key: key, AssetID: assetID, Payload: []byte(`{}`), TagIDs: tags,
		})
	}
	if err != nil {
		t.Fatalf("put reference %s/%s: %v", namespace, key, err)
	}
	return ref
}

func tagNames(tags []ReferenceTag) []string {
	names := make([]string, 0, len(tags))
	for _, tag := range tags {
		names = append(names, tag.Name)
	}
	return names
}

func TestTagsCRUDListAndCounts(t *testing.T) {
	db := openTestStore(t)
	ctx := context.Background()

	strasse := mustCreateTag(t, db, "app", "  Stra\u00dfe  ")
	if strasse.Name != "Stra\u00dfe" || strasse.Namespace != "app" ||
		strasse.ReferenceCount != 0 || !IsValidTagID(strasse.ID) {
		t.Fatalf("created tag = %+v", strasse)
	}
	reused, created, err := db.EnsureTag(ctx, "app", "STRASSE")
	if err != nil || created || reused == nil || reused.ID != strasse.ID || reused.Name != "Stra\u00dfe" {
		t.Fatalf("normalized reuse = %+v created=%v err=%v", reused, created, err)
	}
	other, created, err := db.EnsureTag(ctx, "other", "STRASSE")
	if err != nil || !created || other == nil || other.ID == strasse.ID {
		t.Fatalf("same name in another namespace = %+v created=%v err=%v", other, created, err)
	}
	for _, raw := range []string{"", " \u00a0 ", strings.Repeat("a", 65), "a\tb", "a\u2028b"} {
		if _, _, err := db.EnsureTag(ctx, "app", raw); !errors.Is(err, ErrInvalidTagName) {
			t.Fatalf("ensure %q error = %v", raw, err)
		}
	}
	alpha := mustCreateTag(t, db, "app", "alpha")
	zeta := mustCreateTag(t, db, "app", "Zeta")

	tags, total, err := db.ListTags(ctx, "app", "", 50, 0)
	if err != nil || total != 3 {
		t.Fatalf("list tags = %+v total=%d err=%v", tags, total, err)
	}
	if got := []string{tags[0].Name, tags[1].Name, tags[2].Name}; !reflect.DeepEqual(got, []string{"alpha", "Stra\u00dfe", "Zeta"}) {
		t.Fatalf("tag order = %v", got)
	}
	filtered, total, err := db.ListTags(ctx, "app", "stras", 50, 0)
	if err != nil || total != 1 || len(filtered) != 1 || filtered[0].ID != strasse.ID {
		t.Fatalf("tag search = %+v total=%d err=%v", filtered, total, err)
	}
	paged, total, err := db.ListTags(ctx, "app", "", 1, 1)
	if err != nil || total != 3 || len(paged) != 1 || paged[0].ID != strasse.ID {
		t.Fatalf("tag paging = %+v total=%d err=%v", paged, total, err)
	}
	empty, total, err := db.ListTags(ctx, "app", "nomatch", 50, 0)
	if err != nil || total != 0 || empty == nil || len(empty) != 0 {
		t.Fatalf("empty tag list = %#v total=%d err=%v", empty, total, err)
	}

	// Identical display rename is a no-op; case-only rename updates the display.
	if _, err := db.db.Exec(`UPDATE tags SET updated_at = '2000-01-01T00:00:00.000Z' WHERE id = $1`, alpha.ID); err != nil {
		t.Fatal(err)
	}
	noop, err := db.RenameTag(ctx, alpha.ID, "alpha")
	if err != nil || noop.UpdatedAt != "2000-01-01T00:00:00.000Z" {
		t.Fatalf("identical rename = %+v err=%v", noop, err)
	}
	renamed, err := db.RenameTag(ctx, alpha.ID, "ALPHA")
	if err != nil || renamed.ID != alpha.ID || renamed.Name != "ALPHA" ||
		renamed.UpdatedAt == "2000-01-01T00:00:00.000Z" {
		t.Fatalf("case rename = %+v err=%v", renamed, err)
	}
	if _, err := db.RenameTag(ctx, alpha.ID, "zeta"); !errors.Is(err, ErrTagNameConflict) {
		t.Fatalf("rename conflict = %v", err)
	}
	if renamed, err := db.RenameTag(ctx, alpha.ID, "alpha,beta;gamma"); err != nil || renamed.Name != "alpha,beta;gamma" {
		t.Fatalf("rename punctuation = %+v err=%v", renamed, err)
	}
	if renamed, err := db.RenameTag(ctx, alpha.ID, "ALPHA"); err != nil || renamed.Name != "ALPHA" {
		t.Fatalf("restore rename = %+v err=%v", renamed, err)
	}
	if _, err := db.RenameTag(ctx, testHashID(999), "missing"); !errors.Is(err, ErrTagNotFound) {
		t.Fatalf("rename missing = %v", err)
	}
	if _, err := db.RenameTag(ctx, "bad", "x"); !errors.Is(err, ErrInvalidTagID) {
		t.Fatalf("rename malformed = %v", err)
	}
	if _, err := db.GetTag(ctx, "bad"); !errors.Is(err, ErrInvalidTagID) {
		t.Fatalf("get malformed = %v", err)
	}
	if missing, err := db.GetTag(ctx, testHashID(998)); err != nil || missing != nil {
		t.Fatalf("get missing = %+v err=%v", missing, err)
	}

	// Reference count is namespace-wide and tracks live tagged references.
	assetPublic := insertNamedAsset(t, db, testHashID(1), "photo.png", KindImage, VisibilityPublic)
	assetPrivate := insertNamedAsset(t, db, testHashID(2), "secret.png", KindImage, VisibilityPrivate)
	mustPutReference(t, db, "app", "public", assetPublic.ID, []string{alpha.ID, zeta.ID})
	mustPutReference(t, db, "app", "private", assetPrivate.ID, []string{alpha.ID})
	if _, err := db.db.Exec(`UPDATE assets SET referenced_at = '2001-01-01T00:00:00.000Z' WHERE id = $1`, assetPublic.ID); err != nil {
		t.Fatal(err)
	}
	updatedAlpha, err := db.GetTag(ctx, alpha.ID)
	if err != nil || updatedAlpha.ReferenceCount != 2 {
		t.Fatalf("alpha count = %+v err=%v", updatedAlpha, err)
	}
	ensuredAlpha, created, err := db.EnsureTag(ctx, "app", "  alpha ")
	if err != nil || created || ensuredAlpha == nil || ensuredAlpha.ID != alpha.ID ||
		ensuredAlpha.Name != "ALPHA" || ensuredAlpha.ReferenceCount != 2 ||
		ensuredAlpha.UpdatedAt != updatedAlpha.UpdatedAt {
		t.Fatalf("ensure existing = %+v created=%v err=%v", ensuredAlpha, created, err)
	}
	updatedZeta, err := db.GetTag(ctx, zeta.ID)
	if err != nil || updatedZeta.ReferenceCount != 1 {
		t.Fatalf("zeta count = %+v err=%v", updatedZeta, err)
	}

	ref, asset, err := db.GetReference(ctx, "app", "public")
	if err != nil || ref == nil || asset == nil {
		t.Fatalf("get tagged reference = %+v %+v %v", ref, asset, err)
	}
	if got := tagNames(ref.Tags); !reflect.DeepEqual(got, []string{"ALPHA", "Zeta"}) {
		t.Fatalf("reference tags = %v", got)
	}
	if assetPublicAfter, _ := db.GetMedia(ctx, assetPublic.ID); assetPublicAfter.ReferencedAt == nil ||
		*assetPublicAfter.ReferencedAt != "2001-01-01T00:00:00.000Z" {
		t.Fatalf("tag operations changed asset timestamp: %+v", assetPublicAfter)
	}

	// Deleting a tag cascades only memberships.
	if removed, err := db.DeleteTag(ctx, alpha.ID); err != nil || !removed {
		t.Fatalf("delete alpha = %v %v", removed, err)
	}
	if removed, err := db.DeleteTag(ctx, alpha.ID); err != nil || removed {
		t.Fatalf("delete missing alpha = %v %v", removed, err)
	}
	if _, err := db.DeleteTag(ctx, "bad"); !errors.Is(err, ErrInvalidTagID) {
		t.Fatalf("delete malformed = %v", err)
	}
	ref, asset, err = db.GetReference(ctx, "app", "public")
	if err != nil || ref == nil || asset == nil {
		t.Fatalf("reference after tag delete = %+v %+v %v", ref, asset, err)
	}
	if got := tagNames(ref.Tags); !reflect.DeepEqual(got, []string{"Zeta"}) {
		t.Fatalf("tags after delete = %v", got)
	}
	if !asset.Referenced {
		t.Fatal("deleting a tag must not unref the asset")
	}
}

func TestEnsureTagConcurrentCreatesOneDefinition(t *testing.T) {
	db := openTestStore(t)
	ctx := context.Background()
	names := []string{"Concurrent Tag", "concurrent tag", "  CONCURRENT TAG  ", "Concurrent\u00a0Tag"}
	ids := make([]string, len(names))
	returnedNames := make([]string, len(names))
	createdFlags := make([]bool, len(names))
	errs := make([]error, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Add(1)
		go func(i int, name string) {
			defer wg.Done()
			tag, created, err := db.EnsureTag(ctx, "app", name)
			if tag != nil {
				ids[i] = tag.ID
				returnedNames[i] = tag.Name
			}
			createdFlags[i] = created
			errs[i] = err
		}(i, name)
	}
	wg.Wait()
	createdCount := 0
	for i := range names {
		if errs[i] != nil {
			t.Fatalf("ensure %q error: %v", names[i], errs[i])
		}
		if ids[i] != ids[0] {
			t.Fatalf("ensure %q id = %s, want %s", names[i], ids[i], ids[0])
		}
		if returnedNames[i] != returnedNames[0] {
			t.Fatalf("ensure %q name = %q, want %q", names[i], returnedNames[i], returnedNames[0])
		}
		if createdFlags[i] {
			createdCount++
		}
	}
	if createdCount != 1 {
		t.Fatalf("created count = %d, want 1", createdCount)
	}
	tags, total, err := db.ListTags(ctx, "app", "", 50, 0)
	if err != nil || total != 1 || len(tags) != 1 || tags[0].ID != ids[0] || tags[0].Name != returnedNames[0] {
		t.Fatalf("list concurrent tags = %+v total=%d err=%v", tags, total, err)
	}
}
