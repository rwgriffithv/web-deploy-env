package store

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	defaultSynthesisSubjectRateLimit = 30
	defaultSynthesisMaxRequests      = 100
	synthesisRateWindowSeconds       = 60
	limiterRetentionGraceSeconds     = 60
)

// HitRequest describes one atomic fixed-window limiter hit. The limit and
// window are read fresh from the settings table inside the same statement so a
// lowered ceiling clamps the next request even before the local snapshot
// updates.
type HitRequest struct {
	Scope                string
	Key                  string
	LimitSettingKey      string
	WindowSettingKey     string
	DefaultLimit         int
	DefaultWindowSeconds int
}

// HitResult is the protection outcome. RetryAfterSeconds is computed from
// PostgreSQL time and the DB-stored window end; zero when admitted.
type HitResult struct {
	Allowed           bool
	RetryAfterSeconds int
	ResetAt           time.Time
}

// HitLimit performs one atomic saturating fixed-window hit. Requests already
// over the limit perform no row update and receive the DB-computed reset
// delay.
func (s *Store) HitLimit(ctx context.Context, req HitRequest) (HitResult, error) {
	if req.DefaultLimit < 1 {
		req.DefaultLimit = 1
	}
	if req.DefaultWindowSeconds < 1 {
		req.DefaultWindowSeconds = 1
	}
	const query = `
WITH cfg AS (
  SELECT
    GREATEST(1, COALESCE((SELECT NULLIF(btrim(value), '')::int FROM settings WHERE key = $3), $5)) AS lim,
    GREATEST(1, COALESCE((SELECT NULLIF(btrim(value), '')::int FROM settings WHERE key = $4), $6)) AS win
), params AS (
  SELECT clock_timestamp() AS now_ts,
         cfg.lim,
         cfg.win,
         to_timestamp(floor(extract(epoch FROM clock_timestamp()) / cfg.win::double precision) * cfg.win::double precision) AS win_start
  FROM cfg
), attempt AS (
  INSERT INTO rate_limit_buckets (scope, key, window_start, window_end, count)
  SELECT $1, $2, win_start, win_start + make_interval(secs => win), 1
  FROM params
  ON CONFLICT (scope, key) DO UPDATE SET
    window_start = EXCLUDED.window_start,
    window_end = EXCLUDED.window_end,
    count = CASE
      WHEN rate_limit_buckets.window_end <= EXCLUDED.window_start THEN 1
      ELSE rate_limit_buckets.count + 1
    END
  WHERE rate_limit_buckets.window_end <= EXCLUDED.window_start
     OR rate_limit_buckets.count < (SELECT lim FROM params)
  RETURNING window_end
), result AS (
  SELECT COALESCE(
           (SELECT window_end FROM attempt),
           (SELECT window_end FROM rate_limit_buckets WHERE scope = $1 AND key = $2)
         ) AS reset_at,
         (SELECT now_ts FROM params) AS now_ts
)
SELECT EXISTS(SELECT 1 FROM attempt) AS admitted,
       reset_at,
       GREATEST(1, COALESCE(CEIL(EXTRACT(EPOCH FROM (reset_at - now_ts))), 1)::int) AS retry_after
FROM result`
	var admitted bool
	var resetAt time.Time
	var retryAfter int
	if err := s.pool.QueryRow(ctx, query,
		req.Scope, req.Key, req.LimitSettingKey, req.WindowSettingKey,
		req.DefaultLimit, req.DefaultWindowSeconds,
	).Scan(&admitted, &resetAt, &retryAfter); err != nil {
		return HitResult{}, err
	}
	if admitted {
		retryAfter = 0
	}
	return HitResult{Allowed: admitted, RetryAfterSeconds: retryAfter, ResetAt: resetAt}, nil
}

// ChargeResult reports the synthesis admission result.
type ChargeResult struct {
	Code              string
	RetryAfterSeconds int
}

