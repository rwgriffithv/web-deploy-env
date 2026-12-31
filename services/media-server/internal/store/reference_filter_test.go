package store

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/textnorm"
)

func normalizedQuery(t *testing.T, raw string) string {
	t.Helper()
	query, active, err := textnorm.NormalizeQuery(raw)
	if err != nil {
		t.Fatalf("normalize query %q: %v", raw, err)
	}
	if !active {
		return ""
	}
	return query
}

func referenceKeys(items []ReferenceAsset) []string {
	keys := make([]string, 0, len(items))
	for _, item := range items {
		keys = append(keys, item.Ref.Key)
	}
	return keys
}

func TestListReferencesFiltersSearchAndTags(t *testing.T) {
	db := openTestStore(t)
	ctx := context.Background()
	tagA := mustCreateTag(t, db, "app", "Alpha")
	tagB := mustCreateTag(t, db, "app", "Beta")
	foreign := mustCreateTag(t, db, "other", "Foreign")

	asset1 := insertNamedAsset(t, db, testHashID(1), "Stra\u00dfe Report.png", KindImage, VisibilityPublic)
	asset2 := insertNamedAsset(t, db, testHashID(2), "STRASSE report.mp4", KindVideo, VisibilityPrivate)
	asset3 := insertNamedAsset(t, db, testHashID(3), "Cafe\u0301  Notes.wav", KindAudio, VisibilityPublic)
	asset4 := insertNamedAsset(t, db, testHashID(4), "100%_draft\\final.pdf", KindDocument, VisibilityPrivate)

	mustPutReference(t, db, "app", "library:1", asset1.ID, []string{tagA.ID})
	mustPutReference(t, db, "app", "library:2", asset2.ID, []string{tagB.ID})
	mustPutReference(t, db, "app", "library:3", asset3.ID, []string{tagB.ID, tagA.ID})
	mustPutReference(t, db, "app", "library:4", asset4.ID, []string{})
	mustPutReference(t, db, "app", "other:1", asset1.ID, []string{tagA.ID})

	cases := []struct {
		name   string
		prefix string
		tag    string
		query  string
		vis    Visibility
		kinds  []MediaKind
		keys   []string
	}{
		{name: "all ordered", keys: []string{"library:1", "library:2", "library:3", "library:4", "other:1"}},
		{name: "prefix", prefix: "library:", keys: []string{"library:1", "library:2", "library:3", "library:4"}},
		{name: "tag A", tag: tagA.ID, keys: []string{"library:1", "library:3", "other:1"}},
		{name: "tag B", tag: tagB.ID, keys: []string{"library:2", "library:3"}},
		{name: "unknown tag", tag: testHashID(999), keys: []string{}},
		{name: "foreign tag", tag: foreign.ID, keys: []string{}},
		{name: "filename folded", prefix: "library:", query: "strasse report",
			keys: []string{"library:1", "library:2"}},
		{name: "filename nfd and spaces", prefix: "library:", query: "Cafe\u0301 notes",
			keys: []string{"library:3"}},
		{name: "literal percent", prefix: "library:", query: "%",
			keys: []string{"library:4"}},
		{name: "literal underscore", prefix: "library:", query: "_",
			keys: []string{"library:4"}},
		{name: "literal backslash", prefix: "library:", query: "\\",
			keys: []string{"library:4"}},
		{name: "public", prefix: "library:", vis: VisibilityPublic,
			keys: []string{"library:1", "library:3"}},
		{name: "private", prefix: "library:", vis: VisibilityPrivate,
			keys: []string{"library:2", "library:4"}},
		{name: "audio or video", prefix: "library:", kinds: []MediaKind{KindVideo, KindAudio},
			keys: []string{"library:2", "library:3"}},
		{name: "public audio", prefix: "library:", vis: VisibilityPublic, kinds: []MediaKind{KindAudio},
			keys: []string{"library:3"}},
		{name: "tag A private", prefix: "library:", tag: tagA.ID, vis: VisibilityPrivate, keys: []string{}},
		{name: "combined", prefix: "library:", tag: tagB.ID, query: "strasse",
			vis: VisibilityPrivate, kinds: []MediaKind{KindVideo}, keys: []string{"library:2"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			items, total, err := db.ListReferences(ctx, ReferenceListOptions{
				Namespace:  "app",
				Prefix:     tc.prefix,
				TagID:      tc.tag,
				Query:      normalizedQuery(t, tc.query),
				Visibility: tc.vis,
				Kinds:      tc.kinds,
				Limit:      50,
				Offset:     0,
			})
			if err != nil {
				t.Fatal(err)
			}
			if got := referenceKeys(items); !reflect.DeepEqual(got, tc.keys) {
				t.Fatalf("keys = %v, want %v", got, tc.keys)
			}
			if total != len(tc.keys) {
				t.Fatalf("total = %d, want %d", total, len(tc.keys))
			}
			for _, item := range items {
				if item.Ref.Tags == nil {
					t.Fatalf("tags are nil for %s", item.Ref.Key)
				}
			}
		})
	}

	// Multi-tag refs appear once and tags are ordered by normalized name.
	items, total, err := db.ListReferences(ctx, ReferenceListOptions{
		Namespace: "app", Prefix: "library:", Limit: 50, Offset: 0,
	})
	if err != nil || total != 4 || len(items) != 4 {
		t.Fatalf("list = %d/%d %v", len(items), total, err)
	}
	if got := items[2].Ref.Tags; len(got) != 2 || got[0].Name != "Alpha" || got[1].Name != "Beta" {
		t.Fatalf("multi-tag ref tags = %+v", got)
	}
	if items[3].Ref.Tags == nil || len(items[3].Ref.Tags) != 0 {
		t.Fatalf("untagged ref tags = %#v", items[3].Ref.Tags)
	}

	// Pagination stays deterministic and offset-beyond-total is empty.
	paged, total, err := db.ListReferences(ctx, ReferenceListOptions{
		Namespace: "app", Prefix: "library:", Limit: 2, Offset: 1,
	})
	if err != nil || total != 4 || !reflect.DeepEqual(referenceKeys(paged), []string{"library:2", "library:3"}) {
		t.Fatalf("paged = %v total=%d err=%v", referenceKeys(paged), total, err)
	}
	past, total, err := db.ListReferences(ctx, ReferenceListOptions{
		Namespace: "app", Prefix: "library:", Limit: 2, Offset: 99,
	})
	if err != nil || total != 4 || len(past) != 0 {
		t.Fatalf("past end = %v total=%d err=%v", referenceKeys(past), total, err)
	}

	// Tags marshal as an empty array on untagged references.
	raw, err := json.Marshal(items[3].Ref)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"tags":[]`) {
		t.Fatalf("untagged ref JSON = %s", raw)
	}

	// Both asset insert paths persist a normalized search key while keeping
	// original_name as the display value.
	var original, search string
	if err := db.db.QueryRow(
		`SELECT original_name, search_name FROM assets WHERE id = ?`, asset1.ID,
	).Scan(&original, &search); err != nil {
		t.Fatal(err)
	}
	if original != "Stra\u00dfe Report.png" || search != "strasse report.png" {
		t.Fatalf("stored name/search = %q / %q", original, search)
	}
	var secondOriginal, secondSearch string
	if err := db.db.QueryRow(
		`SELECT original_name, search_name FROM assets WHERE id = ?`, asset3.ID,
	).Scan(&secondOriginal, &secondSearch); err != nil {
		t.Fatal(err)
	}
	if secondOriginal != "Cafe\u0301  Notes.wav" || secondSearch != "caf\u00e9 notes.wav" {
		t.Fatalf("nfd stored name/search = %q / %q", secondOriginal, secondSearch)
	}
	admitAsset := testHashID(5)
	admitBlob := testHashID(6)
	if _, err := db.AdmitIngest(ctx, IngestRequest{
		Blob: NewBlob{ID: admitBlob, Mime: "video/mp4", Ext: "mp4", Size: 1, Kind: KindVideo},
		Asset: NewAsset{
			ID: admitAsset, BlobID: admitBlob,
			OriginalName: "Admit  STRASSE Clip.mp4", Visibility: VisibilityPublic,
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.db.QueryRow(
		`SELECT search_name FROM assets WHERE id = ?`, admitAsset,
	).Scan(&search); err != nil {
		t.Fatal(err)
	}
	if search != "admit strasse clip.mp4" {
		t.Fatalf("admit search_name = %q", search)
	}
}

func TestReferenceListQueryPlansUseIndexes(t *testing.T) {
	db := openTestStore(t)
	cases := []struct {
		name  string
		query string
		args  []any
		want  string
	}{
		{
			name: "tag count membership index",
			query: `EXPLAIN QUERY PLAN
				SELECT ref_key FROM reference_tags rt
				WHERE rt.namespace = ? AND rt.tag_id = ?`,
			args: []any{"app", testHashID(1)},
			want: "idx_reference_tags_tag",
		},
		{
			name: "tag list name order index",
			query: `EXPLAIN QUERY PLAN
				SELECT t.id FROM tags t WHERE t.namespace = ?
				ORDER BY t.normalized_name ASC, t.id ASC LIMIT 50 OFFSET 0`,
			args: []any{"app"},
			want: "sqlite_autoindex_tags_2",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rows, err := db.db.Query(tc.query, tc.args...)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = rows.Close() }()
			var details []string
			for rows.Next() {
				var id, parent, notused int
				var detail string
				if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
					t.Fatal(err)
				}
				details = append(details, detail)
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			joined := fmt.Sprint(details)
			if !strings.Contains(joined, tc.want) {
				t.Fatalf("query plan = %v, want %s", details, tc.want)
			}
		})
	}
}
