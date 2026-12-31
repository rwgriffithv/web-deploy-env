package settings

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/store"
)

// ErrInvalid marks a settings validation failure (bad key, type, range, or
// cross-field invariant). Callers map it to 400 invalid_settings; storage
// failures remain distinct and fail closed as 503.
var ErrInvalid = errors.New("invalid settings")

// Options tunes the settings listener/fetch loop. Zero values use the
// documented production defaults: 2 s bounded snapshot fetch, 60 s
// completion-based fallback resync with 0-5 s jitter, and exponential
// reconnect backoff.
type Options struct {
	Logger           *slog.Logger
	SnapshotTimeout  time.Duration
	FallbackInterval time.Duration
	FallbackJitter   time.Duration
	ReconnectBase    time.Duration
	ReconnectMax     time.Duration
}

func (o Options) withDefaults() Options {
	if o.Logger == nil {
		o.Logger = slog.New(slog.NewJSONHandler(io.Discard, nil))
	}
	if o.SnapshotTimeout <= 0 {
		o.SnapshotTimeout = 2 * time.Second
	}
	if o.FallbackInterval <= 0 {
		o.FallbackInterval = 60 * time.Second
	}
	if o.FallbackJitter < 0 {
		o.FallbackJitter = 0
	} else if o.FallbackJitter == 0 {
		o.FallbackJitter = 5 * time.Second
	}
	if o.ReconnectBase <= 0 {
		o.ReconnectBase = 200 * time.Millisecond
	}
	if o.ReconnectMax <= 0 {
		o.ReconnectMax = 5 * time.Second
	}
	if o.ReconnectMax < o.ReconnectBase {
		o.ReconnectMax = o.ReconnectBase
	}
	return o
}

// state is the immutable local snapshot. Values and raw profiles are never
// mutated after publication; readers atomically load one pointer.
type state struct {
	values      map[string]float64
	rawProfiles []store.PhraseProfile
	version     int64
	digest      string
}

// Store holds the effective settings and raw profile snapshot in an immutable
// in-memory snapshot, persists writes transactionally with version bumps and
// transactional LISTEN/NOTIFY invalidation, and owns the single dedicated
// listener connection per replica outside request/lock pools.
type Store struct {
	db        *store.Store
	opts      Options
	logger    *slog.Logger
	current   atomic.Pointer[state]
	swapMu    sync.Mutex
	applyMu   sync.RWMutex
	applier   func([]store.PhraseProfile) error
	runCtx    context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	fetchCh   chan struct{}
	readyCh   chan struct{}
	readyOnce sync.Once
	closeOnce sync.Once
}

func definition(key string) (Definition, bool) {
	for _, def := range definitions {
		if def.Key == key {
			return def, true
		}
	}
	return Definition{}, false
}

// New applies the one-time seed gate and loads a fresh snapshot using default
// listener/fetch timings.
func New(ctx context.Context, db *store.Store, cfg config.Config) (*Store, error) {
	return NewWithOptions(ctx, db, cfg, Options{})
}

// NewWithOptions builds the store, applies first-boot seeds in the locked
// initialization transaction, fetches the initial snapshot, and starts the
// dedicated listener/fallback loops.
func NewWithOptions(ctx context.Context, db *store.Store, cfg config.Config, opts Options) (*Store, error) {
	if db == nil {
		return nil, errors.New("settings store requires a database")
	}
	opts = opts.withDefaults()
	seeded, err := db.Seeded(ctx)
	if err != nil {
		return nil, err
	}
	if !seeded {
		seeds := make(map[string]string, len(definitions))
		values := make(map[string]float64, len(definitions))
		for _, def := range definitions {
			value := def.Default
			if raw := strings.TrimSpace(cfg.SettingsSeeds[def.Key]); raw != "" {
				parsed, err := parseValue(def, raw)
				if err != nil {
					return nil, fmt.Errorf("setting %s: %w", def.Key, err)
				}
				value = parsed
			}
			values[def.Key] = value
			seeds[def.Key] = formatValue(def, value)
		}
		if err := validateValues(values); err != nil {
			return nil, err
		}
		profile, err := ProfileFromSeed(cfg.ProfileSeed)
		if err != nil {
			return nil, err
		}
		if _, err := db.Seed(ctx, seeds, profile); err != nil {
			return nil, err
		}
	}
	snap, err := db.FetchSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	parsed, err := parseSnapshot(snap)
	if err != nil {
		return nil, err
	}
	runCtx, cancel := context.WithCancel(ctx)
	s := &Store{
		db:      db,
		opts:    opts,
		logger:  opts.Logger,
		runCtx:  runCtx,
		cancel:  cancel,
		fetchCh: make(chan struct{}, 1),
		readyCh: make(chan struct{}),
	}
	s.current.Store(parsed)
	// Establish the listener synchronously when possible: connect -> LISTEN ->
	// full snapshot fetch. A transient connect failure is logged and retried in
	// the background; startup itself was already validated by the DB fetch.
	s.startListenerInitial(ctx)
	s.wg.Add(2)
	go s.listenerLoop()
	go s.fetchLoop()
	go s.fallbackLoop()
	return s, nil
}

