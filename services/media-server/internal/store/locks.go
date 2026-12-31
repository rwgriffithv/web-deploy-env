package store

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// LockClass partitions the bounded dedicated lock reserve.
type LockClass int

const (
	// LockClassMaintenance serves startup/DDL, periodic/manual GC leaders and
	// maintenance-owned long-lived locks. Two slots are reserved so maintenance
	// work cannot be starved by tus/request locks.
	LockClassMaintenance LockClass = iota
	// LockClassRequest serves tus per-upload and request-class locks. Up to six
	// slots are available on the default lock budget.
	LockClassRequest
)

const (
	maintenanceLockSlots = 2
	requestLockSlotsMax  = 6
	// RequestLockTimeout is the bounded wait for request/tus lock acquisition.
	RequestLockTimeout = 5 * time.Second
	// StartupLockTimeout bounds the startup advisory-lock acquisition.
	StartupLockTimeout = 30 * time.Second
	// StartupDDLBudget bounds startup DDL + seed-gate retry work.
	StartupDDLBudget = 2 * time.Minute
)

var (
	// ErrLockTimeout reports that a bounded advisory lock wait expired.
	ErrLockTimeout = errors.New("advisory lock timeout")
	// ErrLockExhausted reports that every reserved slot for the class is busy.
	ErrLockExhausted = errors.New("advisory lock reserve exhausted")
	// ErrLockBusy reports a failed immediate try-lock.
	ErrLockBusy = errors.New("advisory lock busy")
	// ErrLockManagerClosed reports use of a closed lock manager.
	ErrLockManagerClosed = errors.New("lock manager closed")
)

type lockSlot struct {
	class LockClass
	conn  *pgx.Conn
}

// LockManager owns the bounded dedicated pgx.Conn lock reserve. Connections
// are validated before use (no pre-existing advisory locks), explicit acquire/
// release is required, and a connection is closed/never reused after context
// cancellation, panic, unlock error, or validation failure.
type LockManager struct {
	connConfig  *pgx.ConnConfig
	maintenance chan *lockSlot
	request     chan *lockSlot

	mu     sync.Mutex
	closed bool
}

// NewLockManager builds a lock reserve partitioned into 2 maintenance slots
// and up to 6 request/tus slots from the configured total budget.
func NewLockManager(databaseURL string, maxConns int) (*LockManager, error) {
	config, err := lockConnConfig(databaseURL)
	if err != nil {
		return nil, err
	}
	if maxConns < 1 {
		maxConns = 8
	}
	maintenance := maintenanceLockSlots
	if maxConns < maintenance {
		maintenance = maxConns
	}
	request := maxConns - maintenance
	if request > requestLockSlotsMax {
		request = requestLockSlotsMax
	}
	if request < 0 {
		request = 0
	}
	manager := &LockManager{
		connConfig:  config,
		maintenance: make(chan *lockSlot, maintenance),
		request:     make(chan *lockSlot, request),
	}
	for index := 0; index < maintenance; index++ {
		manager.maintenance <- &lockSlot{class: LockClassMaintenance}
	}
	for index := 0; index < request; index++ {
		manager.request <- &lockSlot{class: LockClassRequest}
	}
	return manager, nil
}

func lockConnConfig(databaseURL string) (*pgx.ConnConfig, error) {
	config, err := pgx.ParseConfig(databaseURL)
	if err != nil {
		return nil, err
	}
	if config.RuntimeParams == nil {
		config.RuntimeParams = map[string]string{}
	}
	// Keepalive settings bound network-partition release to ~60 s. Paused
	// processes are handled by the durable lease/fencing rows.
	config.RuntimeParams["tcp_keepalives_idle"] = "30"
	config.RuntimeParams["tcp_keepalives_interval"] = "10"
	config.RuntimeParams["tcp_keepalives_count"] = "3"
	config.RuntimeParams["application_name"] = "media-server-lock"
	if config.ConnectTimeout <= 0 {
		config.ConnectTimeout = 5 * time.Second
	}
	return config, nil
}

