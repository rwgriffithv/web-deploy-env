// Package store owns the PostgreSQL schema and every query. It is the single
// mapping point between snake_case rows and domain records.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
)

// Options configures the PostgreSQL query pool and bounded lock reserve.
type Options struct {
	DSN          string
	MaxOpenConns int
	MaxIdleConns int
	LockMaxConns int
}

const (
	defaultMaxOpenConns = 8
	defaultMaxIdleConns = 2
	defaultLockMaxConns = 8

	poolMaxLifetime    = 5 * time.Minute
	poolMaxIdleTime    = 30 * time.Second
	healthCheckPeriod  = 15 * time.Second
	startupDDLBudget   = 2 * time.Minute
	startupLockTimeout = 30 * time.Second
)

var (
	// ErrLockBusy reports that a bounded advisory lock could not be acquired.
	ErrLockBusy = errors.New("advisory lock busy")
	// ErrLockReserveExhausted reports that every slot in the requested lock
	// reserve class is in use.
	ErrLockReserveExhausted = errors.New("lock reserve exhausted")
)

func formatTimestamp(seconds int64) string {
	return time.Unix(seconds, 0).UTC().Format("2006-01-02T15:04:05.000Z")
}

func formatTime(value time.Time) string {
	return value.UTC().Truncate(time.Second).Format("2006-01-02T15:04:05.000Z")
}

func nullableTimeString(value sql.NullTime) *string {
	if !value.Valid {
		return nil
	}
	formatted := formatTime(value.Time)
	return &formatted
}

func nullableTimeEpoch(value sql.NullTime) *int64 {
	if !value.Valid {
		return nil
	}
	v := value.Time.Unix()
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
	PasswordHash string `json:"-"`
	// ServerNow is PostgreSQL now() captured in the same statement as the row
	// so ban decisions never depend on the serving pod clock.
	ServerNow int64 `json:"-"`
}

func (u *UserRecord) IsBanned(now int64) bool {
	return u.BannedUntil != nil && *u.BannedUntil > now
}

type NewUser struct {
	Sub          string
	Username     string
	Name         string
	PasswordHash string `json:"-"`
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
	db         *sql.DB
	baseConfig *pgx.ConnConfig
	locks      *LockReserve

	healthMu   sync.Mutex
	healthConn *pgx.Conn
	closeOnce  sync.Once
	closeCh    chan struct{}
}

func Open(ctx context.Context, opts Options) (*Store, error) {
	if strings.TrimSpace(opts.DSN) == "" {
		return nil, errors.New("DATABASE_URL is required")
	}
	if opts.MaxOpenConns <= 0 {
		opts.MaxOpenConns = defaultMaxOpenConns
	}
	if opts.MaxIdleConns <= 0 {
		opts.MaxIdleConns = defaultMaxIdleConns
	}
	if opts.LockMaxConns <= 0 {
		opts.LockMaxConns = defaultLockMaxConns
	}
	config, err := pgx.ParseConfig(opts.DSN)
	if err != nil {
		return nil, fmt.Errorf("parse DATABASE_URL: %w", err)
	}
	config.RuntimeParams["idle_in_transaction_session_timeout"] = "30000"
	if config.RuntimeParams["application_name"] == "" {
		config.RuntimeParams["application_name"] = "auth-server"
	}
	db := stdlib.OpenDB(*config)
	db.SetMaxOpenConns(opts.MaxOpenConns)
	db.SetMaxIdleConns(opts.MaxIdleConns)
	db.SetConnMaxLifetime(poolMaxLifetime)
	db.SetConnMaxIdleTime(poolMaxIdleTime)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("connect database: %w", err)
	}
	lockConfig := config.Copy()
	lockConfig.RuntimeParams["tcp_keepalives_idle"] = "30"
	lockConfig.RuntimeParams["tcp_keepalives_interval"] = "10"
	lockConfig.RuntimeParams["tcp_keepalives_count"] = "3"
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	lockConfig.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		return dialer.DialContext(ctx, network, addr)
	}
	s := &Store{
		db:         db,
		baseConfig: config,
		locks:      newLockReserve(lockConfig, opts.LockMaxConns),
		closeCh:    make(chan struct{}),
	}
	go s.healthLoop()
	return s, nil
}