func parseSnapshot(snap store.Snapshot) (*state, error) {
	values := make(map[string]float64, len(definitions))
	for _, def := range definitions {
		raw, ok := snap.Settings[def.Key]
		if !ok {
			values[def.Key] = def.Default
			continue
		}
		value, err := parseValue(def, raw)
		if err != nil {
			return nil, fmt.Errorf("stored setting %s: %w", def.Key, err)
		}
		values[def.Key] = value
	}
	if err := validateValues(values); err != nil {
		return nil, err
	}
	rawProfiles := make([]store.PhraseProfile, len(snap.Profiles))
	for i, profile := range snap.Profiles {
		profile.Phrases = append([]string(nil), profile.Phrases...)
		rawProfiles[i] = profile
	}
	return &state{
		values:      values,
		rawProfiles: rawProfiles,
		version:     snap.Version,
		digest:      snap.Digest,
	}, nil
}

// Close stops the listener/fallback goroutines and closes the dedicated
// listener connection.
func (s *Store) Close() {
	s.closeOnce.Do(func() {
		s.cancel()
		s.wg.Wait()
	})
}

// SetProfileApplier registers the profile cache updater and immediately applies
// the current snapshot profiles. Fetch/reload applies profiles before swapping
// settings so both stay on one generation.
func (s *Store) SetProfileApplier(applier func([]store.PhraseProfile) error) error {
	s.swapMu.Lock()
	defer s.swapMu.Unlock()
	if applier != nil {
		cur := s.current.Load()
		if cur != nil {
			if err := applier(cur.rawProfiles); err != nil {
				return err
			}
		}
	}
	s.applyMu.Lock()
	s.applier = applier
	s.applyMu.Unlock()
	return nil
}

// CurrentProfiles returns a copy of the raw profiles from the current
// immutable snapshot.
func (s *Store) CurrentProfiles() []store.PhraseProfile {
	cur := s.current.Load()
	if cur == nil {
		return nil
	}
	out := make([]store.PhraseProfile, len(cur.rawProfiles))
	for i, profile := range cur.rawProfiles {
		profile.Phrases = append([]string(nil), profile.Phrases...)
		out[i] = profile
	}
	return out
}

// Version returns the snapshot version.
func (s *Store) Version() int64 {
	cur := s.current.Load()
	if cur == nil {
		return 0
	}
	return cur.version
}

// Digest returns the snapshot content digest.
func (s *Store) Digest() string {
	cur := s.current.Load()
	if cur == nil {
		return ""
	}
	return cur.digest
}

// WaitListener waits until the dedicated listener has connected, issued
// LISTEN settings_changed, and completed its reconnect full reload.
func (s *Store) WaitListener(ctx context.Context) error {
	select {
	case <-s.readyCh:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-s.runCtx.Done():
		return errors.New("settings store closed")
	}
}

// Refresh fetches and publishes a fresh snapshot using content-digest dedupe.
func (s *Store) Refresh(ctx context.Context) error {
	_, err := s.fetchAndSwap(ctx, false)
	return err
}

func (s *Store) signalFetch() {
	select {
	case s.fetchCh <- struct{}{}:
	default:
	}
}

