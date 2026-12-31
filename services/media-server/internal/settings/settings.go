// Package settings owns the media service's runtime policy stored in
// PostgreSQL. Environment values seed the first boot only; replicas keep an
// immutable snapshot and use LISTEN/NOTIFY invalidation plus a 60 s
// content-digest fallback resync.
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

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/store"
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
	{Key: "rate_limit_public", Label: "Public read requests per IP", Default: 240, Min: 1, Max: 100000, Unit: "req/window"},
	{Key: "rate_limit_private", Label: "Private read requests per IP", Default: 60, Min: 1, Max: 100000, Unit: "req/window"},
	{Key: "rate_limit_upload", Label: "Upload requests per IP", Default: 20, Min: 1, Max: 100000, Unit: "req/window"},
	{Key: "rate_limit_api", Label: "Internal API requests per IP", Default: 120, Min: 1, Max: 100000, Unit: "req/window"},
	{Key: "rate_limit_gc", Label: "Maintenance GC runs per IP", Default: 2, Min: 1, Max: 1000, Unit: "req/window"},
	{Key: "rate_limit_settings_write", Label: "Settings updates per IP", Default: 10, Min: 1, Max: 1000, Unit: "req/window"},
	{Key: "rate_limit_window_seconds", Label: "Rate limit window", Default: 60, Min: 1, Max: 3600, Unit: "seconds"},
	{Key: "rate_limit_max_entries", Label: "Rate limit tracked IPs", Default: 10000, Min: 100, Max: 1000000},
	{Key: "max_upload_mb", Label: "Maximum upload size", Default: 100, Min: 1, Max: 10240, Unit: "MB"},
	{Key: "max_total_gb", Label: "Total storage quota (0 = unlimited)", Default: 20, Min: 0, Max: 102400, Unit: "GB"},
	{Key: "private_url_ttl", Label: "Max private capability lifetime", Default: 600, Min: 60, Max: 3600, Unit: "seconds"},
	{Key: "upload_grant_max_ttl", Label: "Max upload capability lifetime", Default: 3600, Min: 60, Max: 3600, Unit: "seconds"},
	{Key: "transform_concurrency", Label: "Shared transform slots (image/poster/ingest validation)", Default: 2, Min: 1, Max: 32, Unit: "slots"},
	{Key: "transform_queue", Label: "Shared transform queue (waiters)", Default: 32, Min: 0, Max: 1024, Unit: "waiters"},
	{Key: "video_transcode_concurrency", Label: "Video transcode workers", Default: 1, Min: 1, Max: 8, Unit: "workers"},
	{Key: "video_transcode_queue", Label: "Video transcode queue cap", Default: 8, Min: 2, Max: 256, Unit: "output rows"},
	{Key: "audio_transcode_concurrency", Label: "Audio transcode workers", Default: 1, Min: 1, Max: 8, Unit: "workers"},
	{Key: "audio_transcode_queue", Label: "Audio transcode queue cap", Default: 16, Min: 2, Max: 512, Unit: "output rows"},
	{Key: "video_max_duration_seconds", Label: "Maximum video duration", Default: 120, Min: 1, Max: 3600, Unit: "seconds"},
	{Key: "video_max_long_edge", Label: "Maximum video long edge", Default: 3840, Min: 320, Max: 7680, Unit: "pixels"},
	{Key: "video_max_short_edge", Label: "Maximum video short edge", Default: 2160, Min: 240, Max: 4320, Unit: "pixels"},
	{Key: "audio_max_duration_seconds", Label: "Maximum audio duration", Default: 600, Min: 1, Max: 3600, Unit: "seconds"},
	{Key: "unreferenced_retention_days", Label: "Unreferenced asset retention", Default: 30, Min: 0, Max: 3650, Unit: "days"},
	{Key: "tus_expiration_hours", Label: "Abandoned upload expiration", Default: 1, Min: 1, Max: 720, Unit: "hours"},
	{Key: "orphan_grace_hours", Label: "Orphan upload grace", Default: 24, Min: 1, Max: 720, Unit: "hours"},
	{Key: "temp_file_grace_hours", Label: "Temporary file grace", Default: 24, Min: 1, Max: 720, Unit: "hours"},
	{Key: "upload_sessions_per_subject", Label: "Upload sessions per capability subject", Default: 3, Min: 1, Max: 64, Unit: "sessions"},
	{Key: "upload_sessions_total", Label: "Total active upload sessions", Default: 128, Min: 1, Max: 100000, Unit: "sessions"},
	{Key: "upload_stream_concurrency", Label: "Concurrent upload byte transfers", Default: 8, Min: 1, Max: 256, Unit: "streams"},
	{Key: "upload_rate_mb_per_min", Label: "Capability subject upload rate", Default: 120, Min: 1, Max: 10240, Unit: "MB/min"},
	{Key: "upload_rate_burst_mb", Label: "Capability subject upload burst", Default: 32, Min: 1, Max: 10240, Unit: "MB"},
	{Key: "upload_service_sessions", Label: "Internal service upload sessions", Default: 4, Min: 1, Max: 64, Unit: "sessions"},
	{Key: "upload_service_rate_mb_per_min", Label: "Internal service upload rate", Default: 240, Min: 1, Max: 10240, Unit: "MB/min"},
	{Key: "upload_service_rate_burst_mb", Label: "Internal service upload burst", Default: 64, Min: 1, Max: 10240, Unit: "MB"},
	{Key: "upload_session_retention_hours", Label: "Upload session retention", Default: 168, Min: 1, Max: 8760, Unit: "hours"},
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

