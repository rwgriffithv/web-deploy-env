// Package settings owns the message service's runtime policy stored in
// PostgreSQL. Environment values seed the first boot only; the database is
// authoritative afterwards. Replicas keep an immutable local snapshot and use
// LISTEN/NOTIFY invalidation plus a 60 s content-digest fallback resync.
package settings

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"math/rand/v2"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/store"
)

type Definition struct {
	Key     string `json:"key"`
	Label   string `json:"label"`
	Default int    `json:"default"`
	Min     int    `json:"min"`
	Max     int    `json:"max"`
	Unit    string `json:"unit,omitempty"`
}

var definitions = []Definition{
	{Key: "rate_limit_send", Label: "Messages sent per principal", Default: 30, Min: 1, Max: 100000, Unit: "req/window"},
	{Key: "rate_limit_send_global", Label: "Messages sent globally", Default: 300, Min: 1, Max: 100000, Unit: "req/window"},
	{Key: "rate_limit_read", Label: "Inbox/outbox requests per principal", Default: 120, Min: 1, Max: 100000, Unit: "req/window"},
	{Key: "rate_limit_address", Label: "Address and preference writes per principal", Default: 10, Min: 1, Max: 10000, Unit: "req/window"},
	{Key: "rate_limit_gc", Label: "Maintenance GC runs per service token", Default: 2, Min: 1, Max: 1000, Unit: "req/window"},
	{Key: "rate_limit_settings_write", Label: "Settings updates per service token", Default: 10, Min: 1, Max: 1000, Unit: "req/window"},
	{Key: "rate_limit_window_seconds", Label: "Rate limit window", Default: 60, Min: 1, Max: 3600, Unit: "seconds"},
	{Key: "rate_limit_max_entries", Label: "Rate limit tracked principals", Default: 10000, Min: 100, Max: 1000000},
	{Key: "soft_delete_retention_days", Label: "Soft-deleted delivery retention", Default: 90, Min: 1, Max: 3650, Unit: "days"},
	{Key: "delivery_max_age_days", Label: "Automatic delivery max age (0 = disabled)", Default: 0, Min: 0, Max: 3650, Unit: "days"},
	{Key: "idempotency_tombstone_days", Label: "Idempotency tombstone retention", Default: 30, Min: 0, Max: 3650, Unit: "days"},
	{Key: "email_job_retention_days", Label: "Terminal email job retention", Default: 30, Min: 1, Max: 3650, Unit: "days"},
	{Key: "gc_interval_hours", Label: "Periodic GC interval (0 = off)", Default: 24, Min: 0, Max: 720, Unit: "hours"},
	{Key: "verification_resend_cooldown_seconds", Label: "Verification resend cooldown", Default: 60, Min: 0, Max: 3600, Unit: "seconds"},
	{Key: "email_max_attempts", Label: "Maximum email delivery attempts", Default: 5, Min: 1, Max: 20, Unit: "attempts"},
	{Key: "email_backoff_base_seconds", Label: "Email retry backoff base", Default: 30, Min: 1, Max: 3600, Unit: "seconds"},
	{Key: "email_backoff_max_seconds", Label: "Email retry backoff cap", Default: 3600, Min: 1, Max: 86400, Unit: "seconds"},
	{Key: "email_global_per_minute", Label: "Global email sends per minute", Default: 60, Min: 1, Max: 100000, Unit: "emails/min"},
	{Key: "email_per_recipient_per_hour", Label: "Email sends per recipient per hour", Default: 20, Min: 1, Max: 100000, Unit: "emails/hour"},
	{Key: "max_group_members", Label: "Maximum active members per group", Default: 100000, Min: 1, Max: 1000000, Unit: "members"},
	{Key: "max_group_recipients", Label: "Maximum deliveries per group/thread send or staged audience", Default: 100000, Min: 1, Max: 1000000, Unit: "recipients"},
	{Key: "max_group_batch_recipients", Label: "Maximum entries in a membership batch, recipient list, or audience batch", Default: 1000, Min: 1, Max: 10000, Unit: "entries"},
	{Key: "max_sync_recipients", Label: "Maximum deliveries in a synchronous conversation send", Default: 1000, Min: 1, Max: 10000, Unit: "recipients"},
	{Key: "fanout_batch_size", Label: "Fan-out deliveries inserted per batch", Default: 1000, Min: 1, Max: 10000, Unit: "deliveries"},
	{Key: "fanout_max_attempts", Label: "Maximum fan-out attempts before failed", Default: 5, Min: 1, Max: 20, Unit: "attempts"},
	{Key: "fanout_retry_base_seconds", Label: "Fan-out retry backoff base", Default: 30, Min: 1, Max: 3600, Unit: "seconds"},
	{Key: "fanout_retry_max_seconds", Label: "Fan-out retry backoff cap", Default: 3600, Min: 1, Max: 86400, Unit: "seconds"},
	{Key: "fanout_failed_retention_days", Label: "Failed fan-out retry retention", Default: 7, Min: 1, Max: 365, Unit: "days"},
	{Key: "fanout_max_pending_deliveries", Label: "Global pending fan-out delivery cap (0 = disabled)", Default: 1000000, Min: 0, Max: 100000000, Unit: "deliveries"},
	{Key: "fanout_max_pending_jobs_per_principal", Label: "Pending fan-out jobs per principal (0 = disabled)", Default: 10, Min: 0, Max: 10000, Unit: "jobs"},
	{Key: "max_open_audiences_per_principal", Label: "Open explicit audiences per creator (0 = disabled)", Default: 4, Min: 0, Max: 1000, Unit: "audiences"},
	{Key: "group_membership_retention_days", Label: "Removed membership interval retention", Default: 90, Min: 1, Max: 3650, Unit: "days"},
	{Key: "audience_retention_days", Label: "Unreferenced audience retention", Default: 90, Min: 1, Max: 3650, Unit: "days"},
	{Key: "rate_limit_group_manage", Label: "Group management writes per principal", Default: 60, Min: 1, Max: 100000, Unit: "req/window"},
	{Key: "rate_limit_group_send", Label: "Group/thread sends per principal", Default: 30, Min: 1, Max: 100000, Unit: "req/window"},
	{Key: "rate_limit_group_send_global", Label: "Group/thread sends globally", Default: 300, Min: 1, Max: 100000, Unit: "req/window"},
	{Key: "rate_limit_moderation_write", Label: "Moderation admin writes per service token", Default: 60, Min: 1, Max: 100000, Unit: "req/window"},
	{Key: "moderation_history_retention_days", Label: "Moderation history retention", Default: 365, Min: 1, Max: 3650, Unit: "days"},
}

