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
		 WHERE namespace = 'app' AND ref_key = 'key' AND tag_id = ?`, first.ID,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.Exec(
		`UPDATE assets SET referenced_at = '2000-01-01T00:00:00.000Z',
		 unreferenced_at = NULL WHERE id = ?`, asset.ID,
	); err != nil {
		t.Fatal(err)
	}

	// Replace with first retained and third added.
	ref, returnedAsset, err := db.ReplaceReferenceTags(ctx, "app", "key", []string{third.ID, first.ID}, nil)
	if err != nil || ref == nil || returnedAsset == nil {
		t.Fatalf("replace tags = %+v %+v %v", ref, returnedAsset, err)
	}
	if got := tagNames(ref.Tags); !reflect.DeepEqual(got, []string{"first", "third"}) {
		t.Fatalf("replaced tags = %v", got)
	}
	if ref.UpdatedAt != "2000-01-01T00:00:00.000Z" {
		t.Fatalf("tag-only replace changed reference updatedAt: %q", ref.UpdatedAt)
	}
	var retainedCreated string
	if err := db.db.QueryRow(
		`SELECT created_at FROM reference_tags WHERE namespace = 'app' AND ref_key = 'key' AND tag_id = ?`,
		first.ID,
	).Scan(&retainedCreated); err != nil {
		t.Fatal(err)
	}
	if retainedCreated != "2000-01-01T00:00:00.000Z" {
		t.Fatalf("retained membership created_at = %q", retainedCreated)
	}
	var assetReferencedAt string
	if err := db.db.QueryRow(`SELECT referenced_at FROM assets WHERE id = ?`, asset.ID).Scan(&assetReferencedAt); err != nil {
		t.Fatal(err)
	}
	if assetReferencedAt != "2000-01-01T00:00:00.000Z" {
		t.Fatalf("tag replace changed asset referenced_at = %q", assetReferencedAt)
	}

	// Identical set is a no-op.
	noop, _, err := db.ReplaceReferenceTags(ctx, "app", "key", []string{first.ID, third.ID}, nil)
	if err != nil || !reflect.DeepEqual(tagNames(noop.Tags), []string{"first", "third"}) {
		t.Fatalf("identical replace = %+v err=%v", noop, err)
	}
	// Empty set clears memberships only.
	cleared, _, err := db.ReplaceReferenceTags(ctx, "app", "key", []string{}, nil)
	if err != nil || cleared == nil || len(cleared.Tags) != 0 || cleared.Tags == nil {
		t.Fatalf("clear tags = %#v err=%v", cleared, err)
	}
	// Missing reference and invalid inputs fail atomically.
	if _, _, err := db.ReplaceReferenceTags(ctx, "app", "missing", []string{}, nil); !errors.Is(err, ErrReferenceMissing) {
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
			if _, _, err := db.ReplaceReferenceTags(ctx, "app", "key", tc.tags, nil); !errors.Is(err, tc.want) {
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
	if _, _, err := db.ReplaceReferenceTags(ctx, "app", "key", withDuplicate, nil); err != nil {
		t.Fatalf("32 distinct with duplicate = %v", err)
	}
	tooMany := append(append([]string{}, many...), mustCreateTag(t, db, "app", "bulk-z-extra").ID)
	if _, _, err := db.ReplaceReferenceTags(ctx, "app", "key", tooMany, nil); !errors.Is(err, ErrTooManyTags) {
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
		Tags: []string{"bad"},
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
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM reference_tags WHERE tag_id = ?`, first.ID).Scan(&count); err != nil || count != 0 {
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

func TestReferenceTagNamesReplacementAndAtomicity(t *testing.T) {
	db := openTestStore(t)
	ctx := context.Background()
	asset := insertNamedAsset(t, db, testHashID(1), "names.pdf", KindDocument, VisibilityPublic)
	hero := mustCreateTag(t, db, "app", "Hero")
	kept := mustCreateTag(t, db, "app", "Kept")
	foreign := mustCreateTag(t, db, "other", "Foreign")
	mustPutReference(t, db, "app", "key", asset.ID, []string{kept.ID})

	countTags := func(namespace string) int {
		t.Helper()
		var count int
		if err := db.db.QueryRow(`SELECT COUNT(*) FROM tags WHERE namespace = ?`, namespace).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	appTagsBefore := countTags("app")
	otherTagsBefore := countTags("other")

	// Mixed IDs + names resolves existing normalized names, creates missing
	// ones, collapses overlap/duplicates, and preserves reused definitions.
	ref, _, err := db.ReplaceReferenceTags(ctx, "app", "key",
		[]string{hero.ID},
		[]string{"hero", "  STRASSE ", "Stra\u00dfe", "New Tag", "Foreign"},
	)
	if err != nil {
		t.Fatalf("mixed replace = %v", err)
	}
	if got := tagNames(ref.Tags); !reflect.DeepEqual(got, []string{"Foreign", "Hero", "New Tag", "STRASSE"}) {
		t.Fatalf("mixed replacement tags = %v", got)
	}
	if countTags("app") != appTagsBefore+3 {
		t.Fatalf("app tags = %d, want %d", countTags("app"), appTagsBefore+3)
	}
	if countTags("other") != otherTagsBefore {
		t.Fatalf("other namespace tags changed: %d", countTags("other"))
	}
	reusedHero, err := db.CreateTag(ctx, "app", "HERO")
	if !errors.Is(err, ErrTagNameConflict) || reusedHero != nil {
		t.Fatalf("normalized reuse conflict = %+v %v", reusedHero, err)
	}
	var heroID string
	if err := db.db.QueryRow(`SELECT id FROM tags WHERE namespace = 'app' AND normalized_name = 'hero'`).Scan(&heroID); err != nil {
		t.Fatal(err)
	}
	if heroID != hero.ID {
		t.Fatalf("hero id = %s, want %s", heroID, hero.ID)
	}
	var foreignAppID, foreignOtherID string
	if err := db.db.QueryRow(`SELECT id FROM tags WHERE namespace = 'app' AND normalized_name = 'foreign'`).Scan(&foreignAppID); err != nil {
		t.Fatal(err)
	}
	if foreignAppID == foreign.ID || foreignAppID == "" || foreign.ReferenceCount != 0 {
		t.Fatalf("foreign tag namespace isolation = %s / %s", foreignAppID, foreign.ID)
	}
	if err := db.db.QueryRow(`SELECT id FROM tags WHERE namespace = 'other' AND normalized_name = 'foreign'`).Scan(&foreignOtherID); err != nil || foreignOtherID != foreign.ID {
		t.Fatalf("foreign existing id = %s err=%v", foreignOtherID, err)
	}

	// Names-only replacement with duplicates that collapse under 32 succeeds.
	dupes := make([]string, 0, 40)
	for i := 0; i < 40; i++ {
		dupes = append(dupes, "Duplicate")
	}
	ref, _, err = db.ReplaceReferenceTags(ctx, "app", "key", nil, append(dupes, "Second"))
	if err != nil {
		t.Fatalf("duplicate collapse = %v", err)
	}
	if got := tagNames(ref.Tags); !reflect.DeepEqual(got, []string{"Duplicate", "Second"}) {
		t.Fatalf("names-only tags = %v", got)
	}

	// Present nil/empty clears; invalid names and over-cap lists fail with no
	// tag definitions created and memberships unchanged.
	before := tagNames(ref.Tags)
	beforeCount := countTags("app")
	for _, name := range []string{"a,b", "a;b", " \u00a0 ", "a\tb", strings.Repeat("x", 65)} {
		if _, _, err := db.ReplaceReferenceTags(ctx, "app", "key", nil, []string{"Valid", name}); !errors.Is(err, ErrInvalidTagName) {
			t.Fatalf("name %q error = %v", name, err)
		}
	}
	if countTags("app") != beforeCount {
		t.Fatalf("invalid names created tags: %d -> %d", beforeCount, countTags("app"))
	}
	overCap := make([]string, 0, MaxReferenceTags+1)
	for i := 0; i < MaxReferenceTags+1; i++ {
		overCap = append(overCap, fmt.Sprintf("over-%02d", i))
	}
	if _, _, err := db.ReplaceReferenceTags(ctx, "app", "key", nil, overCap); !errors.Is(err, ErrTooManyTags) {
		t.Fatalf("over-cap names err = %v", err)
	}
	if countTags("app") != beforeCount {
		t.Fatalf("over-cap created tags: %d -> %d", beforeCount, countTags("app"))
	}
	current, _, err := db.GetReference(ctx, "app", "key")
	if err != nil || current == nil || !reflect.DeepEqual(tagNames(current.Tags), before) {
		t.Fatalf("failed replacements changed memberships: %+v err=%v", current, err)
	}
	if _, _, err := db.ReplaceReferenceTags(ctx, "app", "missing", nil, []string{"Orphan"}); !errors.Is(err, ErrReferenceMissing) {
		t.Fatalf("missing ref err = %v", err)
	}
	if countTags("app") != beforeCount {
		t.Fatalf("missing ref created tags: %d -> %d", beforeCount, countTags("app"))
	}
	cleared, _, err := db.ReplaceReferenceTags(ctx, "app", "key", nil, []string{})
	if err != nil || cleared == nil || len(cleared.Tags) != 0 || cleared.Tags == nil {
		t.Fatalf("clear by empty name list = %+v err=%v", cleared, err)
	}

	// 32 ids plus an overlapping existing name succeeds; 32 ids plus a new name
	// fails before creating the new definition.
	many := make([]string, 0, MaxReferenceTags)
	for i := 0; i < MaxReferenceTags; i++ {
		many = append(many, mustCreateTag(t, db, "app", fmt.Sprintf("many-%02d", i)).ID)
	}
	if _, _, err := db.ReplaceReferenceTags(ctx, "app", "key", many, []string{"Many-00"}); err != nil {
		t.Fatalf("32 ids + overlap = %v", err)
	}
	countWith31 := countTags("app")
	if _, _, err := db.ReplaceReferenceTags(ctx, "app", "key", many, []string{"Brand New"}); !errors.Is(err, ErrTooManyTags) {
		t.Fatalf("32 ids + new name err = %v", err)
	}
	if countTags("app") != countWith31 {
		t.Fatalf("32 ids + new name created tags: %d -> %d", countWith31, countTags("app"))
	}

	// Concurrent same-new-name replacements through the store create one definition.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		key := fmt.Sprintf("race-%d", i)
		mustPutReference(t, db, "app", key, asset.ID, nil)
		wg.Add(1)
		go func(key string) {
			defer wg.Done()
			if _, _, err := db.ReplaceReferenceTags(ctx, "app", key, nil, []string{"Race Tag"}); err != nil {
				t.Errorf("race replace %s: %v", key, err)
			}
		}(key)
	}
	wg.Wait()
	var raceCount int
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM tags WHERE namespace = 'app' AND normalized_name = 'race tag'`).Scan(&raceCount); err != nil || raceCount != 1 {
		t.Fatalf("race tag definitions = %d err=%v", raceCount, err)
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
			if _, _, err := db.ReplaceReferenceTags(ctx, "app", "key", desired, nil); err != nil {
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
