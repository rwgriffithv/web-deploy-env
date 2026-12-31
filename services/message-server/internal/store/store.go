// Package store owns the message PostgreSQL schema and every query. It maps
// snake_case rows to domain records in one place.
package store

import (
	"context"
	crand "crypto/rand"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	rand "math/rand/v2"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/moderation"
)

//go:embed schema.sql
var schemaSQL string

var schemaStatements = splitSchemaStatements(schemaSQL)

func splitSchemaStatements(raw string) []string {
	var (
		out   []string
		clean strings.Builder
	)
	for _, line := range strings.Split(raw, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "--") {
			continue
		}
		clean.WriteString(line)
		clean.WriteByte('\n')
	}
	for _, statement := range strings.Split(clean.String(), ";") {
		if trimmed := strings.TrimSpace(statement); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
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
	ErrFanoutCapacityExhausted = errors.New("fanout_capacity_exhausted")
	ErrInvalidCursor           = errors.New("invalid_cursor")
	ErrAudienceLimit           = errors.New("audience_limit")
	ErrContentBlocked          = errors.New("content_blocked")
	ErrMessagingBanned         = errors.New("messaging_banned")
	ErrInvalidLexicon          = errors.New("invalid_lexicon")
	ErrLexiconConflict         = errors.New("lexicon_conflict")
	ErrInvalidReason           = errors.New("invalid_reason")
	ErrInvalidDuration         = errors.New("invalid_duration")
	ErrWarningNotActive        = errors.New("warning_not_active")
	ErrUserNotBanned           = errors.New("user_not_banned")
	ErrGcRunActive             = errors.New("gc_run_active")
	ErrGcRunLost               = errors.New("gc_run_lost")
)

const (
	defaultDatabaseMaxOpenConns = 8
	defaultDatabaseMaxIdleConns = 2
	defaultDatabaseLockMaxConns = 8
	defaultDatabaseConnMaxLife  = 5 * time.Minute
	defaultDatabaseConnMaxIdle  = 30 * time.Second
	defaultDatabaseHealthCheck  = 15 * time.Second
	startupDDLStatementTimeout  = 60 * time.Second
	startupDDLRetryBudget       = 2 * time.Minute
	startupRetryBase            = 150 * time.Millisecond
	startupRetryJitter          = 250 * time.Millisecond
	rowLockTimeout              = 5 * time.Second
	rowStatementTimeout         = 15 * time.Second
	gcBatchStatementTimeout     = 30 * time.Second
	settingsSnapshotTimeout     = 2 * time.Second
)

// Options configures the PostgreSQL pool, lock reserve, and startup
// initialization callback run under the startup advisory lock.
type Options struct {
	DatabaseURL       string
	MaxOpenConns      int
	MaxIdleConns      int
	LockMaxConns      int
	ConnMaxLifetime   time.Duration
	ConnMaxIdleTime   time.Duration
	HealthCheckPeriod time.Duration
	Init              func(context.Context, *sql.Tx) error
}

func (o Options) withDefaults() Options {
	if o.MaxOpenConns <= 0 {
		o.MaxOpenConns = defaultDatabaseMaxOpenConns
	}
	if o.MaxIdleConns <= 0 {
		o.MaxIdleConns = defaultDatabaseMaxIdleConns
	}
	if o.MaxIdleConns > o.MaxOpenConns {
		o.MaxIdleConns = o.MaxOpenConns
	}
	if o.LockMaxConns <= 0 {
		o.LockMaxConns = defaultDatabaseLockMaxConns
	}
	if o.ConnMaxLifetime <= 0 {
		o.ConnMaxLifetime = defaultDatabaseConnMaxLife
	}
	if o.ConnMaxIdleTime <= 0 {
		o.ConnMaxIdleTime = defaultDatabaseConnMaxIdle
	}
	if o.HealthCheckPeriod <= 0 {
		o.HealthCheckPeriod = defaultDatabaseHealthCheck
	}
	return o
}

type Store struct {
	db      *sql.DB
	config  *pgx.ConnConfig
	locks   *lockReserve
	options Options
	lexicon atomic.Pointer[moderation.Lexicon]
}

