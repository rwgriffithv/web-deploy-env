// Package store owns the SQLite schema and every query. It is the single
// mapping point between snake_case rows and domain records, mirroring the
// TypeScript service's AuthDb.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite"
)

const updatedAt = `strftime('%Y-%m-%dT%H:%M:%fZ','now')`

const schema = `
CREATE TABLE IF NOT EXISTS users (
  sub TEXT PRIMARY KEY,
  username TEXT NOT NULL COLLATE NOCASE,
  banned_until INTEGER,
  ban_reason TEXT,
  name TEXT NOT NULL,
  password_hash TEXT NOT NULL,
  is_active INTEGER NOT NULL DEFAULT 1 CHECK (is_active IN (0, 1)),
  token_version INTEGER NOT NULL DEFAULT 1,
  created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  deleted_at TEXT
) STRICT;
CREATE UNIQUE INDEX IF NOT EXISTS uq_users_username ON users(username);
CREATE TABLE IF NOT EXISTS refresh_tokens (
  jti TEXT PRIMARY KEY,
  sub TEXT NOT NULL REFERENCES users(sub) ON DELETE CASCADE,
  family_id TEXT NOT NULL,
  token_hash TEXT NOT NULL UNIQUE,
  token_version INTEGER NOT NULL,
  expires_at INTEGER NOT NULL,
  replaced_by_jti TEXT,
  revoked_at TEXT,
  created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
) STRICT;
CREATE INDEX IF NOT EXISTS idx_refresh_tokens_sub ON refresh_tokens(sub);
CREATE INDEX IF NOT EXISTS idx_refresh_tokens_family ON refresh_tokens(family_id);
CREATE TABLE IF NOT EXISTS account_tokens (
  jti TEXT PRIMARY KEY,
  sub TEXT NOT NULL REFERENCES users(sub) ON DELETE CASCADE,
  purpose TEXT NOT NULL,
  token_hash TEXT NOT NULL UNIQUE,
  expires_at INTEGER NOT NULL,
  consumed_at TEXT,
  created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
) STRICT;
CREATE INDEX IF NOT EXISTS idx_account_tokens_sub_purpose ON account_tokens(sub, purpose);
CREATE TABLE IF NOT EXISTS audit_events (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  sub TEXT REFERENCES users(sub) ON DELETE SET NULL,
  type TEXT NOT NULL,
  metadata TEXT,
  ip TEXT,
  created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
) STRICT;
CREATE TABLE IF NOT EXISTS revoked_tokens (
  jti TEXT PRIMARY KEY,
  sub TEXT NOT NULL REFERENCES users(sub) ON DELETE CASCADE,
  expires_at INTEGER NOT NULL,
  created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
) STRICT;
CREATE TABLE IF NOT EXISTS settings (
  key TEXT PRIMARY KEY,
  value TEXT NOT NULL,
  updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
) STRICT;
CREATE INDEX IF NOT EXISTS idx_audit_events_sub_created ON audit_events(sub, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_audit_events_created ON audit_events(created_at DESC);
`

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
	TokenVersion int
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

type ListUsersOptions struct {
	Limit    int
	Offset   int
	Q        string
	Username string
	// Deleted selects tombstones instead of live accounts.
	Deleted bool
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
	// One current schema only (migration-standards.md): no runtime upgrades
	// of older tables. Pre-release databases are recreated by operator
	// tooling, never migrated by this code path.
	if _, err := db.Exec(schema); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error {
	return s.db.Close()
}

func (s *Store) Ping(ctx context.Context) bool {
	var one int
	return s.db.QueryRowContext(ctx, "SELECT 1").Scan(&one) == nil
}

// IsUniqueViolation reports only SQLite uniqueness errors; other failures
// must surface as 500s.
func IsUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "UNIQUE constraint failed") || strings.Contains(msg, "constraint failed: UNIQUE")
}

const userColumns = `sub, username, banned_until, ban_reason, name, password_hash,
	is_active, token_version, created_at, updated_at, deleted_at`

type rowScanner interface {
	Scan(dest ...any) error
}

