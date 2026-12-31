package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"time"
)

// ErrMissingDeletionPlanner guards purge paths that would otherwise delete
// metadata without recording the corresponding file deletion.
var ErrMissingDeletionPlanner = errors.New("deletion planner is not configured")

func newDeletionClaimToken() (string, error) {
	buffer := make([]byte, 16)
	if _, err := rand.Read(buffer); err != nil {
		return "", err
	}
	return hex.EncodeToString(buffer), nil
}

func (s *Store) enqueueFileDeletionTx(ctx context.Context, tx *sql.Tx, path, blobID, kind string) error {
	if path == "" {
		return nil
	}
	_, err := tx.ExecContext(ctx,
		`INSERT INTO file_deletions (path, blob_id, kind)
		 VALUES ($1, $2, $3)
		 ON CONFLICT(path) DO NOTHING`,
		path, blobID, kind,
	)
	return err
}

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
		if derivative.Status != "ready" {
			continue
		}
		path := ""
		if derivative.PublishedPath != nil && *derivative.PublishedPath != "" {
			path = *derivative.PublishedPath
		} else {
			planned, planErr := s.planner.DerivativeRelPath(blob.ID, derivative.Variant, derivative.Format)
			if planErr != nil {
				return fmt.Errorf("plan derivative path: %w", planErr)
			}
			path = planned
		}
		if err := s.enqueueFileDeletionTx(ctx, tx, path, blob.ID, "derivative"); err != nil {
			return err
		}
	}
	return nil
}

var fileDeletionColumns = `path, blob_id, kind, ` + tsCol("created_at") + `, attempts, ` +
	tsCol("next_attempt_at") + `, last_error, claim_token, claim_owner, ` + tsNullCol("lease_expires_at")

func scanFileDeletion(row rowScanner) (*FileDeletion, error) {
	var (
		item       FileDeletion
		lastError  sql.NullString
		claimToken sql.NullString
		claimOwner sql.NullString
		lease      sql.NullString
	)
	if err := row.Scan(
		&item.Path, &item.BlobID, &item.Kind, &item.CreatedAt, &item.Attempts,
		&item.NextAttemptAt, &lastError, &claimToken, &claimOwner, &lease,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	item.LastError = stringPtrFromNull(lastError)
	item.ClaimToken = stringPtrFromNull(claimToken)
	item.ClaimOwner = stringPtrFromNull(claimOwner)
	item.LeaseExpires = stringPtrFromNull(lease)
	return &item, nil
}

// ListDueFileDeletions returns a bounded batch of unlink intents whose
// backoff elapsed and whose DB-time 30 s cleanup grace has passed.
func (s *Store) ListDueFileDeletions(ctx context.Context, limit int) ([]FileDeletion, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+fileDeletionColumns+`
		 FROM file_deletions
		 WHERE next_attempt_at <= now()
		   AND created_at <= now() - interval '30 seconds'
		   AND (claim_token IS NULL OR lease_expires_at <= now())
		 ORDER BY next_attempt_at ASC, path ASC
		 LIMIT $1`,
		limit,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	items := []FileDeletion{}
	for rows.Next() {
		item, err := scanFileDeletion(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, *item)
	}
	return items, rows.Err()
}

// ClaimFileDeletions claims a bounded due batch with SKIP LOCKED and durable
// claim tokens/leases. Each item gets a unique claim token.
func (s *Store) ClaimFileDeletions(ctx context.Context, owner string, limit int, ttl time.Duration) ([]FileDeletion, error) {
	if limit <= 0 {
		limit = 500
	}
	if ttl <= 0 {
		ttl = 60 * time.Second
	}
	items := []FileDeletion{}
	err := s.withTxTimeouts(ctx, 5*time.Second, 30*time.Second, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx,
			`SELECT `+fileDeletionColumns+`
			 FROM file_deletions
			 WHERE next_attempt_at <= now()
			   AND created_at <= now() - interval '30 seconds'
			   AND (claim_token IS NULL OR lease_expires_at <= now())
			 ORDER BY next_attempt_at ASC, path ASC
			 LIMIT $1
			 FOR UPDATE SKIP LOCKED`,
			limit,
		)
		if err != nil {
			return err
		}
		claimed := []FileDeletion{}
		for rows.Next() {
			item, err := scanFileDeletion(rows)
			if err != nil {
				_ = rows.Close()
				return err
			}
			claimed = append(claimed, *item)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for index := range claimed {
			token, tokenErr := newDeletionClaimToken()
			if tokenErr != nil {
				return tokenErr
			}
			if _, err := tx.ExecContext(ctx,
				`UPDATE file_deletions
				 SET claim_token = $2, claim_owner = $3,
				     lease_expires_at = now() + make_interval(secs => $4),
				     heartbeat_at = now()
				 WHERE path = $1`,
				claimed[index].Path, token, owner, ttl.Seconds(),
			); err != nil {
				return err
			}
			claimed[index].ClaimToken = &token
			claimed[index].ClaimOwner = &owner
		}
		items = claimed
		return nil
	})
	return items, err
}

// RenewFileDeletionClaim CAS-extends one deletion claim lease.
func (s *Store) RenewFileDeletionClaim(ctx context.Context, path, token, owner string, ttl time.Duration) (bool, error) {
	result, err := s.db.ExecContext(ctx,
		`UPDATE file_deletions
		 SET lease_expires_at = now() + make_interval(secs => $4),
		     heartbeat_at = now()
		 WHERE path = $1 AND claim_token = $2 AND claim_owner = $3
		   AND lease_expires_at > now()`,
		path, token, owner, ttl.Seconds(),
	)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	return affected > 0, err
}

// ReleaseFileDeletionClaim clears a claim without completing the row.
func (s *Store) ReleaseFileDeletionClaim(ctx context.Context, path, token string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE file_deletions
		 SET claim_token = NULL, claim_owner = NULL, lease_expires_at = NULL
		 WHERE path = $1 AND claim_token = $2`, path, token,
	)
	return err
}

// CompleteFileDeletion removes the outbox row after a successful unlink (or a
// deliberate cancellation because the blob was recreated).
func (s *Store) CompleteFileDeletion(ctx context.Context, path string) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM file_deletions WHERE path = $1", path)
	return err
}

// FailFileDeletion records a failed unlink, increments attempts, and schedules
// the retry using the supplied DB-time-relative backoff.
func (s *Store) FailFileDeletion(ctx context.Context, path, message string, nextAttempt time.Time) error {
	delay := time.Until(nextAttempt)
	if delay < time.Second {
		delay = time.Second
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE file_deletions
		 SET attempts = attempts + 1,
		     last_error = $2,
		     next_attempt_at = now() + make_interval(secs => $3),
		     claim_token = NULL, claim_owner = NULL, lease_expires_at = NULL
		 WHERE path = $1`,
		path, message, delay.Seconds(),
	)
	return err
}

// FailFileDeletionBackoff records failure and schedules retry using DB time.
func (s *Store) FailFileDeletionBackoff(ctx context.Context, path, token, message string, backoff time.Duration) error {
	if backoff < time.Second {
		backoff = time.Second
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE file_deletions
		 SET attempts = attempts + 1,
		     last_error = $3,
		     next_attempt_at = now() + make_interval(secs => $4),
		     claim_token = NULL, claim_owner = NULL, lease_expires_at = NULL
		 WHERE path = $1 AND ($2 = '' OR claim_token = $2)`,
		path, token, message, backoff.Seconds(),
	)
	return err
}

func (s *Store) CountFileDeletions(ctx context.Context) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM file_deletions").Scan(&count)
	return count, err
}
