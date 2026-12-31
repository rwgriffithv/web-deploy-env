// Package settings owns the auth service's runtime policy stored in
// PostgreSQL. Environment values seed the first boot only; afterwards the
// database is authoritative. Replicas keep an immutable snapshot and use
// LISTEN/NOTIFY invalidation plus a 60 s content-digest fallback resync.
package settings

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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

	"github.com/jackc/pgx/v5"

	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/store"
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
	{Key: "session_idle_ttl_seconds", Label: "Session idle lifetime", Default: 1800, Min: 60, Max: 86400, Unit: "seconds"},
	{Key: "session_absolute_ttl_seconds", Label: "Session absolute lifetime", Default: 43200, Min: 300, Max: 2592000, Unit: "seconds"},
	{Key: "session_touch_interval_seconds", Label: "Session last-seen write interval", Default: 60, Min: 0, Max: 3600, Unit: "seconds"},
	{Key: "access_ttl_seconds", Label: "Access token lifetime", Default: 900, Min: 300, Max: 3600, Unit: "seconds"},
	{Key: "clock_skew_seconds", Label: "Token clock skew tolerance", Default: 60, Min: 0, Max: 300, Unit: "seconds"},
	{Key: "token_ttl_seconds", Label: "Default account-token lifetime", Default: 3600, Min: 60, Max: 3600, Unit: "seconds"},
	{Key: "capability_default_ttl_seconds", Label: "Default capability lifetime", Default: 300, Min: 60, Max: 3600, Unit: "seconds"},
	{Key: "capability_max_ttl_seconds", Label: "Maximum capability lifetime", Default: 172800, Min: 60, Max: 172800, Unit: "seconds"},
	{Key: "capability_mint_rate_limit_per_client", Label: "Capability mints per client/purpose", Default: 60, Min: 1, Max: 100000, Unit: "req/window"},
	{Key: "capability_introspect_rate_limit_per_client", Label: "Capability introspection requests per client", Default: 600, Min: 1, Max: 100000, Unit: "req/window"},
	{Key: "access_introspect_rate_limit_per_client", Label: "Access introspection requests per client", Default: 600, Min: 1, Max: 100000, Unit: "req/window"},
	{Key: "access_token_mint_rate_limit_per_session", Label: "Access-token mints per session", Default: 60, Min: 1, Max: 100000, Unit: "req/window"},
	{Key: "password_min_length", Label: "Minimum password length", Default: 8, Min: 1, Max: 128},
	{Key: "password_concurrency", Label: "Password work concurrency", Default: 2, Min: 1, Max: 16, Unit: "slots"},
	{Key: "password_queue", Label: "Password work queue", Default: 8, Min: 0, Max: 128, Unit: "waiters"},
	{Key: "login_rate_limit_per_ip", Label: "Login attempts per IP", Default: 10, Min: 1, Max: 100000, Unit: "req/window"},
	{Key: "login_rate_limit_per_identifier", Label: "Failed logins per username", Default: 10, Min: 1, Max: 100000, Unit: "req/window"},
	{Key: "token_confirm_rate_limit_per_ip", Label: "Token confirm attempts per IP", Default: 30, Min: 1, Max: 100000, Unit: "req/window"},
	{Key: "change_password_rate_limit_per_ip", Label: "Password change attempts per IP", Default: 10, Min: 1, Max: 100000, Unit: "req/window"},
	{Key: "change_password_rate_limit_per_identifier", Label: "Password change failures per account", Default: 10, Min: 1, Max: 100000, Unit: "req/window"},
	{Key: "account_mutation_rate_limit_per_ip", Label: "Account mutation requests per IP", Default: 60, Min: 1, Max: 100000, Unit: "req/window"},
	{Key: "account_mutation_rate_limit_per_identifier", Label: "Account mutation requests per account", Default: 60, Min: 1, Max: 100000, Unit: "req/window"},
	{Key: "rate_limit_window_seconds", Label: "Rate limit window", Default: 60, Min: 1, Max: 3600, Unit: "seconds"},
	{Key: "rate_limit_max_entries", Label: "Rate-limit tracker capacity", Default: 10000, Min: 100, Max: 1000000},
	{Key: "audit_retention_days", Label: "Audit event retention (0 = keep forever)", Default: 365, Min: 0, Max: 3650, Unit: "days"},
	{Key: "gc_interval_hours", Label: "Maintenance GC interval (0 = off)", Default: 24, Min: 0, Max: 720, Unit: "hours"},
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