func scanUser(row rowScanner) (*UserRecord, error) {
	var (
		u         UserRecord
		banned    sql.NullInt64
		banReason sql.NullString
		isActive  int
		deletedAt sql.NullString
	)
	if err := row.Scan(
		&u.Sub, &u.Username, &banned, &banReason, &u.Name, &u.PasswordHash,
		&isActive, &u.TokenVersion, &u.CreatedAt, &u.UpdatedAt, &deletedAt,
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
	if deletedAt.Valid {
		v := deletedAt.String
		u.DeletedAt = &v
	}
	u.IsActive = isActive == 1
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
	if options.Deleted {
		order = "deleted_at DESC"
	}
	args = append(args, options.Limit, options.Offset)
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+userColumns+` FROM users WHERE `+where+`
		 ORDER BY `+order+`, sub DESC LIMIT ? OFFSET ?`,
		args...,
	)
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

func (s *Store) UpdateProfile(ctx context.Context, sub string, patch ProfilePatch) (*UserRecord, error) {
	sets := []string{"updated_at = " + updatedAt}
	args := []any{}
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
	if _, err := s.db.ExecContext(ctx, `UPDATE users SET `+strings.Join(sets, ", ")+` WHERE sub = ?`, args...); err != nil {
		return nil, err
	}
	return s.GetUserBySub(ctx, sub)
}

// SetPasswordAndRevoke changes the password and invalidates every existing
// session in one transaction. A password change that commits without revoking
// refresh tokens would leave stolen sessions usable, so callers must not split
// these writes.
func (s *Store) SetPasswordAndRevoke(ctx context.Context, sub, passwordHash string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := setPasswordAndRevoke(ctx, tx, sub, passwordHash); err != nil {
		return err
	}
	return tx.Commit()
}

// SetPasswordWithResetToken consumes one password-reset token and changes the
// password in a single transaction. It returns false when the token was already
// consumed (a concurrent confirmation won), leaving the password unchanged.
func (s *Store) SetPasswordWithResetToken(ctx context.Context, sub, jti, passwordHash string) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	result, err := tx.ExecContext(ctx,
		`UPDATE account_tokens SET consumed_at = `+updatedAt+`
		 WHERE jti = ? AND sub = ? AND purpose = 'password_reset' AND consumed_at IS NULL`,
		jti, sub,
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
	if err := setPasswordAndRevoke(ctx, tx, sub, passwordHash); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// setPasswordAndRevoke performs the writes shared by every password change:
// update the hash, bump the token version, revoke refresh tokens, and consume
// outstanding reset links.
func setPasswordAndRevoke(ctx context.Context, tx *sql.Tx, sub, passwordHash string) error {
	if _, err := tx.ExecContext(ctx,
		`UPDATE users SET password_hash = ?, token_version = token_version + 1,
		   updated_at = `+updatedAt+` WHERE sub = ?`,
		passwordHash, sub,
	); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE refresh_tokens SET revoked_at = `+updatedAt+`
		 WHERE sub = ? AND revoked_at IS NULL`,
		sub,
	); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE account_tokens SET consumed_at = `+updatedAt+`
		 WHERE sub = ? AND purpose = 'password_reset' AND consumed_at IS NULL`,
		sub,
	); err != nil {
		return err
	}
	return nil
}

// BumpTokenVersion invalidates every outstanding access token for the user.
func (s *Store) BumpTokenVersion(ctx context.Context, sub string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE users SET token_version = token_version + 1, updated_at = `+updatedAt+` WHERE sub = ?`,
		sub,
	)
	return err
}

func (s *Store) BanUser(ctx context.Context, sub string, bannedUntil int64, reason *string) (*UserRecord, error) {
	if _, err := s.db.ExecContext(ctx,
		`UPDATE users SET banned_until = ?, ban_reason = ?, updated_at = `+updatedAt+` WHERE sub = ?`,
		bannedUntil, reason, sub,
	); err != nil {
		return nil, err
	}
	return s.GetUserBySub(ctx, sub)
}

func (s *Store) UnbanUser(ctx context.Context, sub string) (*UserRecord, error) {
	if _, err := s.db.ExecContext(ctx,
		`UPDATE users SET banned_until = NULL, ban_reason = NULL, updated_at = `+updatedAt+` WHERE sub = ?`,
		sub,
	); err != nil {
		return nil, err
	}
	return s.GetUserBySub(ctx, sub)
}

func (s *Store) SoftDeleteUser(ctx context.Context, sub string) (bool, error) {
	result, err := s.db.ExecContext(ctx,
		`UPDATE users SET deleted_at = `+updatedAt+`, is_active = 0,
		   token_version = token_version + 1, updated_at = `+updatedAt+`
		 WHERE sub = ? AND deleted_at IS NULL`,
		sub,
	)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	return changed > 0, err
}

func (s *Store) RestoreUser(ctx context.Context, sub string) (*UserRecord, error) {
	result, err := s.db.ExecContext(ctx,
		`UPDATE users SET deleted_at = NULL, is_active = 1, updated_at = `+updatedAt+`
		 WHERE sub = ? AND deleted_at IS NOT NULL`,
		sub,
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

// PurgeUser hard-deletes a soft-deleted user. Refresh/account tokens cascade;
// audit rows survive anonymized.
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

func (s *Store) SetSetting(ctx context.Context, key, value string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO settings (key, value) VALUES (?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value,
		   updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')`,
		key, value,
	)
	return err
}

// SetSettings writes several settings in one transaction so a mid-loop
// failure cannot leave a partially applied policy.
func (s *Store) SetSettings(ctx context.Context, values map[string]string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for key, value := range values {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO settings (key, value) VALUES (?, ?)
			 ON CONFLICT(key) DO UPDATE SET value = excluded.value,
			   updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')`,
			key, value,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}