func (m *LockManager) classChannel(class LockClass) chan *lockSlot {
	if class == LockClassMaintenance {
		return m.maintenance
	}
	return m.request
}

func (m *LockManager) acquireSlot(ctx context.Context, class LockClass) (*lockSlot, error) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, ErrLockManagerClosed
	}
	m.mu.Unlock()
	channel := m.classChannel(class)
	select {
	case slot := <-channel:
		if slot == nil {
			return nil, ErrLockManagerClosed
		}
		return slot, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (m *LockManager) releaseSlot(slot *lockSlot, closeConn bool) {
	if closeConn && slot.conn != nil {
		_ = slot.conn.Close(context.Background())
		slot.conn = nil
	}
	m.mu.Lock()
	closed := m.closed
	m.mu.Unlock()
	if closed {
		if slot.conn != nil {
			_ = slot.conn.Close(context.Background())
			slot.conn = nil
		}
		return
	}
	m.classChannel(slot.class) <- slot
}

func (m *LockManager) ensureConn(ctx context.Context, slot *lockSlot, appName string) error {
	if slot.conn != nil && !slot.conn.IsClosed() {
		return m.validateNoAdvisoryLocks(ctx, slot.conn)
	}
	config := m.connConfig.Copy()
	if config.RuntimeParams == nil {
		config.RuntimeParams = map[string]string{}
	}
	if appName != "" {
		config.RuntimeParams["application_name"] = appName
	}
	conn, err := pgx.ConnectConfig(ctx, config)
	if err != nil {
		return err
	}
	slot.conn = conn
	return m.validateNoAdvisoryLocks(ctx, conn)
}

func (m *LockManager) validateNoAdvisoryLocks(ctx context.Context, conn *pgx.Conn) error {
	var count int
	if err := conn.QueryRow(ctx,
		`SELECT count(*) FROM pg_locks
		 WHERE pid = pg_backend_pid() AND locktype = 'advisory'`,
	).Scan(&count); err != nil {
		return err
	}
	if count != 0 {
		return fmt.Errorf("lock reserve connection holds %d advisory locks", count)
	}
	return nil
}

// HeldLock is one explicitly acquired session advisory lock on a dedicated
// reserve connection. Release must be called exactly once.
type HeldLock struct {
	manager  *LockManager
	slot     *lockSlot
	conn     *pgx.Conn
	key      int64
	appName  string
	poisoned atomic.Bool
	once     sync.Once
}

// PID returns the PostgreSQL backend PID holding the lock.
func (h *HeldLock) PID() int32 {
	if h == nil || h.conn == nil {
		return 0
	}
	return int32(h.conn.PgConn().PID())
}

// Conn returns the dedicated connection holding the lock. Callers must not
// close or concurrently query it outside the lock lifetime.
func (h *HeldLock) Conn() *pgx.Conn { return h.conn }

// Poison marks the connection as unusable; Release closes it instead of
// returning a potentially lock-poisoned connection to the reserve.
func (h *HeldLock) Poison() {
	if h != nil {
		h.poisoned.Store(true)
	}
}

// Release unlocks and returns the reserve slot, or closes the connection when
// poisoned, cancelled, or when unlock fails.
func (h *HeldLock) Release() error {
	if h == nil {
		return nil
	}
	var releaseErr error
	h.once.Do(func() {
		closeConn := h.poisoned.Load()
		if !closeConn && h.conn != nil {
			unlockCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if _, err := h.conn.Exec(unlockCtx, `SET lock_timeout = '0'`); err != nil {
				releaseErr = err
				closeConn = true
			}
			var unlocked bool
			if err := h.conn.QueryRow(unlockCtx,
				`SELECT pg_advisory_unlock($1)`, h.key,
			).Scan(&unlocked); err != nil {
				releaseErr = err
				closeConn = true
			} else if !unlocked {
				releaseErr = fmt.Errorf("advisory lock %d was not held", h.key)
				closeConn = true
			}
		}
		h.manager.releaseSlot(h.slot, closeConn)
		h.slot = nil
		h.conn = nil
	})
	return releaseErr
}

// Acquire obtains a session advisory lock on a dedicated reserve connection,
// waiting at most timeout (bounded to the context deadline). The lock uses
// PostgreSQL lock_timeout and retries with jitter within the deadline.
func (m *LockManager) Acquire(
	ctx context.Context,
	class LockClass,
	key int64,
	timeout time.Duration,
) (*HeldLock, error) {
	if timeout <= 0 {
		timeout = RequestLockTimeout
	}
	deadline := time.Now().Add(timeout)
	if existing, ok := ctx.Deadline(); ok && existing.Before(deadline) {
		deadline = existing
	}
	waitCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()

	slot, err := m.acquireSlot(ctx, class)
	if err != nil {
		return nil, err
	}
	appName := "media-server-request-lock"
	if class == LockClassMaintenance {
		appName = "media-server-maintenance-lock"
	}
	if err := m.ensureConn(waitCtx, slot, appName); err != nil {
		closeConn := slot.conn != nil && slot.conn.IsClosed()
		m.releaseSlot(slot, closeConn || true)
		return nil, err
	}

	// Set a bounded lock_timeout and retry until the request/startup deadline.
	locked := false
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		attempt := timeout
		if remaining < attempt {
			attempt = remaining
		}
		ms := attempt.Milliseconds()
		if ms < 1 {
			ms = 1
		}
		if _, err := slot.conn.Exec(waitCtx,
			fmt.Sprintf(`SET lock_timeout = '%dms'`, ms),
		); err != nil {
			m.releaseSlot(slot, true)
			return nil, err
		}
		_, err := slot.conn.Exec(waitCtx, `SELECT pg_advisory_lock($1)`, key)
		if err == nil {
			locked = true
			break
		}
		if !isLockTimeout(err) {
			m.releaseSlot(slot, true)
			return nil, err
		}
		if time.Until(deadline) <= 0 {
			break
		}
		jitter := time.Duration(25+rand.Intn(75)) * time.Millisecond
		select {
		case <-time.After(jitter):
		case <-ctx.Done():
			m.releaseSlot(slot, false)
			return nil, ctx.Err()
		}
	}
	if !locked {
		_, _ = slot.conn.Exec(context.Background(), `SET lock_timeout = '0'`)
		m.releaseSlot(slot, false)
		return nil, ErrLockTimeout
	}
	return &HeldLock{
		manager: m, slot: slot, conn: slot.conn, key: key, appName: appName,
	}, nil
}

