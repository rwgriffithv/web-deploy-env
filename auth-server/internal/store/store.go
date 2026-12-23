// Package store owns the SQLite schema and every query. It is the single
// mapping point between snake_case rows and domain records.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// SchemaVersion is the current auth database shape. It is recorded in
// PRAGMA user_version. A mismatch is a hard startup error: the service never
// migrates an old database at runtime (migration-standards.md).
const SchemaVersion = 1

const schema = `
CREATE TABLE users (
  sub TEXT PRIMARY KEY,
  username TEXT NOT NULL COLLATE NOCASE,
  banned_until INTEGER,
  ban_reason TEXT,
  name TEXT NOT NULL,
  password_hash TEXT NOT NULL,
  is_active INTEGER NOT NULL DEFAULT 1 CHECK (is_active IN (0, 1)),
  created_at INTEGER NOT NULL DEFAULT (unixepoch()),
  updated_at INTEGER NOT NULL DEFAULT (unixepoch()),
  deleted_at INTEGER
) STRICT;
CREATE UNIQUE INDEX uq_users_username ON users(username);

CREATE TABLE clients (
  client_id TEXT PRIMARY KEY,
  name TEXT NOT NULL,
  kind TEXT NOT NULL CHECK (kind IN ('first_party', 'service')),
  enabled INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0, 1)),
  can_introspect INTEGER NOT NULL DEFAULT 0 CHECK (can_introspect IN (0, 1)),
  created_at INTEGER NOT NULL DEFAULT (unixepoch()),
  updated_at INTEGER NOT NULL DEFAULT (unixepoch())
) STRICT;

CREATE TABLE client_secrets (
  id TEXT PRIMARY KEY,
  client_id TEXT NOT NULL REFERENCES clients(client_id) ON DELETE CASCADE,
  secret_hash TEXT NOT NULL UNIQUE,
  created_at INTEGER NOT NULL DEFAULT (unixepoch()),
  expires_at INTEGER,
  revoked_at INTEGER
) STRICT;
CREATE INDEX idx_client_secrets_client ON client_secrets(client_id);

CREATE TABLE client_audiences (
  client_id TEXT NOT NULL REFERENCES clients(client_id) ON DELETE CASCADE,
  audience TEXT NOT NULL,
  PRIMARY KEY (client_id, audience)
) STRICT;

CREATE TABLE client_scopes (
  client_id TEXT NOT NULL,
  audience TEXT NOT NULL,
  scope TEXT NOT NULL,
  PRIMARY KEY (client_id, audience, scope),
  FOREIGN KEY (client_id, audience)
    REFERENCES client_audiences(client_id, audience) ON DELETE CASCADE
) STRICT;

CREATE TABLE sessions (
  id TEXT PRIMARY KEY,
  sub TEXT NOT NULL REFERENCES users(sub) ON DELETE CASCADE,
  token_hash TEXT NOT NULL UNIQUE,
  created_at INTEGER NOT NULL,
  last_seen_at INTEGER NOT NULL,
  idle_expires_at INTEGER NOT NULL,
  absolute_expires_at INTEGER NOT NULL,
  revoked_at INTEGER,
  revoke_reason TEXT,
  client_id TEXT NOT NULL REFERENCES clients(client_id) ON DELETE RESTRICT,
  user_agent TEXT,
  client_ip TEXT
) STRICT;
CREATE INDEX idx_sessions_sub ON sessions(sub) WHERE revoked_at IS NULL;
CREATE INDEX idx_sessions_absolute_expires ON sessions(absolute_expires_at);
CREATE INDEX idx_sessions_idle_expires ON sessions(idle_expires_at);

CREATE TABLE account_tokens (
  jti TEXT PRIMARY KEY,
  sub TEXT NOT NULL REFERENCES users(sub) ON DELETE CASCADE,
  purpose TEXT NOT NULL,
  token_hash TEXT NOT NULL UNIQUE,
  expires_at INTEGER NOT NULL,
  consumed_at INTEGER,
  created_at INTEGER NOT NULL DEFAULT (unixepoch())
) STRICT;
CREATE INDEX idx_account_tokens_sub_purpose ON account_tokens(sub, purpose);

CREATE TABLE audit_events (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  sub TEXT REFERENCES users(sub) ON DELETE SET NULL,
  type TEXT NOT NULL,
  metadata TEXT,
  ip TEXT,
  created_at INTEGER NOT NULL DEFAULT (unixepoch())
) STRICT;
CREATE INDEX idx_audit_events_sub_created ON audit_events(sub, created_at DESC);
CREATE INDEX idx_audit_events_created ON audit_events(created_at DESC);

CREATE TABLE settings (
  key TEXT PRIMARY KEY,
  value TEXT NOT NULL,
  updated_at INTEGER NOT NULL DEFAULT (unixepoch())
) STRICT;

CREATE TABLE capability_purposes (
  name TEXT PRIMARY KEY,
  audience TEXT NOT NULL,
  description TEXT NOT NULL DEFAULT '',
  default_ttl_seconds INTEGER NOT NULL,
  max_ttl_seconds INTEGER NOT NULL,
  claim_schema TEXT NOT NULL CHECK (json_valid(claim_schema)),
  revocable INTEGER NOT NULL DEFAULT 0 CHECK (revocable IN (0, 1)),
  require_introspection INTEGER NOT NULL DEFAULT 0 CHECK (require_introspection IN (0, 1)),
  max_mints_per_minute INTEGER NOT NULL DEFAULT 60,
  enabled INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0, 1)),
  created_at INTEGER NOT NULL DEFAULT (unixepoch()),
  updated_at INTEGER NOT NULL DEFAULT (unixepoch())
) STRICT;

CREATE TABLE capability_purpose_minters (
  purpose TEXT NOT NULL REFERENCES capability_purposes(name) ON DELETE CASCADE,
  client_id TEXT NOT NULL REFERENCES clients(client_id) ON DELETE CASCADE,
  PRIMARY KEY (purpose, client_id)
) STRICT;

CREATE TABLE capability_purpose_session_minters (
  purpose TEXT NOT NULL REFERENCES capability_purposes(name) ON DELETE CASCADE,
  client_id TEXT NOT NULL REFERENCES clients(client_id) ON DELETE CASCADE,
  PRIMARY KEY (purpose, client_id)
) STRICT;

CREATE TABLE revoked_capabilities (
  jti TEXT PRIMARY KEY,
  purpose TEXT NOT NULL,
  client_id TEXT NOT NULL,
  sub TEXT NOT NULL,
  expires_at INTEGER NOT NULL,
  revoked_at INTEGER NOT NULL,
  reason TEXT
) STRICT;
CREATE INDEX idx_revoked_capabilities_expires ON revoked_capabilities(expires_at);
`