// Options tunes listener and fallback timing; zero values use the production
// defaults.
type Options struct {
	Logger           *slog.Logger
	FallbackInterval time.Duration
	ListenerBackoff  time.Duration
}

const (
	defaultFallbackInterval = 60 * time.Second
	defaultListenerBackoff  = 250 * time.Millisecond
	maxListenerBackoff      = 5 * time.Second
)

type Store struct {
	db   *store.Store
	opts Options

	current atomicPointer

	listenerWG sync.WaitGroup
	kick       chan struct{}
	fetchCh    chan struct{}
	closeOnce  sync.Once
	runCtx     context.Context
	cancel     context.CancelFunc
}

// atomicPointer stores an immutable *snapshot.
type atomicPointer struct {
	mu  sync.RWMutex
	cur *snapshot
}

func (a *atomicPointer) Load() *snapshot {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.cur
}

func (a *atomicPointer) Store(v *snapshot) {
	a.mu.Lock()
	a.cur = v
	a.mu.Unlock()
}

// New initializes schema if needed, seeds absent rows from raw env values, and
// loads the committed snapshot. The settings listener/fallback loops start
// immediately.
func New(ctx context.Context, db *store.Store, seeds map[string]string) (*Store, error) {
	return NewWithOptions(ctx, db, seeds, Options{})
}

func NewWithOptions(ctx context.Context, db *store.Store, seeds map[string]string, opts Options) (*Store, error) {
	if db == nil {
		return nil, errors.New("settings store is required")
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if opts.FallbackInterval <= 0 {
		opts.FallbackInterval = defaultFallbackInterval
	}
	if opts.ListenerBackoff <= 0 {
		opts.ListenerBackoff = defaultListenerBackoff
	}
	if err := db.Startup(ctx, nil); err != nil {
		return nil, err
	}
	// Validate seeds and insert only absent keys under the version lock.
	seedUpdates := map[string]string{}
	for _, def := range definitions {
		raw := strings.TrimSpace(seeds[def.Key])
		value := def.Default
		if raw != "" {
			parsed, err := strconv.Atoi(raw)
			if err != nil || parsed < def.Min || parsed > def.Max {
				return nil, fmt.Errorf("invalid seed for %s: must be an integer within %d-%d", def.Key, def.Min, def.Max)
			}
			value = parsed
		}
		seedUpdates[def.Key] = strconv.Itoa(value)
	}
	if _, _, err := db.UpdateSettings(ctx, func(current map[string]string) (map[string]string, error) {
		updates := map[string]string{}
		values := make(map[string]int, len(definitions))
		for _, def := range definitions {
			raw, ok := current[def.Key]
			if !ok {
				raw = seedUpdates[def.Key]
				updates[def.Key] = raw
			}
			value, err := parseStored(def, raw)
			if err != nil {
				return nil, err
			}
			values[def.Key] = value
		}
		if err := validateValues(values); err != nil {
			return nil, err
		}
		return updates, nil
	}); err != nil {
		return nil, err
	}
	version, raw, err := db.LoadSettingsSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	values, err := parseSnapshot(raw)
	if err != nil {
		return nil, err
	}
	if err := validateValues(values); err != nil {
		return nil, err
	}
	runCtx, cancel := context.WithCancel(ctx)
	s := &Store{
		db:      db,
		opts:    opts,
		kick:    make(chan struct{}, 1),
		fetchCh: make(chan struct{}, 1),
		runCtx:  runCtx,
		cancel:  cancel,
	}
	s.current.Store(&snapshot{version: version, digest: digestRaw(raw), values: values})
	s.listenerWG.Add(2)
	go s.listenerLoop()
	go s.fallbackLoop()
	return s, nil
}

func parseStored(def Definition, raw string) (int, error) {
	value, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("stored setting %s is not an integer", def.Key)
	}
	if value < def.Min || value > def.Max {
		return 0, fmt.Errorf("stored setting %s is outside %d-%d", def.Key, def.Min, def.Max)
	}
	return value, nil
}