// Open parses DATABASE_URL, configures the bounded query pool and dedicated
// lock reserve, and runs schema DDL plus the optional first-boot seed gate in
// one transaction under StartupLockKey within a bounded 2-minute budget.
func Open(ctx context.Context, opts Options) (*Store, error) {
	opts = opts.withDefaults()
	if strings.TrimSpace(opts.DatabaseURL) == "" {
		return nil, errors.New("DATABASE_URL is required")
	}
	cfg, err := pgx.ParseConfig(opts.DatabaseURL)
	if err != nil {
		return nil, fmt.Errorf("parse DATABASE_URL: %w", err)
	}
	applyDialKeepalive(cfg)
	db := sql.OpenDB(stdlib.GetConnector(*cfg))
	db.SetMaxOpenConns(opts.MaxOpenConns)
	db.SetMaxIdleConns(opts.MaxIdleConns)
	db.SetConnMaxLifetime(opts.ConnMaxLifetime)
	db.SetConnMaxIdleTime(opts.ConnMaxIdleTime)

	s := &Store{
		db:      db,
		config:  cfg,
		locks:   newLockReserve(cfg, opts.LockMaxConns),
		options: opts,
	}
	budgetCtx, cancel := context.WithTimeout(ctx, startupDDLRetryBudget)
	defer cancel()
	if err := s.initialize(budgetCtx, opts.Init); err != nil {
		_ = s.Close()
		return nil, err
	}
	if err := s.initModeration(ctx); err != nil {
		_ = s.Close()
		return nil, fmt.Errorf("moderation initialization: %w", err)
	}
	return s, nil
}

func (s *Store) initialize(ctx context.Context, init func(context.Context, *sql.Tx) error) error {
	attempt := 0
	for {
		err := s.initializeOnce(ctx, init)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return fmt.Errorf("startup initialization failed after retries: %w (last: %v)", ctx.Err(), err)
		}
		attempt++
		backoff := startupRetryBase * time.Duration(1<<min(attempt, 4))
		if backoff > 2*time.Second {
			backoff = 2 * time.Second
		}
		backoff += time.Duration(rand.Int64N(int64(startupRetryJitter)))
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			return fmt.Errorf("startup initialization failed: %w (last: %v)", ctx.Err(), err)
		}
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func (s *Store) initializeOnce(ctx context.Context, init func(context.Context, *sql.Tx) error) error {
	lock, err := s.locks.acquire(ctx, lockClassMaintenance, StartupLockKey, false, startupLockTimeout)
	if err != nil {
		return fmt.Errorf("startup advisory lock: %w", err)
	}
	defer func() {
		if rec := recover(); rec != nil {
			lock.poison()
			lock.release()
			panic(rec)
		}
		lock.release()
	}()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx,
		fmt.Sprintf("SET LOCAL lock_timeout = '%dms'", (30*time.Second).Milliseconds()),
	); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		fmt.Sprintf("SET LOCAL statement_timeout = '%dms'", startupDDLStatementTimeout.Milliseconds()),
	); err != nil {
		return err
	}
	for _, statement := range schemaStatements {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("schema DDL failed: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO settings_version (id, version, updated_at) VALUES (1, 0, now())
		 ON CONFLICT (id) DO NOTHING`,
	); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO moderation_lexicon (id, revision, updated_at, updated_by)
		 VALUES (1, 1, to_timestamp(0), 'system:initial')
		 ON CONFLICT (id) DO NOTHING`,
	); err != nil {
		return err
	}
	if init != nil {
		if err := init(ctx, tx); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Pool returns the underlying database handle for package-internal tests and
// lifecycle checks. Production callers use the store methods.
func (s *Store) Close() error {
	if s.locks != nil {
		s.locks.close()
	}
	if s.db != nil {
		return s.db.Close()
	}
	return nil
}

func (s *Store) Ping(ctx context.Context) bool {
	var one int
	return s.db.QueryRowContext(ctx, "SELECT 1").Scan(&one) == nil
}

// HealthPing uses a dedicated pooled health connection so pool exhaustion does
// not make every replica unready.
func (s *Store) HealthPing(ctx context.Context) bool {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return false
	}
	defer func() { _ = conn.Close() }()
	var one int
	return conn.QueryRowContext(ctx, "SELECT 1").Scan(&one) == nil
}

// ConnectListener opens one dedicated pgx connection outside the request pool
// and lock reserve for the settings LISTEN/NOTIFY listener.
func (s *Store) ConnectListener(ctx context.Context) (*pgx.Conn, error) {
	return pgx.ConnectConfig(ctx, s.config.Copy())
}

func nowUnix() int64 { return time.Now().Unix() }

func unixTimestamp(seconds int64) time.Time {
	return time.Unix(seconds, 0).UTC()
}

func nullableUnixTimestamp(seconds *int64) any {
	if seconds == nil {
		return nil
	}
	return unixTimestamp(*seconds)
}

func nullableTimeUnix(value sql.NullTime) *int64 {
	if !value.Valid {
		return nil
	}
	seconds := value.Time.Unix()
	return &seconds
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

// IsUnavailable reports database connectivity, resource, or lock-timeout
// failures that must fail closed as 503.
func IsUnavailable(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrLockUnavailable) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "55P03", // lock_not_available
			"57014", // query_canceled (statement_timeout)
			"53300", // too_many_connections
			"08000", "08003", "08006", "57P01", "57P02", "57P03":
			return true
		}
	}
	return false
}