func formatTimestamp(seconds int64) string {
	return time.Unix(seconds, 0).UTC().Format("2006-01-02T15:04:05.000Z")
}

func nullableTimestamp(value sql.NullInt64) *string {
	if !value.Valid {
		return nil
	}
	formatted := formatTimestamp(value.Int64)
	return &formatted
}

func nullableInt(value sql.NullInt64) *int64 {
	if !value.Valid {
		return nil
	}
	v := value.Int64
	return &v
}

func nullableString(value sql.NullString) *string {
	if !value.Valid {
		return nil
	}
	v := value.String
	return &v
}

type IdentityUser struct {
	Sub         string  `json:"sub"`
	Username    string  `json:"username"`
	BannedUntil *int64  `json:"bannedUntil"`
	BanReason   *string `json:"banReason"`
	Name        string  `json:"name"`
	IsActive    bool    `json:"isActive"`
	CreatedAt   string  `json:"createdAt"`
	UpdatedAt   string  `json:"updatedAt"`
	DeletedAt   *string `json:"deletedAt"`
}

// UserRecord is the internal record for login and token paths.
type UserRecord struct {
	IdentityUser
	PasswordHash string
}

func (u *UserRecord) IsBanned(now int64) bool {
	return u.BannedUntil != nil && *u.BannedUntil > now
}

