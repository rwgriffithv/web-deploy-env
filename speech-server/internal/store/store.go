// Package store owns the speech SQLite schema and every query. The database is
// configuration only: settings and keyword profiles. It never stores audio,
// transcripts, TTS input text, sessions, or users.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite"
)

// SchemaVersion is the current self-initialized schema version recorded in
// schema_meta. It is not a migration counter; the service has no migration
// tooling.
const SchemaVersion = 1

const schema = `
CREATE TABLE IF NOT EXISTS settings (
  key TEXT PRIMARY KEY,
  value TEXT NOT NULL,
  updated_at TEXT NOT NULL
) STRICT;
CREATE TABLE IF NOT EXISTS keyword_profiles (
  id TEXT PRIMARY KEY,
  label TEXT NOT NULL,
  purpose TEXT NOT NULL,
  "match" TEXT NOT NULL,
  confirm TEXT NOT NULL,
  enabled INTEGER NOT NULL,
  keywords_json TEXT NOT NULL,
  revision INTEGER NOT NULL,
  updated_at TEXT NOT NULL
) STRICT;
CREATE TABLE IF NOT EXISTS schema_meta (
  id INTEGER PRIMARY KEY CHECK (id = 1),
  version INTEGER NOT NULL,
  seeded_at TEXT
) STRICT;
`

// KeywordProfile is one stored keyword profile. Revision is an internal
// compile-buffer counter and is deliberately absent from the public JSON.
type KeywordProfile struct {
	ID        string   `json:"id"`
	Label     string   `json:"label"`
	Purpose   string   `json:"purpose"`
	Match     string   `json:"match"`
	Confirm   string   `json:"confirm"`
	Enabled   bool     `json:"enabled"`
	Keywords  []string `json:"keywords"`
	Revision  int64    `json:"-"`
	UpdatedAt string   `json:"-"`
}

// SchemaMeta is the single-row initialization record used by readiness
// checks.
type SchemaMeta struct {
	Version  int
	SeededAt string
}

type Store struct {
	db *sql.DB
}

// Open creates the database directory, opens SQLite with the service pragmas,
// and self-initializes the schema. WAL is persistent; the other pragmas are
// applied to the single long-lived connection.
func Open(dbPath string) (*Store, error) {
	if strings.TrimSpace(dbPath) == "" {
		return nil, errors.New("database path is required")
	}
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		return nil, err
	}
	dsn := "file:" + dbPath
	separator := "?"
	if strings.Contains(dsn, "?") {
		separator = "&"
	}
	db, err := sql.Open("sqlite", dsn+separator+"_txlock=immediate")
	if err != nil {
		return nil, err
	}
	// One writer at a time keeps the read-then-write seed gate and settings
	// updates deterministic.
	db.SetMaxOpenConns(1)
	for _, pragma := range []string{
		"journal_mode = WAL",
		"synchronous = NORMAL",
		"foreign_keys = ON",
		"busy_timeout = 5000",
	} {
		if _, err := db.Exec("PRAGMA " + pragma); err != nil {
			_ = db.Close()
			return nil, err
		}
	}
	if _, err := db.Exec(schema); err != nil {
		_ = db.Close()
		return nil, err
	}
	if _, err := db.Exec(
		`INSERT INTO schema_meta (id, version) VALUES (1, ?) ON CONFLICT(id) DO NOTHING`,
		SchemaVersion,
	); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) Ping(ctx context.Context) bool {
	var one int
	return s.db.QueryRowContext(ctx, "SELECT 1").Scan(&one) == nil
}

// withTx runs a write transaction. The connection uses _txlock=immediate, so
// read-then-write flows take the write lock before the first read.
func (s *Store) withTx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// SchemaMeta reads the single initialization row.
func (s *Store) SchemaMeta(ctx context.Context) (SchemaMeta, error) {
	var (
		meta     SchemaMeta
		seededAt sql.NullString
	)
	if err := s.db.QueryRowContext(ctx,
		`SELECT version, seeded_at FROM schema_meta WHERE id = 1`,
	).Scan(&meta.Version, &seededAt); err != nil {
		return SchemaMeta{}, err
	}
	if seededAt.Valid {
		meta.SeededAt = seededAt.String
	}
	return meta, nil
}

