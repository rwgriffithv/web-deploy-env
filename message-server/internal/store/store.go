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

var schemaObjects = []string{
	`CREATE TABLE messages (
  seq INTEGER PRIMARY KEY AUTOINCREMENT,
  id TEXT NOT NULL UNIQUE,
  source_app TEXT NOT NULL CHECK (length(source_app) BETWEEN 1 AND 128),
  sender_principal TEXT NOT NULL CHECK (length(sender_principal) BETWEEN 1 AND 128),
  sender_auth_sub TEXT CHECK (sender_auth_sub IS NULL OR (length(CAST(sender_auth_sub AS BLOB)) BETWEEN 1 AND 128 AND sender_auth_sub NOT GLOB ('*[' || char(1) || '-' || char(32) || char(127) || ']*'))),
  sender_kind TEXT NOT NULL CHECK (sender_kind IN ('user','service')),
  sender_display_name TEXT CHECK (sender_display_name IS NULL OR (length(sender_display_name) BETWEEN 1 AND 128 AND length(CAST(sender_display_name AS BLOB)) <= 512 AND substr(sender_display_name, 1, 1) <> ' ' AND substr(sender_display_name, -1) <> ' ' AND instr(sender_display_name, char(8232)) = 0 AND instr(sender_display_name, char(8233)) = 0 AND sender_display_name NOT GLOB ('*[' || char(1) || '-' || char(31) || char(127) || ']*'))),
  content_protection TEXT NOT NULL CHECK (content_protection IN ('e2ee','managed','plaintext')),
  content_envelope TEXT NOT NULL CHECK (length(content_envelope) BETWEEN 1 AND 174763 AND content_envelope NOT GLOB '*[^A-Za-z0-9_-]*'),
  notification_path TEXT CHECK (notification_path IS NULL OR (length(CAST(notification_path AS BLOB)) BETWEEN 1 AND 2048 AND substr(notification_path, 1, 1) = '/' AND (length(notification_path) = 1 OR substr(notification_path, 1, 2) <> '//') AND instr(notification_path, char(92)) = 0 AND instr(notification_path, '?') = 0 AND instr(notification_path, '#') = 0 AND notification_path NOT GLOB ('*[' || char(1) || '-' || char(32) || char(127) || ']*'))),
  request_hash TEXT NOT NULL CHECK (length(request_hash) = 64 AND request_hash NOT GLOB '*[^0-9a-f]*'),
  idempotency_key TEXT NOT NULL CHECK (length(idempotency_key) BETWEEN 8 AND 128),
  created_at INTEGER NOT NULL CHECK (created_at >= 0),
  group_id TEXT REFERENCES groups(id) ON DELETE RESTRICT,
  thread_id TEXT REFERENCES threads(id) ON DELETE RESTRICT,
  reply_to_message_id TEXT REFERENCES messages(id) ON DELETE SET NULL,
  recipient_limit INTEGER NOT NULL CHECK (recipient_limit BETWEEN 1 AND 1000000),
  CHECK (sender_kind <> 'user' OR sender_auth_sub IS NOT NULL),
  CHECK (sender_kind <> 'service' OR sender_auth_sub IS NULL),
  CHECK (sender_kind <> 'service' OR sender_display_name IS NULL)
) STRICT`,
	`CREATE UNIQUE INDEX uq_messages_idempotency ON messages(source_app, sender_principal, idempotency_key)`,
	`CREATE INDEX idx_messages_sender_created ON messages(sender_principal, created_at, id)`,
	`CREATE INDEX idx_messages_group_seq ON messages(group_id, seq)`,
	`CREATE INDEX idx_messages_thread_seq ON messages(thread_id, seq)`,
	`CREATE INDEX idx_messages_source_created ON messages(source_app, created_at, id)`,

	`CREATE TABLE idempotency_tombstones (
  source_app TEXT NOT NULL,
  sender_principal TEXT NOT NULL,
  idempotency_key TEXT NOT NULL,
  request_hash TEXT NOT NULL,
  message_id TEXT NOT NULL,
  purged_at INTEGER NOT NULL,
  expires_at INTEGER NOT NULL,
  PRIMARY KEY (source_app, sender_principal, idempotency_key)
) STRICT`,
	`CREATE INDEX idx_idempotency_tombstones_expires ON idempotency_tombstones(expires_at)`,

	`CREATE TABLE deliveries (
  seq INTEGER PRIMARY KEY AUTOINCREMENT,
  id TEXT NOT NULL UNIQUE,
  message_id TEXT NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
  recipient_auth_sub TEXT NOT NULL CHECK (length(recipient_auth_sub) BETWEEN 1 AND 128),
  state TEXT NOT NULL CHECK (state IN ('unread','read','archived')),
  read_at INTEGER,
  archived_at INTEGER,
  deleted_at INTEGER,
  created_at INTEGER NOT NULL CHECK (created_at >= 0),
  updated_at INTEGER NOT NULL CHECK (updated_at >= 0)
) STRICT`,
	`CREATE UNIQUE INDEX uq_deliveries_message_recipient ON deliveries(message_id, recipient_auth_sub)`,
	`CREATE INDEX idx_deliveries_recipient_state_created ON deliveries(recipient_auth_sub, state, created_at, id)`,
	`CREATE INDEX idx_deliveries_recipient_seq ON deliveries(recipient_auth_sub, seq)`,
	`CREATE INDEX idx_deliveries_recipient_message ON deliveries(recipient_auth_sub, message_id)`,
	`CREATE INDEX idx_deliveries_message_seq ON deliveries(message_id, seq)`,
	`CREATE INDEX idx_deliveries_message_state_deleted ON deliveries(message_id, state, deleted_at)`,

	`CREATE TABLE email_jobs (
  id TEXT PRIMARY KEY,
  purpose TEXT NOT NULL CHECK (purpose IN ('verification','notification')),
  auth_sub TEXT NOT NULL CHECK (length(auth_sub) BETWEEN 1 AND 128),
  delivery_id TEXT REFERENCES deliveries(id) ON DELETE CASCADE,
  to_address TEXT NOT NULL,
  verification_url TEXT,
  state TEXT NOT NULL CHECK (state IN ('pending','sending','sent','failed','skipped')),
  skip_reason TEXT CHECK (skip_reason IS NULL OR skip_reason IN ('no_verified_address','notifications_disabled','sender_muted','email_disabled','address_changed','source_unavailable')),
  attempts INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
  next_attempt_at INTEGER,
  leased_until INTEGER,
  sent_at INTEGER,
  claim_token TEXT,
  last_error TEXT,
  created_at INTEGER NOT NULL CHECK (created_at >= 0),
  updated_at INTEGER NOT NULL CHECK (updated_at >= 0),
  CHECK (purpose <> 'notification' OR delivery_id IS NOT NULL),
  CHECK (purpose <> 'verification' OR delivery_id IS NULL)
) STRICT`,
	`CREATE INDEX idx_email_jobs_state_next ON email_jobs(state, next_attempt_at)`,
	`CREATE INDEX idx_email_jobs_auth_sub ON email_jobs(auth_sub)`,
	`CREATE UNIQUE INDEX uq_email_jobs_notification_delivery ON email_jobs(delivery_id) WHERE delivery_id IS NOT NULL`,

	`CREATE TABLE email_addresses (
  auth_sub TEXT PRIMARY KEY,
  address TEXT NOT NULL COLLATE NOCASE CHECK (length(address) BETWEEN 3 AND 254),
  verified_at INTEGER,
  verification_hash TEXT,
  verification_expires_at INTEGER,
  last_verification_at INTEGER,
  created_at INTEGER NOT NULL CHECK (created_at >= 0),
  updated_at INTEGER NOT NULL CHECK (updated_at >= 0)
) STRICT`,

	`CREATE TABLE email_preferences (
  auth_sub TEXT PRIMARY KEY CHECK (length(auth_sub) BETWEEN 1 AND 128),
  notify_direct INTEGER NOT NULL DEFAULT 1 CHECK (notify_direct IN (0, 1)),
  notify_group INTEGER NOT NULL DEFAULT 1 CHECK (notify_group IN (0, 1)),
  notify_thread INTEGER NOT NULL DEFAULT 1 CHECK (notify_thread IN (0, 1)),
  muted_direct TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(muted_direct) AND json_type(muted_direct) = 'array' AND length(muted_direct) <= 65536 AND muted_direct NOT GLOB ('*[' || char(1) || '-' || char(32) || char(127) || ']*')),
  muted_group TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(muted_group) AND json_type(muted_group) = 'array' AND length(muted_group) <= 65536 AND muted_group NOT GLOB ('*[' || char(1) || '-' || char(32) || char(127) || ']*')),
  muted_thread TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(muted_thread) AND json_type(muted_thread) = 'array' AND length(muted_thread) <= 65536 AND muted_thread NOT GLOB ('*[' || char(1) || '-' || char(32) || char(127) || ']*')),
  updated_at INTEGER NOT NULL CHECK (updated_at >= 0)
) STRICT`,

	`CREATE TABLE settings (
  key TEXT PRIMARY KEY,
  value TEXT NOT NULL,
  updated_at INTEGER NOT NULL
) STRICT`,

	`CREATE TABLE groups (
  id TEXT PRIMARY KEY,
  source_app TEXT NOT NULL CHECK (length(source_app) BETWEEN 1 AND 128),
  label TEXT NOT NULL CHECK (length(label) BETWEEN 1 AND 64 AND substr(label, 1, 1) GLOB '[a-z]' AND label NOT GLOB '*[^a-z0-9._-]*'),
  kind TEXT NOT NULL CHECK (kind IN ('list','room','direct')),
  display_name TEXT NOT NULL CHECK (length(display_name) BETWEEN 1 AND 80 AND length(CAST(display_name AS BLOB)) BETWEEN 1 AND 320 AND substr(display_name, 1, 1) <> ' ' AND substr(display_name, -1) <> ' ' AND instr(display_name, char(8232)) = 0 AND instr(display_name, char(8233)) = 0 AND display_name NOT GLOB ('*[' || char(1) || '-' || char(31) || char(127) || ']*')),
  content_protection TEXT NOT NULL CHECK (content_protection IN ('e2ee','managed','plaintext')),
  post_policy TEXT NOT NULL CHECK (post_policy IN ('members','owners')),
  member_visibility TEXT NOT NULL CHECK (member_visibility IN ('members','owners')),
  member_limit INTEGER NOT NULL CHECK (member_limit BETWEEN 1 AND 1000000),
  membership_version INTEGER NOT NULL CHECK (membership_version >= 1),
  created_by_auth_sub TEXT NOT NULL CHECK (length(created_by_auth_sub) BETWEEN 1 AND 128),
  client_key TEXT CHECK (client_key IS NULL OR length(client_key) BETWEEN 1 AND 128),
  client_request_hash TEXT CHECK (client_request_hash IS NULL OR (length(client_request_hash) = 64 AND client_request_hash NOT GLOB '*[^0-9a-f]*')),
  created_at INTEGER NOT NULL CHECK (created_at >= 0),
  updated_at INTEGER NOT NULL CHECK (updated_at >= 0),
  deleted_at INTEGER,
  CHECK ((kind = 'direct' AND label = 'direct') OR (kind IN ('list','room') AND label <> 'direct')),
  CHECK ((client_key IS NULL AND client_request_hash IS NULL) OR (client_key IS NOT NULL AND client_request_hash IS NOT NULL))
) STRICT`,
	`CREATE UNIQUE INDEX uq_groups_source_creator_client ON groups(source_app, created_by_auth_sub, client_key) WHERE client_key IS NOT NULL`,
	`CREATE INDEX idx_groups_source_created ON groups(source_app, created_at, id)`,

	`CREATE TABLE group_memberships (
  group_id TEXT NOT NULL REFERENCES groups(id) ON DELETE CASCADE,
  auth_sub TEXT NOT NULL CHECK (length(auth_sub) BETWEEN 1 AND 128),
  role TEXT NOT NULL CHECK (role IN ('owner','member')),
  added_version INTEGER NOT NULL CHECK (added_version >= 1),
  removed_version INTEGER CHECK (removed_version IS NULL OR (removed_version >= 1 AND removed_version > added_version)),
  added_by_auth_sub TEXT NOT NULL CHECK (length(added_by_auth_sub) BETWEEN 1 AND 128),
  added_at INTEGER NOT NULL,
  removed_at INTEGER,
  PRIMARY KEY (group_id, auth_sub, added_version),
  CHECK ((removed_version IS NULL AND removed_at IS NULL) OR (removed_version IS NOT NULL AND removed_at IS NOT NULL AND removed_at >= added_at))
) STRICT`,
	`CREATE UNIQUE INDEX uq_group_memberships_active ON group_memberships(group_id, auth_sub) WHERE removed_version IS NULL`,
	`CREATE INDEX idx_group_memberships_snapshot ON group_memberships(group_id, auth_sub, added_version, removed_version)`,

	`CREATE TABLE threads (
  id TEXT PRIMARY KEY,
  source_app TEXT NOT NULL CHECK (length(source_app) BETWEEN 1 AND 128),
  group_id TEXT REFERENCES groups(id) ON DELETE RESTRICT,
  label TEXT CHECK (label IS NULL OR (length(label) BETWEEN 1 AND 64 AND substr(label, 1, 1) GLOB '[a-z]' AND label NOT GLOB '*[^a-z0-9._-]*')),
  root_message_id TEXT NOT NULL UNIQUE,
  created_by_auth_sub TEXT NOT NULL CHECK (length(created_by_auth_sub) BETWEEN 1 AND 128),
  created_at INTEGER NOT NULL CHECK (created_at >= 0),
  updated_at INTEGER NOT NULL CHECK (updated_at >= 0)
) STRICT`,
	`CREATE INDEX idx_threads_group_created ON threads(group_id, created_at, id)`,
	`CREATE INDEX idx_threads_source_created ON threads(source_app, created_at, id)`,

	`CREATE TABLE thread_members (
  thread_id TEXT NOT NULL REFERENCES threads(id) ON DELETE CASCADE,
  auth_sub TEXT NOT NULL CHECK (length(auth_sub) BETWEEN 1 AND 128),
  added_at INTEGER NOT NULL,
  added_by_auth_sub TEXT NOT NULL CHECK (length(added_by_auth_sub) BETWEEN 1 AND 128),
  PRIMARY KEY (thread_id, auth_sub)
) STRICT`,
	`CREATE INDEX idx_thread_members_auth_thread ON thread_members(auth_sub, thread_id)`,

	`CREATE TABLE audiences (
  id TEXT PRIMARY KEY,
  source_app TEXT NOT NULL CHECK (length(source_app) BETWEEN 1 AND 128),
  client_key TEXT CHECK (client_key IS NULL OR length(client_key) BETWEEN 1 AND 128),
  kind TEXT NOT NULL CHECK (kind IN ('group','explicit')),
  group_id TEXT REFERENCES groups(id) ON DELETE RESTRICT,
  membership_version INTEGER CHECK (membership_version IS NULL OR membership_version >= 1),
  state TEXT NOT NULL CHECK (state IN ('collecting','sealed','sent')),
  target_count INTEGER CHECK (target_count IS NULL OR target_count BETWEEN 0 AND 1000000),
  created_by_auth_sub TEXT NOT NULL CHECK (length(created_by_auth_sub) BETWEEN 1 AND 128),
  created_at INTEGER NOT NULL,
  sealed_at INTEGER,
  sent_at INTEGER,
  updated_at INTEGER NOT NULL,
  CHECK (updated_at >= created_at),
  CHECK (
    (kind = 'group'
      AND client_key IS NULL
      AND group_id IS NOT NULL
      AND membership_version IS NOT NULL
      AND state = 'sent'
      AND target_count IS NOT NULL
      AND target_count BETWEEN 1 AND 1000000
      AND sealed_at IS NOT NULL
      AND sent_at IS NOT NULL
      AND sealed_at >= created_at
      AND sent_at >= sealed_at)
    OR
    (kind = 'explicit'
      AND group_id IS NULL
      AND membership_version IS NULL
      AND (
        (state = 'collecting'
          AND target_count IS NULL
          AND sealed_at IS NULL
          AND sent_at IS NULL)
        OR (state = 'sealed'
          AND target_count IS NOT NULL
          AND target_count BETWEEN 0 AND 1000000
          AND sealed_at IS NOT NULL
          AND sealed_at >= created_at
          AND sent_at IS NULL)
        OR (state = 'sent'
          AND target_count IS NOT NULL
          AND target_count BETWEEN 1 AND 1000000
          AND sealed_at IS NOT NULL
          AND sealed_at >= created_at
          AND sent_at IS NOT NULL
          AND sent_at >= sealed_at)
      ))
  )
) STRICT`,
	`CREATE UNIQUE INDEX uq_audiences_source_creator_client ON audiences(source_app, created_by_auth_sub, client_key) WHERE client_key IS NOT NULL`,
	`CREATE INDEX idx_audiences_group ON audiences(group_id) WHERE group_id IS NOT NULL`,
	`CREATE INDEX idx_audiences_state_updated ON audiences(state, updated_at)`,
	`CREATE INDEX idx_audiences_creator_state ON audiences(source_app, created_by_auth_sub, state)`,

	`CREATE TABLE audience_entries (
  audience_id TEXT NOT NULL REFERENCES audiences(id) ON DELETE CASCADE,
  auth_sub TEXT NOT NULL CHECK (length(auth_sub) BETWEEN 1 AND 128),
  added_at INTEGER NOT NULL,
  PRIMARY KEY (audience_id, auth_sub)
) STRICT`,

	`CREATE TABLE fanout_jobs (
  message_id TEXT PRIMARY KEY REFERENCES messages(id) ON DELETE CASCADE,
  audience_id TEXT NOT NULL UNIQUE REFERENCES audiences(id) ON DELETE RESTRICT,
  cursor_auth_sub TEXT CHECK (cursor_auth_sub IS NULL OR length(cursor_auth_sub) BETWEEN 1 AND 128),
  delivered_count INTEGER NOT NULL DEFAULT 0 CHECK (delivered_count >= 0),
  state TEXT NOT NULL CHECK (state IN ('pending','sending','complete','failed')),
  attempts INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
  next_attempt_at INTEGER,
  leased_until INTEGER,
  claim_token TEXT,
  last_error TEXT,
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL,
  failed_at INTEGER,
  completed_at INTEGER
) STRICT`,
	`CREATE INDEX idx_fanout_jobs_state_next ON fanout_jobs(state, next_attempt_at)`,
	`CREATE INDEX idx_fanout_jobs_created ON fanout_jobs(created_at, message_id)`,
}