type NewUser struct {
	Sub          string
	Username     string
	Name         string
	PasswordHash string
}

// UserCursor is the keyset position of the last user returned by an admin
// listing. At is created_at for active listings and deleted_at for deleted
// listings.
type UserCursor struct {
	At  int64
	Sub string
}

type ListUsersOptions struct {
	Limit    int
	Offset   int
	Q        string
	Username string
	Deleted  bool
	Cursor   *UserCursor
}

type Store struct {
	db *sql.DB
}

func Open(dbPath string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		return nil, err
	}
	dsn := "file:" + dbPath + "?_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// One connection: SQLite has a single writer, and per-connection pragmas
	// (foreign_keys, busy_timeout) then apply to every query.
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

// initSchema creates the current schema on an empty database and rejects any
// other version. It never upgrades or repairs an old shape.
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
		// Create the schema and stamp the version in one transaction. A crash
		// between the two statements would otherwise leave current tables with
		// version 0, which the next startup must reject as an unknown shape.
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
			"auth database schema version %d is incompatible with this release (%d); back up and recreate the auth data directory (see docs/auth-server.md)",
			version, SchemaVersion,
		)
	}
	return nil
}

func (s *Store) Close() error {
	return s.db.Close()
}

func (s *Store) Ping(ctx context.Context) bool {
	var one int
	return s.db.QueryRowContext(ctx, "SELECT 1").Scan(&one) == nil
}

func IsUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "UNIQUE constraint failed") || strings.Contains(msg, "constraint failed: UNIQUE")
}

const userColumns = `sub, username, banned_until, ban_reason, name, password_hash,
	is_active, created_at, updated_at, deleted_at`

type rowScanner interface {
	Scan(dest ...any) error
}

