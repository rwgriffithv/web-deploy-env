package store

import (
	"context"
	"database/sql"
	"time"
)

// RateLimitResult is one shared fixed-window admission result computed from
// PostgreSQL time. Rejections update no row.
type RateLimitResult struct {
	Allowed           bool
	RetryAfterSeconds int
	ResetAt           time.Time
}

// HitRateLimit performs one saturating statement against rate_limits. The
// effective ceiling and window are read fresh from settings in the same
// statement so a lowered policy clamps the next request.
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
  INSERT INTO rate_limits (scope, key, window_start, window_end, count, updated_at)
  SELECT $1, $2, win_start, win_start + make_interval(secs => win), 1, now() FROM params
  ON CONFLICT (scope, key) DO UPDATE SET
    window_start = EXCLUDED.window_start,
    window_end = EXCLUDED.window_end,
    count = CASE
      WHEN rate_limits.window_end <= EXCLUDED.window_start THEN 1
      ELSE rate_limits.count + 1
    END,
    updated_at = now()
  WHERE rate_limits.window_end <= EXCLUDED.window_start
     OR rate_limits.count < (SELECT lim FROM params)
  RETURNING window_end
), result AS (
  SELECT COALESCE(
           (SELECT window_end FROM attempt),
           (SELECT window_end FROM rate_limits WHERE scope = $1 AND key = $2)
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
		if err == sql.ErrNoRows {
			return RateLimitResult{}, err
		}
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
