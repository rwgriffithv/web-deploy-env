// Package store owns the speech PostgreSQL schema and every query. The
// database is configuration and coordination only: settings, phrase profiles,
// limiter buckets, capability leases, and schema initialization metadata. It
// never stores audio, transcripts, TTS input text, sessions, or users.
package store

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed schema.sql
var schemaFS embed.FS

const (
	defaultStartupLockTimeout = 30 * time.Second
	defaultDDLBudget          = 2 * time.Minute
	defaultStartupStmtTimeout = 60 * time.Second
	defaultRowLockTimeout     = 5 * time.Second
	defaultRowStmtTimeout     = 15 * time.Second
	defaultGCStmtTimeout      = 30 * time.Second
	defaultIdleInTxTimeout    = 30 * time.Second
	defaultSnapshotStmtTO     = 2 * time.Second
	cleanupBatchSize          = 1000
)

var schemaStatements []string

func init() {
	raw, err := schemaFS.ReadFile("schema.sql")
	if err != nil {
		panic(fmt.Sprintf("store: read embedded schema: %v", err))
	}
	for _, statement := range strings.Split(string(raw), ";") {
		if trimmed := strings.TrimSpace(statement); trimmed != "" {
			schemaStatements = append(schemaStatements, trimmed)
		}
	}
}

// Options configures one PostgreSQL store and its pools.
type Options struct {
	URL               string
	MaxOpenConns      int
	MaxIdleConns      int
	LockMaxConns      int
	ConnMaxLifetime   time.Duration
	ConnMaxIdleTime   time.Duration
	HealthCheckPeriod time.Duration
}

// Normalize applies the documented defaults.
func (o Options) Normalize() Options {
	if o.MaxOpenConns < 1 {
		o.MaxOpenConns = 8
	}
	if o.MaxIdleConns < 0 {
		o.MaxIdleConns = 2
	}
	if o.MaxIdleConns > o.MaxOpenConns {
		o.MaxIdleConns = o.MaxOpenConns
	}
	if o.LockMaxConns < 2 {
		o.LockMaxConns = 8
	}
	if o.ConnMaxLifetime <= 0 {
		o.ConnMaxLifetime = 5 * time.Minute
	}
	if o.ConnMaxIdleTime <= 0 {
		o.ConnMaxIdleTime = 30 * time.Second
	}
	if o.HealthCheckPeriod <= 0 {
		o.HealthCheckPeriod = 15 * time.Second
	}
	return o
}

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
	SeededAt string
}

// Snapshot is one generation of settings and phrase profiles read in a single
// repeatable-read transaction. Digest hashes canonical snapshot content only,
// never the version, so version reuse/regression with different content still
// swaps while identical content is deduplicated.
type Snapshot struct {
	Version  int64
	Digest   string
	Settings map[string]string
	Profiles []PhraseProfile
}

// Store is the PostgreSQL-backed speech store.
type Store struct {
	pool      *pgxpool.Pool
	opts      Options
	connCfg   *pgx.ConnConfig
	reserve   *LockReserve
	healthMu  sync.Mutex
	healthCon *pgx.Conn
	closeOnce sync.Once
}

