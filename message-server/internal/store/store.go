// Package store owns the message SQLite schema and every query. It maps
// snake_case rows to domain records in one place.
package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// SchemaVersion is the current message database shape. It is recorded in
// PRAGMA user_version. A mismatch is a hard startup error: the service never
// migrates an old database at runtime (migration-standards.md).
const SchemaVersion = 1

const schema = `
CREATE TABLE messages (
  id TEXT PRIMARY KEY,
  source_app TEXT NOT NULL,
  sender_principal TEXT NOT NULL,
  sender_auth_sub TEXT,
  sender_kind TEXT NOT NULL CHECK (sender_kind IN ('user','service')),
  kind TEXT NOT NULL CHECK (length(kind) BETWEEN 1 AND 32 AND kind GLOB '[a-z]*' AND kind NOT GLOB '*[^a-z0-9_-]*'),
  subject TEXT NOT NULL CHECK (length(subject) BETWEEN 1 AND 200),
  body TEXT NOT NULL CHECK (length(body) BETWEEN 1 AND 65536),
  data TEXT CHECK (data IS NULL OR (json_valid(data) AND length(data) <= 16384)),
  action_url TEXT CHECK (action_url IS NULL OR length(action_url) <= 2048),
  source_ref TEXT CHECK (source_ref IS NULL OR length(source_ref) <= 128),
  request_hash TEXT NOT NULL,
  idempotency_key TEXT NOT NULL CHECK (length(idempotency_key) BETWEEN 8 AND 128),
  created_at INTEGER NOT NULL,
  CONSTRAINT uq_messages_idempotency UNIQUE (source_app, sender_principal, idempotency_key),
  CHECK (sender_kind <> 'user' OR sender_auth_sub IS NOT NULL),
  CHECK (sender_kind <> 'service' OR sender_auth_sub IS NULL)
) STRICT;
CREATE INDEX idx_messages_sender_created ON messages(sender_principal, created_at, id);

CREATE TABLE idempotency_tombstones (
  source_app TEXT NOT NULL,
  sender_principal TEXT NOT NULL,
  idempotency_key TEXT NOT NULL,
  request_hash TEXT NOT NULL,
  message_id TEXT NOT NULL,
  purged_at INTEGER NOT NULL,
  expires_at INTEGER NOT NULL,
  PRIMARY KEY (source_app, sender_principal, idempotency_key)
) STRICT;
CREATE INDEX idx_idempotency_tombstones_expires ON idempotency_tombstones(expires_at);

CREATE TABLE deliveries (
  id TEXT PRIMARY KEY,
  message_id TEXT NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
  recipient_auth_sub TEXT NOT NULL CHECK (length(recipient_auth_sub) BETWEEN 1 AND 128),
  state TEXT NOT NULL CHECK (state IN ('unread','read','archived')),
  read_at INTEGER,
  archived_at INTEGER,
  deleted_at INTEGER,
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL,
  CONSTRAINT uq_deliveries_message_recipient UNIQUE (message_id, recipient_auth_sub)
) STRICT;
CREATE INDEX idx_deliveries_recipient_state_created ON deliveries(recipient_auth_sub, state, created_at, id);
CREATE INDEX idx_deliveries_message ON deliveries(message_id);

CREATE TABLE email_jobs (
  id TEXT PRIMARY KEY,
  purpose TEXT NOT NULL CHECK (purpose IN ('verification','forward')),
  auth_sub TEXT NOT NULL CHECK (length(auth_sub) BETWEEN 1 AND 128),
  delivery_id TEXT REFERENCES deliveries(id) ON DELETE CASCADE,
  to_address TEXT NOT NULL,
  verification_url TEXT,
  state TEXT NOT NULL CHECK (state IN ('pending','sending','sent','failed','skipped')),
  skip_reason TEXT CHECK (skip_reason IS NULL OR skip_reason IN ('no_verified_address','forwarding_disabled','email_disabled','address_changed')),
  attempts INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
  next_attempt_at INTEGER,
  leased_until INTEGER,
  sent_at INTEGER,
  claim_token TEXT,
  last_error TEXT,
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL,
  CHECK (purpose <> 'forward' OR delivery_id IS NOT NULL),
  CHECK (purpose <> 'verification' OR delivery_id IS NULL)
) STRICT;
CREATE INDEX idx_email_jobs_state_next ON email_jobs(state, next_attempt_at);
CREATE INDEX idx_email_jobs_auth_sub ON email_jobs(auth_sub);
CREATE UNIQUE INDEX uq_email_jobs_forward_delivery ON email_jobs(delivery_id) WHERE delivery_id IS NOT NULL;

CREATE TABLE email_addresses (
  auth_sub TEXT PRIMARY KEY,
  address TEXT NOT NULL COLLATE NOCASE CHECK (length(address) BETWEEN 3 AND 254),
  verified_at INTEGER,
  verification_hash TEXT,
  verification_expires_at INTEGER,
  last_verification_at INTEGER,
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL
) STRICT;

CREATE TABLE email_preferences (
  auth_sub TEXT PRIMARY KEY,
  forward_to_email INTEGER NOT NULL DEFAULT 0 CHECK (forward_to_email IN (0, 1)),
  updated_at INTEGER NOT NULL
) STRICT;

CREATE TABLE settings (
  key TEXT PRIMARY KEY,
  value TEXT NOT NULL,
  updated_at INTEGER NOT NULL
) STRICT;
`

