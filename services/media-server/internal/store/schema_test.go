package store

import (
	"context"
	"strings"
	"testing"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/testdb"
)

func TestFreshSchemaHasCurrentShapeSearchAndTagTables(t *testing.T) {
	db, err := Open(context.Background(), DBConfig{URL: testdb.DSN(t)})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	columns := func(table string) map[string]struct{} {
		t.Helper()
		rows, err := db.db.Query(`SELECT column_name FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = $1`, table)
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

	if _, err := db.db.Exec(
		`INSERT INTO tags (id, namespace, name, normalized_name) VALUES ('bad', 'app', 'x', 'x')`,
	); err == nil {
		t.Fatal("tags accepted malformed id")
	}
	if _, err := db.db.Exec(
		`INSERT INTO tags (id, namespace, name, normalized_name) VALUES ($1, 'app', 'x', 'x')`,
		strings.Repeat("A", 64),
	); err == nil {
		t.Fatal("tags accepted uppercase id")
	}

	rows, err := db.db.Query(`
		SELECT tc.constraint_name, rc.delete_rule
		FROM information_schema.table_constraints tc
		JOIN information_schema.referential_constraints rc ON rc.constraint_name = tc.constraint_name
		WHERE tc.table_schema = current_schema() AND tc.table_name = 'reference_tags' AND tc.constraint_type = 'FOREIGN KEY'`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	fkCount := 0
	for rows.Next() {
		var name, rule string
		if err := rows.Scan(&name, &rule); err != nil {
			t.Fatal(err)
		}
		if rule != "CASCADE" {
			t.Fatalf("foreign key %s on_delete = %s", name, rule)
		}
		fkCount++
	}
	if fkCount < 2 {
		t.Fatalf("reference_tags foreign keys = %d, want >=2", fkCount)
	}

	var indexCount int
	if err := db.db.QueryRow(
		`SELECT COUNT(*) FROM pg_indexes WHERE schemaname = current_schema() AND indexname = 'idx_reference_tags_tag'`,
	).Scan(&indexCount); err != nil || indexCount != 1 {
		t.Fatalf("idx_reference_tags_tag count = %d err=%v", indexCount, err)
	}
}