// Open creates the pool, lock reserve, health connection slot, and initializes
// the current-shape schema under the fixed startup advisory lock.
func Open(ctx context.Context, opts Options) (*Store, error) {
	opts = opts.Normalize()
	if strings.TrimSpace(opts.URL) == "" {
		return nil, errors.New("database URL is required")
	}
	poolCfg, err := pgxpool.ParseConfig(opts.URL)
	if err != nil {
		return nil, fmt.Errorf("parse database URL: %w", err)
	}
	poolCfg.MaxConns = int32(opts.MaxOpenConns)
	poolCfg.MaxConnLifetime = opts.ConnMaxLifetime
	poolCfg.MaxConnIdleTime = opts.ConnMaxIdleTime
	poolCfg.HealthCheckPeriod = opts.HealthCheckPeriod
	if poolCfg.ConnConfig.RuntimeParams == nil {
		poolCfg.ConnConfig.RuntimeParams = map[string]string{}
	}
	setDefaultParam(poolCfg.ConnConfig.RuntimeParams, "idle_in_transaction_session_timeout", fmt.Sprintf("%dms", defaultIdleInTxTimeout.Milliseconds()))
	setDefaultParam(poolCfg.ConnConfig.RuntimeParams, "tcp_keepalives_idle", "30")
	setDefaultParam(poolCfg.ConnConfig.RuntimeParams, "tcp_keepalives_interval", "10")
	setDefaultParam(poolCfg.ConnConfig.RuntimeParams, "tcp_keepalives_count", "3")

	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return nil, fmt.Errorf("create database pool: %w", err)
	}
	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	err = pool.Ping(pingCtx)
	cancel()
	if err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping database: %w", err)
	}
	baseConn := poolCfg.ConnConfig.Copy()
	reserve, err := newLockReserve(baseConn, opts.LockMaxConns)
	if err != nil {
		pool.Close()
		return nil, err
	}
	s := &Store{
		pool:    pool,
		opts:    opts,
		connCfg: baseConn,
		reserve: reserve,
	}
	if err := s.Initialize(ctx, nil); err != nil {
		_ = s.Close()
		return nil, err
	}
	return s, nil
}

// ConnConfig returns a copy of the service connection config for dedicated
// listener connections outside the request pool and lock reserve.
func (s *Store) ConnConfig() *pgx.ConnConfig { return s.connCfg.Copy() }

func setDefaultParam(params map[string]string, key, value string) {
	if _, ok := params[key]; !ok {
		params[key] = value
	}
}

// Close releases the health connection, lock reserve, and query pool.
func (s *Store) Close() error {
	var err error
	s.closeOnce.Do(func() {
		s.healthMu.Lock()
		if s.healthCon != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = s.healthCon.Close(ctx)
			cancel()
			s.healthCon = nil
		}
		s.healthMu.Unlock()
		if s.reserve != nil {
			if closeErr := s.reserve.Close(); closeErr != nil {
				err = closeErr
			}
		}
		if s.pool != nil {
			s.pool.Close()
		}
	})
	return err
}

// Ping checks the database over the dedicated health connection, which is
// counted separately from the request pool so pool exhaustion does not make
// every replica unready.
func (s *Store) Ping(ctx context.Context) bool {
	s.healthMu.Lock()
	defer s.healthMu.Unlock()
	if s.healthCon == nil || s.healthCon.IsClosed() {
		conn, err := pgx.ConnectConfig(ctx, s.connCfg.Copy())
		if err != nil {
			return false
		}
		s.healthCon = conn
	}
	var one int
	if err := s.healthCon.QueryRow(ctx, "SELECT 1").Scan(&one); err != nil {
		_ = s.healthCon.Close(context.Background())
		s.healthCon = nil
		return false
	}
	return one == 1
}

// Exec runs one statement on the query pool (tests and maintenance helpers).
func (s *Store) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	return s.pool.Exec(ctx, sql, args...)
}

// QueryRow runs one row query on the query pool (tests and diagnostics).
func (s *Store) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return s.pool.QueryRow(ctx, sql, args...)
}