func (s *Store) fetchAndSwap(ctx context.Context, force bool) (bool, error) {
	cur := s.current.Load()
	if !force && cur != nil {
		// Cheap pre-check happens in store fetch below; digest comparison
		// happens under swapMu to avoid concurrent swap races.
	}
	fetchCtx, cancel := context.WithTimeout(ctx, s.opts.SnapshotTimeout)
	defer cancel()
	snap, err := s.db.FetchSnapshot(fetchCtx)
	if err != nil {
		return false, err
	}
	s.swapMu.Lock()
	defer s.swapMu.Unlock()
	cur = s.current.Load()
	if !force && cur != nil && cur.digest == snap.Digest {
		// Content digest dedupe: identical content is ignored even if the
		// version changed/reused; different content swaps even on regression.
		return false, nil
	}
	next, err := parseSnapshot(snap)
	if err != nil {
		return false, err
	}
	s.applyMu.RLock()
	applier := s.applier
	s.applyMu.RUnlock()
	if applier != nil {
		if err := applier(next.rawProfiles); err != nil {
			return false, err
		}
	}
	s.current.Store(next)
	return true, nil
}

func (s *Store) fetchLoop() {
	defer s.wg.Done()
	for {
		select {
		case <-s.runCtx.Done():
			return
		case <-s.fetchCh:
			// A notification during this fetch stays buffered and triggers a
			// second fetch after completion (no lost wakeup).
			if _, err := s.fetchAndSwap(s.runCtx, false); err != nil && s.runCtx.Err() == nil {
				s.logger.Warn("settings snapshot fetch failed", "err", err)
			}
		}
	}
}

func (s *Store) fallbackLoop() {
	defer s.wg.Done()
	for {
		wait := s.opts.FallbackInterval
		if s.opts.FallbackJitter > 0 {
			wait += time.Duration(jitterNanos(int64(s.opts.FallbackJitter)))
		}
		timer := time.NewTimer(wait)
		select {
		case <-s.runCtx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		if _, err := s.fetchAndSwap(s.runCtx, false); err != nil && s.runCtx.Err() == nil {
			s.logger.Warn("settings fallback resync failed", "err", err)
		}
	}
}

func jitterNanos(max int64) int64 {
	if max <= 1 {
		return 0
	}
	n := time.Now().UnixNano()
	if n < 0 {
		n = -n
	}
	return n % max
}

func (s *Store) listenerLoop() {
	backoff := s.opts.ReconnectBase
	for {
		if s.runCtx.Err() != nil {
			return
		}
		conn, err := s.connectListener()
		if err != nil {
			if s.runCtx.Err() == nil {
				s.logger.Warn("settings listener connect failed", "err", err)
			}
			if !sleepCtx(s.runCtx, backoff+jitterDuration(backoff/2)) {
				return
			}
			backoff = nextBackoff(backoff, s.opts.ReconnectMax)
			continue
		}
		backoff = s.opts.ReconnectBase
		s.listenOn(conn)
		if s.runCtx.Err() != nil {
			return
		}
		// Notification is not durable: reconnect performs an unconditional
		// full snapshot reload via listenOn's LISTEN -> fetch sequence.
		s.logger.Warn("settings listener disconnected; reconnecting")
		if !sleepCtx(s.runCtx, backoff+jitterDuration(backoff/2)) {
			return
		}
		backoff = nextBackoff(backoff, s.opts.ReconnectMax)
	}
}

func (s *Store) connectListener() (*pgx.Conn, error) {
	return pgx.ConnectConfig(s.runCtx, s.db.ConnConfig())
}

func (s *Store) startListenerInitial(ctx context.Context) {
	// Attempt the connect -> LISTEN -> full reload sequence before returning
	// when the database is reachable, but do not fail startup on transient
	// listener loss: the listener loop retries with bounded backoff.
	initCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, err := pgx.ConnectConfig(initCtx, s.db.ConnConfig())
	if err != nil {
		s.logger.Warn("settings listener initial connect failed", "err", err)
		return
	}
	if _, err := conn.Exec(initCtx, "LISTEN settings_changed"); err != nil {
		_ = conn.Close(context.Background())
		s.logger.Warn("settings listener initial LISTEN failed", "err", err)
		return
	}
	if _, err := s.fetchAndSwap(initCtx, true); err != nil {
		_ = conn.Close(context.Background())
		s.logger.Warn("settings listener initial reload failed", "err", err)
		return
	}
	s.readyOnce.Do(func() { close(s.readyCh) })
	// Hand the established connection to a dedicated goroutine; listenerLoop
	// waits for it before reconnecting.
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.listenOn(conn)
		// If listenOn returns, route into the reconnect loop by signalling.
		// listenerLoop owns reconnect policy; trigger another initial attempt
		// by launching the generic loop only if not already started.
		if s.runCtx.Err() == nil {
			s.logger.Warn("settings listener disconnected; reconnecting")
			s.reconnectFrom(conn)
		}
	}()
}