type Options struct {
	Logger           *slog.Logger
	FallbackInterval time.Duration
	ListenerBackoff  time.Duration
}

const (
	defaultFallbackInterval = 60 * time.Second
	defaultListenerBackoff  = 250 * time.Millisecond
)

type snapshot struct {
	version int64
	digest  string
	values  map[string]int
}

type Store struct {
	db   *store.Store
	caps map[string]int
	opts Options

	mu  sync.RWMutex
	cur *snapshot

	runCtx    context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	fetchCh   chan struct{}
	closeOnce sync.Once
}

func New(ctx context.Context, db *store.Store, caps map[string]int, seeds map[string]string) (*Store, error) {
	return NewWithOptions(ctx, db, caps, seeds, Options{})
}

func NewWithOptions(ctx context.Context, db *store.Store, caps map[string]int, seeds map[string]string, opts Options) (*Store, error) {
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
	s := &Store{db: db, caps: caps, opts: opts, fetchCh: make(chan struct{}, 1)}
	// Validate seeds before writing.
	seedValues := map[string]string{}
	for _, def := range definitions {
		value := def.Default
		if raw := strings.TrimSpace(seeds[def.Key]); raw != "" {
			parsed, err := strconv.Atoi(raw)
			if err != nil {
				return nil, fmt.Errorf("setting %s: invalid seed %q", def.Key, raw)
			}
			value = parsed
		}
		// Deployment caps apply to effective values; seed stores the raw value.
		seedValues[def.Key] = strconv.Itoa(value)
	}
	if _, _, err := db.UpdateSettings(ctx, func(current map[string]string) (map[string]string, error) {
		updates := map[string]string{}
		for _, def := range definitions {
			value, ok := current[def.Key]
			if !ok {
				updates[def.Key] = seedValues[def.Key]
				continue
			}
			if _, err := strconv.Atoi(value); err != nil {
				return nil, fmt.Errorf("setting %s: invalid stored value %q", def.Key, value)
			}
		}
		return updates, nil
	}); err != nil {
		return nil, err
	}
	ver, raw, err := db.LoadSettingsSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	values, err := s.parseSnapshot(raw)
	if err != nil {
		return nil, err
	}
	s.cur = &snapshot{version: ver, digest: digestRaw(raw), values: values}
	s.runCtx, s.cancel = context.WithCancel(ctx)
	s.wg.Add(2)
	go s.listenerLoop()
	go s.fallbackLoop()
	return s, nil
}

func (s *Store) effectiveMax(def Definition) int {
	if limit, ok := s.caps[def.Key]; ok && limit < def.Max {
		return limit
	}
	return def.Max
}

func (s *Store) clamp(def Definition, value int) int {
	maxValue := s.effectiveMax(def)
	if value < def.Min {
		return def.Min
	}
	if value > maxValue {
		return maxValue
	}
	return value
}

