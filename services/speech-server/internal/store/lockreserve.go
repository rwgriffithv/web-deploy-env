package store

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

// LockClass selects a partitioned slot in the bounded lock reserve. Two slots
// are reserved for maintenance/GC/startup-class locks and up to six for
// request-class locks so streams cannot starve leadership.
type LockClass int

const (
	LockClassMaintenance LockClass = iota
	LockClassRequest
)

type lockSlot struct {
	conn *pgx.Conn
}

// LockReserve owns dedicated pgx.Conn connections used only for session
// advisory locks. Connections never enter the query pool.
type LockReserve struct {
	base        *pgx.ConnConfig
	maintenance chan *lockSlot
	request     chan *lockSlot
	all         []*lockSlot
	mu          sync.Mutex
	closed      bool
}

func newLockReserve(base *pgx.ConnConfig, lockMax int) (*LockReserve, error) {
	if base == nil {
		return nil, errors.New("lock reserve requires a connection config")
	}
	if lockMax < 2 {
		return nil, fmt.Errorf("DATABASE_LOCK_MAX_CONNS must be at least 2, got %d", lockMax)
	}
	maintenanceSlots := 2
	if maintenanceSlots > lockMax {
		maintenanceSlots = lockMax
	}
	requestSlots := lockMax - maintenanceSlots
	if requestSlots > 6 {
		requestSlots = 6
	}
	if requestSlots < 0 {
		requestSlots = 0
	}
	reserve := &LockReserve{
		base:        base,
		maintenance: make(chan *lockSlot, maintenanceSlots),
		request:     make(chan *lockSlot, requestSlots),
	}
	for range maintenanceSlots {
		slot := &lockSlot{}
		reserve.maintenance <- slot
		reserve.all = append(reserve.all, slot)
	}
	for range requestSlots {
		slot := &lockSlot{}
		reserve.request <- slot
		reserve.all = append(reserve.all, slot)
	}
	return reserve, nil
}

// MaintenanceSlots and RequestSlots expose the configured partition sizes for
// tests and documentation checks.
func (r *LockReserve) MaintenanceSlots() int { return cap(r.maintenance) }
func (r *LockReserve) RequestSlots() int     { return cap(r.request) }

func (r *LockReserve) classChannel(class LockClass) chan *lockSlot {
	if class == LockClassMaintenance {
		return r.maintenance
	}
	return r.request
}

func (r *LockReserve) acquireSlot(ctx context.Context, class LockClass) (*lockSlot, chan *lockSlot, error) {
	channel := r.classChannel(class)
	r.mu.Lock()
	closed := r.closed
	r.mu.Unlock()
	if closed {
		return nil, nil, errors.New("lock reserve is closed")
	}
	select {
	case slot := <-channel:
		return slot, channel, nil
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	}
}

func (r *LockReserve) releaseSlot(slot *lockSlot, channel chan *lockSlot, discard bool) {
	if discard && slot.conn != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = slot.conn.Close(ctx)
		cancel()
		slot.conn = nil
	}
	channel <- slot
}

// ensureValidConn dials the slot connection when missing and validates on
// acquire that the backend holds no advisory locks. A connection that fails
// validation is closed and replaced rather than reused.
func (r *LockReserve) ensureValidConn(ctx context.Context, slot *lockSlot) (*pgx.Conn, error) {
	if slot.conn != nil && !slot.conn.IsClosed() {
		var locks int
		if err := slot.conn.QueryRow(ctx,
			`SELECT count(*) FROM pg_locks WHERE pid = pg_backend_pid() AND locktype = 'advisory'`,
		).Scan(&locks); err == nil && locks == 0 {
			return slot.conn, nil
		}
		closeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = slot.conn.Close(closeCtx)
		cancel()
		slot.conn = nil
	}
	conn, err := pgx.ConnectConfig(ctx, r.base.Copy())
	if err != nil {
		return nil, err
	}
	var locks int
	if err := conn.QueryRow(ctx,
		`SELECT count(*) FROM pg_locks WHERE pid = pg_backend_pid() AND locktype = 'advisory'`,
	).Scan(&locks); err != nil {
		closeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = conn.Close(closeCtx)
		cancel()
		return nil, err
	}
	if locks != 0 {
		closeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = conn.Close(closeCtx)
		cancel()
		return nil, fmt.Errorf("lock reserve connection already holds %d advisory locks", locks)
	}
	slot.conn = conn
	return conn, nil
}