// TryAcquire attempts an immediate pg_try_advisory_lock for GC leadership.
func (m *LockManager) TryAcquire(
	ctx context.Context,
	class LockClass,
	key int64,
) (*HeldLock, error) {
	slot, err := m.acquireSlot(ctx, class)
	if err != nil {
		return nil, err
	}
	appName := "media-server-gc-lock"
	if err := m.ensureConn(ctx, slot, appName); err != nil {
		m.releaseSlot(slot, true)
		return nil, err
	}
	var acquired bool
	if err := slot.conn.QueryRow(ctx,
		`SELECT pg_try_advisory_lock($1)`, key,
	).Scan(&acquired); err != nil {
		m.releaseSlot(slot, true)
		return nil, err
	}
	if !acquired {
		m.releaseSlot(slot, false)
		return nil, ErrLockBusy
	}
	return &HeldLock{
		manager: m, slot: slot, conn: slot.conn, key: key, appName: appName,
	}, nil
}

// StartupTx runs fn inside a transaction under the fixed startup xact advisory
// lock on a maintenance reserve connection, retrying lock timeouts and
// transient failures with bounded backoff+jitter inside budget.
func (m *LockManager) StartupTx(
	ctx context.Context,
	budget time.Duration,
	fn func(context.Context, pgx.Tx) error,
) error {
	if budget <= 0 {
		budget = StartupDDLBudget
	}
	deadline := time.Now().Add(budget)
	var lastErr error
	backoff := 100 * time.Millisecond
	for attempt := 0; ; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			if lastErr != nil {
				return fmt.Errorf("startup init budget exceeded: %w", lastErr)
			}
			return errors.New("startup init budget exceeded")
		}
		attemptCtx, cancel := context.WithDeadline(ctx, deadline)
		err := m.startupTxAttempt(attemptCtx, fn)
		cancel()
		if err == nil {
			return nil
		}
		lastErr = err
		if !startupRetryable(err) {
			return err
		}
		if time.Until(deadline) <= 0 {
			return fmt.Errorf("startup init budget exceeded: %w", lastErr)
		}
		jitter := time.Duration(rand.Intn(int(backoff/2) + 1))
		sleep := backoff + jitter
		if rem := time.Until(deadline); sleep > rem {
			sleep = rem
		}
		timer := time.NewTimer(sleep)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		backoff *= 2
		if backoff > 5*time.Second {
			backoff = 5 * time.Second
		}
	}
}

