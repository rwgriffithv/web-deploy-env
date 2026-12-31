// Package settings owns the media service's runtime policy stored in
// SQLite. Environment values seed the first boot only.
package settings

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"sync"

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

type Store struct {
	mu     sync.RWMutex
	db     *store.Store
	caps   map[string]int
	values map[string]int
}

// New seeds absent rows from raw env values, then loads the stored values.
// caps holds deployment-enforced upper bounds (e.g. max_upload_mb from
// MEDIA_MAX_UPLOAD_MB). Caps apply to both seeds and loaded rows, but the
// stored row itself is never rewritten: the effective value is bounded in
// memory so lowering an environment cap takes effect immediately.
func New(ctx context.Context, db *store.Store, caps map[string]int, seeds map[string]string) (*Store, error) {
	s := &Store{db: db, caps: caps, values: map[string]int{}}
	for _, def := range definitions {
		existing, err := db.GetSetting(ctx, def.Key)
		if err != nil {
			return nil, err
		}
		if existing != nil {
			continue
		}
		parsed := def.Default
		if raw := seeds[def.Key]; raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil {
				return nil, fmt.Errorf("setting %s: invalid seed %q", def.Key, raw)
			}
			parsed = n
		}
		if err := db.SetSetting(ctx, def.Key, strconv.Itoa(s.clamp(def, parsed))); err != nil {
			return nil, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, def := range definitions {
		raw, err := db.GetSetting(ctx, def.Key)
		if err != nil {
			return nil, err
		}
		value := def.Default
		if raw != nil {
			n, err := strconv.Atoi(*raw)
			if err != nil {
				return nil, fmt.Errorf("setting %s: invalid stored value %q", def.Key, *raw)
			}
			value = n
		}
		s.values[def.Key] = s.clamp(def, value)
	}
	return s, nil
}

func (s *Store) Get(key string) int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	value, ok := s.values[key]
	if !ok {
		panic("unknown setting: " + key)
	}
	return value
}

func (s *Store) All() map[string]int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]int, len(s.values))
	for key, value := range s.values {
		out[key] = value
	}
	return out
}

// Definitions reports each definition with its effective (capped) maximum.
func (s *Store) Definitions() []Definition {
	out := make([]Definition, 0, len(definitions))
	for _, def := range definitions {
		capped := def
		capped.Max = s.effectiveMax(def)
		out = append(out, capped)
	}
	return out
}

func (s *Store) effectiveMax(def Definition) int {
	if limit, ok := s.caps[def.Key]; ok && limit < def.Max {
		return limit
	}
	return def.Max
}

// clamp bounds a value to the definition's range and the deployment cap.
// The stored row is left untouched; only the effective in-memory value is
// reduced.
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

// Patch is a dynamic settings update: setting names mapped to their raw JSON
// values. Update validates every key against the definition table, so a struct
// cannot model this payload.
type Patch map[string]json.RawMessage

// toNumber accepts JSON numbers and numeric strings, mirroring the
// TypeScript Number coercion the service has always allowed.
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
	s.mu.Lock()
	defer s.mu.Unlock()
	values := make(map[string]string, len(updates))
	for _, item := range updates {
		values[item.key] = strconv.Itoa(item.value)
	}
	if err := s.db.SetSettings(ctx, values); err != nil {
		return nil, err
	}
	for _, item := range updates {
		s.values[item.key] = item.value
	}
	out := make(map[string]int, len(s.values))
	for key, value := range s.values {
		out[key] = value
	}
	return out, nil
}
