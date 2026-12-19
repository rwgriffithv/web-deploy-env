package store

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func createRawSchema(t *testing.T, statements []string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "message.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range statements {
		if _, err := db.Exec(statement); err != nil {
			_ = db.Close()
			t.Fatalf("raw schema statement failed: %v\n%s", err, statement)
		}
	}
	if _, err := db.Exec("PRAGMA user_version = 1"); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func alteredSchema(mutate func([]string) []string) []string {
	statements := append([]string(nil), schemaObjects...)
	return mutate(statements)
}

func TestSchemaRejectsMissingOrAlteredRequiredShape(t *testing.T) {
	// Pre-feature 7-table database is rejected before serving requests.
	legacy := createRawSchema(t, []string{
		`CREATE TABLE messages (id TEXT PRIMARY KEY)`,
		`CREATE TABLE idempotency_tombstones (id TEXT PRIMARY KEY)`,
		`CREATE TABLE deliveries (id TEXT PRIMARY KEY)`,
		`CREATE TABLE email_jobs (id TEXT PRIMARY KEY)`,
		`CREATE TABLE email_addresses (id TEXT PRIMARY KEY)`,
		`CREATE TABLE email_preferences (id TEXT PRIMARY KEY)`,
		`CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT NOT NULL)`,
	})
	if _, err := Open(legacy); err == nil || !strings.Contains(err.Error(), "tables") {
		t.Fatalf("legacy 7-table database error = %v", err)
	}
	if _, err := Open(legacy); err == nil || !strings.Contains(err.Error(), "back up and recreate") {
		t.Fatalf("legacy error missing recreation guidance: %v", err)
	}

	cases := []struct {
		name   string
		mutate func([]string) []string
	}{
		{"missing new messages column", func(s []string) []string {
			return replaceSchema(s, `  forward_to_email INTEGER NOT NULL DEFAULT 0 CHECK (forward_to_email IN (0, 1)),
`, ``)
		}},
		{"missing group member visibility column", func(s []string) []string {
			return replaceSchema(s, `member_visibility TEXT NOT NULL CHECK (member_visibility IN ('members','owners')),
  member_limit`, `member_limit`)
		}},
		{"altered messages foreign key action", func(s []string) []string {
			return replaceSchema(s, `group_id TEXT REFERENCES groups(id) ON DELETE RESTRICT`,
				`group_id TEXT REFERENCES groups(id) ON DELETE SET NULL`)
		}},
		{"altered group kind check", func(s []string) []string {
			return replaceSchema(s, `kind TEXT NOT NULL CHECK (kind IN ('list','room'))`,
				`kind TEXT NOT NULL CHECK (kind IN ('list','channel'))`)
		}},
		{"missing thread root partial unique index", func(s []string) []string {
			return removeSchemaPrefix(s, `CREATE UNIQUE INDEX uq_threads_root_message`)
		}},
		{"altered active membership partial predicate", func(s []string) []string {
			return replaceSchema(s, `WHERE removed_version IS NULL`,
				`WHERE removed_version IS NOT NULL`)
		}},
		{"missing deliveries ordering index", func(s []string) []string {
			return removeSchemaPrefix(s, `CREATE INDEX idx_deliveries_message_recipient`)
		}},
		{"altered fanout state enum", func(s []string) []string {
			return replaceSchema(s, `state TEXT NOT NULL CHECK (state IN ('pending','sending','complete','failed'))`,
				`state TEXT NOT NULL CHECK (state IN ('pending','sending','complete','failed','paused'))`)
		}},
		{"altered group membership foreign key", func(s []string) []string {
			return replaceSchema(s, `group_id TEXT NOT NULL REFERENCES groups(id) ON DELETE CASCADE`,
				`group_id TEXT NOT NULL REFERENCES groups(id) ON DELETE RESTRICT`)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := createRawSchema(t, alteredSchema(tc.mutate))
			// Store a sentinel row to prove failed validation does not mutate data or schema.
			raw, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := raw.Exec(`INSERT INTO settings (key, value, updated_at) VALUES ('probe', '7', 1)`); err != nil {
				_ = raw.Close()
				t.Fatal(err)
			}
			beforeInfo, err := os.Stat(path)
			if err != nil {
				_ = raw.Close()
				t.Fatal(err)
			}
			_ = raw.Close()
			if _, err := Open(path); err == nil {
				t.Fatal("malformed schema opened")
			} else if !strings.Contains(err.Error(), "back up and recreate") {
				t.Fatalf("malformed schema error lacks guidance: %v", err)
			}
			raw, err = sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = raw.Close() }()
			var version int
			if err := raw.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 1 {
				t.Fatalf("user_version after rejected open = %d, %v", version, err)
			}
			var value string
			if err := raw.QueryRow(`SELECT value FROM settings WHERE key = 'probe'`).Scan(&value); err != nil || value != "7" {
				t.Fatalf("sentinel row after rejected open = %q, %v", value, err)
			}
			afterInfo, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if !beforeInfo.ModTime().Equal(afterInfo.ModTime()) && beforeInfo.Size() != afterInfo.Size() {
				t.Fatalf("rejected open changed db size: %d -> %d", beforeInfo.Size(), afterInfo.Size())
			}
		})
	}
}

func replaceSchema(statements []string, old, new string) []string {
	out := append([]string(nil), statements...)
	found := false
	for i, statement := range out {
		if strings.Contains(statement, old) {
			out[i] = strings.ReplaceAll(statement, old, new)
			found = true
		}
	}
	if !found {
		panic("schema anchor not found: " + old)
	}
	return out
}

func removeSchemaPrefix(statements []string, prefix string) []string {
	out := make([]string, 0, len(statements))
	for _, statement := range statements {
		if strings.HasPrefix(statement, prefix) {
			continue
		}
		out = append(out, statement)
	}
	return out
}
