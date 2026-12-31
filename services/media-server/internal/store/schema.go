package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

//go:embed schema.sql
var schemaSQL string

// DBConfig is the generic PostgreSQL connection/pool configuration. Every
// service and the deployment layer use the same DATABASE_* keys.
type DBConfig struct {
	URL               string
	MaxOpenConns      int
	MaxIdleConns      int
	LockMaxConns      int
	ConnMaxLifetime   time.Duration
	ConnMaxIdleTime   time.Duration
	HealthCheckPeriod time.Duration
}

func (c DBConfig) withDefaults() DBConfig {
	if c.MaxOpenConns <= 0 {
		c.MaxOpenConns = 8
	}
	if c.MaxIdleConns < 0 {
		c.MaxIdleConns = 0
	}
	if c.LockMaxConns <= 0 {
		c.LockMaxConns = 8
	}
	if c.ConnMaxLifetime <= 0 {
		c.ConnMaxLifetime = 5 * time.Minute
	}
	if c.ConnMaxIdleTime <= 0 {
		c.ConnMaxIdleTime = 30 * time.Second
	}
	if c.HealthCheckPeriod <= 0 {
		c.HealthCheckPeriod = 15 * time.Second
	}
	return c
}

// Store is the single PostgreSQL implementation for media metadata, durable
// coordination, settings versioning, rate limits, uploads and maintenance.
type Store struct {
	db         *sql.DB
	config     DBConfig
	connConfig *pgx.ConnConfig
	locks      *LockManager
	planner    DeletionPlanner

	healthMu   sync.Mutex
	healthConn *pgx.Conn
}

// Open opens the PostgreSQL pool and initializes the current-shape schema under
// the fixed startup advisory lock and bounded DDL budget. It never reads or
// migrates legacy SQLite state.
func Open(ctx context.Context, cfg DBConfig) (*Store, error) {
	return OpenWithInit(ctx, cfg, nil)
}

// OpenWithInit opens the pool and runs schema.sql plus initTx (first-boot
// settings/seed gates) in the same locked initialization transaction.
func OpenWithInit(
	ctx context.Context,
	cfg DBConfig,
	initTx func(context.Context, pgx.Tx) error,
) (*Store, error) {
	cfg = cfg.withDefaults()
	if strings.TrimSpace(cfg.URL) == "" {
		return nil, errors.New("DATABASE_URL is required")
	}
	connConfig, err := pgx.ParseConfig(cfg.URL)
	if err != nil {
		return nil, err
	}
	if connConfig.RuntimeParams == nil {
		connConfig.RuntimeParams = map[string]string{}
	}
	connConfig.RuntimeParams["idle_in_transaction_session_timeout"] = "30s"
	connConfig.RuntimeParams["application_name"] = "media-server"
	if connConfig.ConnectTimeout <= 0 {
		connConfig.ConnectTimeout = 5 * time.Second
	}
	db := stdlib.OpenDB(*connConfig)
	db.SetMaxOpenConns(cfg.MaxOpenConns)
	db.SetMaxIdleConns(cfg.MaxIdleConns)
	db.SetConnMaxLifetime(cfg.ConnMaxLifetime)
	db.SetConnMaxIdleTime(cfg.ConnMaxIdleTime)
	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	err = db.PingContext(pingCtx)
	cancel()
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("connect database: %w", err)
	}
	locks, err := NewLockManager(cfg.URL, cfg.LockMaxConns)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	s := &Store{db: db, config: cfg, connConfig: connConfig.Copy(), locks: locks}
	initErr := locks.StartupTx(ctx, StartupDDLBudget, func(ctx context.Context, tx pgx.Tx) error {
		if err := applySchema(ctx, tx); err != nil {
			return err
		}
		if initTx != nil {
			if err := initTx(ctx, tx); err != nil {
				return err
			}
		}
		return nil
	})
	if initErr != nil {
		_ = s.Close()
		return nil, initErr
	}
	return s, nil
}

