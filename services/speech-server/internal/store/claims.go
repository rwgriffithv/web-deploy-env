package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// ErrLeaseLost reports a heartbeat/release/session write that failed its
// owner + claim_token CAS guard.
var ErrLeaseLost = errors.New("capability claim lease lost")

// ClaimRequest is one DB-only admission transaction request. GlobalMax and
// SubjectMax are enforced in the same transaction as the JTI claims.
type ClaimRequest struct {
	JTIs       []string
	Subject    string
	Owner      string
	ClaimToken string
	SessionKey string
	GlobalMax  int
	SubjectMax int
	LeaseTTL   time.Duration
}

// ClaimSessionResult reports admission outcome. Exactly one of InUse,
// SessionLimit, or success is set.
type ClaimSessionResult struct {
	InUse          bool
	ConflictJTI    string
	RemainingLease time.Duration
	SessionLimit   bool
	LimitScope     string
	LimitValue     int
	LeaseExpiresAt time.Time
}

// ClaimSession atomically enforces the global session cap, per-subject cap,
// and unique-JTI claims in one transaction following the documented global
// row-lock order: global cap row -> subject cap row -> capability claims sorted
// by jti. Expired claims are reclaimed under the row lock. On rejection no
// claims or cap state are written.
func (s *Store) ClaimSession(ctx context.Context, req ClaimRequest) (ClaimSessionResult, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return ClaimSessionResult{}, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if err := applyRowTimeouts(ctx, tx); err != nil {
		return ClaimSessionResult{}, err
	}
	// 1. Global session cap row.
	if _, err := tx.Exec(ctx, `INSERT INTO session_cap_global (id) VALUES (1) ON CONFLICT (id) DO NOTHING`); err != nil {
		return ClaimSessionResult{}, err
	}
	var globalID int16
	if err := tx.QueryRow(ctx, `SELECT id FROM session_cap_global WHERE id = 1 FOR UPDATE`).Scan(&globalID); err != nil {
		return ClaimSessionResult{}, err
	}
	// 2. Subject cap row.
	if _, err := tx.Exec(ctx, `INSERT INTO session_cap_subjects (subject) VALUES ($1) ON CONFLICT (subject) DO NOTHING`, req.Subject); err != nil {
		return ClaimSessionResult{}, err
	}
	var lockedSubject string
	if err := tx.QueryRow(ctx, `SELECT subject FROM session_cap_subjects WHERE subject = $1 FOR UPDATE`, req.Subject).Scan(&lockedSubject); err != nil {
		return ClaimSessionResult{}, err
	}
	// 3. Existing claim rows sorted by JTI.
	rows, err := tx.Query(ctx,
		`SELECT jti, lease_expires_at FROM capability_claims WHERE jti = ANY($1::text[]) ORDER BY jti FOR UPDATE`,
		req.JTIs,
	)
	if err != nil {
		return ClaimSessionResult{}, err
	}
	type existingClaim struct {
		lease time.Time
	}
	existing := make(map[string]existingClaim, len(req.JTIs))
	for rows.Next() {
		var jti string
		var lease time.Time
		if err := rows.Scan(&jti, &lease); err != nil {
			rows.Close()
			return ClaimSessionResult{}, err
		}
		existing[jti] = existingClaim{lease: lease}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return ClaimSessionResult{}, err
	}
	var dbNow time.Time
	if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&dbNow); err != nil {
		return ClaimSessionResult{}, err
	}
	// Conflicts: any live existing claim wins over expired rows.
	var (
		conflictJTI  string
		minRemaining time.Duration
	)
	for _, jti := range req.JTIs {
		claim, ok := existing[jti]
		if !ok || !claim.lease.After(dbNow) {
			continue
		}
		if conflictJTI == "" {
			conflictJTI = jti
		}
		remaining := claim.lease.Sub(dbNow)
		if minRemaining == 0 || remaining < minRemaining {
			minRemaining = remaining
		}
	}
	if conflictJTI != "" {
		if minRemaining < time.Second {
			minRemaining = time.Second
		}
		return ClaimSessionResult{
			InUse:          true,
			ConflictJTI:    conflictJTI,
			RemainingLease: minRemaining,
		}, nil
	}
	// Reclaim expired matching claims while still under their row locks.
	if _, err := tx.Exec(ctx,
		`DELETE FROM capability_claims WHERE jti = ANY($1::text[]) AND lease_expires_at <= clock_timestamp()`,
		req.JTIs,
	); err != nil {
		return ClaimSessionResult{}, err
	}
	// Enforce global then subject caps against live sessions.
	var globalCount int
	if err := tx.QueryRow(ctx,
		`SELECT count(DISTINCT session_key) FROM capability_claims WHERE lease_expires_at > clock_timestamp()`,
	).Scan(&globalCount); err != nil {
		return ClaimSessionResult{}, err
	}
	if globalCount >= req.GlobalMax {
		return ClaimSessionResult{SessionLimit: true, LimitScope: "global", LimitValue: req.GlobalMax}, nil
	}
	var subjectCount int
	if err := tx.QueryRow(ctx,
		`SELECT count(DISTINCT session_key) FROM capability_claims
		  WHERE subject = $1 AND lease_expires_at > clock_timestamp()`,
		req.Subject,
	).Scan(&subjectCount); err != nil {
		return ClaimSessionResult{}, err
	}
	if subjectCount >= req.SubjectMax {
		return ClaimSessionResult{SessionLimit: true, LimitScope: "subject", LimitValue: req.SubjectMax}, nil
	}
	// Insert claims in JTI order with one shared DB-time lease.
	insertRows, err := tx.Query(ctx, `
WITH lease AS (
  SELECT clock_timestamp() + make_interval(secs => $6::double precision) AS expires_at
)
INSERT INTO capability_claims
  (jti, subject, session_key, owner, claim_token, lease_expires_at, created_at, updated_at)
SELECT t.jti, $2, $3, $4, $5, lease.expires_at, clock_timestamp(), clock_timestamp()
FROM unnest($1::text[]) AS t(jti), lease
ORDER BY t.jti
RETURNING lease_expires_at`,
		req.JTIs, req.Subject, req.SessionKey, req.Owner, req.ClaimToken, req.LeaseTTL.Seconds(),
	)
	if err != nil {
		return ClaimSessionResult{}, err
	}
	var leaseExpires time.Time
	for insertRows.Next() {
		if err := insertRows.Scan(&leaseExpires); err != nil {
			insertRows.Close()
			return ClaimSessionResult{}, err
		}
	}
	insertRows.Close()
	if err := insertRows.Err(); err != nil {
		return ClaimSessionResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ClaimSessionResult{}, err
	}
	return ClaimSessionResult{LeaseExpiresAt: leaseExpires}, nil
}