// Seeded reports whether the one-time first-boot seed has completed.
func (s *Store) Seeded(ctx context.Context) (bool, error) {
	meta, err := s.SchemaMeta(ctx)
	if err != nil {
		return false, err
	}
	return meta.SeededAt != "", nil
}

// Seed writes the first-boot settings and optional keyword profile and marks
// schema_meta.seeded_at in one transaction. It is a one-time gate, not a
// per-row presence check: once seeded_at is set this is a no-op, so a row
// deleted afterwards is never resurrected. It reports whether it seeded.
func (s *Store) Seed(ctx context.Context, settings map[string]string, profile *KeywordProfile) (bool, error) {
	seeded := false
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var seededAt sql.NullString
		if err := tx.QueryRowContext(ctx,
			`SELECT seeded_at FROM schema_meta WHERE id = 1`,
		).Scan(&seededAt); err != nil {
			return err
		}
		if seededAt.Valid && seededAt.String != "" {
			return nil
		}
		for key, value := range settings {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO settings (key, value, updated_at)
				 VALUES (?, ?, strftime('%Y-%m-%dT%H:%M:%fZ','now'))`,
				key, value,
			); err != nil {
				return err
			}
		}
		if profile != nil {
			keywords, err := json.Marshal(profile.Keywords)
			if err != nil {
				return err
			}
			revision := profile.Revision
			if revision < 1 {
				revision = 1
			}
			enabled := 0
			if profile.Enabled {
				enabled = 1
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO keyword_profiles
				   (id, label, purpose, "match", confirm, enabled, keywords_json, revision, updated_at)
				 VALUES (?, ?, ?, ?, ?, ?, ?, ?, strftime('%Y-%m-%dT%H:%M:%fZ','now'))`,
				profile.ID, profile.Label, profile.Purpose, profile.Match, profile.Confirm,
				enabled, string(keywords), revision,
			); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE schema_meta SET seeded_at = strftime('%Y-%m-%dT%H:%M:%fZ','now') WHERE id = 1`,
		); err != nil {
			return err
		}
		seeded = true
		return nil
	})
	return seeded, err
}

func (s *Store) GetSetting(ctx context.Context, key string) (*string, error) {
	var value string
	err := s.db.QueryRowContext(ctx, "SELECT value FROM settings WHERE key = ?", key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &value, nil
}

// AllSettings returns every stored setting row.
func (s *Store) AllSettings(ctx context.Context) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT key, value FROM settings")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	values := map[string]string{}
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return nil, err
		}
		values[key] = value
	}
	return values, rows.Err()
}

func (s *Store) SetSetting(ctx context.Context, key, value string) error {
	return s.SetSettings(ctx, map[string]string{key: value})
}

// SetSettings writes several settings in one transaction so a mid-loop
// failure cannot leave a partially applied policy.
func (s *Store) SetSettings(ctx context.Context, values map[string]string) error {
	if len(values) == 0 {
		return nil
	}
	return s.withTx(ctx, func(tx *sql.Tx) error {
		for key, value := range values {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO settings (key, value, updated_at) VALUES (?, ?, strftime('%Y-%m-%dT%H:%M:%fZ','now'))
				 ON CONFLICT(key) DO UPDATE SET value = excluded.value,
				   updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')`,
				key, value,
			); err != nil {
				return err
			}
		}
		return nil
	})
}

// DeleteSetting removes one stored setting. The one-time seed gate does not
// recreate it on restart.
func (s *Store) DeleteSetting(ctx context.Context, key string) (bool, error) {
	result, err := s.db.ExecContext(ctx, "DELETE FROM settings WHERE key = ?", key)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	return changed > 0, err
}