// OpenReadOnly opens a query pool without executing schema or seed writes for
// read-only CLI commands such as reconcile --report.
func OpenReadOnly(ctx context.Context, cfg DBConfig) (*Store, error) {
	cfg = cfg.withDefaults()
	if strings.TrimSpace(cfg.URL) == "" {
		return nil, errors.New("DATABASE_URL is required")
	}
	connConfig, err := pgx.ParseConfig(cfg.URL)
	if err != nil {
		return nil, err
	}
	if connConfig.RuntimeParams == nil {
		connConfig.RuntimeParams = map[string]string{}
	}
	connConfig.RuntimeParams["application_name"] = "media-server-reconcile"
	db := stdlib.OpenDB(*connConfig)
	db.SetMaxOpenConns(cfg.MaxOpenConns)
	db.SetMaxIdleConns(cfg.MaxIdleConns)
	db.SetConnMaxLifetime(cfg.ConnMaxLifetime)
	db.SetConnMaxIdleTime(cfg.ConnMaxIdleTime)
	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	err = db.PingContext(pingCtx)
	cancel()
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("connect database: %w", err)
	}
	return &Store{db: db, config: cfg, connConfig: connConfig.Copy()}, nil
}

func applySchema(ctx context.Context, tx pgx.Tx) error {
	for _, statement := range schemaStatements() {
		if _, err := tx.Exec(ctx, statement); err != nil {
			return fmt.Errorf("apply schema: %w", err)
		}
	}
	return nil
}

func schemaStatements() []string {
	lines := strings.Split(schemaSQL, "\n")
	statements := []string{}
	current := []string{}
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "--") {
			continue
		}
		current = append(current, line)
		if strings.HasSuffix(trimmed, ";") {
			statement := strings.TrimSpace(strings.Join(current, "\n"))
			statement = strings.TrimSuffix(statement, ";")
			if strings.TrimSpace(statement) != "" {
				statements = append(statements, statement)
			}
			current = nil
		}
	}
	if len(current) > 0 {
		statement := strings.TrimSpace(strings.Join(current, "\n"))
		if statement != "" {
			statements = append(statements, statement)
		}
	}
	return statements
}

// DB exposes the database/sql view used by the query layer and database/sql-
// compatible multi-statement helpers.
func (s *Store) DB() *sql.DB { return s.db }

// Locks exposes the bounded lock reserve.
func (s *Store) Locks() *LockManager { return s.locks }

// SetDeletionPlanner wires the file layout used by purge transactions. It is
// set once at startup, before any request can purge an asset.
func (s *Store) SetDeletionPlanner(planner DeletionPlanner) {
	s.planner = planner
}

// ConnectListener opens one dedicated pgx connection outside the request pool
// and lock reserve for the settings LISTEN/NOTIFY listener.
func (s *Store) ConnectListener(ctx context.Context) (*pgx.Conn, error) {
	cfg := s.connConfig.Copy()
	return pgx.ConnectConfig(ctx, cfg)
}

// SettingsSnapshot is one generation of settings rows read in one
// repeatable-read transaction. Digest hashes canonical content only.
type SettingsSnapshot struct {
	Version int64
	Digest  string
	Values  map[string]string
}

func settingsDigest(values map[string]string) string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	h := sha256.New()
	for _, key := range keys {
		fmt.Fprintf(h, "%s=%s\n", key, values[key])
	}
	return hex.EncodeToString(h.Sum(nil))
}

// LoadSettingsSnapshot reads the version and settings rows in one
// repeatable-read transaction bounded to 2 s.
func (s *Store) LoadSettingsSnapshot(ctx context.Context) (int64, map[string]string, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SET LOCAL statement_timeout = '2s'`); err != nil {
		return 0, nil, err
	}
	var version int64
	if err := tx.QueryRowContext(ctx, `SELECT version FROM settings_version WHERE id = 1`).Scan(&version); err != nil {
		return 0, nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT key, value FROM settings ORDER BY key`)
	if err != nil {
		return 0, nil, err
	}
	values := map[string]string{}
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			_ = rows.Close()
			return 0, nil, err
		}
		values[key] = value
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, nil, err
	}
	_ = rows.Close()
	if err := tx.Commit(); err != nil {
		return 0, nil, err
	}
	return version, values, nil
}