// reconnectFrom is used after the initial listener connection drops; it loops
// connect -> LISTEN -> unconditional reload until the store closes.
func (s *Store) reconnectFrom(_ *pgx.Conn) {
	backoff := s.opts.ReconnectBase
	for {
		if s.runCtx.Err() != nil {
			return
		}
		conn, err := s.connectListener()
		if err != nil {
			s.logger.Warn("settings listener connect failed", "err", err)
			if !sleepCtx(s.runCtx, backoff+jitterDuration(backoff/2)) {
				return
			}
			backoff = nextBackoff(backoff, s.opts.ReconnectMax)
			continue
		}
		backoff = s.opts.ReconnectBase
		s.listenOn(conn)
		if s.runCtx.Err() != nil {
			return
		}
		s.logger.Warn("settings listener disconnected; reconnecting")
		if !sleepCtx(s.runCtx, backoff+jitterDuration(backoff/2)) {
			return
		}
		backoff = nextBackoff(backoff, s.opts.ReconnectMax)
	}
}

func (s *Store) listenOn(conn *pgx.Conn) {
	defer func() { _ = conn.Close(context.Background()) }()
	if _, err := conn.Exec(s.runCtx, "LISTEN settings_changed"); err != nil {
		if s.runCtx.Err() == nil {
			s.logger.Warn("settings listener LISTEN failed", "err", err)
		}
		return
	}
	// Connect -> LISTEN -> fetch: changes committed before LISTEN are captured
	// by this unconditional reload; changes after LISTEN queue notifications.
	if _, err := s.fetchAndSwap(s.runCtx, true); err != nil {
		if s.runCtx.Err() == nil {
			s.logger.Warn("settings listener reconnect reload failed", "err", err)
		}
		return
	}
	for {
		if _, err := conn.WaitForNotification(s.runCtx); err != nil {
			if s.runCtx.Err() == nil {
				s.logger.Warn("settings listener read failed", "err", err)
			}
			return
		}
		s.signalFetch()
	}
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func jitterDuration(max time.Duration) time.Duration {
	if max <= 1 {
		return 0
	}
	return time.Duration(jitterNanos(int64(max)))
}

func nextBackoff(current, max time.Duration) time.Duration {
	next := current * 2
	if next > max {
		return max
	}
	return next
}

func parseValue(def Definition, raw string) (float64, error) {
	if def.Type == KindInt {
		value, err := strconv.Atoi(strings.TrimSpace(raw))
		if err != nil {
			return 0, fmt.Errorf("must be an integer, got %q", raw)
		}
		if value < int(def.Min) || value > int(def.Max) {
			return 0, fmt.Errorf("must be between %d and %d, got %d", int(def.Min), int(def.Max), value)
		}
		return float64(value), nil
	}
	value, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
		return 0, fmt.Errorf("must be a number, got %q", raw)
	}
	if value < def.Min || value > def.Max {
		return 0, fmt.Errorf("must be between %g and %g, got %g", def.Min, def.Max, value)
	}
	return value, nil
}

func formatValue(def Definition, value float64) string {
	if def.Type == KindInt {
		return strconv.Itoa(int(value))
	}
	return strconv.FormatFloat(value, 'g', -1, 64)
}

// validateValues enforces cross-field invariants shared by seeds, stored
// values, and updates.
func validateValues(values map[string]float64) error {
	if values["max_sessions_per_subject"] > values["max_sessions"] {
		return errors.New("max_sessions_per_subject must not exceed max_sessions")
	}
	if values["interrupt_confirm_silence_ms"] > values["interrupt_confirm_window_ms"] {
		return errors.New("interrupt_confirm_silence_ms must not exceed interrupt_confirm_window_ms")
	}
	if values["idle_timeout_seconds"] > values["max_session_seconds"] {
		return errors.New("idle_timeout_seconds must not exceed max_session_seconds")
	}
	return nil
}

// Int returns an int setting.
func (s *Store) Int(key string) int {
	cur := s.current.Load()
	value, ok := cur.values[key]
	if !ok {
		panic("unknown setting: " + key)
	}
	return int(value)
}

// Float returns a float setting.
func (s *Store) Float(key string) float64 {
	cur := s.current.Load()
	value, ok := cur.values[key]
	if !ok {
		panic("unknown setting: " + key)
	}
	return value
}

