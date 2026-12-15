// Package store owns the speech SQLite schema and every query. The database is
// configuration only: settings and phrase profiles. It never stores audio,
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
CREATE TABLE IF NOT EXISTS phrase_profiles (
  id TEXT PRIMARY KEY,
  label TEXT NOT NULL,
  is_enabled INTEGER NOT NULL,
  phrases_json TEXT NOT NULL,
  updated_at TEXT NOT NULL
) STRICT;
CREATE TABLE IF NOT EXISTS schema_meta (
  id INTEGER PRIMARY KEY CHECK (id = 1),
  version INTEGER NOT NULL,
  seeded_at TEXT
) STRICT;
`

// PhraseProfile is one stored phrase profile. UpdatedAt is internal and is
// deliberately absent from the public JSON.
type PhraseProfile struct {
	ID        string   `json:"id"`
	Label     string   `json:"label"`
	Enabled   bool     `json:"enabled"`
	Phrases   []string `json:"phrases"`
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

// Seed writes the first-boot settings and optional phrase profile and marks
// schema_meta.seeded_at in one transaction. It is a one-time gate, not a
// per-row presence check: once seeded_at is set this is a no-op, so a row
// deleted afterwards is never resurrected. It reports whether it seeded.
func (s *Store) Seed(ctx context.Context, settings map[string]string, profile *PhraseProfile) (bool, error) {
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
			phrases, err := json.Marshal(profile.Phrases)
			if err != nil {
				return err
			}
			enabled := 0
			if profile.Enabled {
				enabled = 1
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO phrase_profiles
				   (id, label, is_enabled, phrases_json, updated_at)
				 VALUES (?, ?, ?, ?, strftime('%Y-%m-%dT%H:%M:%fZ','now'))`,
				profile.ID, profile.Label, enabled, string(phrases),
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

const phraseProfileColumns = `id, label, is_enabled, phrases_json, updated_at`

func scanPhraseProfile(row interface{ Scan(dest ...any) error }) (*PhraseProfile, error) {
	var (
		profile PhraseProfile
		enabled int
		phrases string
	)
	if err := row.Scan(
		&profile.ID, &profile.Label, &enabled, &phrases, &profile.UpdatedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	profile.Enabled = enabled != 0
	if err := json.Unmarshal([]byte(phrases), &profile.Phrases); err != nil {
		return nil, fmt.Errorf("phrase profile %s: invalid phrases_json: %w", profile.ID, err)
	}
	if profile.Phrases == nil {
		profile.Phrases = []string{}
	}
	return &profile, nil
}

// PhraseProfile returns one profile or nil when it does not exist.
func (s *Store) PhraseProfile(ctx context.Context, id string) (*PhraseProfile, error) {
	return scanPhraseProfile(s.db.QueryRowContext(ctx,
		`SELECT `+phraseProfileColumns+` FROM phrase_profiles WHERE id = ?`, id,
	))
}

// ListPhraseProfiles returns every profile ordered by ID.
func (s *Store) ListPhraseProfiles(ctx context.Context) ([]PhraseProfile, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+phraseProfileColumns+` FROM phrase_profiles ORDER BY id`,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	profiles := []PhraseProfile{}
	for rows.Next() {
		profile, err := scanPhraseProfile(rows)
		if err != nil {
			return nil, err
		}
		profiles = append(profiles, *profile)
	}
	return profiles, rows.Err()
}

// UpsertPhraseProfile inserts or replaces one profile atomically and refreshes
// updated_at.
func (s *Store) UpsertPhraseProfile(ctx context.Context, profile PhraseProfile) error {
	phrases, err := json.Marshal(profile.Phrases)
	if err != nil {
		return err
	}
	enabled := 0
	if profile.Enabled {
		enabled = 1
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO phrase_profiles
		   (id, label, is_enabled, phrases_json, updated_at)
		 VALUES (?, ?, ?, ?, strftime('%Y-%m-%dT%H:%M:%fZ','now'))
		 ON CONFLICT(id) DO UPDATE SET
		   label = excluded.label,
		   is_enabled = excluded.is_enabled,
		   phrases_json = excluded.phrases_json,
		   updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')`,
		profile.ID, profile.Label, enabled, string(phrases),
	)
	return err
}

// DeletePhraseProfile removes one profile. The one-time seed gate does not
// recreate it on restart.
func (s *Store) DeletePhraseProfile(ctx context.Context, id string) (bool, error) {
	result, err := s.db.ExecContext(ctx, "DELETE FROM phrase_profiles WHERE id = ?", id)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	return changed > 0, err
}
