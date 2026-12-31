package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// RateLimitResult is the outcome of one fixed-window admission attempt. All
// timing (window reset and Retry-After) is computed from PostgreSQL time.
type RateLimitResult struct {
	Allowed    bool
	ResetAt    time.Time
	RetryAfter int
}

// HitRateLimit performs one atomic INSERT ... ON CONFLICT limiter statement.
// The window end and admission use PostgreSQL now(); the effective ceiling is
// clamped by a live settings row read in the same statement (never above
// fallbackLimit) so a lowered policy clamps the next request despite a pinned
// settings snapshot. Already-over-limit requests perform no row update.
func (s *Store) HitRateLimit(ctx context.Context, key, limitSetting string, fallbackLimit, fallbackWindowSeconds int) (RateLimitResult, error) {
	if fallbackLimit < 1 {
		fallbackLimit = 1
	}
	if fallbackWindowSeconds < 1 {
		fallbackWindowSeconds = 1
	}
	query := `
WITH hit AS (
  INSERT INTO rate_limit_buckets (key, count, window_end, updated_at)
  VALUES (
    $1, 1,
    now() + make_interval(secs => GREATEST(1, COALESCE(
      (SELECT value::int FROM settings WHERE key = 'rate_limit_window_seconds'),
      $4::int))),
    now()
  )
  ON CONFLICT (key) DO UPDATE SET
    count = CASE
      WHEN rate_limit_buckets.window_end <= now() THEN 1
      ELSE rate_limit_buckets.count + 1
    END,
    window_end = CASE
      WHEN rate_limit_buckets.window_end <= now() THEN
        now() + make_interval(secs => GREATEST(1, COALESCE(
          (SELECT value::int FROM settings WHERE key = 'rate_limit_window_seconds'),
          $4::int)))
      ELSE rate_limit_buckets.window_end
    END,
    updated_at = now()
  WHERE rate_limit_buckets.window_end <= now()
     OR rate_limit_buckets.count < GREATEST(1, LEAST(
          $3::int,
          COALESCE((SELECT value::int FROM settings WHERE key = $2), $3::int)))
  RETURNING count, window_end
)
SELECT
  (h.count IS NOT NULL) AS allowed,
  COALESCE(
    h.window_end,
    b.window_end,
    now() + make_interval(secs => GREATEST(1, COALESCE(
      (SELECT value::int FROM settings WHERE key = 'rate_limit_window_seconds'),
      $4::int)))
  ) AS window_end,
  GREATEST(1, CEIL(EXTRACT(EPOCH FROM (
    COALESCE(
      h.window_end,
      b.window_end,
      now() + make_interval(secs => GREATEST(1, COALESCE(
        (SELECT value::int FROM settings WHERE key = 'rate_limit_window_seconds'),
        $4::int)))
    ) - now()
  ))))::int AS retry_after
FROM (SELECT 1) AS one
LEFT JOIN hit h ON TRUE
LEFT JOIN rate_limit_buckets b ON b.key = $1 AND h.count IS NULL`
	var (
		result RateLimitResult
		window time.Time
		retry  int
	)
	err := s.db.QueryRowContext(ctx, query, key, limitSetting, fallbackLimit, fallbackWindowSeconds).
		Scan(&result.Allowed, &window, &retry)
	if errors.Is(err, sql.ErrNoRows) {
		return RateLimitResult{}, errors.New("rate limit statement returned no row")
	}
	if err != nil {
		return RateLimitResult{}, err
	}
	result.ResetAt = window
	result.RetryAfter = retry
	if result.RetryAfter < 1 {
		result.RetryAfter = 1
	}
	return result, nil
}

// ResetRateLimit deletes a limiter row, for example after a successful login
// proves the caller and clears its failed-attempt window.
func (s *Store) ResetRateLimit(ctx context.Context, key string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM rate_limit_buckets WHERE key = $1`, key)
	return err
}

// DeleteExpiredRateLimitBucketsBatch deletes up to limit limiter rows past
// window_end + 60 second grace using database time.
func (s *Store) DeleteExpiredRateLimitBucketsBatch(ctx context.Context, limit int) (int64, error) {
	result, err := s.db.ExecContext(ctx,
		`DELETE FROM rate_limit_buckets WHERE key IN (
		   SELECT key FROM rate_limit_buckets
		   WHERE window_end < now() - interval '60 seconds'
		   ORDER BY key LIMIT $1
		 )`, limit)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}