func definition(key string) (Definition, bool) {
	for _, def := range definitions {
		if def.Key == key {
			return def, true
		}
	}
	return Definition{}, false
}

type snapshot struct {
	version int64
	digest  string
	values  map[string]int
}

// Options tunes the listener/fallback loops; zero values use the production
// contract defaults.
type Options struct {
	FallbackInterval time.Duration
	FallbackJitter   func() time.Duration
	ListenerBackoff  time.Duration
	Logger           *slog.Logger
}

const (
	defaultFallbackInterval  = 60 * time.Second
	defaultFallbackMaxJitter = 5 * time.Second
	defaultListenerBackoff   = 250 * time.Millisecond
	maxListenerBackoff       = 5 * time.Second
	notifyChannel            = "settings_changed"
)

type Store struct {
	db   *store.Store
	mu   sync.RWMutex
	snap *snapshot
	opts Options

	listenerMu     sync.Mutex
	listenerCancel context.CancelFunc
	listenerWG     sync.WaitGroup
	kick           chan struct{}
}

// New seeds absent rows from raw env values inside a version-locked
// transaction (validating every seed before writing), then loads the committed
// snapshot. The listener is started separately via StartListener.
func New(ctx context.Context, db *store.Store, seeds map[string]string) (*Store, error) {
	return NewWithOptions(ctx, db, seeds, Options{})
}