// Initialize runs current-shape DDL and an optional callback in one
// transaction while holding the startup advisory lock on a maintenance-class
// reserve connection. It retries lock/connection/serialization failures with
// bounded backoff and jitter inside the two-minute startup DDL budget.
func (s *Store) Initialize(ctx context.Context, fn func(context.Context, pgx.Tx) error) error {
	budgetCtx, cancel := context.WithTimeout(ctx, defaultDDLBudget)
	defer cancel()
	var lastErr error
	backoff := 100 * time.Millisecond
	attempt := 0
	for {
		attempt++
		err := s.initializeOnce(budgetCtx, fn)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var callbackErr *nonRetryableInitError
		if errors.As(err, &callbackErr) {
			return callbackErr.Err
		}
		if !isRetryableDBError(err) {
			return err
		}
		lastErr = err
		delay := backoff + jitterDuration(backoff/2+1, attempt)
		if budgetCtx.Err() != nil || time.Until(deadlineOrZero(budgetCtx)) < delay {
			return fmt.Errorf("initialize database under startup lock: %w", lastErr)
		}
		timer := time.NewTimer(delay)
		select {
		case <-budgetCtx.Done():
			timer.Stop()
			return fmt.Errorf("initialize database under startup lock: %w", lastErr)
		case <-timer.C:
		}
		if backoff < 2*time.Second {
			backoff *= 2
		}
	}
}

func deadlineOrZero(ctx context.Context) time.Time {
	deadline, _ := ctx.Deadline()
	return deadline
}

func jitterDuration(max time.Duration, seed int) time.Duration {
	if max <= 1 {
		return 0
	}
	// Deterministic jitter seeded by attempt and nanosecond time avoids a
	// thundering herd without cryptographic overhead.
	n := int64(time.Now().UnixNano() >> 10)
	n += int64(seed * 7919)
	if n < 0 {
		n = -n
	}
	return time.Duration(n % int64(max))
}

type nonRetryableInitError struct{ Err error }

func (e *nonRetryableInitError) Error() string { return e.Err.Error() }
func (e *nonRetryableInitError) Unwrap() error { return e.Err }

func (s *Store) initializeOnce(ctx context.Context, fn func(context.Context, pgx.Tx) error) error {
	return s.reserve.WithSessionLock(ctx, LockClassMaintenance, LockKeyStartup, defaultStartupLockTimeout, 0, func(lockCtx context.Context, conn *pgx.Conn) error {
		tx, err := conn.BeginTx(lockCtx, pgx.TxOptions{})
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		if _, err := tx.Exec(lockCtx, "SET LOCAL statement_timeout = '60s'"); err != nil {
			return err
		}
		if _, err := tx.Exec(lockCtx, "SET LOCAL lock_timeout = '30s'"); err != nil {
			return err
		}
		for _, statement := range schemaStatements {
			if _, err := tx.Exec(lockCtx, statement); err != nil {
				return fmt.Errorf("apply schema: %w", err)
			}
		}
		if _, err := tx.Exec(lockCtx, `INSERT INTO schema_meta (id) VALUES (1) ON CONFLICT (id) DO NOTHING`); err != nil {
			return err
		}
		if _, err := tx.Exec(lockCtx, `INSERT INTO settings_version (id) VALUES (1) ON CONFLICT (id) DO NOTHING`); err != nil {
			return err
		}
		if _, err := tx.Exec(lockCtx, `INSERT INTO session_cap_global (id) VALUES (1) ON CONFLICT (id) DO NOTHING`); err != nil {
			return err
		}
		if fn != nil {
			if err := fn(lockCtx, tx); err != nil {
				if isRetryableDBError(err) {
					return err
				}
				return &nonRetryableInitError{Err: err}
			}
		}
		if err := tx.Commit(lockCtx); err != nil {
			return err
		}
		return nil
	})
}

func isRetryableDBError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "55P03", // lock_not_available (lock_timeout)
			"40001", // serialization_failure
			"40P01", // deadlock_detected
			"57P01", // admin_shutdown
			"57P02", // crash_shutdown
			"57P03", // cannot_connect_now
			"08000", "08003", "08006", "08001", "08004":
			return true
		default:
			return false
		}
	}
	// Connection/network failures have no PgError code. Retry until budget.
	return true
}