// ChargeSynthesis atomically checks per-subject fixed-window synthesis rate
// and per-JTI terminal request budget in one transaction. Rejections check
// both conditions without writing either row: rate rejection consumes no
// budget and budget rejection consumes no subject rate. Effective limits are
// read fresh from settings inside the transaction.
func (s *Store) ChargeSynthesis(
	ctx context.Context,
	jti, subject string,
	claimMaxRequests int,
	expiresAt time.Time,
) (ChargeResult, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return ChargeResult{}, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if err := applyRowTimeouts(ctx, tx); err != nil {
		return ChargeResult{}, err
	}
	subjectLimit, err := readSettingIntTx(ctx, tx, "tts_requests_per_minute_per_subject", defaultSynthesisSubjectRateLimit)
	if err != nil {
		return ChargeResult{}, err
	}
	liveMax, err := readSettingIntTx(ctx, tx, "tts_max_requests", defaultSynthesisMaxRequests)
	if err != nil {
		return ChargeResult{}, err
	}
	effectiveMax := claimMaxRequests
	if liveMax < effectiveMax {
		effectiveMax = liveMax
	}
	if subjectLimit < 1 {
		subjectLimit = 1
	}
	if effectiveMax < 0 {
		effectiveMax = 0
	}

	// Lock existing limiter rows in the documented (scope, key) order.
	rows, err := tx.Query(ctx,
		`SELECT scope, window_end, count FROM rate_limit_buckets
		  WHERE (scope = 'tts_jti' AND key = $1) OR (scope = 'tts_subject' AND key = $2)
		  ORDER BY scope, key FOR UPDATE`,
		jti, subject,
	)
	if err != nil {
		return ChargeResult{}, err
	}
	var subjectRow, budgetRow *bucketRow
	for rows.Next() {
		var r bucketRow
		if err := rows.Scan(&r.scope, &r.windowEnd, &r.count); err != nil {
			rows.Close()
			return ChargeResult{}, err
		}
		copy := r
		if r.scope == "tts_subject" {
			subjectRow = &copy
		} else {
			budgetRow = &copy
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return ChargeResult{}, err
	}

	var dbNow time.Time
	if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&dbNow); err != nil {
		return ChargeResult{}, err
	}
	if !expiresAt.IsZero() && !expiresAt.After(dbNow) {
		return ChargeResult{Code: "expired"}, nil
	}
	if subjectRow != nil && subjectRow.windowEnd.After(dbNow) && subjectRow.count >= subjectLimit {
		return ChargeResult{
			Code:              "rate_limited",
			RetryAfterSeconds: ceilSeconds(subjectRow.windowEnd.Sub(dbNow)),
		}, nil
	}
	if budgetRow != nil && budgetRow.windowEnd.After(dbNow) && budgetRow.count >= effectiveMax {
		return ChargeResult{Code: "tts_request_limit"}, nil
	}

	if _, err := tx.Exec(ctx, `
INSERT INTO rate_limit_buckets (scope, key, window_start, window_end, count)
SELECT 'tts_subject', $1, ws, ws + make_interval(secs => $2), 1
FROM (SELECT to_timestamp(floor(extract(epoch FROM clock_timestamp()) / $2::double precision) * $2::double precision) AS ws) p
ON CONFLICT (scope, key) DO UPDATE SET
  window_start = EXCLUDED.window_start,
  window_end = EXCLUDED.window_end,
  count = CASE
    WHEN rate_limit_buckets.window_end <= EXCLUDED.window_start THEN 1
    ELSE rate_limit_buckets.count + 1
  END`,
		subject, synthesisRateWindowSeconds,
	); err != nil {
		return ChargeResult{}, err
	}
	var expiry any = expiresAt
	if expiresAt.IsZero() {
		expiry = "infinity"
	}
	if _, err := tx.Exec(ctx, `
INSERT INTO rate_limit_buckets (scope, key, window_start, window_end, count)
VALUES ('tts_jti', $1, clock_timestamp(), $2::timestamptz, 1)
ON CONFLICT (scope, key) DO UPDATE SET
  window_start = CASE
    WHEN rate_limit_buckets.window_end <= clock_timestamp() THEN EXCLUDED.window_start
    ELSE rate_limit_buckets.window_start
  END,
  window_end = EXCLUDED.window_end,
  count = CASE
    WHEN rate_limit_buckets.window_end <= clock_timestamp() THEN 1
    ELSE rate_limit_buckets.count + 1
  END`,
		jti, expiry,
	); err != nil {
		return ChargeResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ChargeResult{}, err
	}
	return ChargeResult{Code: ""}, nil
}

type bucketRow struct {
	scope     string
	windowEnd time.Time
	count     int
}

func readSettingIntTx(ctx context.Context, tx pgx.Tx, key string, fallback int) (int, error) {
	var raw string
	err := tx.QueryRow(ctx, `SELECT value FROM settings WHERE key = $1`, key).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return fallback, nil
	}
	if err != nil {
		return 0, err
	}
	value, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return 0, err
	}
	return value, nil
}

func ceilSeconds(d time.Duration) int {
	seconds := int((d + time.Second - 1) / time.Second)
	if seconds < 1 {
		return 1
	}
	return seconds
}

// CleanupRateLimitBatch deletes at most one bounded batch of expired limiter
// rows older than window_end + 60s grace.
func (s *Store) CleanupRateLimitBatch(ctx context.Context) (int64, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, "SET LOCAL lock_timeout = '5s'"); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, "SET LOCAL statement_timeout = '30s'"); err != nil {
		return 0, err
	}
	tag, err := tx.Exec(ctx, `
DELETE FROM rate_limit_buckets
WHERE ctid IN (
  SELECT ctid FROM rate_limit_buckets
  WHERE window_end < clock_timestamp() - make_interval(secs => $1)
  ORDER BY window_end
  LIMIT $2
)`, limiterRetentionGraceSeconds, cleanupBatchSize)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// CleanupExpiredClaimsBatch deletes at most one bounded batch of expired
// capability claims.
func (s *Store) CleanupExpiredClaimsBatch(ctx context.Context) (int64, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, "SET LOCAL lock_timeout = '5s'"); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, "SET LOCAL statement_timeout = '30s'"); err != nil {
		return 0, err
	}
	tag, err := tx.Exec(ctx, `
DELETE FROM capability_claims
WHERE ctid IN (
  SELECT ctid FROM capability_claims
  WHERE lease_expires_at <= clock_timestamp()
  ORDER BY lease_expires_at
  LIMIT $1
)`, cleanupBatchSize)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// RunLeaderCleanupOnce attempts the immediate GC leader advisory lock on a
// maintenance reserve connection. Only the leader runs one bounded cleanup
// pass of limiter rows and expired claims.
func (s *Store) RunLeaderCleanupOnce(ctx context.Context) (bool, error) {
	var removed int64
	acquired, err := s.reserve.WithTrySessionLock(ctx, LockClassMaintenance, LockKeyGCLeader,
		func(lockCtx context.Context, _ *pgx.Conn) error {
			limits, err := s.CleanupRateLimitBatch(lockCtx)
			if err != nil {
				return err
			}
			claims, err := s.CleanupExpiredClaimsBatch(lockCtx)
			if err != nil {
				return err
			}
			removed = limits + claims
			return nil
		})
	_ = removed
	return acquired, err
}
