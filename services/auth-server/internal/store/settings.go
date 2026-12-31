package store

import (
	"context"
	"database/sql"
	"errors"
)

// SeedSettingsTx inserts only absent settings rows and ensures the monotonic
// version row exists. It runs inside the locked startup transaction.
func (s *Store) SeedSettingsTx(ctx context.Context, tx *sql.Tx, want map[string]string) (int, error) {
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO settings_version (id, version) VALUES (1, 0) ON CONFLICT (id) DO NOTHING`); err != nil {
		return 0, err
	}
	inserted := 0
	// Insert in deterministic key order to follow the documented row-lock order.
	keys := sortedKeys(want)
	for _, key := range keys {
		result, err := tx.ExecContext(ctx,
			`INSERT INTO settings (key, value, updated_at) VALUES ($1, $2, now())
			 ON CONFLICT (key) DO NOTHING`,
			key, want[key],
		)
		if err != nil {
			return 0, err
		}
		if changed, err := result.RowsAffected(); err == nil {
			inserted += int(changed)
		}
	}
	if inserted > 0 {
		if _, err := tx.ExecContext(ctx,
			`UPDATE settings_version SET version = version + 1, updated_at = now() WHERE id = 1`); err != nil {
			return 0, err
		}
	}
	return inserted, nil
}

func sortedKeys(values map[string]string) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
	return keys
}

// LoadSettingsSnapshot reads the version row and settings rows in one
// repeatable-read transaction with a bounded 2 s statement timeout.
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

// UpdateSettings runs a settings write transaction: lock the version row,
// lock and re-read all settings rows FOR UPDATE, apply the mutation callback
// (which validates cross-field invariants against fresh state), bump the
// version, pg_notify in the same transaction, and commit.
func (s *Store) UpdateSettings(
	ctx context.Context,
	mutate func(current map[string]string) (updates map[string]string, err error),
) (int64, map[string]string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := setTxTimeouts(ctx, tx, false); err != nil {
		return 0, nil, err
	}
	var version int64
	if err := tx.QueryRowContext(ctx,
		`SELECT version FROM settings_version WHERE id = 1 FOR UPDATE`).Scan(&version); err != nil {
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
	for _, key := range sortedKeys(updates) {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO settings (key, value, updated_at) VALUES ($1, $2, now())
			 ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = now()`,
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
	if _, err := tx.ExecContext(ctx, `SELECT pg_notify('settings_changed', $1)`, formatInt64(version)); err != nil {
		return 0, nil, err
	}
	if err := tx.Commit(); err != nil {
		return 0, nil, err
	}
	return version, current, nil
}

func formatInt64(value int64) string {
	if value == 0 {
		return "0"
	}
	negative := value < 0
	if negative {
		value = -value
	}
	var buf [20]byte
	pos := len(buf)
	for value > 0 {
		pos--
		buf[pos] = byte('0' + value%10)
		value /= 10
	}
	if negative {
		pos--
		buf[pos] = '-'
	}
	return string(buf[pos:])
}

// SettingsRowExists reports whether a key exists (used by fresh-read paths).
func (s *Store) SettingsRowExists(ctx context.Context, key string) (bool, error) {
	var one int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM settings WHERE key = $1`, key).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}