var schema = strings.Join(schemaObjects, ";\n") + ";\n"

var expectedTables = []string{
	"audience_entries",
	"audiences",
	"deliveries",
	"email_addresses",
	"email_jobs",
	"email_preferences",
	"fanout_jobs",
	"group_memberships",
	"groups",
	"idempotency_tombstones",
	"messages",
	"settings",
	"thread_members",
	"threads",
}

// Domain errors mapped to the documented HTTP error codes by httpapi.
var (
	ErrIdempotencyConflict     = errors.New("idempotency conflict")
	ErrIdempotencyExpired      = errors.New("idempotency expired")
	ErrNotFound                = errors.New("not found")
	ErrInvalidState            = errors.New("invalid state")
	ErrInvalidEmailState       = errors.New("invalid email state")
	ErrInvalidVerification     = errors.New("invalid verification")
	ErrClaimLost               = errors.New("claim lost")
	ErrInvalidRequest          = errors.New("invalid_request")
	ErrCapabilityScope         = errors.New("capability_scope")
	ErrGroupDirectoryForbidden = errors.New("group_directory_forbidden")
	ErrGroupOwnerRequired      = errors.New("group_owner_required")
	ErrGroupMemberLimit        = errors.New("group_member_limit")
	ErrGroupPostForbidden      = errors.New("group_post_forbidden")
	ErrRecipientNotMember      = errors.New("recipient_not_member")
	ErrRecipientLimit          = errors.New("recipient_limit")
	ErrNoRecipients            = errors.New("no_recipients")
	ErrThreadExists            = errors.New("thread_exists")
	ErrThreadParticipantLimit  = errors.New("thread_participant_limit")
	ErrFanoutNotRetryable      = errors.New("fanout_not_retryable")
	ErrFanoutBacklogFull       = errors.New("fanout_backlog_full")
	ErrInvalidCursor           = errors.New("invalid_cursor")
	ErrAudienceLimit           = errors.New("audience_limit")
)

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
			"message database tables [%s] do not match this release [%s]; delete and recreate the message data directory (destructive reset; no backup or migration path; see docs/message-server.md)",
			strings.Join(got, ", "), strings.Join(want, ", "),
		)
	}
	return nil
}

