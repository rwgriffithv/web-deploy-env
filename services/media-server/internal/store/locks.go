package store

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"strings"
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
	// work cannot be starved by request locks.
	LockClassMaintenance LockClass = iota
	// LockClassRequest serves per-upload append locks, heartbeats, and finish
	// lease workers. Up to six slots are available on the default lock budget.
	LockClassRequest
)

const (
	// MaintenanceLockSlots is the fixed maintenance reserve size.
	MaintenanceLockSlots = 2
	// RequestLockSlots is the fixed request reserve size.
	RequestLockSlots = 6
	// RequestLockTimeout is the bounded wait for request lock acquisition.
	RequestLockTimeout = 5 * time.Second
	// StartupLockTimeout bounds the startup advisory-lock acquisition.
	StartupLockTimeout = 30 * time.Second
	// StartupDDLBudget bounds startup DDL + seed-gate retry work.
	StartupDDLBudget = 2 * time.Minute
	// LockHeartbeatInterval is the fixed lease heartbeat cadence.
	LockHeartbeatInterval = 15 * time.Second
	// LockHeartbeatAttemptTimeout bounds one heartbeat statement.
	LockHeartbeatAttemptTimeout = 5 * time.Second
	// LockHeartbeatMaxFailures cancels work after consecutive failures.
	LockHeartbeatMaxFailures = 2
	// LockHeartbeatStaleAfter cancels work when no heartbeat succeeds for this long.
	LockHeartbeatStaleAfter = 40 * time.Second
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
	instanceID  string
	maintenance chan *lockSlot
	request     chan *lockSlot

	mu     sync.Mutex
	closed bool
}