// SchemaMeta reads the single initialization row.
func (s *Store) SchemaMeta(ctx context.Context) (SchemaMeta, error) {
	var seededAt *time.Time
	if err := s.pool.QueryRow(ctx, `SELECT seeded_at FROM schema_meta WHERE id = 1`).Scan(&seededAt); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return SchemaMeta{}, nil
		}
		return SchemaMeta{}, err
	}
	meta := SchemaMeta{}
	if seededAt != nil && !seededAt.IsZero() {
		meta.SeededAt = seededAt.UTC().Format(time.RFC3339Nano)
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
// schema_meta.seeded_at in one locked initialization transaction (schema DDL
// included). It is a one-time gate, not a per-row presence check: once
// seeded_at is set this is a no-op, so a row deleted afterwards is never
// resurrected. It reports whether it seeded.
func (s *Store) Seed(ctx context.Context, settings map[string]string, profile *PhraseProfile) (bool, error) {
	seeded := false
	err := s.Initialize(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var seededAt *time.Time
		if err := tx.QueryRow(ctx, `SELECT seeded_at FROM schema_meta WHERE id = 1 FOR UPDATE`).Scan(&seededAt); err != nil {
			return err
		}
		if seededAt != nil && !seededAt.IsZero() {
			return nil
		}
		// Lock the version row before writing rows to follow the documented
		// lock order.
		var version int64
		if err := tx.QueryRow(ctx, `SELECT version FROM settings_version WHERE id = 1 FOR UPDATE`).Scan(&version); err != nil {
			return err
		}
		keys := make([]string, 0, len(settings))
		for key := range settings {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			if _, err := tx.Exec(ctx,
				`INSERT INTO settings (key, value, updated_at)
				 VALUES ($1, $2, clock_timestamp())
				 ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, updated_at = clock_timestamp()`,
				key, settings[key],
			); err != nil {
				return err
			}
		}
		if profile != nil {
			phrases, err := json.Marshal(profile.Phrases)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx,
				`INSERT INTO phrase_profiles
				   (id, label, is_enabled, phrases_json, updated_at)
				 VALUES ($1, $2, $3, $4::jsonb, clock_timestamp())`,
				profile.ID, profile.Label, profile.Enabled, string(phrases),
			); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx,
			`UPDATE schema_meta SET seeded_at = clock_timestamp() WHERE id = 1`,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`UPDATE settings_version SET version = version + 1, updated_at = clock_timestamp() WHERE id = 1`,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `SELECT pg_notify('settings_changed', (version)::text) FROM settings_version WHERE id = 1`); err != nil {
			return err
		}
		seeded = true
		return nil
	})
	return seeded, err
}

func (s *Store) GetSetting(ctx context.Context, key string) (*string, error) {
	var value string
	err := s.pool.QueryRow(ctx, `SELECT value FROM settings WHERE key = $1`, key).Scan(&value)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &value, nil
}