const profileColumns = `id, label, purpose, "match", confirm, enabled, keywords_json, revision, updated_at`

func scanProfile(row interface{ Scan(dest ...any) error }) (*KeywordProfile, error) {
	var (
		profile  KeywordProfile
		enabled  int
		keywords string
	)
	if err := row.Scan(
		&profile.ID, &profile.Label, &profile.Purpose, &profile.Match, &profile.Confirm,
		&enabled, &keywords, &profile.Revision, &profile.UpdatedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	profile.Enabled = enabled != 0
	if err := json.Unmarshal([]byte(keywords), &profile.Keywords); err != nil {
		return nil, fmt.Errorf("keyword profile %s: invalid keywords_json: %w", profile.ID, err)
	}
	if profile.Keywords == nil {
		profile.Keywords = []string{}
	}
	return &profile, nil
}

// KeywordProfile returns one profile or nil when it does not exist.
func (s *Store) KeywordProfile(ctx context.Context, id string) (*KeywordProfile, error) {
	return scanProfile(s.db.QueryRowContext(ctx,
		`SELECT `+profileColumns+` FROM keyword_profiles WHERE id = ?`, id,
	))
}

// ListKeywordProfiles returns every profile ordered by ID.
func (s *Store) ListKeywordProfiles(ctx context.Context) ([]KeywordProfile, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+profileColumns+` FROM keyword_profiles ORDER BY id`,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	profiles := []KeywordProfile{}
	for rows.Next() {
		profile, err := scanProfile(rows)
		if err != nil {
			return nil, err
		}
		profiles = append(profiles, *profile)
	}
	return profiles, rows.Err()
}

// UpsertKeywordProfile inserts or replaces one profile atomically. Replacing a
// row increments its revision and refreshes updated_at, so every management
// write is observable as a new compile generation. It returns the stored
// revision.
func (s *Store) UpsertKeywordProfile(ctx context.Context, profile KeywordProfile) (int64, error) {
	keywords, err := json.Marshal(profile.Keywords)
	if err != nil {
		return 0, err
	}
	enabled := 0
	if profile.Enabled {
		enabled = 1
	}
	revision := profile.Revision
	if revision < 1 {
		revision = 1
	}
	var stored int64
	err = s.db.QueryRowContext(ctx,
		`INSERT INTO keyword_profiles
		   (id, label, purpose, "match", confirm, enabled, keywords_json, revision, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, strftime('%Y-%m-%dT%H:%M:%fZ','now'))
		 ON CONFLICT(id) DO UPDATE SET
		   label = excluded.label,
		   purpose = excluded.purpose,
		   "match" = excluded."match",
		   confirm = excluded.confirm,
		   enabled = excluded.enabled,
		   keywords_json = excluded.keywords_json,
		   revision = keyword_profiles.revision + 1,
		   updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		 RETURNING revision`,
		profile.ID, profile.Label, profile.Purpose, profile.Match, profile.Confirm,
		enabled, string(keywords), revision,
	).Scan(&stored)
	if err != nil {
		return 0, err
	}
	return stored, nil
}

// BumpKeywordProfileRevision increments one profile's compile revision after a
// successful recompile and returns the new value. It never changes the profile
// content.
func (s *Store) BumpKeywordProfileRevision(ctx context.Context, id string) (int64, error) {
	var revision int64
	err := s.db.QueryRowContext(ctx,
		`UPDATE keyword_profiles
		 SET revision = revision + 1,
		     updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		 WHERE id = ?
		 RETURNING revision`,
		id,
	).Scan(&revision)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("keyword profile %s does not exist", id)
	}
	if err != nil {
		return 0, err
	}
	return revision, nil
}

// DeleteKeywordProfile removes one profile. The one-time seed gate does not
// recreate it on restart.
func (s *Store) DeleteKeywordProfile(ctx context.Context, id string) (bool, error) {
	result, err := s.db.ExecContext(ctx, "DELETE FROM keyword_profiles WHERE id = ?", id)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	return changed > 0, err
}