func (s *Store) parseSnapshot(raw map[string]string) (map[string]int, error) {
	values := make(map[string]int, len(definitions))
	for _, def := range definitions {
		stored, ok := raw[def.Key]
		if !ok {
			return nil, fmt.Errorf("stored setting %s is missing", def.Key)
		}
		parsed, err := strconv.Atoi(stored)
		if err != nil {
			return nil, fmt.Errorf("setting %s: invalid stored value %q", def.Key, stored)
		}
		values[def.Key] = s.clamp(def, parsed)
	}
	return values, nil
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

func (s *Store) Close() {
	s.closeOnce.Do(func() {
		s.cancel()
		s.wg.Wait()
	})
}

func (s *Store) Get(key string) int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	value, ok := s.cur.values[key]
	if !ok {
		panic("unknown setting: " + key)
	}
	return value
}

func (s *Store) All() map[string]int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]int, len(s.cur.values))
	for key, value := range s.cur.values {
		out[key] = value
	}
	return out
}

func (s *Store) Definitions() []Definition {
	out := make([]Definition, 0, len(definitions))
	for _, def := range definitions {
		capped := def
		capped.Max = s.effectiveMax(def)
		out = append(out, capped)
	}
	return out
}

type Patch map[string]json.RawMessage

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
	return parsed, err == nil
}

func (s *Store) Update(ctx context.Context, patch Patch) (map[string]int, error) {
	type update struct {
		key   string
		value int
	}
	updates := []update{}
	for key, raw := range patch {
		def, ok := definition(key)
		if !ok {
			return nil, apierr.New(400, "unknown_setting: "+key)
		}
		number, ok := toNumber(raw)
		maxValue := s.effectiveMax(def)
		if !ok || math.IsNaN(number) || math.IsInf(number, 0) || number < float64(def.Min) || number > float64(maxValue) {
			return nil, apierr.New(400, "invalid_setting: "+key+" ("+strconv.Itoa(def.Min)+"-"+strconv.Itoa(maxValue)+")")
		}
		updates = append(updates, update{key: key, value: int(math.Round(number))})
	}
	if len(updates) == 0 {
		return nil, apierr.New(400, "no_settings_provided")
	}
	_, fresh, err := s.db.UpdateSettings(ctx, func(current map[string]string) (map[string]string, error) {
		for key, raw := range current {
			def, ok := definition(key)
			if !ok {
				continue
			}
			if _, err := strconv.Atoi(raw); err != nil {
				return nil, fmt.Errorf("setting %s: invalid stored value", key)
			}
			_ = def
		}
		out := make(map[string]string, len(updates))
		for _, item := range updates {
			out[item.key] = strconv.Itoa(item.value)
		}
		return out, nil
	})
	if err != nil {
		return nil, err
	}
	values, err := s.parseSnapshot(fresh)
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
	s.mu.Lock()
	if s.cur != nil && s.cur.digest == digest {
		s.mu.Unlock()
		return
	}
	s.cur = &snapshot{digest: digest, values: values}
	s.mu.Unlock()
}

func (s *Store) reload(ctx context.Context) error {
	ver, raw, err := s.db.LoadSettingsSnapshot(ctx)
	if err != nil {
		return err
	}
	values, err := s.parseSnapshot(raw)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.cur = &snapshot{version: ver, digest: digestRaw(raw), values: values}
	s.mu.Unlock()
	return nil
}

func (s *Store) listenerLoop() {
	defer s.wg.Done()
	for {
		if s.runCtx.Err() != nil {
			return
		}
		conn, err := s.db.ConnectListener(s.runCtx)
		if err != nil {
			s.opts.Logger.Warn("settings listener connect failed", "err", err)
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
			nctx, cancel := context.WithTimeout(s.runCtx, 30*time.Second)
			_, err := conn.WaitForNotification(nctx)
			cancel()
			if err == nil {
				select {
				case s.fetchCh <- struct{}{}:
				default:
				}
				continue
			}
			if nctx.Err() != nil && s.runCtx.Err() == nil {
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
	defer s.wg.Done()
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
			if !sleepCtx(s.runCtx, time.Duration(rand.Int64N(int64(5*time.Second)))) {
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