func NewWithOptions(ctx context.Context, db *store.Store, seeds map[string]string, opts Options) (*Store, error) {
	if db == nil {
		return nil, errors.New("settings store is required")
	}
	if opts.FallbackInterval <= 0 {
		opts.FallbackInterval = defaultFallbackInterval
	}
	if opts.FallbackJitter == nil {
		opts.FallbackJitter = func() time.Duration {
			return time.Duration(rand.Int64N(int64(defaultFallbackMaxJitter) + 1))
		}
	}
	if opts.ListenerBackoff <= 0 {
		opts.ListenerBackoff = defaultListenerBackoff
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if err := seedAbsent(ctx, db, seeds); err != nil {
		return nil, err
	}
	fetched, err := db.FetchSettingsSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	values, err := parseSnapshotValues(fetched.Values)
	if err != nil {
		return nil, err
	}
	s := &Store{
		db:   db,
		snap: &snapshot{version: fetched.Version, digest: fetched.Digest, values: values},
		opts: opts,
		kick: make(chan struct{}, 1),
	}
	return s, nil
}

func parseSnapshotValues(raw map[string]string) (map[string]int, error) {
	values := make(map[string]int, len(definitions))
	for _, def := range definitions {
		stored, ok := raw[def.Key]
		if !ok {
			return nil, fmt.Errorf("setting %s: missing stored value", def.Key)
		}
		parsed, err := strconv.Atoi(stored)
		if err != nil {
			return nil, fmt.Errorf("setting %s: invalid stored value %q", def.Key, stored)
		}
		values[def.Key] = clamp(def, parsed)
	}
	return values, nil
}

func clamp(def Definition, value int) int {
	if value < def.Min {
		return def.Min
	}
	if value > def.Max {
		return def.Max
	}
	return value
}

// SeedTx validates all env seeds and inserts only absent setting rows in the
// caller-owned startup transaction. Stored values are also validated.
func SeedTx(ctx context.Context, tx *sql.Tx, seeds map[string]string) error {
	pending := map[string]string{}
	for _, def := range definitions {
		var existing string
		err := tx.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = $1`, def.Key).Scan(&existing)
		switch {
		case err == nil:
			if _, err := strconv.Atoi(existing); err != nil {
				return fmt.Errorf("setting %s: invalid stored value %q", def.Key, existing)
			}
			continue
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		value := def.Default
		if raw := seeds[def.Key]; raw != "" {
			parsed, err := strconv.Atoi(raw)
			if err != nil {
				return fmt.Errorf("setting %s: invalid seed %q", def.Key, raw)
			}
			value = parsed
		}
		value = clamp(def, value)
		pending[def.Key] = strconv.Itoa(value)
	}
	if len(pending) == 0 {
		return nil
	}
	return store.SeedSettingsTx(ctx, tx, pending)
}

func seedAbsent(ctx context.Context, db *store.Store, seeds map[string]string) error {
	// Validate raw seeds before opening a transaction so invalid input never
	// writes a partial seed set.
	for key, raw := range seeds {
		if raw == "" {
			continue
		}
		if _, ok := definition(key); !ok {
			continue
		}
		if _, err := strconv.Atoi(raw); err != nil {
			return fmt.Errorf("setting %s: invalid seed %q", key, raw)
		}
	}
	tx, err := db.BeginSettingsInitTx(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SET LOCAL lock_timeout = '5s'`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `SET LOCAL statement_timeout = '15s'`); err != nil {
		return err
	}
	if err := SeedTx(ctx, tx, seeds); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) Get(key string) int {
	snap := s.current()
	value, ok := snap.values[key]
	if !ok {
		panic("unknown setting: " + key)
	}
	return value
}

func (s *Store) current() *snapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.snap
}