// ConnectListener opens one dedicated pgx connection outside the request pool
// and lock reserve for the settings LISTEN/NOTIFY listener.
func (s *Store) ConnectListener(ctx context.Context) (*pgx.Conn, error) {
	return pgx.ConnectConfig(ctx, s.baseConfig.Copy())
}

func (s *Store) Close() error {
	s.closeOnce.Do(func() {
		close(s.closeCh)
	})
	s.healthMu.Lock()
	if s.healthConn != nil {
		_ = s.healthConn.Close(context.Background())
		s.healthConn = nil
	}
	s.healthMu.Unlock()
	return s.db.Close()
}

// Startup runs current-shape schema initialization and the first-boot seed
// callback in one transaction under the fixed startup advisory lock. Retries
// are bounded to the 2 minute startup DDL budget.
func (s *Store) Startup(ctx context.Context, seed func(context.Context, *sql.Tx) error) error {
	budgetCtx, cancel := context.WithTimeout(ctx, startupDDLBudget)
	defer cancel()
	delay := 150 * time.Millisecond
	var lastErr error
	for {
		err := s.startupOnce(budgetCtx, seed)
		if err == nil {
			return nil
		}
		lastErr = err
		if budgetCtx.Err() != nil || !retryableStartupError(err) {
			return fmt.Errorf("startup database initialization failed: %w", err)
		}
		remaining := time.Until(deadlineOf(budgetCtx))
		if remaining <= 0 {
			return fmt.Errorf("startup database initialization budget exhausted: %w", lastErr)
		}
		jitter := time.Duration(time.Now().UnixNano() % int64(delay/2+1))
		sleep := delay + jitter
		if sleep > remaining {
			sleep = remaining
		}
		timer := time.NewTimer(sleep)
		select {
		case <-budgetCtx.Done():
			timer.Stop()
			return fmt.Errorf("startup database initialization budget exhausted: %w", lastErr)
		case <-timer.C:
		}
		delay *= 2
		if delay > 5*time.Second {
			delay = 5 * time.Second
		}
	}
}

func deadlineOf(ctx context.Context) time.Time {
	if deadline, ok := ctx.Deadline(); ok {
		return deadline
	}
	return time.Now()
}

func (s *Store) startupOnce(ctx context.Context, seed func(context.Context, *sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SET LOCAL lock_timeout = '30s'`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `SET LOCAL statement_timeout = '60s'`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, KeyStartup); err != nil {
		return err
	}
	for _, statement := range splitStatements(schema) {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("schema statement failed: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO settings_version (id, version) VALUES (1, 0) ON CONFLICT (id) DO NOTHING`); err != nil {
		return err
	}
	if seed != nil {
		if err := seed(ctx, tx); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func splitStatements(raw string) []string {
	parts := strings.Split(raw, ";")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		trimmed := strings.TrimSpace(part)
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func retryableStartupError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		if pgErr.Code == "55P03" || pgErr.Code == "40P01" || pgErr.Code == "40001" {
			return true
		}
		if strings.HasPrefix(pgErr.Code, "08") {
			return true
		}
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	var connectErr *pgconn.ConnectError
	if errors.As(err, &connectErr) {
		return true
	}
	return false
}

func (s *Store) healthLoop() {
	ticker := time.NewTicker(healthCheckPeriod)
	defer ticker.Stop()
	for {
		select {
		case <-s.closeCh:
			return
		case <-ticker.C:
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			_ = s.Ping(ctx)
			cancel()
		}
	}
}

func (s *Store) Ping(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	s.healthMu.Lock()
	defer s.healthMu.Unlock()
	if s.healthConn != nil {
		if err := s.healthConn.Ping(ctx); err == nil {
			return true
		}
		_ = s.healthConn.Close(context.Background())
		s.healthConn = nil
	}
	conn, err := pgx.ConnectConfig(ctx, s.baseConfig.Copy())
	if err != nil {
		return false
	}
	if err := conn.Ping(ctx); err != nil {
		_ = conn.Close(context.Background())
		return false
	}
	s.healthConn = conn
	return true
}

// Now returns PostgreSQL server time as epoch seconds.
func (s *Store) Now(ctx context.Context) (int64, error) {
	var now int64
	err := s.db.QueryRowContext(ctx, `SELECT EXTRACT(EPOCH FROM now())::bigint`).Scan(&now)
	return now, err
}

// IsUnavailable reports whether err is a connection/DB-unavailability class
// error that protected paths must fail closed on with 503.
func IsUnavailable(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return strings.HasPrefix(pgErr.Code, "08") || pgErr.Code == "57P01" || pgErr.Code == "57P02" || pgErr.Code == "57P03"
	}
	var connectErr *pgconn.ConnectError
	if errors.As(err, &connectErr) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

func IsUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return true
	}
	return false
}