// AllSettings returns every stored setting row.
func (s *Store) AllSettings(ctx context.Context) (map[string]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT key, value FROM settings ORDER BY key`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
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

// SetSetting writes one raw setting row through the versioned write path.
func (s *Store) SetSetting(ctx context.Context, key, value string) error {
	return s.SetSettings(ctx, map[string]string{key: value})
}

// SetSettings writes raw setting rows in one transaction, locking the version
// row and affected setting rows FOR UPDATE, bumping the version, and emitting a
// transactional settings_changed notification.
func (s *Store) SetSettings(ctx context.Context, values map[string]string) error {
	if len(values) == 0 {
		return nil
	}
	_, err := s.UpdateSettings(ctx, func(current map[string]string) (map[string]string, error) {
		next := make(map[string]string, len(values))
		for key, value := range values {
			next[key] = value
		}
		return next, nil
	})
	return err
}

// UpdateSettings applies one versioned settings write transaction. build
// receives fresh current raw settings and returns only the rows to upsert. The
// transaction locks the version row, locks affected existing rows FOR UPDATE
// in key order, validates/applies via build, bumps the version, and emits
// pg_notify in the same transaction. It returns the fresh committed snapshot.
func (s *Store) UpdateSettings(
	ctx context.Context,
	build func(current map[string]string) (updates map[string]string, err error),
) (Snapshot, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return Snapshot{}, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if err := applyRowTimeouts(ctx, tx); err != nil {
		return Snapshot{}, err
	}
	var version int64
	if err := tx.QueryRow(ctx, `SELECT version FROM settings_version WHERE id = 1 FOR UPDATE`).Scan(&version); err != nil {
		return Snapshot{}, err
	}
	current, err := readSettingsTx(ctx, tx)
	if err != nil {
		return Snapshot{}, err
	}
	updates, err := build(current)
	if err != nil {
		return Snapshot{}, &nonRetryableInitError{Err: err}
	}
	keys := make([]string, 0, len(updates))
	for key := range updates {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	// Lock affected existing rows in deterministic key order.
	for _, key := range keys {
		var existing string
		err := tx.QueryRow(ctx, `SELECT key FROM settings WHERE key = $1 FOR UPDATE`, key).Scan(&existing)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return Snapshot{}, err
		}
	}
	for _, key := range keys {
		if _, err := tx.Exec(ctx,
			`INSERT INTO settings (key, value, updated_at)
			 VALUES ($1, $2, clock_timestamp())
			 ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, updated_at = clock_timestamp()`,
			key, updates[key],
		); err != nil {
			return Snapshot{}, err
		}
	}
	version, err = bumpVersionTx(ctx, tx)
	if err != nil {
		return Snapshot{}, err
	}
	snap, err := readSnapshotTx(ctx, tx, version)
	if err != nil {
		return Snapshot{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Snapshot{}, err
	}
	return snap, nil
}

func (s *Store) DeleteSetting(ctx context.Context, key string) (bool, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if err := applyRowTimeouts(ctx, tx); err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `SELECT version FROM settings_version WHERE id = 1 FOR UPDATE`); err != nil {
		return false, err
	}
	var lockedKey string
	err = tx.QueryRow(ctx, `SELECT key FROM settings WHERE key = $1 FOR UPDATE`, key).Scan(&lockedKey)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	tag, err := tx.Exec(ctx, `DELETE FROM settings WHERE key = $1`, key)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() == 0 {
		return false, nil
	}
	if _, err := bumpVersionTx(ctx, tx); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return true, nil
}

func applyRowTimeouts(ctx context.Context, tx pgx.Tx) error {
	if _, err := tx.Exec(ctx, "SET LOCAL lock_timeout = '5s'"); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "SET LOCAL statement_timeout = '15s'"); err != nil {
		return err
	}
	return nil
}

func bumpVersionTx(ctx context.Context, tx pgx.Tx) (int64, error) {
	var version int64
	if err := tx.QueryRow(ctx,
		`UPDATE settings_version SET version = version + 1, updated_at = clock_timestamp()
		 WHERE id = 1 RETURNING version`,
	).Scan(&version); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, `SELECT pg_notify('settings_changed', $1)`, fmt.Sprintf("%d", version)); err != nil {
		return 0, err
	}
	return version, nil
}

const phraseProfileColumns = `id, label, is_enabled, phrases_json, updated_at`

func scanPhraseProfile(row pgx.Row) (*PhraseProfile, error) {
	var (
		profile   PhraseProfile
		phrases   []byte
		updatedAt time.Time
	)
	if err := row.Scan(&profile.ID, &profile.Label, &profile.Enabled, &phrases, &updatedAt); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	profile.UpdatedAt = updatedAt.UTC().Format(time.RFC3339Nano)
	if err := json.Unmarshal(phrases, &profile.Phrases); err != nil {
		return nil, fmt.Errorf("phrase profile %s: invalid phrases_json: %w", profile.ID, err)
	}
	if profile.Phrases == nil {
		profile.Phrases = []string{}
	}
	return &profile, nil
}

// PhraseProfile returns one profile or nil when it does not exist.
func (s *Store) PhraseProfile(ctx context.Context, id string) (*PhraseProfile, error) {
	return scanPhraseProfile(s.pool.QueryRow(ctx,
		`SELECT `+phraseProfileColumns+` FROM phrase_profiles WHERE id = $1`, id,
	))
}

// ListPhraseProfiles returns every profile ordered by ID.
func (s *Store) ListPhraseProfiles(ctx context.Context) ([]PhraseProfile, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT `+phraseProfileColumns+` FROM phrase_profiles ORDER BY id`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectProfiles(rows)
}

