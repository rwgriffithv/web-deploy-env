package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// ErrBackupHoldLost reports a renew/release whose own row expired or was
// released.
var ErrBackupHoldLost = errors.New("backup hold lost")

// AcquireBackupHold takes the exclusive cleanup-gate lock (waiting for any
// in-flight unlink batch to commit), then inserts its own durable hold row and
// commits before the backup records recovery point T.
func (s *Store) AcquireBackupHold(
	ctx context.Context,
	holdID, owner string,
	ttl time.Duration,
) (time.Time, error) {
	if ttl <= 0 {
		ttl = 600 * time.Second
	}
	if holdID == "" || owner == "" {
		return time.Time{}, errors.New("hold_id and owner are required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return time.Time{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SET LOCAL lock_timeout = '30s'`); err != nil {
		return time.Time{}, err
	}
	if _, err := tx.ExecContext(ctx, `SET LOCAL statement_timeout = '30s'`); err != nil {
		return time.Time{}, err
	}
	if _, err := tx.ExecContext(ctx,
		`SELECT pg_advisory_xact_lock($1)`, CleanupGateLockKey,
	); err != nil {
		return time.Time{}, err
	}
	var expires time.Time
	err = tx.QueryRowContext(ctx,
		`INSERT INTO backup_holds (hold_id, owner, acquired_at, expires_at, updated_at)
		 VALUES ($1, $2, now(), now() + make_interval(secs => $3), now())
		 ON CONFLICT (hold_id) DO UPDATE SET
		   expires_at = excluded.expires_at,
		   updated_at = now()
		 WHERE backup_holds.owner = excluded.owner
		 RETURNING expires_at`,
		holdID, owner, ttl.Seconds(),
	).Scan(&expires)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, errors.New("hold_id already owned by another owner")
	}
	if err != nil {
		return time.Time{}, err
	}
	if err := tx.Commit(); err != nil {
		return time.Time{}, err
	}
	return expires, nil
}

// RenewBackupHold extends only the caller's own unexpired hold using DB time.
func (s *Store) RenewBackupHold(
	ctx context.Context,
	holdID, owner string,
	ttl time.Duration,
) (time.Time, error) {
	if ttl <= 0 {
		ttl = 600 * time.Second
	}
	var expires time.Time
	err := s.db.QueryRowContext(ctx,
		`UPDATE backup_holds
		 SET expires_at = now() + make_interval(secs => $3), updated_at = now()
		 WHERE hold_id = $1 AND owner = $2 AND expires_at > now()
		 RETURNING expires_at`,
		holdID, owner, ttl.Seconds(),
	).Scan(&expires)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, ErrBackupHoldLost
	}
	return expires, err
}

// ReleaseBackupHold deletes only the caller's own hold row.
func (s *Store) ReleaseBackupHold(ctx context.Context, holdID, owner string) (bool, error) {
	result, err := s.db.ExecContext(ctx,
		`DELETE FROM backup_holds WHERE hold_id = $1 AND owner = $2`,
		holdID, owner,
	)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	return affected > 0, err
}

// CountActiveBackupHolds returns the number of unexpired holds (DB time).
func (s *Store) CountActiveBackupHolds(ctx context.Context) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM backup_holds WHERE expires_at > now()`,
	).Scan(&count)
	return count, err
}

// BackupHold describes one hold row for diagnostics/tests.
type BackupHold struct {
	HoldID    string    `json:"holdId"`
	Owner     string    `json:"owner"`
	Acquired  time.Time `json:"acquiredAt"`
	ExpiresAt time.Time `json:"expiresAt"`
}

func (s *Store) ListBackupHolds(ctx context.Context) ([]BackupHold, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT hold_id, owner, acquired_at, expires_at
		 FROM backup_holds ORDER BY hold_id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	items := []BackupHold{}
	for rows.Next() {
		var item BackupHold
		if err := rows.Scan(&item.HoldID, &item.Owner, &item.Acquired, &item.ExpiresAt); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// CleanupExpiredBackupHolds removes expired hold rows in a bounded batch.
func (s *Store) CleanupExpiredBackupHolds(ctx context.Context, limit int) (int64, error) {
	if limit <= 0 {
		limit = 1000
	}
	result, err := s.db.ExecContext(ctx,
		`DELETE FROM backup_holds
		 WHERE hold_id IN (
		   SELECT hold_id FROM backup_holds WHERE expires_at <= now()
		   ORDER BY expires_at LIMIT $1
		 )`, limit,
	)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// WithDeletionGateTx runs fn in a transaction holding the shared cleanup-gate
// advisory lock. backup-hold acquisition takes the exclusive variant and waits
// for these unlink-batch transactions to commit.
func (s *Store) WithDeletionGateTx(
	ctx context.Context,
	statementTimeout time.Duration,
	fn func(*sql.Tx) error,
) error {
	if statementTimeout <= 0 {
		statementTimeout = 30 * time.Second
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SET LOCAL lock_timeout = '5s'`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `SET LOCAL statement_timeout = '30s'`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`SELECT pg_advisory_xact_lock_shared($1)`, CleanupGateLockKey,
	); err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// AnyActiveHoldTx reports whether any unexpired backup hold exists. Callers
// invoke it inside the shared cleanup-gate transaction.
func AnyActiveHoldTx(ctx context.Context, tx *sql.Tx) (bool, error) {
	var exists bool
	err := tx.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM backup_holds WHERE expires_at > now())`,
	).Scan(&exists)
	return exists, err
}