var expectedTables = []string{
	"deliveries",
	"email_addresses",
	"email_jobs",
	"email_preferences",
	"idempotency_tombstones",
	"messages",
	"settings",
}

type Store struct {
	db *sql.DB
}

// Open creates the current schema on an empty database and rejects any other
// version or table shape. It never upgrades or repairs an old database.
func Open(dbPath string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		return nil, err
	}
	dsn := "file:" + dbPath + "?_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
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
	if err := initSchema(db); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &Store{db: db}, nil
}

func tableSet(db *sql.DB) (map[string]bool, error) {
	rows, err := db.Query("SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	found := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		found[name] = true
	}
	return found, rows.Err()
}

func validateTableSet(found map[string]bool) error {
	want := append([]string(nil), expectedTables...)
	got := make([]string, 0, len(found))
	for name := range found {
		got = append(got, name)
	}
	sort.Strings(want)
	sort.Strings(got)
	if strings.Join(want, ",") != strings.Join(got, ",") {
		return fmt.Errorf(
			"message database tables [%s] do not match this release [%s]; back up and recreate the message data directory (see docs/message-server.md)",
			strings.Join(got, ", "), strings.Join(want, ", "),
		)
	}
	return nil
}

func initSchema(db *sql.DB) error {
	var version int
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	var tables int
	if err := db.QueryRow(
		"SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'",
	).Scan(&tables); err != nil {
		return err
	}
	if version == 0 && tables == 0 {
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		if _, err := tx.Exec(schema); err != nil {
			return err
		}
		if _, err := tx.Exec(fmt.Sprintf("PRAGMA user_version = %d", SchemaVersion)); err != nil {
			return err
		}
		return tx.Commit()
	}
	if version != SchemaVersion {
		return fmt.Errorf(
			"message database schema version %d is incompatible with this release (%d); back up and recreate the message data directory (see docs/message-server.md)",
			version, SchemaVersion,
		)
	}
	found, err := tableSet(db)
	if err != nil {
		return err
	}
	return validateTableSet(found)
}

func (s *Store) Close() error {
	return s.db.Close()
}

func (s *Store) Ping(ctx context.Context) bool {
	var one int
	return s.db.QueryRowContext(ctx, "SELECT 1").Scan(&one) == nil
}

func nowUnix() int64 { return time.Now().Unix() }

func IsUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "UNIQUE constraint failed") || strings.Contains(msg, "constraint failed: UNIQUE")
}

// NewID returns a random RFC 4122 v4 UUID for message, delivery, and job ids.
func NewID() string {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		panic(err)
	}
	buf[6] = (buf[6] & 0x0f) | 0x40
	buf[8] = (buf[8] & 0x3f) | 0x80
	return strings.Join([]string{
		hex.EncodeToString(buf[0:4]),
		hex.EncodeToString(buf[4:6]),
		hex.EncodeToString(buf[6:8]),
		hex.EncodeToString(buf[8:10]),
		hex.EncodeToString(buf[10:16]),
	}, "-")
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

func (s *Store) SetSetting(ctx context.Context, key, value string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO settings (key, value, updated_at) VALUES (?, ?, unixepoch())
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
		key, value,
	)
	return err
}

func (s *Store) SetSettings(ctx context.Context, values map[string]string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for key, value := range values {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO settings (key, value, updated_at) VALUES (?, ?, unixepoch())
			 ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
			key, value,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}
