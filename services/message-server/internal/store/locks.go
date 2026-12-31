package store

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

// ErrLockUnavailable marks lock reserve exhaustion or lock acquisition
// timeout; HTTP callers map it to a fail-closed 503.
var ErrLockUnavailable = errors.New("advisory lock unavailable")

type lockClass int

const (
	lockClassMaintenance lockClass = iota
	lockClassRequest
)

const (
	lockMaintenanceSlots = 2
	lockRequestSlots     = 6
	startupLockTimeout   = 30 * time.Second
	requestLockTimeout   = 5 * time.Second
)

type lockReserve struct {
	config *pgx.ConnConfig

	maintenanceTokens chan struct{}
	requestTokens     chan struct{}
	maintenanceIdle   chan *pgx.Conn
	requestIdle       chan *pgx.Conn

	closed   bool
	closeMu  sync.Mutex
	closeAll []*pgx.Conn
}

func newLockReserve(config *pgx.ConnConfig, maxConns int) *lockReserve {
	if maxConns <= 0 {
		maxConns = lockMaintenanceSlots + lockRequestSlots
	}
	maintenance := lockMaintenanceSlots
	if maxConns < maintenance {
		maintenance = maxConns
	}
	requests := maxConns - maintenance
	if requests > lockRequestSlots {
		requests = lockRequestSlots
	}
	r := &lockReserve{
		config:            config,
		maintenanceTokens: make(chan struct{}, maintenance),
		requestTokens:     make(chan struct{}, requests),
		maintenanceIdle:   make(chan *pgx.Conn, maintenance),
		requestIdle:       make(chan *pgx.Conn, requests),
	}
	for i := 0; i < maintenance; i++ {
		r.maintenanceTokens <- struct{}{}
	}
	for i := 0; i < requests; i++ {
		r.requestTokens <- struct{}{}
	}
	return r
}

type advisoryLock struct {
	reserve  *lockReserve
	class    lockClass
	conn     *pgx.Conn
	key      int64
	ctx      context.Context
	released bool
	poisoned bool
}

// acquire obtains one reserve slot for class and holds the session advisory
// lock key on a dedicated pgx.Conn. When try is true it uses
// pg_try_advisory_lock and returns (nil, nil) when another backend holds it.
func (r *lockReserve) acquire(ctx context.Context, class lockClass, key int64, try bool, timeout time.Duration) (*advisoryLock, error) {
	var tokens chan struct{}
	switch class {
	case lockClassMaintenance:
		tokens = r.maintenanceTokens
	case lockClassRequest:
		tokens = r.requestTokens
	default:
		return nil, errors.New("invalid lock class")
	}
	select {
	case <-tokens:
	case <-ctx.Done():
		return nil, fmt.Errorf("%w: %v", ErrLockUnavailable, ctx.Err())
	}
	slotHeld := true
	releaseSlot := func() {
		if slotHeld {
			slotHeld = false
			tokens <- struct{}{}
		}
	}
	poisonSlot := func(conn *pgx.Conn) {
		if conn != nil {
			_ = conn.Close(context.Background())
		}
		releaseSlot()
	}
	if r.isClosed() {
		releaseSlot()
		return nil, ErrLockUnavailable
	}

	var conn *pgx.Conn
	if class == lockClassMaintenance {
		select {
		case conn = <-r.maintenanceIdle:
		default:
		}
	} else {
		select {
		case conn = <-r.requestIdle:
		default:
		}
	}
	if conn == nil {
		var err error
		conn, err = pgx.ConnectConfig(ctx, r.config.Copy())
		if err != nil {
			releaseSlot()
			return nil, err
		}
	}
	if err := conn.Ping(ctx); err != nil {
		poisonSlot(conn)
		return nil, ErrLockUnavailable
	}
	if timeout <= 0 {
		timeout = requestLockTimeout
	}
	if _, err := conn.Exec(ctx, fmt.Sprintf("SET lock_timeout = '%dms'", timeout.Milliseconds())); err != nil {
		poisonSlot(conn)
		return nil, err
	}
	// Validate the reserve connection holds no advisory locks before reuse.
	var held int64
	if err := conn.QueryRow(ctx,
		`SELECT count(*) FROM pg_locks WHERE pid = pg_backend_pid() AND locktype = 'advisory'`,
	).Scan(&held); err != nil {
		poisonSlot(conn)
		return nil, err
	}
	if held != 0 {
		// A poisoned connection is never reused and never unlocked blindly.
		poisonSlot(conn)
		return nil, ErrLockUnavailable
	}
	var acquired bool
	if try {
		if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, key).Scan(&acquired); err != nil {
			poisonSlot(conn)
			return nil, err
		}
		if !acquired {
			// Clean connection remains safe to return to the class pool.
			r.putIdle(class, conn)
			releaseSlot()
			return nil, nil
		}
	} else {
		if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, key); err != nil {
			poisonSlot(conn)
			return nil, err
		}
	}
	return &advisoryLock{reserve: r, class: class, conn: conn, key: key, ctx: ctx}, nil
}