func parseSnapshot(raw map[string]string) (map[string]int, error) {
	values := make(map[string]int, len(definitions))
	for _, def := range definitions {
		stored, ok := raw[def.Key]
		if !ok {
			return nil, fmt.Errorf("stored setting %s is missing", def.Key)
		}
		value, err := parseStored(def, stored)
		if err != nil {
			return nil, err
		}
		values[def.Key] = value
	}
	return values, nil
}

func validateValues(values map[string]int) error {
	if values["session_idle_ttl_seconds"] > values["session_absolute_ttl_seconds"] {
		return errors.New("session_idle_ttl_seconds must not exceed session_absolute_ttl_seconds")
	}
	if values["session_touch_interval_seconds"] > values["session_idle_ttl_seconds"] {
		return errors.New("session_touch_interval_seconds must not exceed session_idle_ttl_seconds")
	}
	if values["capability_default_ttl_seconds"] > values["capability_max_ttl_seconds"] {
		return errors.New("capability_default_ttl_seconds must not exceed capability_max_ttl_seconds")
	}
	return nil
}

func digestRaw(raw map[string]string) string {
	keys := make([]string, 0, len(raw))
	for key := range raw {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, key := range keys {
		b.WriteString(key)
		b.WriteByte('=')
		b.WriteString(raw[key])
		b.WriteByte('\n')
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

// Close stops the listener/fallback goroutines.
func (s *Store) Close() {
	s.closeOnce.Do(func() {
		s.cancel()
		s.listenerWG.Wait()
	})
}

func (s *Store) Get(key string) int {
	snap := s.current.Load()
	value, ok := snap.values[key]
	if !ok {
		panic("unknown setting: " + key)
	}
	return value
}

func (s *Store) All() map[string]int {
	snap := s.current.Load()
	out := make(map[string]int, len(snap.values))
	for key, value := range snap.values {
		out[key] = value
	}
	return out
}

func (s *Store) Definitions() []Definition {
	return append([]Definition(nil), definitions...)
}

// Maximum returns the largest value the settings table permits for key.
func Maximum(key string) int {
	def, ok := definition(key)
	if !ok {
		panic("unknown setting: " + key)
	}
	return def.Max
}

type Patch map[string]json.RawMessage

func (s *Store) Update(ctx context.Context, patch Patch) (map[string]int, error) {
	type change struct {
		key   string
		value int
	}
	changes := make([]change, 0, len(patch))
	for key, raw := range patch {
		def, ok := definition(key)
		if !ok {
			return nil, apierr.New(400, "unknown_setting: "+key)
		}
		number, ok := toFloat(raw)
		if !ok || math.IsNaN(number) || math.IsInf(number, 0) || math.Trunc(number) != number ||
			number < float64(def.Min) || number > float64(def.Max) {
			return nil, apierr.New(400, "invalid_setting: "+key+" ("+strconv.Itoa(def.Min)+"-"+strconv.Itoa(def.Max)+")")
		}
		changes = append(changes, change{key: key, value: int(number)})
	}
	if len(changes) == 0 {
		return nil, apierr.New(400, "no_settings_provided")
	}
	_, fresh, err := s.db.UpdateSettings(ctx, func(current map[string]string) (map[string]string, error) {
		values := make(map[string]int, len(definitions))
		for _, def := range definitions {
			if raw, ok := current[def.Key]; ok {
				parsed, err := parseStored(def, raw)
				if err != nil {
					return nil, err
				}
				values[def.Key] = parsed
			}
		}
		for _, item := range changes {
			values[item.key] = item.value
		}
		if err := validateValues(values); err != nil {
			return nil, apierr.New(400, err.Error())
		}
		updates := make(map[string]string, len(changes))
		for _, item := range changes {
			updates[item.key] = strconv.Itoa(item.value)
		}
		return updates, nil
	})
	if err != nil {
		return nil, err
	}
	values, err := parseSnapshot(fresh)
	if err != nil {
		return nil, err
	}
	s.swap(fresh, values)
	out := make(map[string]int, len(values))
	for key, value := range values {
		out[key] = value
	}
	return out, nil
}

func (s *Store) swap(raw map[string]string, values map[string]int) {
	digest := digestRaw(raw)
	if cur := s.current.Load(); cur != nil && cur.digest == digest {
		return
	}
	s.current.Store(&snapshot{digest: digest, values: values})
}

func (s *Store) reload(ctx context.Context) error {
	ver, raw, err := s.db.LoadSettingsSnapshot(ctx)
	if err != nil {
		return err
	}
	values, err := parseSnapshot(raw)
	if err != nil {
		return err
	}
	if err := validateValues(values); err != nil {
		return err
	}
	s.current.Store(&snapshot{version: ver, digest: digestRaw(raw), values: values})
	return nil
}

func (s *Store) listenerLoop() {
	defer s.listenerWG.Done()
	for {
		if s.runCtx.Err() != nil {
			return
		}
		conn, err := s.db.ConnectListener(s.runCtx)
		if err != nil {
			if !sleepCtx(s.runCtx, s.opts.ListenerBackoff) {
				return
			}
			continue
		}
		if _, err := conn.Exec(s.runCtx, "LISTEN settings_changed"); err != nil {
			_ = conn.Close(context.Background())
			if !sleepCtx(s.runCtx, s.opts.ListenerBackoff) {
				return
			}
			continue
		}
		if err := s.reload(s.runCtx); err != nil {
			_ = conn.Close(context.Background())
			if !sleepCtx(s.runCtx, s.opts.ListenerBackoff) {
				return
			}
			continue
		}
		for s.runCtx.Err() == nil {
			notifCtx, cancel := context.WithTimeout(s.runCtx, 30*time.Second)
			_, err := conn.WaitForNotification(notifCtx)
			cancel()
			if err == nil {
				select {
				case s.fetchCh <- struct{}{}:
				default:
				}
				continue
			}
			if notifCtx.Err() != nil && s.runCtx.Err() == nil {
				continue
			}
			break
		}
		_ = conn.Close(context.Background())
		if !sleepCtx(s.runCtx, s.opts.ListenerBackoff) {
			return
		}
	}
}

func (s *Store) fallbackLoop() {
	defer s.listenerWG.Done()
	ticker := time.NewTicker(s.opts.FallbackInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.runCtx.Done():
			return
		case <-s.fetchCh:
			if err := s.reload(s.runCtx); err != nil {
				s.opts.Logger.Warn("settings reload failed", "err", err)
			}
		case <-ticker.C:
			jitter := time.Duration(rand.Int64N(int64(5 * time.Second)))
			if !sleepCtx(s.runCtx, jitter) {
				return
			}
			if err := s.reload(s.runCtx); err != nil {
				s.opts.Logger.Warn("settings fallback resync failed", "err", err)
			}
		}
	}
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func toFloat(raw json.RawMessage) (float64, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] == '"' {
		return 0, false
	}
	var number json.Number
	if err := json.Unmarshal(trimmed, &number); err != nil {
		return 0, false
	}
	parsed, err := strconv.ParseFloat(number.String(), 64)
	return parsed, err == nil
}

// Keep pgx import if listener code is trimmed by build tags.
var _ = pgx.ErrNoRows