func (m *LockManager) startupTxAttempt(
	ctx context.Context,
	fn func(context.Context, pgx.Tx) error,
) error {
	slot, err := m.acquireSlot(ctx, LockClassMaintenance)
	if err != nil {
		return err
	}
	if err := m.ensureConn(ctx, slot, "media-server-startup"); err != nil {
		m.releaseSlot(slot, true)
		return err
	}
	conn := slot.conn
	closeOnError := false
	defer func() {
		if closeOnError {
			m.releaseSlot(slot, true)
			return
		}
		// Validate the connection is clean before returning it.
		if err := m.validateNoAdvisoryLocks(context.Background(), conn); err != nil {
			m.releaseSlot(slot, true)
			return
		}
		m.releaseSlot(slot, false)
	}()
	if _, err := conn.Exec(ctx, `SET lock_timeout = '30s'`); err != nil {
		closeOnError = true
		return err
	}
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		closeOnError = conn.IsClosed() || ctx.Err() != nil
		return err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, `SET LOCAL lock_timeout = '30s'`); err != nil {
		closeOnError = conn.IsClosed()
		return err
	}
	if _, err := tx.Exec(ctx, `SET LOCAL statement_timeout = '60s'`); err != nil {
		closeOnError = conn.IsClosed()
		return err
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, StartupLockKey); err != nil {
		closeOnError = conn.IsClosed() && !isLockTimeout(err)
		return err
	}
	if err := fn(ctx, tx); err != nil {
		closeOnError = conn.IsClosed()
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		closeOnError = true
		return err
	}
	closeOnError = conn.IsClosed()
	return nil
}

// Close closes idle reserve connections and prevents new acquisitions.
func (m *LockManager) Close() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	m.mu.Unlock()
	closeSlotChannel := func(channel chan *lockSlot) {
		for {
			select {
			case slot := <-channel:
				if slot != nil && slot.conn != nil {
					_ = slot.conn.Close(context.Background())
				}
			default:
				return
			}
		}
	}
	closeSlotChannel(m.maintenance)
	closeSlotChannel(m.request)
}

func isLockTimeout(err error) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == "55P03" // lock_not_available
	}
	return false
}

func startupRetryable(err error) bool {
	if err == nil {
		return false
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		code := pgErr.Code
		if code == "55P03" || code == "40P01" || code == "40001" ||
			code == "57014" || len(code) >= 2 && (code[:2] == "53" || code[:2] == "57" || code[:2] == "08") {
			return true
		}
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	// Connection loss and driver errors surface without a PgError. Retry until
	// the DDL budget, but do not swallow explicit validation errors.
	var connectErr *pgconn.ConnectError
	if errors.As(err, &connectErr) {
		return true
	}
	if pgconn.SafeToRetry(err) {
		return true
	}
	return false
}
