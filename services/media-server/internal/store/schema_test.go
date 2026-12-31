package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

func TestFreshSchemaHasCurrentShapeSearchAndTagTables(t *testing.T) {
	db := openTestStore(t)

	columns := func(table string) map[string]struct{} {
		t.Helper()
		rows, err := db.db.Query(`SELECT name FROM pragma_table_info(?)`, table)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rows.Close() }()
		out := map[string]struct{}{}
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				t.Fatal(err)
			}
			out[name] = struct{}{}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	assetColumns := columns("assets")
	for _, name := range []string{"id", "blob_id", "original_name", "search_name", "visibility", "created_at", "referenced_at", "unreferenced_at"} {
		if _, ok := assetColumns[name]; !ok {
			t.Fatalf("assets missing column %s: %v", name, assetColumns)
		}
	}
	for _, name := range []string{"id", "namespace", "name", "normalized_name", "created_at", "updated_at"} {
		if _, ok := columns("tags")[name]; !ok {
			t.Fatalf("tags missing column %s", name)
		}
	}
	for _, name := range []string{"namespace", "ref_key", "tag_id", "created_at"} {
		if _, ok := columns("reference_tags")[name]; !ok {
			t.Fatalf("reference_tags missing column %s", name)
		}
	}

	// Tag ids use the lowercase 64-hex check constraint.
	if _, err := db.db.Exec(
		`INSERT INTO tags (id, namespace, name, normalized_name) VALUES ('bad', 'app', 'x', 'x')`,
	); err == nil {
		t.Fatal("tags accepted malformed id")
	}
	if _, err := db.db.Exec(
		`INSERT INTO tags (id, namespace, name, normalized_name) VALUES (?, 'app', 'x', 'x')`,
		strings.Repeat("A", 64),
	); err == nil {
		t.Fatal("tags accepted uppercase id")
	}

	// Both reference tags foreign keys cascade on delete.
	rows, err := db.db.Query(`SELECT "table", "from", "to", on_delete FROM pragma_foreign_key_list('reference_tags')`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	foundRef, foundTag := false, false
	for rows.Next() {
		var table, from, to, onDelete string
		if err := rows.Scan(&table, &from, &to, &onDelete); err != nil {
			t.Fatal(err)
		}
		if onDelete != "CASCADE" {
			t.Fatalf("foreign key %s.%s on_delete = %s", table, from, onDelete)
		}
		switch {
		case table == "asset_refs" && from == "namespace" && to == "namespace":
			foundRef = true
		case table == "asset_refs" && from == "ref_key" && to == "ref_key":
			foundRef = true
		case table == "tags" && from == "tag_id" && to == "id":
			foundTag = true
		case table == "tags" && from == "namespace" && to == "namespace":
			foundTag = true
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !foundRef || !foundTag {
		t.Fatalf("missing cascading foreign keys: ref=%v tag=%v", foundRef, foundTag)
	}

	var indexCount int
	if err := db.db.QueryRow(
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'idx_reference_tags_tag'`,
	).Scan(&indexCount); err != nil || indexCount != 1 {
		t.Fatalf("idx_reference_tags_tag count = %d err=%v", indexCount, err)
	}
}

func TestOldShapeDatabaseIsNotUpgradedOrBackfilled(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	old, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = old.Exec(`
		CREATE TABLE blobs (
		  id TEXT PRIMARY KEY,
		  mime TEXT NOT NULL,
		  ext TEXT NOT NULL,
		  size INTEGER NOT NULL,
		  width INTEGER,
		  height INTEGER,
		  duration_ms INTEGER,
		  kind TEXT NOT NULL CHECK (kind IN ('image','video','audio','document')),
		  created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
		) STRICT;
		CREATE TABLE assets (
		  id TEXT PRIMARY KEY,
		  blob_id TEXT NOT NULL REFERENCES blobs(id) ON DELETE RESTRICT,
		  original_name TEXT NOT NULL,
		  visibility TEXT NOT NULL DEFAULT 'public' CHECK (visibility IN ('public','private')),
		  created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
		  referenced_at TEXT,
		  unreferenced_at TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
		) STRICT;
		CREATE TABLE asset_refs (
		  namespace TEXT NOT NULL,
		  ref_key TEXT NOT NULL,
		  asset_id TEXT NOT NULL REFERENCES assets(id) ON DELETE RESTRICT,
		  payload TEXT NOT NULL DEFAULT '{}',
		  created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
		  updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
		  PRIMARY KEY (namespace, ref_key)
		) STRICT;
	`)
	if err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	var searchColumn int
	if err := db.db.QueryRow(
		`SELECT COUNT(*) FROM pragma_table_info('assets') WHERE name = 'search_name'`,
	).Scan(&searchColumn); err != nil {
		t.Fatal(err)
	}
	if searchColumn != 0 {
		t.Fatalf("old assets table was upgraded with search_name")
	}
	if _, _, err := db.ListReferences(context.Background(), ReferenceListOptions{
		Namespace: "app", Query: "doc", Limit: 50, Offset: 0,
	}); err == nil || !strings.Contains(err.Error(), "search_name") {
		t.Fatalf("old-shape read error = %v, want missing search_name failure", err)
	}
	// Tag queries are not usable against the old assets table either; no
	// compatibility fallback exists.
	if _, err := db.InsertBlob(context.Background(), NewBlob{
		ID: testHashID(1), Mime: "application/pdf", Ext: "pdf", Size: 1, Kind: KindDocument,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.InsertAsset(context.Background(), NewAsset{
		ID: testHashID(2), BlobID: testHashID(1), OriginalName: "x.pdf", Visibility: VisibilityPublic,
	}); err == nil || !strings.Contains(err.Error(), "search_name") {
		t.Fatalf("old-shape insert error = %v, want missing search_name failure", err)
	}
}
