package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"time"
)

// ErrMissingDeletionPath guards purge paths that would delete metadata without
// a DB-recorded durable path and deletion intent.
var ErrMissingDeletionPath = errors.New("deletion path is missing")

func newDeletionClaimToken() (string, error) {
	buffer := make([]byte, 16)
	if _, err := rand.Read(buffer); err != nil {
		return "", err
	}
	return hex.EncodeToString(buffer), nil
}

func (s *Store) enqueueFileDeletionTx(ctx context.Context, tx *sql.Tx, path, blobID, kind string) error {
	if path == "" {
		return ErrMissingDeletionPath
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
	if blob.OriginalPath == "" {
		return ErrMissingDeletionPath
	}
	if err := s.enqueueFileDeletionTx(ctx, tx, blob.OriginalPath, blob.ID, "original"); err != nil {
		return err
	}
	for _, derivative := range derivatives {
		if derivative.Status != "ready" {
			continue
		}
		if derivative.PublishedPath == nil || *derivative.PublishedPath == "" {
			return ErrMissingDeletionPath
		}
		if err := s.enqueueFileDeletionTx(ctx, tx, *derivative.PublishedPath, blob.ID, "derivative"); err != nil {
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
// backoff elapsed and whose DB-time initial cleanup grace passed.
func (s *Store) ListDueFileDeletions(ctx context.Context, limit int) ([]FileDeletion, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+fileDeletionColumns+`
		 FROM file_deletions
		 WHERE next_attempt_at <= clock_timestamp()
		   AND created_at <= clock_timestamp() - interval '30 seconds'
		   AND (claim_token IS NULL OR lease_expires_at <= clock_timestamp())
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
// claim tokens/leases using PostgreSQL time. Each item gets a unique token.
func (s *Store) ClaimFileDeletions(ctx context.Context, owner string, limit int, ttl time.Duration) ([]FileDeletion, error) {
	if limit <= 0 || limit > 100 {
		limit = 100
	}
	if ttl <= 0 {
		ttl = 60 * time.Second
	}
	items := []FileDeletion{}
	err := s.withTxTimeouts(ctx, 5*time.Second, 30*time.Second, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx,
			`SELECT `+fileDeletionColumns+`
			 FROM file_deletions
			 WHERE next_attempt_at <= clock_timestamp()
			   AND created_at <= clock_timestamp() - interval '30 seconds'
			   AND (claim_token IS NULL OR lease_expires_at <= clock_timestamp())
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
				     lease_expires_at = clock_timestamp() + make_interval(secs => $4),
				     heartbeat_at = clock_timestamp()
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
	if ttl <= 0 {
		ttl = 60 * time.Second
	}
	result, err := s.db.ExecContext(ctx,
		`UPDATE file_deletions
		 SET lease_expires_at = clock_timestamp() + make_interval(secs => $4),
		     heartbeat_at = clock_timestamp()
		 WHERE path = $1 AND claim_token = $2 AND claim_owner = $3
		   AND lease_expires_at > clock_timestamp()`,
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

// DeletionEligibility is the immediate pre-unlink recheck result.
type DeletionEligibility struct {
	TokenLive     bool
	ActiveHold    bool
	ReferenceLive bool
}

// CheckDeletionEligibility rechecks the claim token, active backup holds, and
// every metadata reference immediately before an unlink. It uses PostgreSQL
// time only.
func (s *Store) CheckDeletionEligibility(ctx context.Context, path, claimToken string) (DeletionEligibility, error) {
	var result DeletionEligibility
	if err := s.db.QueryRowContext(ctx,
		`SELECT EXISTS (
		   SELECT 1 FROM file_deletions
		   WHERE path = $1 AND claim_token = $2
		     AND lease_expires_at > clock_timestamp()
		 )`, path, claimToken,
	).Scan(&result.TokenLive); err != nil {
		return result, err
	}
	if err := s.db.QueryRowContext(ctx,
		`SELECT EXISTS (
		   SELECT 1 FROM backup_holds WHERE expires_at > clock_timestamp()
		 )`,
	).Scan(&result.ActiveHold); err != nil {
		return result, err
	}
	if err := s.db.QueryRowContext(ctx,
		`SELECT EXISTS (
		   SELECT 1 FROM blobs WHERE original_path = $1
		   UNION ALL
		   SELECT 1 FROM derivatives WHERE published_path = $1 OR staged_path = $1
		   UNION ALL
		   SELECT 1 FROM pending_publications
		     WHERE path = $1 AND expires_at + interval '60 seconds' > clock_timestamp()
		   UNION ALL
		   SELECT 1 FROM upload_chunks WHERE file_name = $1
		 )`, path,
	).Scan(&result.ReferenceLive); err != nil {
		return result, err
	}
	return result, nil
}

// CompleteFileDeletion token-fences deletion of the outbox row after unlink.
func (s *Store) CompleteFileDeletion(ctx context.Context, path, claimToken string) (bool, error) {
	result, err := s.db.ExecContext(ctx,
		`DELETE FROM file_deletions
		 WHERE path = $1 AND claim_token = $2 AND lease_expires_at > clock_timestamp()`,
		path, claimToken,
	)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	return affected > 0, err
}

// FailFileDeletionBackoff token-fences failure recording and schedules retry
// using PostgreSQL time. A stale holder's failure cannot overwrite a new claim.
func (s *Store) FailFileDeletionBackoff(ctx context.Context, path, token, message string, backoff time.Duration) (bool, error) {
	if backoff < time.Second {
		backoff = time.Second
	}
	result, err := s.db.ExecContext(ctx,
		`UPDATE file_deletions
		 SET attempts = attempts + 1, last_error = $3,
		     next_attempt_at = clock_timestamp() + make_interval(secs => $4),
		     claim_token = NULL, claim_owner = NULL, lease_expires_at = NULL
		 WHERE path = $1 AND claim_token = $2`,
		path, token, message, backoff.Seconds(),
	)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	return affected > 0, err
}

func (s *Store) CountFileDeletions(ctx context.Context) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM file_deletions").Scan(&count)
	return count, err
}

// ListFileDeletionPaths returns all durable paths currently queued for
// token-fenced deletion so orphan GC does not race the deletion worker.
func (s *Store) ListFileDeletionPaths(ctx context.Context) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT path FROM file_deletions`)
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