const userColumns = `sub, username, banned_until, ban_reason, name, password_hash,
	is_active, created_at, updated_at, deleted_at`

type rowScanner interface {
	Scan(dest ...any) error
}

func scanUser(row *sql.Row) (*UserRecord, error) {
	var (
		u         UserRecord
		banned    sql.NullTime
		banReason sql.NullString
		created   time.Time
		updated   time.Time
		deleted   sql.NullTime
		now       int64
	)
	if err := row.Scan(
		&u.Sub, &u.Username, &banned, &banReason, &u.Name, &u.PasswordHash,
		&u.IsActive, &created, &updated, &deleted, &now,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	u.BannedUntil = nullableTimeEpoch(banned)
	u.BanReason = nullableString(banReason)
	u.CreatedAt = formatTime(created)
	u.UpdatedAt = formatTime(updated)
	u.DeletedAt = nullableTimeString(deleted)
	u.ServerNow = now
	return &u, nil
}

func (s *Store) selectUser(ctx context.Context, query string, args ...any) (*UserRecord, error) {
	return scanUser(s.db.QueryRowContext(ctx, `SELECT `+userColumns+`, EXTRACT(EPOCH FROM now())::bigint FROM users WHERE `+query, args...))
}

func (s *Store) InsertUser(ctx context.Context, user NewUser) (*UserRecord, error) {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO users (sub, username, name, password_hash, created_at, updated_at)
		 VALUES ($1, $2, $3, $4, date_trunc('second', now()), date_trunc('second', now()))`,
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
	return s.selectUser(ctx, "sub = $1", sub)
}

func (s *Store) GetUserByUsername(ctx context.Context, username string) (*UserRecord, error) {
	return s.selectUser(ctx, "lower(username) = lower($1)", username)
}

const visibleUsers = "deleted_at IS NULL"

func userFilter(options ListUsersOptions) (string, []any) {
	scope := visibleUsers
	if options.Deleted {
		scope = "deleted_at IS NOT NULL"
	}
	clauses := []string{scope}
	args := []any{}
	add := func(clause string, values ...any) {
		placeholders := make([]string, len(values))
		for i, value := range values {
			args = append(args, value)
			placeholders[i] = fmt.Sprintf("$%d", len(args))
		}
		clauses = append(clauses, fmt.Sprintf(clause, placeholders))
	}
	if options.Q != "" {
		pattern := "%" + escapeLike(options.Q) + "%"
		placeholder := fmt.Sprintf("$%d", len(args)+1)
		args = append(args, pattern)
		clauses = append(clauses,
			`(lower(username) LIKE lower(`+placeholder+`) ESCAPE '\' OR lower(name) LIKE lower(`+placeholder+`) ESCAPE '\')`)
	}
	if options.Username != "" {
		placeholder := fmt.Sprintf("$%d", len(args)+1)
		args = append(args, options.Username)
		clauses = append(clauses, "lower(username) = lower("+placeholder+")")
	}
	_ = add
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
		atPlaceholder := fmt.Sprintf("$%d", len(args)+1)
		subPlaceholder := fmt.Sprintf("$%d", len(args)+2)
		query += fmt.Sprintf(` AND (`+cursorColumn+` < to_timestamp(%s) OR (`, atPlaceholder) +
			cursorColumn + ` = to_timestamp(` + atPlaceholder + `) AND sub < ` + subPlaceholder + `))`
		args = append(args, options.Cursor.At, options.Cursor.Sub)
	}
	limitPlaceholder := fmt.Sprintf("$%d", len(args)+1)
	args = append(args, options.Limit)
	query += ` ORDER BY ` + order + `, sub DESC LIMIT ` + limitPlaceholder
	if options.Cursor == nil {
		offsetPlaceholder := fmt.Sprintf("$%d", len(args)+1)
		args = append(args, options.Offset)
		query += " OFFSET " + offsetPlaceholder
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	users := []IdentityUser{}
	for rows.Next() {
		record, err := scanUserRow(rows)
		if err != nil {
			return nil, err
		}
		users = append(users, record.IdentityUser)
	}
	return users, rows.Err()
}

func scanUserRow(rows *sql.Rows) (*UserRecord, error) {
	var (
		u         UserRecord
		banned    sql.NullTime
		banReason sql.NullString
		created   time.Time
		updated   time.Time
		deleted   sql.NullTime
	)
	if err := rows.Scan(
		&u.Sub, &u.Username, &banned, &banReason, &u.Name, &u.PasswordHash,
		&u.IsActive, &created, &updated, &deleted,
	); err != nil {
		return nil, err
	}
	u.BannedUntil = nullableTimeEpoch(banned)
	u.BanReason = nullableString(banReason)
	u.CreatedAt = formatTime(created)
	u.UpdatedAt = formatTime(updated)
	u.DeletedAt = nullableTimeString(deleted)
	return &u, nil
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
func (s *Store) UpdateProfile(ctx context.Context, sub string, patch ProfilePatch) (*UserRecord, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := setTxTimeouts(ctx, tx, false); err != nil {
		return nil, err
	}
	sets := []string{"updated_at = date_trunc('second', now())"}
	args := []any{}
	add := func(column string, value any) {
		args = append(args, value)
		sets = append(sets, fmt.Sprintf("%s = $%d", column, len(args)))
	}
	if patch.Username != nil {
		add("username", *patch.Username)
	}
	if patch.Name != nil {
		add("name", *patch.Name)
	}
	if patch.IsActive != nil {
		add("is_active", *patch.IsActive)
	}
	args = append(args, sub)
	if _, err := tx.ExecContext(ctx,
		`UPDATE users SET `+strings.Join(sets, ", ")+fmt.Sprintf(` WHERE sub = $%d`, len(args)), args...); err != nil {
		return nil, err
	}
	if patch.IsActive != nil && !*patch.IsActive {
		if _, err := revokeAllSessions(ctx, tx, sub, "deactivated"); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.GetUserBySub(ctx, sub)
}

func setTxTimeouts(ctx context.Context, tx *sql.Tx, batch bool) error {
	if _, err := tx.ExecContext(ctx, `SET LOCAL lock_timeout = '5s'`); err != nil {
		return err
	}
	timeout := "15s"
	if batch {
		timeout = "30s"
	}
	_, err := tx.ExecContext(ctx, `SET LOCAL statement_timeout = '`+timeout+`'`)
	return err
}

func (s *Store) SetPasswordAndRevoke(ctx context.Context, sub, passwordHash string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := setTxTimeouts(ctx, tx, false); err != nil {
		return err
	}
	if err := setPasswordAndRevoke(ctx, tx, sub, passwordHash); err != nil {
		return err
	}
	return tx.Commit()
}

// UpdatePasswordHash replaces a hash without revoking sessions. It is used to
// upgrade hashing parameters after a successful login.
func (s *Store) UpdatePasswordHash(ctx context.Context, sub, passwordHash string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE users SET password_hash = $1, updated_at = date_trunc('second', now()) WHERE sub = $2`,
		passwordHash, sub,
	)
	return err
}

func (s *Store) SetPasswordWithResetToken(ctx context.Context, sub, jti, passwordHash string) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := setTxTimeouts(ctx, tx, false); err != nil {
		return false, err
	}
	var consumedJTI string
	err = tx.QueryRowContext(ctx,
		`UPDATE account_tokens SET consumed_at = now()
		 WHERE jti = $1 AND sub = $2 AND purpose = 'password_reset'
		   AND consumed_at IS NULL AND expires_at > now()
		 RETURNING jti`,
		jti, sub,
	).Scan(&consumedJTI)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := setPasswordAndRevoke(ctx, tx, sub, passwordHash); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

func setPasswordAndRevoke(ctx context.Context, tx *sql.Tx, sub, passwordHash string) error {
	if _, err := tx.ExecContext(ctx,
		`UPDATE users SET password_hash = $1, updated_at = date_trunc('second', now()) WHERE sub = $2`,
		passwordHash, sub,
	); err != nil {
		return err
	}
	if _, err := revokeAllSessions(ctx, tx, sub, "password_change"); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE account_tokens SET consumed_at = now()
		 WHERE sub = $1 AND purpose = 'password_reset' AND consumed_at IS NULL`,
		sub,
	); err != nil {
		return err
	}
	return nil
}

func (s *Store) BanUser(ctx context.Context, sub string, durationSeconds int64, reason *string) (*UserRecord, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := setTxTimeouts(ctx, tx, false); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE users SET banned_until = now() + make_interval(secs => $1), ban_reason = $2,
		   updated_at = date_trunc('second', now()) WHERE sub = $3`,
		durationSeconds, reason, sub,
	); err != nil {
		return nil, err
	}
	if _, err := revokeAllSessions(ctx, tx, sub, "banned"); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.GetUserBySub(ctx, sub)
}

func (s *Store) UnbanUser(ctx context.Context, sub string) (*UserRecord, error) {
	if _, err := s.db.ExecContext(ctx,
		`UPDATE users SET banned_until = NULL, ban_reason = NULL,
		   updated_at = date_trunc('second', now()) WHERE sub = $1`,
		sub,
	); err != nil {
		return nil, err
	}
	return s.GetUserBySub(ctx, sub)
}

func (s *Store) SoftDeleteUser(ctx context.Context, sub string) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := setTxTimeouts(ctx, tx, false); err != nil {
		return false, err
	}
	result, err := tx.ExecContext(ctx,
		`UPDATE users SET deleted_at = date_trunc('second', now()), is_active = FALSE,
		   updated_at = date_trunc('second', now())
		 WHERE sub = $1 AND deleted_at IS NULL`,
		sub,
	)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if changed > 0 {
		if _, err := revokeAllSessions(ctx, tx, sub, "deleted"); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return changed > 0, nil
}

func (s *Store) RestoreUser(ctx context.Context, sub string) (*UserRecord, error) {
	result, err := s.db.ExecContext(ctx,
		`UPDATE users SET deleted_at = NULL, is_active = TRUE,
		   updated_at = date_trunc('second', now())
		 WHERE sub = $1 AND deleted_at IS NOT NULL`,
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

func (s *Store) PurgeUser(ctx context.Context, sub string) (bool, error) {
	result, err := s.db.ExecContext(ctx, "DELETE FROM users WHERE sub = $1 AND deleted_at IS NOT NULL", sub)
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
	err = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE `+visibleUsers+` AND is_active = TRUE`).Scan(&active)
	return total, active, err
}

func (s *Store) GetSetting(ctx context.Context, key string) (*string, error) {
	var value string
	err := s.db.QueryRowContext(ctx, "SELECT value FROM settings WHERE key = $1", key).Scan(&value)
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
		`INSERT INTO settings (key, value, updated_at) VALUES ($1, $2, now())
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value,
		   updated_at = now()`,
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
			`INSERT INTO settings (key, value, updated_at) VALUES ($1, $2, now())
			 ON CONFLICT(key) DO UPDATE SET value = excluded.value,
			   updated_at = now()`,
			key, value,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}