func setSessionLockTimeout(ctx context.Context, conn *pgx.Conn, wait time.Duration) error {
	ms := wait.Milliseconds()
	if ms < 0 {
		ms = 0
	}
	_, err := conn.Exec(ctx, fmt.Sprintf("SET lock_timeout = '%dms'", ms))
	return err
}

func unlockSession(ctx context.Context, conn *pgx.Conn, key int64) error {
	var unlocked bool
	if err := conn.QueryRow(ctx, `SELECT pg_advisory_unlock($1)`, key).Scan(&unlocked); err != nil {
		return err
	}
	if !unlocked {
		return fmt.Errorf("advisory lock %d was not held by unlocker", key)
	}
	return nil
}

// WithSessionLock acquires a session-level advisory lock on a validated
// reserve connection, runs fn, unlocks in defer on every normal and error
// return, and closes the connection instead of reusing it on context
// cancellation, panic, or unlock failure.
func (r *LockReserve) WithSessionLock(
	ctx context.Context,
	class LockClass,
	key int64,
	waitTimeout time.Duration,
	_ time.Duration,
	fn func(context.Context, *pgx.Conn) error,
) (err error) {
	slot, channel, acquireErr := r.acquireSlot(ctx, class)
	if acquireErr != nil {
		return acquireErr
	}
	discard := false
	defer func() {
		if recovered := recover(); recovered != nil {
			discard = true
			r.releaseSlot(slot, channel, discard)
			panic(recovered)
		}
		r.releaseSlot(slot, channel, discard)
	}()
	conn, err := r.ensureValidConn(ctx, slot)
	if err != nil {
		return err
	}
	if err := setSessionLockTimeout(ctx, conn, waitTimeout); err != nil {
		discard = true
		return err
	}
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, key); err != nil {
		discard = true
		return err
	}
	locked := true
	defer func() {
		if !locked {
			return
		}
		if ctx.Err() != nil {
			discard = true
			return
		}
		unlockCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if unlockErr := unlockSession(unlockCtx, conn, key); unlockErr != nil {
			discard = true
			return
		}
		if _, resetErr := conn.Exec(unlockCtx, "SET lock_timeout = 0"); resetErr != nil {
			discard = true
		}
		locked = false
	}()
	runErr := fn(ctx, conn)
	if ctx.Err() != nil {
		discard = true
	}
	return runErr
}

// WithTrySessionLock is the immediate, non-blocking leadership path
// (pg_try_advisory_lock) used by periodic cleanup. It returns acquired=false
// without running fn when another replica holds the lock.
func (r *LockReserve) WithTrySessionLock(
	ctx context.Context,
	class LockClass,
	key int64,
	fn func(context.Context, *pgx.Conn) error,
) (acquired bool, err error) {
	slot, channel, acquireErr := r.acquireSlot(ctx, class)
	if acquireErr != nil {
		return false, acquireErr
	}
	discard := false
	defer func() {
		if recovered := recover(); recovered != nil {
			discard = true
			r.releaseSlot(slot, channel, discard)
			panic(recovered)
		}
		r.releaseSlot(slot, channel, discard)
	}()
	conn, err := r.ensureValidConn(ctx, slot)
	if err != nil {
		return false, err
	}
	if _, err := conn.Exec(ctx, "SET lock_timeout = 0"); err != nil {
		discard = true
		return false, err
	}
	var got bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, key).Scan(&got); err != nil {
		discard = true
		return false, err
	}
	if !got {
		return false, nil
	}
	defer func() {
		if ctx.Err() != nil {
			discard = true
			return
		}
		unlockCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if unlockErr := unlockSession(unlockCtx, conn, key); unlockErr != nil {
			discard = true
		}
	}()
	runErr := fn(ctx, conn)
	if ctx.Err() != nil {
		discard = true
	}
	return true, runErr
}

// Close closes every reserve connection.
func (r *LockReserve) Close() error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	r.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var firstErr error
	for _, slot := range r.all {
		if slot.conn != nil {
			if err := slot.conn.Close(ctx); err != nil && firstErr == nil {
				firstErr = err
			}
			slot.conn = nil
		}
	}
	return firstErr
}