// NewLockManager builds a lock reserve partitioned into 2 maintenance slots
// and up to 6 request slots from the configured total budget.
func NewLockManager(databaseURL string, maxConns int, instanceID string) (*LockManager, error) {
	config, err := lockConnConfig(databaseURL)
	if err != nil {
		return nil, err
	}
	if maxConns < MaintenanceLockSlots+RequestLockSlots {
		return nil, fmt.Errorf(
			"lock reserve requires at least %d connections (2 maintenance + 6 request)",
			MaintenanceLockSlots+RequestLockSlots,
		)
	}
	if strings.TrimSpace(instanceID) == "" {
		instanceID = defaultInstanceID()
	}
	maintenance := MaintenanceLockSlots
	if maxConns < maintenance {
		maintenance = maxConns
	}
	if maintenance < 0 {
		maintenance = 0
	}
	request := maxConns - maintenance
	if request > RequestLockSlots {
		request = RequestLockSlots
	}
	if request < 0 {
		request = 0
	}
	manager := &LockManager{
		connConfig:  config,
		instanceID:  instanceID,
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

func defaultInstanceID() string {
	host, err := os.Hostname()
	if err != nil || strings.TrimSpace(host) == "" {
		host = "unknown"
	}
	return fmt.Sprintf("%s-%d", host, os.Getpid())
}

func lockConnConfig(databaseURL string) (*pgx.ConnConfig, error) {
	config, err := pgx.ParseConfig(databaseURL)
	if err != nil {
		return nil, err
	}
	if config.RuntimeParams == nil {
		config.RuntimeParams = map[string]string{}
	}
	// Keepalive settings bound network-partition release. Paused processes are
	// handled by the durable lease/fencing rows.
	config.RuntimeParams["tcp_keepalives_idle"] = "30"
	config.RuntimeParams["tcp_keepalives_interval"] = "10"
	config.RuntimeParams["tcp_keepalives_count"] = "3"
	if config.ConnectTimeout <= 0 {
		config.ConnectTimeout = 5 * time.Second
	}
	return config, nil
}

// InstanceID returns the application-level identity recorded on leases.
func (m *LockManager) InstanceID() string {
	if m == nil {
		return ""
	}
	return m.instanceID
}

// ApplicationName returns the exact PostgreSQL application_name used by lock
// reserve connections for eviction verification.
func (m *LockManager) ApplicationName() string {
	return "media-server-lock:" + m.instanceID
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
	default:
		return nil, ErrLockExhausted
	}
}

func (m *LockManager) releaseSlot(slot *lockSlot, closeConn bool) {
	if slot == nil {
		return
	}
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
	select {
	case m.classChannel(slot.class) <- slot:
	default:
		if slot.conn != nil {
			_ = slot.conn.Close(context.Background())
			slot.conn = nil
		}
	}
}

func (m *LockManager) ensureConn(ctx context.Context, slot *lockSlot) error {
	if slot.conn != nil && !slot.conn.IsClosed() {
		return m.validateNoAdvisoryLocks(ctx, slot.conn)
	}
	config := m.connConfig.Copy()
	if config.RuntimeParams == nil {
		config.RuntimeParams = map[string]string{}
	}
	config.RuntimeParams["application_name"] = m.ApplicationName()
	conn, err := pgx.ConnectConfig(ctx, config)
	if err != nil {
		return err
	}
	slot.conn = conn
	if err := m.validateNoAdvisoryLocks(ctx, conn); err != nil {
		return err
	}
	return nil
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
	shared   bool
	appName  string
	poisoned atomic.Bool
	once     sync.Once

	hbMu     sync.Mutex
	hbCancel context.CancelFunc
	hbDone   chan struct{}
	hbFailed atomic.Bool
}

// PID returns the PostgreSQL backend PID holding the lock.
func (h *HeldLock) PID() int32 {
	if h == nil || h.conn == nil {
		return 0
	}
	return int32(h.conn.PgConn().PID())
}

// Conn returns the dedicated connection holding the lock. Callers must not
// close or concurrently query it outside the lock lifetime or heartbeat.
func (h *HeldLock) Conn() *pgx.Conn { return h.conn }

// InstanceID returns the media instance that owns this reserve connection.
func (h *HeldLock) InstanceID() string {
	if h == nil || h.manager == nil {
		return ""
	}
	return h.manager.instanceID
}

// BackendStart returns PostgreSQL's observed backend_start for this reserve
// connection. It is recorded on durable leases for verified eviction.
func (h *HeldLock) BackendStart(ctx context.Context) (time.Time, error) {
	if h == nil || h.conn == nil {
		return time.Time{}, errors.New("lock connection is not held")
	}
	queryCtx, cancel := context.WithTimeout(ctx, LockHeartbeatAttemptTimeout)
	defer cancel()
	var started time.Time
	if err := h.conn.QueryRow(queryCtx,
		`SELECT backend_start FROM pg_stat_activity WHERE pid = pg_backend_pid()`,
	).Scan(&started); err != nil {
		return time.Time{}, err
	}
	return started.UTC(), nil
}

// Poison marks the connection as unusable; Release closes it instead of
// returning a potentially lock-poisoned connection to the reserve.
func (h *HeldLock) Poison() {
	if h != nil {
		h.poisoned.Store(true)
	}
}

// StartHeartbeat renews a lease on the held reserve connection every 15 s.
// Two consecutive failures or 40 s without success cancels the returned
// context; callers must stop work and never commit after cancellation.
func (h *HeldLock) StartHeartbeat(
	ctx context.Context,
	renew func(context.Context, *pgx.Conn) error,
) context.Context {
	if h == nil || renew == nil {
		return ctx
	}
	hbCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	h.hbMu.Lock()
	if h.hbCancel != nil {
		h.hbCancel()
	}
	h.hbCancel = cancel
	h.hbDone = done
	h.hbMu.Unlock()
	go func() {
		defer close(done)
		ticker := time.NewTicker(LockHeartbeatInterval)
		defer ticker.Stop()
		consecutive := 0
		lastSuccess := time.Now()
		for {
			select {
			case <-hbCtx.Done():
				return
			case <-ticker.C:
				if h.hbFailed.Load() {
					return
				}
				attemptCtx, attemptCancel := context.WithTimeout(hbCtx, LockHeartbeatAttemptTimeout)
				err := renew(attemptCtx, h.conn)
				attemptCancel()
				if err == nil {
					consecutive = 0
					lastSuccess = time.Now()
					continue
				}
				consecutive++
				if consecutive >= LockHeartbeatMaxFailures || time.Since(lastSuccess) >= LockHeartbeatStaleAfter {
					h.hbFailed.Store(true)
					h.Poison()
					cancel()
					return
				}
			}
		}
	}()
	if h.hbFailed.Load() {
		cancel()
	}
	return hbCtx
}

// HeartbeatFailed reports whether the heartbeat loop gave up.
func (h *HeldLock) HeartbeatFailed() bool {
	return h != nil && h.hbFailed.Load()
}

func (h *HeldLock) stopHeartbeat() {
	if h == nil {
		return
	}
	h.hbMu.Lock()
	cancel := h.hbCancel
	done := h.hbDone
	h.hbCancel = nil
	h.hbDone = nil
	h.hbMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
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
		h.stopHeartbeat()
		closeConn := h.poisoned.Load()
		if !closeConn && h.conn != nil {
			unlockCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if _, err := h.conn.Exec(unlockCtx, `SET lock_timeout = '0'`); err != nil {
				releaseErr = err
				closeConn = true
			}
			function := `pg_advisory_unlock($1)`
			if h.shared {
				function = `pg_advisory_unlock_shared($1)`
			}
			var unlocked bool
			if err := h.conn.QueryRow(unlockCtx, `SELECT `+function, h.key).Scan(&unlocked); err != nil {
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

// Acquire obtains a session-exclusive advisory lock on a dedicated reserve
// connection, waiting at most timeout (bounded to the context deadline).
func (m *LockManager) Acquire(
	ctx context.Context,
	class LockClass,
	key int64,
	timeout time.Duration,
) (*HeldLock, error) {
	return m.acquire(ctx, class, key, timeout, false)
}

// AcquireShared obtains a shared session advisory lock for read-like gates such
// as cleanup batches. Shared and exclusive acquisitions use the same bigint
// key space and therefore conflict as intended.
func (m *LockManager) AcquireShared(
	ctx context.Context,
	class LockClass,
	key int64,
	timeout time.Duration,
) (*HeldLock, error) {
	return m.acquire(ctx, class, key, timeout, true)
}

func (m *LockManager) acquire(
	ctx context.Context,
	class LockClass,
	key int64,
	timeout time.Duration,
	shared bool,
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

	slot, err := m.acquireSlot(waitCtx, class)
	if err != nil {
		return nil, err
	}
	if err := m.ensureConn(waitCtx, slot); err != nil {
		m.releaseSlot(slot, true)
		return nil, err
	}

	locked := false
	lockFunction := `pg_advisory_lock($1)`
	if shared {
		lockFunction = `pg_advisory_lock_shared($1)`
	}
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		ms := remaining.Milliseconds()
		if ms < 1 {
			ms = 1
		}
		if _, err := slot.conn.Exec(waitCtx,
			fmt.Sprintf(`SET lock_timeout = '%dms'`, ms),
		); err != nil {
			m.releaseSlot(slot, true)
			return nil, err
		}
		_, err := slot.conn.Exec(waitCtx, `SELECT `+lockFunction, key)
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
		case <-waitCtx.Done():
			m.releaseSlot(slot, false)
			return nil, waitCtx.Err()
		}
	}
	if !locked {
		_, _ = slot.conn.Exec(context.Background(), `SET lock_timeout = '0'`)
		invalid := m.validateNoAdvisoryLocks(context.Background(), slot.conn) != nil
		m.releaseSlot(slot, invalid)
		return nil, ErrLockTimeout
	}
	return &HeldLock{
		manager: m, slot: slot, conn: slot.conn, key: key, shared: shared,
		appName: m.ApplicationName(),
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
	if err := m.ensureConn(ctx, slot); err != nil {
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
		manager: m, slot: slot, conn: slot.conn, key: key,
		appName: m.ApplicationName(),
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
	if err := m.ensureConn(ctx, slot); err != nil {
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
	if errors.As(err, &pgErr) && pgErr.Code == "55P03" {
		return true
	}
	text := strings.ToLower(err.Error())
	return strings.Contains(text, "lock timeout") || strings.Contains(text, "canceling statement due to lock timeout")
}

func startupRetryable(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return false
	}
	if isLockTimeout(err) {
		return true
	}
	text := strings.ToLower(err.Error())
	return strings.Contains(text, "deadlock") || strings.Contains(text, "connection") ||
		strings.Contains(text, "eof") || strings.Contains(text, "serialization")
}
