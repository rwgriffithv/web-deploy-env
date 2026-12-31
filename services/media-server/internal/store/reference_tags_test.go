package store

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
)

func TestReferenceTagReplacementPreservesTimestampsAndLiveness(t *testing.T) {
	db := openTestStore(t)
	ctx := context.Background()
	first := mustCreateTag(t, db, "app", "first")
	second := mustCreateTag(t, db, "app", "second")
	third := mustCreateTag(t, db, "app", "third")
	otherNamespace := mustCreateTag(t, db, "other", "foreign")

	asset := insertNamedAsset(t, db, testHashID(1), "doc.pdf", KindDocument, VisibilityPublic)
	created := mustPutReference(t, db, "app", "key", asset.ID, []string{second.ID, first.ID})
	if got := tagNames(created.Tags); !reflect.DeepEqual(got, []string{"first", "second"}) {
		t.Fatalf("created tags = %v", got)
	}
	if _, err := db.db.Exec(
		`UPDATE asset_refs SET updated_at = '2000-01-01T00:00:00.000Z' WHERE namespace = 'app' AND ref_key = 'key'`,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.Exec(
		`UPDATE reference_tags SET created_at = '2000-01-01T00:00:00.000Z'
		 WHERE namespace = 'app' AND ref_key = 'key' AND tag_id = $1`, first.ID,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.Exec(
		`UPDATE assets SET referenced_at = '2000-01-01T00:00:00.000Z',
		 unreferenced_at = NULL WHERE id = $1`, asset.ID,
	); err != nil {
		t.Fatal(err)
	}

	// Replace with first retained and third added.
	ref, returnedAsset, err := db.ReplaceReferenceTags(ctx, "app", "key", []string{third.ID, first.ID})
	if err != nil || ref == nil || returnedAsset == nil {
		t.Fatalf("replace tags = %+v %+v %v", ref, returnedAsset, err)
	}
	if got := tagNames(ref.Tags); !reflect.DeepEqual(got, []string{"first", "third"}) {
		t.Fatalf("replaced tags = %v", got)
	}
	if ref.UpdatedAt != "2000-01-01T00:00:00.000Z" {
		t.Fatalf("tag-only replace changed reference updatedAt: %q", ref.UpdatedAt)
	}
	var retainedCreated bool
	if err := db.db.QueryRow(
		`SELECT created_at = '2000-01-01T00:00:00.000Z'::timestamptz
		 FROM reference_tags WHERE namespace = 'app' AND ref_key = 'key' AND tag_id = $1`,
		first.ID,
	).Scan(&retainedCreated); err != nil {
		t.Fatal(err)
	}
	if !retainedCreated {
		t.Fatal("tag replace changed retained membership created_at")
	}
	var assetReferencedAt bool
	if err := db.db.QueryRow(
		`SELECT referenced_at = '2000-01-01T00:00:00.000Z'::timestamptz FROM assets WHERE id = $1`,
		asset.ID,
	).Scan(&assetReferencedAt); err != nil {
		t.Fatal(err)
	}
	if !assetReferencedAt {
		t.Fatal("tag replace changed asset referenced_at")
	}

	// Identical set is a no-op.
	noop, _, err := db.ReplaceReferenceTags(ctx, "app", "key", []string{first.ID, third.ID})
	if err != nil || !reflect.DeepEqual(tagNames(noop.Tags), []string{"first", "third"}) {
		t.Fatalf("identical replace = %+v err=%v", noop, err)
	}
	// Empty set clears memberships only.
	cleared, _, err := db.ReplaceReferenceTags(ctx, "app", "key", []string{})
	if err != nil || cleared == nil || len(cleared.Tags) != 0 || cleared.Tags == nil {
		t.Fatalf("clear tags = %#v err=%v", cleared, err)
	}
	// Missing reference and invalid inputs fail atomically.
	if _, _, err := db.ReplaceReferenceTags(ctx, "app", "missing", []string{}); !errors.Is(err, ErrReferenceMissing) {
		t.Fatalf("missing ref error = %v", err)
	}
	for _, tc := range []struct {
		name string
		tags []string
		want error
	}{
		{"malformed", []string{"bad"}, ErrInvalidTagID},
		{"unknown", []string{testHashID(777)}, ErrInvalidTagID},
		{"cross namespace", []string{otherNamespace.ID}, ErrInvalidTagID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := db.ReplaceReferenceTags(ctx, "app", "key", tc.tags); !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
		})
	}
	// Duplicate ids dedupe before the 32-tag limit.
	many := make([]string, 0, MaxReferenceTags+1)
	for index := 0; index < MaxReferenceTags; index++ {
		many = append(many, mustCreateTag(t, db, "app", "bulk-"+string(rune('a'+index%26))+string(rune('a'+index/26))).ID)
	}
	withDuplicate := append(append([]string{}, many...), many[0])
	if _, _, err := db.ReplaceReferenceTags(ctx, "app", "key", withDuplicate); err != nil {
		t.Fatalf("32 distinct with duplicate = %v", err)
	}
	tooMany := append(append([]string{}, many...), mustCreateTag(t, db, "app", "bulk-z-extra").ID)
	if _, _, err := db.ReplaceReferenceTags(ctx, "app", "key", tooMany); !errors.Is(err, ErrTooManyTags) {
		t.Fatalf("too many error = %v", err)
	}

	// PutReference: tags missing preserves, [] clears, supplied replaces.
	preserved := mustPutReference(t, db, "app", "key", asset.ID, nil)
	if len(preserved.Tags) != MaxReferenceTags {
		t.Fatalf("missing tags should preserve memberships: %d", len(preserved.Tags))
	}
	replaced := mustPutReference(t, db, "app", "key", asset.ID, []string{second.ID})
	if got := tagNames(replaced.Tags); !reflect.DeepEqual(got, []string{"second"}) {
		t.Fatalf("put replace tags = %v", got)
	}
	emptied := mustPutReference(t, db, "app", "key", asset.ID, []string{})
	if emptied.Tags == nil || len(emptied.Tags) != 0 {
		t.Fatalf("put empty tags = %#v", emptied.Tags)
	}

	// Invalid PutReference tags roll back asset/payload/ref changes.
	beforeAsset := insertNamedAsset(t, db, testHashID(2), "next.pdf", KindDocument, VisibilityPrivate)
	_, _, err = db.PutReference(ctx, NewReference{
		Namespace: "app", Key: "key", AssetID: beforeAsset.ID, Payload: []byte(`{"x":1}`),
		TagIDs: []string{"bad"},
	})
	if !errors.Is(err, ErrInvalidTagID) {
		t.Fatalf("invalid put tags error = %v", err)
	}
	current, currentAsset, err := db.GetReference(ctx, "app", "key")
	if err != nil || current == nil || currentAsset == nil || current.AssetID != asset.ID {
		t.Fatalf("failed put mutated reference: %+v %+v %v", current, currentAsset, err)
	}
	if len(current.Tags) != 0 {
		t.Fatalf("failed put mutated tags: %v", current.Tags)
	}

	// Delete reference cascades memberships; delete tag cascades memberships.
	mustPutReference(t, db, "app", "key", asset.ID, []string{first.ID, second.ID})
	if _, err := db.DeleteReference(ctx, "app", "key"); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM reference_tags WHERE namespace = 'app' AND ref_key = 'key'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("cascade after ref delete = %d %v", count, err)
	}
	if media, _ := db.GetMedia(ctx, asset.ID); media == nil || media.Referenced {
		t.Fatalf("deleted ref should unref asset: %+v", media)
	}
	mustPutReference(t, db, "app", "other", asset.ID, []string{first.ID})
	if _, err := db.DeleteTag(ctx, first.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM reference_tags WHERE tag_id = $1`, first.ID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("cascade after tag delete = %d %v", count, err)
	}
	otherRef, otherAsset, err := db.GetReference(ctx, "app", "other")
	if err != nil || otherRef == nil || otherAsset == nil || !otherAsset.Referenced {
		t.Fatalf("ref/asset after tag delete = %+v %+v %v", otherRef, otherAsset, err)
	}
	if otherRef.Tags == nil || len(otherRef.Tags) != 0 {
		t.Fatalf("tags after tag delete = %#v", otherRef.Tags)
	}
}

func TestEnsureTagNormalizedReuseAndPunctuation(t *testing.T) {
	db := openTestStore(t)
	ctx := context.Background()

	first, created, err := db.EnsureTag(ctx, "app", "  Stra\u00dfe  ")
	if err != nil || !created || first == nil || first.Name != "Stra\u00dfe" {
		t.Fatalf("first ensure = %+v created=%v err=%v", first, created, err)
	}
	reused, created, err := db.EnsureTag(ctx, "app", "STRASSE")
	if err != nil || created || reused == nil || reused.ID != first.ID || reused.Name != first.Name ||
		reused.CreatedAt != first.CreatedAt || reused.UpdatedAt != first.UpdatedAt {
		t.Fatalf("normalized reuse = %+v created=%v err=%v", reused, created, err)
	}
	punct, created, err := db.EnsureTag(ctx, "app", "Topic: Media, Team; Alpha")
	if err != nil || !created || punct == nil || punct.Name != "Topic: Media, Team; Alpha" {
		t.Fatalf("punctuation ensure = %+v created=%v err=%v", punct, created, err)
	}
	other, created, err := db.EnsureTag(ctx, "other", "STRASSE")
	if err != nil || !created || other == nil || other.ID == first.ID || other.Namespace != "other" {
		t.Fatalf("cross-namespace ensure = %+v created=%v err=%v", other, created, err)
	}
	for _, raw := range []string{"", " \u00a0 ", "a\tb", strings.Repeat("x", 65), "a\u2028b"} {
		if _, _, err := db.EnsureTag(ctx, "app", raw); !errors.Is(err, ErrInvalidTagName) {
			t.Fatalf("invalid name %q error = %v", raw, err)
		}
	}
	tags, total, err := db.ListTags(ctx, "app", "", 50, 0)
	if err != nil || total != 2 || len(tags) != 2 {
		t.Fatalf("app tags = %+v total=%d err=%v", tags, total, err)
	}
}

func TestReferenceTagConcurrentReplacementIsAtomic(t *testing.T) {
	db := openTestStore(t)
	ctx := context.Background()
	asset := insertNamedAsset(t, db, testHashID(1), "concurrent.pdf", KindDocument, VisibilityPublic)
	tagA := mustCreateTag(t, db, "app", "a")
	tagB := mustCreateTag(t, db, "app", "b")
	mustPutReference(t, db, "app", "key", asset.ID, nil)
	var wg sync.WaitGroup
	for index := 0; index < 20; index++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			desired := []string{tagA.ID}
			if index%2 == 1 {
				desired = []string{tagB.ID}
			}
			if _, _, err := db.ReplaceReferenceTags(ctx, "app", "key", desired); err != nil {
				t.Errorf("replace %d: %v", index, err)
			}
		}(index)
	}
	wg.Wait()
	ref, _, err := db.GetReference(ctx, "app", "key")
	if err != nil || ref == nil {
		t.Fatalf("final ref = %+v %v", ref, err)
	}
	if len(ref.Tags) != 1 || (ref.Tags[0].ID != tagA.ID && ref.Tags[0].ID != tagB.ID) {
		t.Fatalf("final tags = %+v", ref.Tags)
	}
}