func normalizeSQL(sql string) string {
	return strings.Join(strings.Fields(strings.ToLower(strings.TrimSpace(sql))), " ")
}

func schemaObjectKey(ddl string) (string, error) {
	fields := strings.Fields(ddl)
	if len(fields) < 3 || !strings.EqualFold(fields[0], "CREATE") {
		return "", fmt.Errorf("unrecognized schema statement")
	}
	index := 1
	kind := ""
	if strings.EqualFold(fields[index], "UNIQUE") {
		index++
	}
	if index+1 >= len(fields) {
		return "", fmt.Errorf("unrecognized schema statement")
	}
	switch strings.ToUpper(fields[index]) {
	case "TABLE":
		kind = "table"
	case "INDEX":
		kind = "index"
	default:
		return "", fmt.Errorf("unrecognized schema statement")
	}
	name := strings.Trim(fields[index+1], "`\"")
	return kind + ":" + name, nil
}

func expectedSchemaObjects() (map[string]string, error) {
	out := map[string]string{}
	for _, ddl := range schemaObjects {
		key, err := schemaObjectKey(ddl)
		if err != nil {
			return nil, err
		}
		out[key] = normalizeSQL(ddl)
	}
	return out, nil
}

func validateSchemaShape(db *sql.DB) error {
	expected, err := expectedSchemaObjects()
	if err != nil {
		return err
	}
	rows, err := db.Query(
		`SELECT type, name, COALESCE(sql, '') FROM sqlite_master
		 WHERE type IN ('table', 'index') AND name NOT LIKE 'sqlite_%' ORDER BY type, name`,
	)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	seen := map[string]bool{}
	for rows.Next() {
		var objectType, name, ddl string
		if err := rows.Scan(&objectType, &name, &ddl); err != nil {
			return err
		}
		key := objectType + ":" + name
		seen[key] = true
		want, ok := expected[key]
		if !ok {
			return fmt.Errorf(
				"message database contains unexpected %s %q; delete and recreate the message data directory (destructive reset; no backup or migration path; see docs/message-server.md)",
				objectType, name,
			)
		}
		if normalizeSQL(ddl) != want {
			return fmt.Errorf(
				"message database %s %q does not match this release; delete and recreate the message data directory (destructive reset; no backup or migration path; see docs/message-server.md)",
				objectType, name,
			)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for key := range expected {
		if !seen[key] {
			parts := strings.SplitN(key, ":", 2)
			return fmt.Errorf(
				"message database is missing %s %q; delete and recreate the message data directory (destructive reset; no backup or migration path; see docs/message-server.md)",
				parts[0], parts[1],
			)
		}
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
			"message database schema version %d is incompatible with this release (%d); delete and recreate the message data directory (destructive reset; no backup or migration path; see docs/message-server.md)",
			version, SchemaVersion,
		)
	}
	found, err := tableSet(db)
	if err != nil {
		return err
	}
	if err := validateTableSet(found); err != nil {
		return err
	}
	return validateSchemaShape(db)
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