func collectProfiles(rows pgx.Rows) ([]PhraseProfile, error) {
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

// UpsertPhraseProfile inserts or replaces one profile through the versioned
// write transaction (locks the version row and profile row FOR UPDATE, bumps
// the version, and notifies transactionally).
func (s *Store) UpsertPhraseProfile(ctx context.Context, profile PhraseProfile) error {
	_, err := s.UpsertPhraseProfileVersioned(ctx, profile)
	return err
}

// UpsertPhraseProfileVersioned is UpsertPhraseProfile returning the fresh
// committed snapshot for immediate local swap.
func (s *Store) UpsertPhraseProfileVersioned(ctx context.Context, profile PhraseProfile) (Snapshot, error) {
	phrases, err := json.Marshal(profile.Phrases)
	if err != nil {
		return Snapshot{}, err
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return Snapshot{}, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if err := applyRowTimeouts(ctx, tx); err != nil {
		return Snapshot{}, err
	}
	var version int64
	if err := tx.QueryRow(ctx, `SELECT version FROM settings_version WHERE id = 1 FOR UPDATE`).Scan(&version); err != nil {
		return Snapshot{}, err
	}
	var existing string
	err = tx.QueryRow(ctx, `SELECT id FROM phrase_profiles WHERE id = $1 FOR UPDATE`, profile.ID).Scan(&existing)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return Snapshot{}, err
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO phrase_profiles
		   (id, label, is_enabled, phrases_json, updated_at)
		 VALUES ($1, $2, $3, $4::jsonb, clock_timestamp())
		 ON CONFLICT (id) DO UPDATE SET
		   label = EXCLUDED.label,
		   is_enabled = EXCLUDED.is_enabled,
		   phrases_json = EXCLUDED.phrases_json,
		   updated_at = clock_timestamp()`,
		profile.ID, profile.Label, profile.Enabled, string(phrases),
	); err != nil {
		return Snapshot{}, err
	}
	version, err = bumpVersionTx(ctx, tx)
	if err != nil {
		return Snapshot{}, err
	}
	snap, err := readSnapshotTx(ctx, tx, version)
	if err != nil {
		return Snapshot{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Snapshot{}, err
	}
	return snap, nil
}

// DeletePhraseProfile removes one profile through the versioned write path.
func (s *Store) DeletePhraseProfile(ctx context.Context, id string) (bool, error) {
	deleted, _, err := s.DeletePhraseProfileVersioned(ctx, id)
	return deleted, err
}

// DeletePhraseProfileVersioned removes one profile and returns the fresh
// committed snapshot.
func (s *Store) DeletePhraseProfileVersioned(ctx context.Context, id string) (bool, Snapshot, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return false, Snapshot{}, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if err := applyRowTimeouts(ctx, tx); err != nil {
		return false, Snapshot{}, err
	}
	if _, err := tx.Exec(ctx, `SELECT version FROM settings_version WHERE id = 1 FOR UPDATE`); err != nil {
		return false, Snapshot{}, err
	}
	var existing string
	err = tx.QueryRow(ctx, `SELECT id FROM phrase_profiles WHERE id = $1 FOR UPDATE`, id).Scan(&existing)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, Snapshot{}, nil
	}
	if err != nil {
		return false, Snapshot{}, err
	}
	tag, err := tx.Exec(ctx, `DELETE FROM phrase_profiles WHERE id = $1`, id)
	if err != nil {
		return false, Snapshot{}, err
	}
	if tag.RowsAffected() == 0 {
		return false, Snapshot{}, nil
	}
	version, err := bumpVersionTx(ctx, tx)
	if err != nil {
		return false, Snapshot{}, err
	}
	snap, err := readSnapshotTx(ctx, tx, version)
	if err != nil {
		return false, Snapshot{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, Snapshot{}, err
	}
	return true, snap, nil
}

func readSettingsTx(ctx context.Context, tx pgx.Tx) (map[string]string, error) {
	rows, err := tx.Query(ctx, `SELECT key, value FROM settings ORDER BY key`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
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

func readProfilesTx(ctx context.Context, tx pgx.Tx) ([]PhraseProfile, error) {
	rows, err := tx.Query(ctx, `SELECT `+phraseProfileColumns+` FROM phrase_profiles ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectProfiles(rows)
}

func readSnapshotTx(ctx context.Context, tx pgx.Tx, version int64) (Snapshot, error) {
	settings, err := readSettingsTx(ctx, tx)
	if err != nil {
		return Snapshot{}, err
	}
	profiles, err := readProfilesTx(ctx, tx)
	if err != nil {
		return Snapshot{}, err
	}
	return newSnapshot(version, settings, profiles), nil
}

func newSnapshot(version int64, settings map[string]string, profiles []PhraseProfile) Snapshot {
	digest := snapshotDigest(settings, profiles)
	if settings == nil {
		settings = map[string]string{}
	}
	if profiles == nil {
		profiles = []PhraseProfile{}
	}
	return Snapshot{Version: version, Digest: digest, Settings: settings, Profiles: profiles}
}

func snapshotDigest(settings map[string]string, profiles []PhraseProfile) string {
	type canonicalProfile struct {
		ID      string   `json:"id"`
		Label   string   `json:"label"`
		Enabled bool     `json:"enabled"`
		Phrases []string `json:"phrases"`
	}
	keys := make([]string, 0, len(settings))
	for key := range settings {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	orderedProfiles := make([]canonicalProfile, 0, len(profiles))
	for _, profile := range profiles {
		orderedProfiles = append(orderedProfiles, canonicalProfile{
			ID:      profile.ID,
			Label:   profile.Label,
			Enabled: profile.Enabled,
			Phrases: append([]string(nil), profile.Phrases...),
		})
	}
	sort.Slice(orderedProfiles, func(i, j int) bool { return orderedProfiles[i].ID < orderedProfiles[j].ID })
	type content struct {
		Settings map[string]string  `json:"settings"`
		Profiles []canonicalProfile `json:"profiles"`
	}
	encoded, _ := json.Marshal(content{Settings: settings, Profiles: orderedProfiles})
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

// FetchSnapshot reads settings and profiles in one repeatable-read read-only
// transaction with a bounded two-second statement timeout so the version and
// rows always come from one generation.
func (s *Store) FetchSnapshot(ctx context.Context) (Snapshot, error) {
	fetchCtx, cancel := context.WithTimeout(ctx, defaultSnapshotStmtTO)
	defer cancel()
	tx, err := s.pool.BeginTx(fetchCtx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return Snapshot{}, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(fetchCtx, "SET LOCAL statement_timeout = '2s'"); err != nil {
		return Snapshot{}, err
	}
	var version int64
	if err := tx.QueryRow(fetchCtx, `SELECT version FROM settings_version WHERE id = 1`).Scan(&version); err != nil {
		return Snapshot{}, err
	}
	snap, err := readSnapshotTx(fetchCtx, tx, version)
	if err != nil {
		return Snapshot{}, err
	}
	if err := tx.Commit(fetchCtx); err != nil {
		return Snapshot{}, err
	}
	return snap, nil
}