func (r *lockReserve) putIdle(class lockClass, conn *pgx.Conn) {
	if r.isClosed() {
		_ = conn.Close(context.Background())
		return
	}
	if class == lockClassMaintenance {
		select {
		case r.maintenanceIdle <- conn:
		default:
			_ = conn.Close(context.Background())
		}
		return
	}
	select {
	case r.requestIdle <- conn:
	default:
		_ = conn.Close(context.Background())
	}
}

func (r *lockReserve) isClosed() bool {
	r.closeMu.Lock()
	defer r.closeMu.Unlock()
	return r.closed
}

func (r *lockReserve) close() {
	r.closeMu.Lock()
	if r.closed {
		r.closeMu.Unlock()
		return
	}
	r.closed = true
	conns := r.closeAll
	r.closeAll = nil
	r.closeMu.Unlock()
	for {
		select {
		case conn := <-r.maintenanceIdle:
			if conn != nil {
				_ = conn.Close(context.Background())
			}
		case conn := <-r.requestIdle:
			if conn != nil {
				_ = conn.Close(context.Background())
			}
		default:
			for _, conn := range conns {
				_ = conn.Close(context.Background())
			}
			return
		}
	}
}

func (l *advisoryLock) poison() {
	l.poisoned = true
}

// release unlocks and returns the connection to the reserve only after a clean
// unlock. Context cancellation, panic poisoning, or unlock failure closes the
// connection so a canceled request cannot poison a reused reserve connection.
func (l *advisoryLock) release() {
	if l == nil || l.released {
		return
	}
	l.released = true
	unlockCtx := l.ctx
	if l.poisoned || unlockCtx == nil || unlockCtx.Err() != nil {
		_ = l.conn.Close(context.Background())
		l.reserve.releaseToken(l.class)
		return
	}
	unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(l.ctx), 5*time.Second)
	defer cancel()
	var ok bool
	err := l.conn.QueryRow(unlockCtx, `SELECT pg_advisory_unlock($1)`, l.key).Scan(&ok)
	if err != nil || !ok {
		_ = l.conn.Close(context.Background())
		l.reserve.releaseToken(l.class)
		return
	}
	l.reserve.putIdle(l.class, l.conn)
	l.reserve.releaseToken(l.class)
}

func (r *lockReserve) releaseToken(class lockClass) {
	if class == lockClassMaintenance {
		r.maintenanceTokens <- struct{}{}
		return
	}
	r.requestTokens <- struct{}{}
}

// withLock runs fn while holding key, poisoning the reserve connection on
// panic so a crashed critical section never returns a lock-bearing connection.
func (r *lockReserve) withLock(ctx context.Context, class lockClass, key int64, try bool, timeout time.Duration, fn func() error) (holding bool, err error) {
	lock, err := r.acquire(ctx, class, key, try, timeout)
	if err != nil || lock == nil {
		return false, err
	}
	defer func() {
		if rec := recover(); rec != nil {
			lock.poison()
			lock.release()
			panic(rec)
		}
		lock.release()
	}()
	return true, fn()
}

func applyDialKeepalive(cfg *pgx.ConnConfig) {
	cfg.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		dialer := &net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
			KeepAliveConfig: net.KeepAliveConfig{
				Enable:   true,
				Idle:     30 * time.Second,
				Interval: 10 * time.Second,
				Count:    3,
			},
		}
		return dialer.DialContext(ctx, network, addr)
	}
	if cfg.RuntimeParams == nil {
		cfg.RuntimeParams = map[string]string{}
	}
	if _, ok := cfg.RuntimeParams["idle_in_transaction_session_timeout"]; !ok {
		cfg.RuntimeParams["idle_in_transaction_session_timeout"] = "30000"
	}
}