// NewID returns a random RFC 4122 v4 UUID for message, delivery, and job ids.
func NewID() string {
	buf := make([]byte, 16)
	if _, err := crand.Read(buf); err != nil {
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
	err := s.db.QueryRowContext(ctx, "SELECT value FROM settings WHERE key = $1", key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &value, nil
}

// SetSetting writes one setting transactionally with the monotonic version
// bump and same-transaction pg_notify invalidation.
func (s *Store) SetSetting(ctx context.Context, key, value string) error {
	return s.SetSettings(ctx, map[string]string{key: value})
}

// SetSettings locks the version row, upserts all keys, bumps the version, and
// emits pg_notify('settings_changed', version) in the same transaction.
func (s *Store) SetSettings(ctx context.Context, values map[string]string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := setRowLockTimeouts(ctx, tx, rowLockTimeout, rowStatementTimeout); err != nil {
		return err
	}
	if err := s.seedOrUpdateSettingsTx(ctx, tx, values, false); err != nil {
		return err
	}
	return tx.Commit()
}

func setRowLockTimeouts(ctx context.Context, tx *sql.Tx, lockTimeout, statementTimeout time.Duration) error {
	if _, err := tx.ExecContext(ctx,
		fmt.Sprintf("SET LOCAL lock_timeout = '%dms'", lockTimeout.Milliseconds()),
	); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		fmt.Sprintf("SET LOCAL statement_timeout = '%dms'", statementTimeout.Milliseconds()),
	); err != nil {
		return err
	}
	return nil
}

func (s *Store) seedOrUpdateSettingsTx(ctx context.Context, tx *sql.Tx, values map[string]string, onlyAbsent bool) error {
	var version int64
	if err := tx.QueryRowContext(ctx,
		`INSERT INTO settings_version (id, version, updated_at) VALUES (1, 1, now())
		 ON CONFLICT (id) DO UPDATE SET version = settings_version.version + 1, updated_at = now()
		 RETURNING version`,
	).Scan(&version); err != nil {
		return err
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	wrote := false
	for _, key := range keys {
		value := values[key]
		if onlyAbsent {
			res, err := tx.ExecContext(ctx,
				`INSERT INTO settings (key, value, updated_at) VALUES ($1, $2, now())
				 ON CONFLICT (key) DO NOTHING`,
				key, value,
			)
			if err != nil {
				return err
			}
			changed, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if changed == 1 {
				wrote = true
			}
			continue
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO settings (key, value, updated_at) VALUES ($1, $2, now())
			 ON CONFLICT (key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
			key, value,
		); err != nil {
			return err
		}
		wrote = true
	}
	if !wrote && onlyAbsent {
		// Keep the version unchanged when there was nothing new to seed.
		if _, err := tx.ExecContext(ctx,
			`UPDATE settings_version SET version = version - 1 WHERE id = 1`,
		); err != nil {
			return err
		}
		return nil
	}
	if _, err := tx.ExecContext(ctx,
		`SELECT pg_notify('settings_changed', $1)`, strconv.FormatInt(version, 10),
	); err != nil {
		return err
	}
	return nil
}

// BeginSettingsInitTx opens a transaction for standalone settings seeding
// outside the server startup path; SeedSettingsTx locks the version row.
func (s *Store) BeginSettingsInitTx(ctx context.Context) (*sql.Tx, error) {
	return s.db.BeginTx(ctx, nil)
}

// SeedSettingsTx inserts only absent setting keys in the caller-owned startup
// transaction and bumps/notifies once when at least one row was seeded.
func SeedSettingsTx(ctx context.Context, tx *sql.Tx, values map[string]string) error {
	// Version row exists from the startup DDL transaction; lock it FOR UPDATE.
	var current int64
	if err := tx.QueryRowContext(ctx,
		`SELECT version FROM settings_version WHERE id = 1 FOR UPDATE`,
	).Scan(&current); err != nil {
		return err
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	wrote := false
	for _, key := range keys {
		res, err := tx.ExecContext(ctx,
			`INSERT INTO settings (key, value, updated_at) VALUES ($1, $2, now())
			 ON CONFLICT (key) DO NOTHING`,
			key, values[key],
		)
		if err != nil {
			return err
		}
		changed, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if changed == 1 {
			wrote = true
		}
	}
	if !wrote {
		return nil
	}
	var version int64
	if err := tx.QueryRowContext(ctx,
		`UPDATE settings_version SET version = version + 1, updated_at = now()
		 WHERE id = 1 RETURNING version`,
	).Scan(&version); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx,
		`SELECT pg_notify('settings_changed', $1)`, strconv.FormatInt(version, 10),
	)
	return err
}

// UpdateSettingsTx locks the version and setting rows, passes a fresh map to
// validate, writes returned updates, bumps the version, and notifies in the
// same transaction. validate returns the subset/values to persist (nil means
// no write).
func (s *Store) UpdateSettingsTx(ctx context.Context, validate func(current map[string]string) (map[string]string, error)) (int64, map[string]string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := setRowLockTimeouts(ctx, tx, rowLockTimeout, rowStatementTimeout); err != nil {
		return 0, nil, err
	}
	var version int64
	if err := tx.QueryRowContext(ctx,
		`SELECT version FROM settings_version WHERE id = 1 FOR UPDATE`,
	).Scan(&version); err != nil {
		return 0, nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT key, value FROM settings ORDER BY key FOR UPDATE`)
	if err != nil {
		return 0, nil, err
	}
	current := map[string]string{}
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			_ = rows.Close()
			return 0, nil, err
		}
		current[key] = value
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, nil, err
	}
	_ = rows.Close()
	updates, err := validate(current)
	if err != nil {
		return 0, nil, err
	}
	if len(updates) > 0 {
		keys := make([]string, 0, len(updates))
		for key := range updates {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO settings (key, value, updated_at) VALUES ($1, $2, now())
				 ON CONFLICT (key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
				key, updates[key],
			); err != nil {
				return 0, nil, err
			}
			current[key] = updates[key]
		}
		if err := tx.QueryRowContext(ctx,
			`UPDATE settings_version SET version = version + 1, updated_at = now()
			 WHERE id = 1 RETURNING version`,
		).Scan(&version); err != nil {
			return 0, nil, err
		}
		if _, err := tx.ExecContext(ctx,
			`SELECT pg_notify('settings_changed', $1)`, strconv.FormatInt(version, 10),
		); err != nil {
			return 0, nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, nil, err
	}
	return version, current, nil
}

// SettingsSnapshot is one repeatable-read generation of settings values.
type SettingsSnapshot struct {
	Version int64
	Digest  string
	Values  map[string]string
}

// FetchSettingsSnapshot reads the version row and all setting rows in one
// repeatable-read transaction bounded by a 2 s statement timeout.
func (s *Store) FetchSettingsSnapshot(ctx context.Context) (*SettingsSnapshot, error) {
	fetchCtx, cancel := context.WithTimeout(ctx, settingsSnapshotTimeout)
	defer cancel()
	tx, err := s.db.BeginTx(fetchCtx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(fetchCtx,
		fmt.Sprintf("SET LOCAL statement_timeout = '%dms'", settingsSnapshotTimeout.Milliseconds()),
	); err != nil {
		return nil, err
	}
	var version int64
	if err := tx.QueryRowContext(fetchCtx,
		`SELECT version FROM settings_version WHERE id = 1`,
	).Scan(&version); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(fetchCtx, `SELECT key, value FROM settings ORDER BY key`)
	if err != nil {
		return nil, err
	}
	values := map[string]string{}
	var canonical strings.Builder
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			_ = rows.Close()
			return nil, err
		}
		values[key] = value
		canonical.WriteString(key)
		canonical.WriteByte('=')
		canonical.WriteString(value)
		canonical.WriteByte('\n')
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(canonical.String()))
	return &SettingsSnapshot{
		Version: version,
		Digest:  hex.EncodeToString(sum[:]),
		Values:  values,
	}, nil
}
