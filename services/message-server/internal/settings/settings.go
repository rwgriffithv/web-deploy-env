// Package settings owns the message service's runtime policy stored in SQLite.
// Environment values seed the first boot only; the database is authoritative
// afterwards.
package settings

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"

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

type Store struct {
	mu     sync.RWMutex
	db     *store.Store
	values map[string]int
}

// New seeds absent rows from raw env values, then loads stored values.
// Invalid seed or stored text fails startup; out-of-range values clamp to the
// definition bounds, matching media-server. All seeds are validated before
// any row is written so a failed startup never leaves a partial seed set.
func New(ctx context.Context, db *store.Store, seeds map[string]string) (*Store, error) {
	values := make(map[string]int, len(definitions))
	pending := make(map[string]string)
	for _, def := range definitions {
		existing, err := db.GetSetting(ctx, def.Key)
		if err != nil {
			return nil, err
		}
		if existing != nil {
			parsed, err := strconv.Atoi(*existing)
			if err != nil {
				return nil, fmt.Errorf("setting %s: invalid stored value %q", def.Key, *existing)
			}
			values[def.Key] = clamp(def, parsed)
			continue
		}
		value := def.Default
		if raw := seeds[def.Key]; raw != "" {
			parsed, err := strconv.Atoi(raw)
			if err != nil {
				return nil, fmt.Errorf("setting %s: invalid seed %q", def.Key, raw)
			}
			value = parsed
		}
		value = clamp(def, value)
		values[def.Key] = value
		pending[def.Key] = strconv.Itoa(value)
	}
	if len(pending) > 0 {
		if err := db.SetSettings(ctx, pending); err != nil {
			return nil, err
		}
	}
	return &Store{db: db, values: values}, nil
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
	type update struct {
		key   string
		value int
	}
	updates := []update{}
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
		updates = append(updates, update{key: key, value: int(math.Round(number))})
	}
	if len(updates) == 0 {
		return nil, apierr.New(400, "invalid_setting")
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