func scanUser(row rowScanner) (*UserRecord, error) {
	var (
		u         UserRecord
		banned    sql.NullInt64
		banReason sql.NullString
		isActive  int
		created   int64
		updated   int64
		deleted   sql.NullInt64
	)
	if err := row.Scan(
		&u.Sub, &u.Username, &banned, &banReason, &u.Name, &u.PasswordHash,
		&isActive, &created, &updated, &deleted,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	if banned.Valid {
		v := banned.Int64
		u.BannedUntil = &v
	}
	if banReason.Valid {
		v := banReason.String
		u.BanReason = &v
	}
	u.IsActive = isActive == 1
	u.CreatedAt = formatTimestamp(created)
	u.UpdatedAt = formatTimestamp(updated)
	u.DeletedAt = nullableTimestamp(deleted)
	return &u, nil
}

func (s *Store) InsertUser(ctx context.Context, user NewUser) (*UserRecord, error) {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO users (sub, username, name, password_hash) VALUES (?, ?, ?, ?)`,
		user.Sub, user.Username, user.Name, user.PasswordHash,
	)
	if err != nil {
		return nil, err
	}
	record, err := s.GetUserBySub(ctx, user.Sub)
	if err != nil {
		return nil, err
	}
	if record == nil {
		return nil, fmt.Errorf("failed to read user row %s", user.Sub)
	}
	return record, nil
}

func (s *Store) GetUserBySub(ctx context.Context, sub string) (*UserRecord, error) {
	return scanUser(s.db.QueryRowContext(ctx, `SELECT `+userColumns+` FROM users WHERE sub = ?`, sub))
}

func (s *Store) GetUserByUsername(ctx context.Context, username string) (*UserRecord, error) {
	return scanUser(
		s.db.QueryRowContext(ctx, `SELECT `+userColumns+` FROM users WHERE username = ? COLLATE NOCASE`, username),
	)
}

const visibleUsers = "deleted_at IS NULL"

func userFilter(options ListUsersOptions) (string, []any) {
	scope := visibleUsers
	if options.Deleted {
		scope = "deleted_at IS NOT NULL"
	}
	clauses := []string{scope}
	args := []any{}
	if options.Q != "" {
		pattern := "%" + escapeLike(options.Q) + "%"
		clauses = append(clauses, `(username LIKE ? ESCAPE '\' OR name LIKE ? ESCAPE '\')`)
		args = append(args, pattern, pattern)
	}
	if options.Username != "" {
		clauses = append(clauses, "username = ? COLLATE NOCASE")
		args = append(args, options.Username)
	}
	return strings.Join(clauses, " AND "), args
}

func escapeLike(value string) string {
	replacer := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return replacer.Replace(value)
}

func (s *Store) ListUsers(ctx context.Context, options ListUsersOptions) ([]IdentityUser, error) {
	where, args := userFilter(options)
	order := "created_at DESC"
	cursorColumn := "created_at"
	if options.Deleted {
		order = "deleted_at DESC"
		cursorColumn = "deleted_at"
	}
	query := `SELECT ` + userColumns + ` FROM users WHERE ` + where
	if options.Cursor != nil {
		query += ` AND (` + cursorColumn + ` < ? OR (` + cursorColumn + ` = ? AND sub < ?))`
		args = append(args, options.Cursor.At, options.Cursor.At, options.Cursor.Sub)
	}
	query += ` ORDER BY ` + order + `, sub DESC LIMIT ?`
	args = append(args, options.Limit)
	if options.Cursor == nil {
		query += ` OFFSET ?`
		args = append(args, options.Offset)
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	users := []IdentityUser{}
	for rows.Next() {
		record, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		users = append(users, record.IdentityUser)
	}
	return users, rows.Err()
}

func (s *Store) CountMatchingUsers(ctx context.Context, options ListUsersOptions) (int, error) {
	where, args := userFilter(options)
	var count int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE `+where, args...).Scan(&count)
	return count, err
}

type ProfilePatch struct {
	Username *string
	Name     *string
	IsActive *bool
}

// UpdateProfile applies a profile patch. Deactivation revokes every session in
// the same transaction; reactivation does not resurrect them.
func (s *Store) UpdateProfile(ctx context.Context, sub string, patch ProfilePatch, now int64) (*UserRecord, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	sets := []string{"updated_at = ?"}
	args := []any{now}
	if patch.Username != nil {
		sets = append(sets, "username = ?")
		args = append(args, *patch.Username)
	}
	if patch.Name != nil {
		sets = append(sets, "name = ?")
		args = append(args, *patch.Name)
	}
	if patch.IsActive != nil {
		sets = append(sets, "is_active = ?")
		if *patch.IsActive {
			args = append(args, 1)
		} else {
			args = append(args, 0)
		}
	}
	args = append(args, sub)
	if _, err := tx.ExecContext(ctx, `UPDATE users SET `+strings.Join(sets, ", ")+` WHERE sub = ?`, args...); err != nil {
		return nil, err
	}
	if patch.IsActive != nil && !*patch.IsActive {
		if _, err := revokeAllSessions(ctx, tx, sub, "deactivated", now); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.GetUserBySub(ctx, sub)
}

func (s *Store) SetPasswordAndRevoke(ctx context.Context, sub, passwordHash string, now int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := setPasswordAndRevoke(ctx, tx, sub, passwordHash, now); err != nil {
		return err
	}
	return tx.Commit()
}

// UpdatePasswordHash replaces a hash without revoking sessions. It is used to
// upgrade hashing parameters after a successful login.
func (s *Store) UpdatePasswordHash(ctx context.Context, sub, passwordHash string, now int64) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE users SET password_hash = ?, updated_at = ? WHERE sub = ?`,
		passwordHash, now, sub,
	)
	return err
}

func (s *Store) SetPasswordWithResetToken(ctx context.Context, sub, jti, passwordHash string, now int64) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	result, err := tx.ExecContext(ctx,
		`UPDATE account_tokens SET consumed_at = ?
		 WHERE jti = ? AND sub = ? AND purpose = 'password_reset' AND consumed_at IS NULL`,
		now, jti, sub,
	)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if changed != 1 {
		return false, nil
	}
	if err := setPasswordAndRevoke(ctx, tx, sub, passwordHash, now); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

func setPasswordAndRevoke(ctx context.Context, tx *sql.Tx, sub, passwordHash string, now int64) error {
	if _, err := tx.ExecContext(ctx,
		`UPDATE users SET password_hash = ?, updated_at = ? WHERE sub = ?`,
		passwordHash, now, sub,
	); err != nil {
		return err
	}
	if _, err := revokeAllSessions(ctx, tx, sub, "password_change", now); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE account_tokens SET consumed_at = ?
		 WHERE sub = ? AND purpose = 'password_reset' AND consumed_at IS NULL`,
		now, sub,
	); err != nil {
		return err
	}
	return nil
}

func (s *Store) BanUser(ctx context.Context, sub string, bannedUntil int64, reason *string, now int64) (*UserRecord, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx,
		`UPDATE users SET banned_until = ?, ban_reason = ?, updated_at = ? WHERE sub = ?`,
		bannedUntil, reason, now, sub,
	); err != nil {
		return nil, err
	}
	if _, err := revokeAllSessions(ctx, tx, sub, "banned", now); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.GetUserBySub(ctx, sub)
}

func (s *Store) UnbanUser(ctx context.Context, sub string, now int64) (*UserRecord, error) {
	if _, err := s.db.ExecContext(ctx,
		`UPDATE users SET banned_until = NULL, ban_reason = NULL, updated_at = ? WHERE sub = ?`,
		now, sub,
	); err != nil {
		return nil, err
	}
	return s.GetUserBySub(ctx, sub)
}

func (s *Store) SoftDeleteUser(ctx context.Context, sub string, now int64) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	result, err := tx.ExecContext(ctx,
		`UPDATE users SET deleted_at = ?, is_active = 0, updated_at = ?
		 WHERE sub = ? AND deleted_at IS NULL`,
		now, now, sub,
	)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if changed > 0 {
		if _, err := revokeAllSessions(ctx, tx, sub, "deleted", now); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return changed > 0, nil
}

func (s *Store) RestoreUser(ctx context.Context, sub string, now int64) (*UserRecord, error) {
	result, err := s.db.ExecContext(ctx,
		`UPDATE users SET deleted_at = NULL, is_active = 1, updated_at = ?
		 WHERE sub = ? AND deleted_at IS NOT NULL`,
		now, sub,
	)
	if err != nil {
		return nil, err
	}
	changed, err := result.RowsAffected()
	if err != nil || changed == 0 {
		return nil, err
	}
	return s.GetUserBySub(ctx, sub)
}

func (s *Store) PurgeUser(ctx context.Context, sub string) (bool, error) {
	result, err := s.db.ExecContext(ctx, "DELETE FROM users WHERE sub = ? AND deleted_at IS NOT NULL", sub)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	return changed > 0, err
}

func (s *Store) CountUsers(ctx context.Context) (total, active int, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE `+visibleUsers).Scan(&total)
	if err != nil {
		return 0, 0, err
	}
	err = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE `+visibleUsers+` AND is_active = 1`).Scan(&active)
	return total, active, err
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

func (s *Store) SetSetting(ctx context.Context, key, value string, now int64) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO settings (key, value, updated_at) VALUES (?, ?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value,
		   updated_at = excluded.updated_at`,
		key, value, now,
	)
	return err
}

func (s *Store) SetSettings(ctx context.Context, values map[string]string, now int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for key, value := range values {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO settings (key, value, updated_at) VALUES (?, ?, ?)
			 ON CONFLICT(key) DO UPDATE SET value = excluded.value,
			   updated_at = excluded.updated_at`,
			key, value, now,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}