// UpdateSettings applies one version-locked settings write transaction,
// validates cross-field invariants on fresh rows, bumps the version, emits
// pg_notify in the same transaction, and commits.
func (s *Store) UpdateSettings(
	ctx context.Context,
	mutate func(current map[string]string) (updates map[string]string, err error),
) (int64, map[string]string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SET LOCAL lock_timeout = '5s'`); err != nil {
		return 0, nil, err
	}
	if _, err := tx.ExecContext(ctx, `SET LOCAL statement_timeout = '15s'`); err != nil {
		return 0, nil, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO settings_version (id, version) VALUES (1, 0) ON CONFLICT (id) DO NOTHING`); err != nil {
		return 0, nil, err
	}
	var version int64
	if err := tx.QueryRowContext(ctx, `SELECT version FROM settings_version WHERE id = 1 FOR UPDATE`).Scan(&version); err != nil {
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
	updates, err := mutate(current)
	if err != nil {
		return 0, nil, err
	}
	keys := make([]string, 0, len(updates))
	for key := range updates {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO settings (key, value, updated_at) VALUES ($1, $2, now())
			 ON CONFLICT (key) DO UPDATE SET value = excluded.value, updated_at = now()`,
			key, updates[key],
		); err != nil {
			return 0, nil, err
		}
		current[key] = updates[key]
	}
	if err := tx.QueryRowContext(ctx,
		`UPDATE settings_version SET version = version + 1, updated_at = now()
		 WHERE id = 1 RETURNING version`).Scan(&version); err != nil {
		return 0, nil, err
	}
	if _, err := tx.ExecContext(ctx, `SELECT pg_notify('settings_changed', $1)`, strconv.FormatInt(version, 10)); err != nil {
		return 0, nil, err
	}
	if err := tx.Commit(); err != nil {
		return 0, nil, err
	}
	return version, current, nil
}

func (s *Store) Close() error {
	var err error
	if s.healthConn != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		if closeErr := s.healthConn.Close(ctx); closeErr != nil {
			err = closeErr
		}
		cancel()
		s.healthConn = nil
	}
	if s.locks != nil {
		s.locks.Close()
	}
	if s.db != nil {
		if closeErr := s.db.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	}
	return err
}

// Ping performs a health query on a dedicated health connection counted in the
// connection budget, so query-pool exhaustion cannot make every replica
// unready.
func (s *Store) Ping(ctx context.Context) bool {
	s.healthMu.Lock()
	defer s.healthMu.Unlock()
	if s.healthConn == nil || s.healthConn.IsClosed() {
		config, err := pgx.ParseConfig(s.config.URL)
		if err != nil {
			return false
		}
		if config.RuntimeParams == nil {
			config.RuntimeParams = map[string]string{}
		}
		config.RuntimeParams["application_name"] = "media-server-health"
		if config.ConnectTimeout <= 0 {
			config.ConnectTimeout = 3 * time.Second
		}
		connectCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		conn, connectErr := pgx.ConnectConfig(connectCtx, config)
		cancel()
		if connectErr != nil {
			return false
		}
		s.healthConn = conn
	}
	var one int
	queryCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err := s.healthConn.QueryRow(queryCtx, "SELECT 1").Scan(&one); err != nil {
		_ = s.healthConn.Close(context.Background())
		s.healthConn = nil
		return false
	}
	return true
}

// Now returns PostgreSQL server time for runtime decisions that must not rely
// on pod clocks (skew probes, tests).
func (s *Store) Now(ctx context.Context) (time.Time, error) {
	var value time.Time
	err := s.db.QueryRowContext(ctx, "SELECT now()").Scan(&value)
	return value, err
}
