package store

import (
	"context"
	"time"
)

// RateLimitResult is one fixed-window admission outcome. Timing comes from
// PostgreSQL time so replicas share one clock and one bucket table.
type RateLimitResult struct {
	Allowed           bool
	RetryAfterSeconds int
	ResetAt           time.Time
}

// HitRateLimit performs one saturating fixed-window limiter statement. The
// effective ceiling and window are read fresh from settings inside the query
// so a lowered policy clamps the next request without waiting for the local
// snapshot refresh. Rejected requests update no row.
func (s *Store) HitRateLimit(ctx context.Context, scope, key, limitSetting string, fallbackLimit, fallbackWindowSeconds int) (RateLimitResult, error) {
	if fallbackLimit < 1 {
		fallbackLimit = 1
	}
	if fallbackWindowSeconds < 1 {
		fallbackWindowSeconds = 1
	}
	const query = `
WITH cfg AS (
  SELECT
    GREATEST(1, COALESCE((SELECT NULLIF(btrim(value), '')::int FROM settings WHERE key = $3), $5)) AS lim,
    GREATEST(1, COALESCE((SELECT NULLIF(btrim(value), '')::int FROM settings WHERE key = 'rate_limit_window_seconds'), $6)) AS win
), params AS (
  SELECT clock_timestamp() AS now_ts, cfg.lim, cfg.win,
         to_timestamp(floor(extract(epoch FROM clock_timestamp()) / cfg.win::double precision) * cfg.win::double precision) AS win_start
  FROM cfg
), attempt AS (
  INSERT INTO rate_limit_buckets (scope, bucket_key, window_start, window_end, count)
  SELECT $1, $2, win_start, win_start + make_interval(secs => win), 1 FROM params
  ON CONFLICT (scope, bucket_key) DO UPDATE SET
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
           (SELECT window_end FROM rate_limit_buckets WHERE scope = $1 AND bucket_key = $2)
         ) AS reset_at,
         (SELECT now_ts FROM params) AS now_ts
)
SELECT EXISTS(SELECT 1 FROM attempt) AS admitted,
       reset_at,
       GREATEST(1, COALESCE(CEIL(EXTRACT(EPOCH FROM (reset_at - now_ts))), 1)::int) AS retry_after
FROM result`
	var result RateLimitResult
	if err := s.db.QueryRowContext(ctx, query, scope, key, limitSetting, "", fallbackLimit, fallbackWindowSeconds).
		Scan(&result.Allowed, &result.ResetAt, &result.RetryAfterSeconds); err != nil {
		return RateLimitResult{}, err
	}
	if result.Allowed {
		result.RetryAfterSeconds = 0
	}
	if result.RetryAfterSeconds < 1 && !result.Allowed {
		result.RetryAfterSeconds = 1
	}
	return result, nil
}

// DeleteExpiredRateLimitBucketsBatch removes one bounded batch of limiter rows
// older than a 60 s grace using database time.
func (s *Store) DeleteExpiredRateLimitBucketsBatch(ctx context.Context, limit int) (int64, error) {
	if limit <= 0 {
		limit = 1000
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM rate_limit_buckets WHERE ctid IN (
		SELECT ctid FROM rate_limit_buckets
		WHERE window_end < now() - interval '60 seconds'
		ORDER BY window_end LIMIT $1
	)`, limit)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
