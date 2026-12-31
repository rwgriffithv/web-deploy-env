package store

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// LockReserve is the bounded reserve of dedicated pgx connections used for
// long-lived session advisory locks. It is partitioned into two
// maintenance/GC/startup/admin slots and up to six request-class slots so
// streams cannot starve leadership.
type LockReserve struct {
	config      *pgx.ConnConfig
	maintenance chan struct{}
	request     chan struct{}
}

func newLockReserve(config *pgx.ConnConfig, maxConns int) *LockReserve {
	if maxConns < 1 {
		maxConns = 1
	}
	maintenance := 2
	if maintenance > maxConns {
		maintenance = maxConns
	}
	request := maxConns - maintenance
	if request > 6 {
		request = 6
	}
	if request < 0 {
		request = 0
	}
	return &LockReserve{
		config:      config,
		maintenance: make(chan struct{}, maintenance),
		request:     make(chan struct{}, request),
	}
}

func (r *LockReserve) slots(class LockClass) chan struct{} {
	if class == LockClassRequest {
		return r.request
	}
	return r.maintenance
}

// LockLease is a held session advisory lock on a dedicated connection. Release
// explicitly unlocks and closes the connection; it is safe to call more than
// once and safe in a defer (including on panic).
type LockLease struct {
	store   *Store
	reserve *LockReserve
	slot    chan struct{}
	conn    *pgx.Conn
	key     int64
	once    sync.Once
}

// AcquireLock acquires an advisory lock on a dedicated reserve connection.
// The connection is validated to hold no advisory locks before use. A
// cancelled context, panic, or unlock failure closes the connection instead of
// returning it to a pool.
func (s *Store) AcquireLock(ctx context.Context, class LockClass, key int64, timeout time.Duration, tryOnly bool) (*LockLease, error) {
	slots := s.locks.slots(class)
	acquireCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		acquireCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	if tryOnly {
		select {
		case slots <- struct{}{}:
		default:
			return nil, ErrLockReserveExhausted
		}
	} else {
		select {
		case slots <- struct{}{}:
		case <-acquireCtx.Done():
			if errors.Is(acquireCtx.Err(), context.DeadlineExceeded) {
				return nil, fmt.Errorf("%w: lock reserve %s exhausted", ErrLockReserveExhausted, class)
			}
			return nil, acquireCtx.Err()
		}
	}
	releaseSlot := func() { <-slots }
	conn, err := pgx.ConnectConfig(acquireCtx, s.locks.config.Copy())
	if err != nil {
		releaseSlot()
		return nil, err
	}
	closeConn := func() { _ = conn.Close(context.Background()) }
	var held int
	if err := conn.QueryRow(acquireCtx,
		`SELECT count(*) FROM pg_locks WHERE pid = pg_backend_pid() AND locktype = 'advisory'`).Scan(&held); err != nil {
		closeConn()
		releaseSlot()
		return nil, err
	}
	if held != 0 {
		closeConn()
		releaseSlot()
		return nil, errors.New("lock reserve connection already holds advisory locks")
	}
	lockTimeout := "0"
	if timeout > 0 {
		lockTimeout = fmt.Sprintf("%dms", timeout.Milliseconds())
		if timeout.Milliseconds() < 1 {
			lockTimeout = "1ms"
		}
	}
	if _, err := conn.Exec(acquireCtx, "SET lock_timeout = '"+lockTimeout+"'"); err != nil {
		closeConn()
		releaseSlot()
		return nil, err
	}
	if tryOnly {
		var acquired bool
		if err := conn.QueryRow(acquireCtx, "SELECT pg_try_advisory_lock($1)", key).Scan(&acquired); err != nil {
			closeConn()
			releaseSlot()
			return nil, err
		}
		if !acquired {
			closeConn()
			releaseSlot()
			return nil, ErrLockBusy
		}
	} else {
		if _, err := conn.Exec(acquireCtx, "SELECT pg_advisory_lock($1)", key); err != nil {
			closeConn()
			releaseSlot()
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "55P03" {
				return nil, fmt.Errorf("%w: %s", ErrLockBusy, pgErr.Message)
			}
			return nil, err
		}
	}
	return &LockLease{
		store:   s,
		reserve: s.locks,
		slot:    slots,
		conn:    conn,
		key:     key,
	}, nil
}

// Release unlocks the session advisory lock and always closes the dedicated
// connection, returning the reserve slot for a fresh connection next time.
func (l *LockLease) Release() error {
	if l == nil {
		return nil
	}
	var releaseErr error
	l.once.Do(func() {
		if l.conn != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_, err := l.conn.Exec(ctx, "SELECT pg_advisory_unlock($1)", l.key)
			cancel()
			releaseErr = err
			_ = l.conn.Close(context.Background())
			l.conn = nil
		}
		<-l.slot
	})
	return releaseErr
}