// HeartbeatClaim renews every JTI claim with a CAS-guarded update
// (WHERE jti = $1 AND owner = $2 AND claim_token = $3). If any row is missing
// or owned by another token, the transaction rolls back and returns
// ErrLeaseLost. The heartbeat transaction is bounded to two seconds.
func (s *Store) HeartbeatClaim(
	ctx context.Context,
	jtis []string,
	owner, claimToken string,
	leaseTTL time.Duration,
) (time.Time, error) {
	hbCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	tx, err := s.pool.BeginTx(hbCtx, pgx.TxOptions{})
	if err != nil {
		return time.Time{}, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(hbCtx, "SET LOCAL lock_timeout = '2s'"); err != nil {
		return time.Time{}, err
	}
	if _, err := tx.Exec(hbCtx, "SET LOCAL statement_timeout = '2s'"); err != nil {
		return time.Time{}, err
	}
	var minLease time.Time
	for _, jti := range jtis {
		var expires time.Time
		err := tx.QueryRow(hbCtx,
			`UPDATE capability_claims
			    SET lease_expires_at = clock_timestamp() + make_interval(secs => $4::double precision),
			        updated_at = clock_timestamp()
			  WHERE jti = $1 AND owner = $2 AND claim_token = $3
			  RETURNING lease_expires_at`,
			jti, owner, claimToken, leaseTTL.Seconds(),
		).Scan(&expires)
		if errors.Is(err, pgx.ErrNoRows) {
			return time.Time{}, ErrLeaseLost
		}
		if err != nil {
			return time.Time{}, err
		}
		if minLease.IsZero() || expires.Before(minLease) {
			minLease = expires
		}
	}
	if err := tx.Commit(hbCtx); err != nil {
		return time.Time{}, err
	}
	return minLease, nil
}

// ReleaseClaim deletes every JTI claim with the owner + claim_token CAS guard.
// It is safe to call on graceful close/drain and is idempotent when the lease
// was already lost or reclaimed.
func (s *Store) ReleaseClaim(ctx context.Context, jtis []string, owner, claimToken string) (int64, error) {
	relCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	tx, err := s.pool.BeginTx(relCtx, pgx.TxOptions{})
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(relCtx, "SET LOCAL lock_timeout = '2s'"); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(relCtx, "SET LOCAL statement_timeout = '2s'"); err != nil {
		return 0, err
	}
	var deleted int64
	for _, jti := range jtis {
		tag, err := tx.Exec(relCtx,
			`DELETE FROM capability_claims WHERE jti = $1 AND owner = $2 AND claim_token = $3`,
			jti, owner, claimToken,
		)
		if err != nil {
			return 0, err
		}
		deleted += tag.RowsAffected()
	}
	if err := tx.Commit(relCtx); err != nil {
		return 0, err
	}
	return deleted, nil
}

// ActiveClaim reports whether jti has an unexpired claim using DB time.
func (s *Store) ActiveClaim(ctx context.Context, jti string) (bool, error) {
	var active bool
	if err := s.pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM capability_claims WHERE jti = $1 AND lease_expires_at > clock_timestamp())`,
		jti,
	).Scan(&active); err != nil {
		return false, err
	}
	return active, nil
}

// ClaimStatus returns the stored owner/token/lease for tests and diagnostics.
func (s *Store) ClaimStatus(ctx context.Context, jti string) (owner, token string, lease time.Time, exists bool, err error) {
	err = s.pool.QueryRow(ctx,
		`SELECT owner, claim_token, lease_expires_at FROM capability_claims WHERE jti = $1`, jti,
	).Scan(&owner, &token, &lease)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", time.Time{}, false, nil
	}
	if err != nil {
		return "", "", time.Time{}, false, err
	}
	return owner, token, lease, true, nil
}

// ActiveSessionCounts returns live distinct-session counts (total, per
// subject) using DB time for tests and stats.
func (s *Store) ActiveSessionCounts(ctx context.Context, subject string) (int, int, error) {
	var total, perSubject int
	if err := s.pool.QueryRow(ctx,
		`SELECT count(DISTINCT session_key) FROM capability_claims WHERE lease_expires_at > clock_timestamp()`,
	).Scan(&total); err != nil {
		return 0, 0, err
	}
	if err := s.pool.QueryRow(ctx,
		`SELECT count(DISTINCT session_key) FROM capability_claims
		  WHERE subject = $1 AND lease_expires_at > clock_timestamp()`, subject,
	).Scan(&perSubject); err != nil {
		return 0, 0, err
	}
	return total, perSubject, nil
}