func (s *Store) All() map[string]int {
	snap := s.current()
	out := make(map[string]int, len(snap.values))
	for key, value := range snap.values {
		out[key] = value
	}
	return out
}

// VersionAndDigest reports the active snapshot generation for diagnostics and
// tests.
func (s *Store) VersionAndDigest() (int64, string) {
	snap := s.current()
	return snap.version, snap.digest
}

func (s *Store) Definitions() []Definition {
	out := make([]Definition, 0, len(definitions))
	out = append(out, definitions...)
	return out
}

// Patch is a dynamic settings update: setting names mapped to their raw JSON
// values. The keys are caller-defined, matching the documented settings-map
// exception.
type Patch map[string]any

func (s *Store) Update(ctx context.Context, patch Patch) (map[string]int, error) {
	updates := make(map[string]string, len(patch))
	for key, raw := range patch {
		def, ok := definition(key)
		if !ok {
			return nil, apierr.New(400, "invalid_setting")
		}
		number, ok := toNumber(raw)
		if !ok || math.IsNaN(number) || math.IsInf(number, 0) ||
			number != math.Trunc(number) ||
			number < float64(def.Min) || number > float64(def.Max) {
			return nil, apierr.New(400, "invalid_setting")
		}
		updates[key] = strconv.Itoa(int(math.Round(number)))
	}
	if len(updates) == 0 {
		return nil, apierr.New(400, "invalid_setting")
	}
	version, current, err := s.db.UpdateSettingsTx(ctx, func(current map[string]string) (map[string]string, error) {
		if _, err := parseSnapshotValues(current); err != nil {
			return nil, err
		}
		return updates, nil
	})
	if err != nil {
		return nil, err
	}
	values, err := parseSnapshotValues(current)
	if err != nil {
		return nil, err
	}
	digest := canonicalDigest(current)
	s.swap(&snapshot{version: version, digest: digest, values: values})
	out := make(map[string]int, len(values))
	for key, value := range values {
		out[key] = value
	}
	return out, nil
}

