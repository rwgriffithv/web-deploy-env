package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// ErrPendingPublicationConflict reports a still-live publication intent for the
// same target path owned by another operation.
var ErrPendingPublicationConflict = errors.New("pending publication conflict")

// PendingPublication is one durable target-path reservation.
type PendingPublication struct {
	Path            string
	OwnerLeaseToken string
	Operation       string
	ExpiresAt       string
	CreatedAt       string
}

// CreatePendingPublication records a target path reservation before any rename
// to a durable path whose metadata row does not yet exist. Expired intents may
// be replaced; a live conflicting intent fails closed.
func (s *Store) CreatePendingPublication(
	ctx context.Context,
	path, ownerToken, operation string,
	ttl time.Duration,
) error {
	if path == "" || ownerToken == "" || operation == "" {
		return errors.New("pending publication path, token, and operation are required")
	}
	if ttl <= 0 {
		ttl = 60 * time.Second
	}
	var inserted bool
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx,
			`INSERT INTO pending_publications
			   (path, owner_lease_token, operation, expires_at, created_at)
			 VALUES ($1, $2, $3, clock_timestamp() + make_interval(secs => $4), clock_timestamp())
			 ON CONFLICT (path) DO UPDATE SET
			   owner_lease_token = excluded.owner_lease_token,
			   operation = excluded.operation,
			   expires_at = excluded.expires_at,
			   created_at = clock_timestamp()
			 WHERE pending_publications.expires_at <= clock_timestamp()
			 RETURNING 1`,
			path, ownerToken, operation, ttl.Seconds(),
		).Scan(&inserted)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrPendingPublicationConflict
		}
		return err
	})
	if err != nil {
		return err
	}
	if !inserted {
		return ErrPendingPublicationConflict
	}
	return nil
}

// RenewPendingPublication extends only the caller's own live intent.
func (s *Store) RenewPendingPublication(
	ctx context.Context,
	path, ownerToken, operation string,
	ttl time.Duration,
) (bool, error) {
	if ttl <= 0 {
		ttl = 60 * time.Second
	}
	result, err := s.db.ExecContext(ctx,
		`UPDATE pending_publications
		 SET expires_at = clock_timestamp() + make_interval(secs => $4)
		 WHERE path = $1 AND owner_lease_token = $2 AND operation = $3
		   AND expires_at > clock_timestamp()`,
		path, ownerToken, operation, ttl.Seconds(),
	)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	return affected > 0, err
}

// ConsumePendingPublicationTx requires a live owned intent and deletes it in
// the same metadata transaction. A stale owner after expiry fails closed.
func ConsumePendingPublicationTx(
	ctx context.Context,
	tx *sql.Tx,
	path, ownerToken, operation string,
) error {
	result, err := tx.ExecContext(ctx,
		`DELETE FROM pending_publications
		 WHERE path = $1 AND owner_lease_token = $2 AND operation = $3
		   AND expires_at > clock_timestamp()`,
		path, ownerToken, operation,
	)
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected != 1 {
		return ErrPendingPublicationConflict
	}
	return nil
}

// DiscardPendingPublication deletes the caller's own intent row without
// requiring it to be live. It is used only to clean up publication rollback.
func (s *Store) DiscardPendingPublication(
	ctx context.Context,
	path, ownerToken, operation string,
) error {
	_, err := s.db.ExecContext(ctx,
		`DELETE FROM pending_publications
		 WHERE path = $1 AND owner_lease_token = $2 AND operation = $3`,
		path, ownerToken, operation,
	)
	return err
}

// ListPendingPublications returns rows for diagnostics and GC protection.
func (s *Store) ListPendingPublications(ctx context.Context) ([]PendingPublication, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT path, owner_lease_token, operation, `+tsCol("expires_at")+`, `+tsCol("created_at")+`
		 FROM pending_publications ORDER BY path`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	items := []PendingPublication{}
	for rows.Next() {
		var item PendingPublication
		if err := rows.Scan(&item.Path, &item.OwnerLeaseToken, &item.Operation,
			&item.ExpiresAt, &item.CreatedAt); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// ListProtectedPublicationPaths returns every path whose intent is still live
// or within the fixed 60 s expiry grace. These paths must not be GC-deleted.
func (s *Store) ListProtectedPublicationPaths(ctx context.Context, grace time.Duration) (map[string]bool, error) {
	if grace <= 0 {
		grace = 60 * time.Second
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT path FROM pending_publications
		 WHERE expires_at + make_interval(secs => $1) > clock_timestamp()`,
		grace.Seconds(),
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]bool{}
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			return nil, err
		}
		out[path] = true
	}
	return out, rows.Err()
}

// CleanupExpiredPendingPublications removes rows past expiry plus grace in a
// bounded batch; orphan file cleanup separately applies the same grace.
func (s *Store) CleanupExpiredPendingPublications(ctx context.Context, grace time.Duration, limit int) (int64, error) {
	if grace <= 0 {
		grace = 60 * time.Second
	}
	if limit <= 0 {
		limit = 1000
	}
	result, err := s.db.ExecContext(ctx,
		`DELETE FROM pending_publications
		 WHERE path IN (
		   SELECT path FROM pending_publications
		   WHERE expires_at + make_interval(secs => $1) <= clock_timestamp()
		   ORDER BY expires_at LIMIT $2
		 )`, grace.Seconds(), limit,
	)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}