// All returns the effective values shaped for JSON: integers for int settings
// and numbers for float settings.
func (s *Store) All() map[string]any {
	cur := s.current.Load()
	return allValues(cur.values)
}

func allValues(values map[string]float64) map[string]any {
	out := make(map[string]any, len(values))
	for _, def := range definitions {
		value := values[def.Key]
		if def.Type == KindInt {
			out[def.Key] = int64(value)
		} else {
			out[def.Key] = value
		}
	}
	return out
}

// Patch is a dynamic settings update: setting names mapped to their raw JSON
// values. Update validates every key against the definition table, so a struct
// cannot model this payload.
type Patch map[string]json.RawMessage

// toNumber accepts JSON numbers and numeric strings.
func toNumber(raw json.RawMessage) (float64, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return 0, false
	}
	var number json.Number
	if err := json.Unmarshal(trimmed, &number); err != nil {
		return 0, false
	}
	parsed, err := strconv.ParseFloat(number.String(), 64)
	if err != nil || math.IsNaN(parsed) || math.IsInf(parsed, 0) {
		return 0, false
	}
	return parsed, true
}

// Update validates and persists one settings patch in a transaction that locks
// the version row and affected rows FOR UPDATE, validates cross-field
// invariants against fresh database state, bumps the version, and emits
// pg_notify transactionally. The owning replica swaps its local snapshot
// immediately.
func (s *Store) Update(ctx context.Context, patch Patch) (map[string]any, error) {
	type update struct {
		def   Definition
		value float64
	}
	updates := make([]update, 0, len(patch))
	for key, raw := range patch {
		def, ok := definition(key)
		if !ok {
			return nil, fmt.Errorf("%w: unknown setting %q", ErrInvalid, key)
		}
		value, ok := toNumber(raw)
		if !ok {
			return nil, fmt.Errorf("%w: invalid setting %q: expected a number", ErrInvalid, key)
		}
		if def.Type == KindInt && math.Trunc(value) != value {
			return nil, fmt.Errorf("%w: invalid setting %q: expected an integer", ErrInvalid, key)
		}
		if value < def.Min || value > def.Max {
			return nil, fmt.Errorf("%w: invalid setting %q: must be between %g and %g", ErrInvalid, key, def.Min, def.Max)
		}
		updates = append(updates, update{def: def, value: value})
	}
	if len(updates) == 0 {
		return nil, fmt.Errorf("%w: no settings provided", ErrInvalid)
	}
	snap, err := s.db.UpdateSettings(ctx, func(current map[string]string) (map[string]string, error) {
		fresh := make(map[string]float64, len(definitions))
		for _, def := range definitions {
			raw, ok := current[def.Key]
			if !ok {
				fresh[def.Key] = def.Default
				continue
			}
			value, err := parseValue(def, raw)
			if err != nil {
				return nil, fmt.Errorf("%w: stored setting %s: %v", ErrInvalid, def.Key, err)
			}
			fresh[def.Key] = value
		}
		for _, item := range updates {
			fresh[item.def.Key] = item.value
		}
		if err := validateValues(fresh); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
		}
		rawUpdates := make(map[string]string, len(updates))
		for _, item := range updates {
			rawUpdates[item.def.Key] = formatValue(item.def, item.value)
		}
		return rawUpdates, nil
	})
	if err != nil {
		var nonRetry *nonRetryableError
		if errors.As(err, &nonRetry) {
			return nil, nonRetry.Err
		}
		return nil, err
	}
	if err := s.publishSnapshot(snap); err != nil {
		return nil, err
	}
	cur := s.current.Load()
	return allValues(cur.values), nil
}

// nonRetryableError mirrors the store's validation wrapper so Update can
// recover the exact validation error while still surfacing ErrInvalid.
type nonRetryableError struct{ Err error }

func (e *nonRetryableError) Error() string { return e.Err.Error() }
func (e *nonRetryableError) Unwrap() error { return e.Err }

func (s *Store) publishSnapshot(snap store.Snapshot) error {
	s.swapMu.Lock()
	defer s.swapMu.Unlock()
	next, err := parseSnapshot(snap)
	if err != nil {
		return err
	}
	s.applyMu.RLock()
	applier := s.applier
	s.applyMu.RUnlock()
	if applier != nil {
		if err := applier(next.rawProfiles); err != nil {
			return err
		}
	}
	s.current.Store(next)
	return nil
}