func canonicalDigest(raw map[string]string) string {
	keys := make([]string, 0, len(raw))
	for key := range raw {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var canonical strings.Builder
	for _, key := range keys {
		canonical.WriteString(key)
		canonical.WriteByte('=')
		canonical.WriteString(raw[key])
		canonical.WriteByte('\n')
	}
	sum := sha256.Sum256([]byte(canonical.String()))
	return hex.EncodeToString(sum[:])
}

func (s *Store) swap(next *snapshot) {
	s.mu.Lock()
	s.snap = next
	s.mu.Unlock()
}

// StartListener starts the dedicated LISTEN connection loop and the
// independent 60 s fallback resync loop. Idempotent; Close stops both.
func (s *Store) StartListener(ctx context.Context) {
	s.listenerMu.Lock()
	if s.listenerCancel != nil {
		s.listenerMu.Unlock()
		return
	}
	loopCtx, cancel := context.WithCancel(ctx)
	s.listenerCancel = cancel
	s.listenerWG.Add(2)
	go func() {
		defer s.listenerWG.Done()
		s.listenerLoop(loopCtx)
	}()
	go func() {
		defer s.listenerWG.Done()
		s.fallbackLoop(loopCtx)
	}()
	s.listenerMu.Unlock()
	// Always load at least once after start to pair connect/listen/fetch.
	s.signalReload()
}

// Close stops the listener and fallback loops. It does not close the DB.
func (s *Store) Close() error {
	s.listenerMu.Lock()
	cancel := s.listenerCancel
	s.listenerCancel = nil
	s.listenerMu.Unlock()
	if cancel != nil {
		cancel()
	}
	done := make(chan struct{})
	go func() {
		s.listenerWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
	}
	return nil
}

func (s *Store) signalReload() {
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

func (s *Store) listenerLoop(ctx context.Context) {
	backoff := s.opts.ListenerBackoff
	for ctx.Err() == nil {
		conn, err := s.db.ConnectListener(ctx)
		if err != nil {
			s.opts.Logger.Warn("settings listener connect failed", "err", err)
			s.sleepBackoff(ctx, backoff)
			backoff = minDuration(backoff*2, maxListenerBackoff)
			continue
		}
		if _, err := conn.Exec(ctx, "LISTEN "+notifyChannel); err != nil {
			_ = conn.Close(context.Background())
			s.opts.Logger.Warn("settings listener LISTEN failed", "err", err)
			s.sleepBackoff(ctx, backoff)
			backoff = minDuration(backoff*2, maxListenerBackoff)
			continue
		}
		backoff = s.opts.ListenerBackoff
		// connect -> LISTEN -> fetch (unconditional reload on every (re)connect).
		s.signalReload()
		// Fetch loop is shared; start a worker to process coalesced wakes.
		fetchDone := make(chan struct{})
		fetchCtx, stopFetch := context.WithCancel(ctx)
		go func() {
			defer close(fetchDone)
			s.fetchWorker(fetchCtx)
		}()
		for ctx.Err() == nil {
			notification, err := conn.WaitForNotification(fetchCtx)
			if err != nil {
				if fetchCtx.Err() == nil {
					s.opts.Logger.Warn("settings listener disconnected", "err", err)
				}
				break
			}
			if notification != nil && notification.Channel == notifyChannel {
				s.signalReload()
			}
		}
		stopFetch()
		<-fetchDone
		_ = conn.Close(context.Background())
		if ctx.Err() == nil {
			// Reconnect with exponential backoff+jitter and unconditional reload.
			s.sleepBackoff(ctx, backoff)
			backoff = minDuration(backoff*2, maxListenerBackoff)
		}
	}
}

// fetchWorker consumes coalesced wake signals for one listener generation.
// Any wake arriving while a fetch is in flight remains buffered (or is
// coalesced to one pending wake), so no notification can be lost.
func (s *Store) fetchWorker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.kick:
			// Initial wake after connect/reconnect forces an unconditional swap.
			s.resync(ctx, true)
		}
	}
}

func (s *Store) fallbackLoop(ctx context.Context) {
	for {
		delay := s.opts.FallbackInterval + s.opts.FallbackJitter()
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		if ctx.Err() != nil {
			return
		}
		s.resync(ctx, false)
	}
}

func (s *Store) resync(ctx context.Context, unconditional bool) {
	fetched, err := s.db.FetchSettingsSnapshot(ctx)
	if err != nil {
		if ctx.Err() == nil {
			s.opts.Logger.Warn("settings snapshot fetch failed", "err", err)
		}
		return
	}
	values, err := parseSnapshotValues(fetched.Values)
	if err != nil {
		s.opts.Logger.Warn("settings snapshot validation failed", "err", err)
		return
	}
	current := s.current()
	if !unconditional && fetched.Digest == current.digest {
		return
	}
	// Dedupe is by content digest, never version ordering: version reuse
	// after failover/PITR regression still swaps because the digest differs.
	s.swap(&snapshot{version: fetched.Version, digest: fetched.Digest, values: values})
}

func (s *Store) sleepBackoff(ctx context.Context, delay time.Duration) {
	if delay <= 0 {
		delay = defaultListenerBackoff
	}
	jitter := time.Duration(rand.Int64N(int64(delay/2) + 1))
	select {
	case <-time.After(delay + jitter):
	case <-ctx.Done():
	}
}

func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}

// toNumber accepts JSON numbers and numeric strings, mirroring the other
// Go services' settings API.
func toNumber(raw any) (float64, bool) {
	switch value := raw.(type) {
	case float64:
		return value, true
	case string:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		return parsed, err == nil
	default:
		return 0, false
	}
}
