package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// ErrMissingDeletionPlanner guards purge paths that would otherwise delete
// metadata without recording the corresponding file deletion.
var ErrMissingDeletionPlanner = errors.New("deletion planner is not configured")

func (s *Store) enqueueFileDeletionTx(ctx context.Context, tx *sql.Tx, path, blobID, kind string) error {
	if path == "" {
		return nil
	}
	_, err := tx.ExecContext(ctx,
		`INSERT INTO file_deletions (path, blob_id, kind)
		 VALUES (?, ?, ?)
		 ON CONFLICT(path) DO NOTHING`,
		path, blobID, kind,
	)
	return err
}

// enqueueFileDeletionsTx records every file belonging to a blob in the same
// transaction that removes its metadata. The worker re-checks the blob row
// before unlinking, so a re-ingested hash is never deleted.
func (s *Store) enqueueFileDeletionsTx(ctx context.Context, tx *sql.Tx, blob BlobRow, derivatives []DerivativeRow) error {
	if s.planner == nil {
		return ErrMissingDeletionPlanner
	}
	original, err := s.planner.OriginalRelPath(blob.ID, blob.Ext)
	if err != nil {
		return fmt.Errorf("plan original path: %w", err)
	}
	if err := s.enqueueFileDeletionTx(ctx, tx, original, blob.ID, "original"); err != nil {
		return err
	}
	for _, derivative := range derivatives {
		// Only ready rows own files. Pending/running/failed rows have no
		// durable output to enqueue.
		if derivative.Status != "ready" {
			continue
		}
		path, err := s.planner.DerivativeRelPath(blob.ID, derivative.Variant, derivative.Format)
		if err != nil {
			return fmt.Errorf("plan derivative path: %w", err)
		}
		if err := s.enqueueFileDeletionTx(ctx, tx, path, blob.ID, "derivative"); err != nil {
			return err
		}
	}
	return nil
}

// ListDueFileDeletions returns a bounded batch of unlink intents whose
// backoff has elapsed.
func (s *Store) ListDueFileDeletions(ctx context.Context, limit int) ([]FileDeletion, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT path, blob_id, kind, created_at, attempts, next_attempt_at, last_error
		 FROM file_deletions
		 WHERE next_attempt_at <= strftime('%Y-%m-%dT%H:%M:%fZ','now')
		 ORDER BY next_attempt_at ASC
		 LIMIT ?`,
		limit,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	items := []FileDeletion{}
	for rows.Next() {
		var item FileDeletion
		var lastError sql.NullString
		if err := rows.Scan(
			&item.Path, &item.BlobID, &item.Kind, &item.CreatedAt,
			&item.Attempts, &item.NextAttemptAt, &lastError,
		); err != nil {
			return nil, err
		}
		if lastError.Valid {
			value := lastError.String
			item.LastError = &value
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// CompleteFileDeletion removes the outbox row after a successful unlink (or a
// deliberate cancellation because the blob was recreated).
func (s *Store) CompleteFileDeletion(ctx context.Context, path string) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM file_deletions WHERE path = ?", path)
	return err
}

// FailFileDeletion records a failed unlink, increments attempts, and schedules
// the retry.
func (s *Store) FailFileDeletion(ctx context.Context, path, message string, nextAttempt time.Time) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE file_deletions
		 SET attempts = attempts + 1,
		     last_error = ?,
		     next_attempt_at = ?
		 WHERE path = ?`,
		message, nextAttempt.UTC().Format("2006-01-02T15:04:05.000Z"), path,
	)
	return err
}

func (s *Store) CountFileDeletions(ctx context.Context) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM file_deletions").Scan(&count)
	return count, err
}
