package store

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"time"
)

// ReserveUploadBytes locks one principal's PostgreSQL token bucket, refills it
// from PostgreSQL time using the capacity/rate snapshotted on the row, and
// debits amount when enough tokens are available. Concurrent reservations are
// serialized by SELECT ... FOR UPDATE and can never make tokens negative or
// exceed capacity. When denied it returns the bounded Retry-After in seconds.
func (s *Store) ReserveUploadBytes(
	ctx context.Context,
	principal string,
	capacity float64,
	refillPerSecond float64,
	amount int64,
) (bool, int, error) {
	if amount <= 0 {
		return true, 0, nil
	}
	if capacity <= 0 {
		capacity = 1
	}
	if refillPerSecond <= 0 {
		refillPerSecond = 1
	}
	allowed := false
	retryAfter := 0
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO upload_byte_rates
			   (principal, tokens, capacity, refill_per_second, updated_at)
			 VALUES ($1, $2, $3, $4, clock_timestamp())
			 ON CONFLICT (principal) DO NOTHING`,
			principal, capacity, capacity, refillPerSecond,
		); err != nil {
			return err
		}
		var tokens, rowCapacity, rowRate float64
		var elapsed float64
		if err := tx.QueryRowContext(ctx,
			`SELECT tokens, capacity, refill_per_second,
			        GREATEST(0, EXTRACT(EPOCH FROM (clock_timestamp() - updated_at)))
			 FROM upload_byte_rates WHERE principal = $1 FOR UPDATE`, principal,
		).Scan(&tokens, &rowCapacity, &rowRate, &elapsed); err != nil {
			return err
		}
		refilled := tokens + elapsed*rowRate
		if refilled > rowCapacity {
			refilled = rowCapacity
		}
		if refilled < 0 || math.IsNaN(refilled) || math.IsInf(refilled, 0) {
			refilled = 0
		}
		needed := float64(amount)
		if needed <= refilled {
			next := refilled - needed
			if next < 0 {
				next = 0
			}
			_, err := tx.ExecContext(ctx,
				`UPDATE upload_byte_rates
				 SET tokens = $2, updated_at = clock_timestamp()
				 WHERE principal = $1`,
				principal, next,
			)
			if err != nil {
				return err
			}
			allowed = true
			return nil
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE upload_byte_rates
			 SET tokens = $2, updated_at = clock_timestamp()
			 WHERE principal = $1`,
			principal, refilled,
		); err != nil {
			return err
		}
		deficit := needed - refilled
		seconds := deficit / rowRate
		if seconds < 1 {
			seconds = 1
		}
		if seconds > 300 {
			seconds = 300
		}
		retryAfter = int(math.Ceil(seconds))
		return nil
	})
	return allowed, retryAfter, err
}

// RefundUploadBytes returns only the unread part of a reservation. The bucket
// is capped at its snapshotted capacity and never exceeds it under concurrency.
func (s *Store) RefundUploadBytes(ctx context.Context, principal string, amount int64) error {
	if amount <= 0 {
		return nil
	}
	return s.withTx(ctx, func(tx *sql.Tx) error {
		var exists bool
		if err := tx.QueryRowContext(ctx,
			`SELECT EXISTS (SELECT 1 FROM upload_byte_rates WHERE principal = $1)`,
			principal,
		).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return nil
		}
		_, err := tx.ExecContext(ctx,
			`UPDATE upload_byte_rates
			 SET tokens = LEAST(capacity, tokens + $2),
			     updated_at = clock_timestamp()
			 WHERE principal = $1`,
			principal, float64(amount),
		)
		return err
	})
}

// UploadByteRate is one bucket snapshot for diagnostics/tests.
type UploadByteRate struct {
	Principal       string
	Tokens          float64
	Capacity        float64
	RefillPerSecond float64
	UpdatedAt       string
}

// GetUploadByteRate returns a bucket snapshot or nil.
func (s *Store) GetUploadByteRate(ctx context.Context, principal string) (*UploadByteRate, error) {
	var item UploadByteRate
	err := s.db.QueryRowContext(ctx,
		`SELECT principal, tokens, capacity, refill_per_second, `+tsCol("updated_at")+`
		 FROM upload_byte_rates WHERE principal = $1`, principal,
	).Scan(&item.Principal, &item.Tokens, &item.Capacity, &item.RefillPerSecond, &item.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &item, nil
}

// CleanupIdleUploadByteRates removes buckets untouched for retention.
func (s *Store) CleanupIdleUploadByteRates(ctx context.Context, idle time.Duration) (int64, error) {
	if idle <= 0 {
		idle = 24 * time.Hour
	}
	result, err := s.db.ExecContext(ctx,
		`DELETE FROM upload_byte_rates
		 WHERE updated_at <= clock_timestamp() - make_interval(secs => $1)`,
		idle.Seconds(),
	)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}
