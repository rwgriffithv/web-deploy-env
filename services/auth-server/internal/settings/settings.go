// Package settings owns the runtime policy stored in SQLite. Environment
// values only seed the first boot; afterwards the database is authoritative.
package settings

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"sync"
	"time"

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
	{Key: "capability_max_ttl_seconds", Label: "Maximum capability lifetime", Default: 3600, Min: 60, Max: 86400, Unit: "seconds"},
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

type Store struct {
	mu     sync.RWMutex
	db     *store.Store
	values map[string]int
}

// New seeds absent rows from `seeds` (raw env values) and loads the stored
// values. A row that already exists is never rewritten. Invalid seeds or
// stored values fail startup instead of silently falling back or clamping.
func New(ctx context.Context, db *store.Store, seeds map[string]string) (*Store, error) {
	values := make(map[string]int, len(definitions))
	missing := make(map[string]string, len(definitions))
	for _, def := range definitions {
		existing, err := db.GetSetting(ctx, def.Key)
		if err != nil {
			return nil, err
		}
		if existing != nil {
			value, err := parseStored(def, *existing)
			if err != nil {
				return nil, err
			}
			values[def.Key] = value
			continue
		}
		value := def.Default
		if raw, ok := seeds[def.Key]; ok && raw != "" {
			parsed, err := parseSeed(def, raw)
			if err != nil {
				return nil, err
			}
			value = parsed
		}
		values[def.Key] = value
		missing[def.Key] = strconv.Itoa(value)
	}
	if err := validateValues(values); err != nil {
		return nil, err
	}
	if len(missing) > 0 {
		if err := db.SetSettings(ctx, missing, time.Now().Unix()); err != nil {
			return nil, err
		}
	}
	return &Store{db: db, values: values}, nil
}

func parseSeed(def Definition, raw string) (int, error) {
	value, err := strconv.Atoi(raw)
	if err != nil {
		return 0, errors.New("invalid seed for " + def.Key + ": must be an integer")
	}
	if value < def.Min || value > def.Max {
		return 0, errors.New("invalid seed for " + def.Key + ": must be within " +
			strconv.Itoa(def.Min) + "-" + strconv.Itoa(def.Max))
	}
	return value, nil
}

func parseStored(def Definition, raw string) (int, error) {
	value, err := strconv.Atoi(raw)
	if err != nil {
		return 0, errors.New("stored setting " + def.Key + " is not an integer")
	}
	if value < def.Min || value > def.Max {
		return 0, errors.New("stored setting " + def.Key + " is outside " +
			strconv.Itoa(def.Min) + "-" + strconv.Itoa(def.Max))
	}
	return value, nil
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
	copyValues := make(map[string]int, len(s.values))
	for key, value := range s.values {
		copyValues[key] = value
	}
	return copyValues
}

func (s *Store) Definitions() []Definition {
	return append([]Definition(nil), definitions...)
}

// Maximum returns the largest value the settings table permits for key. It is
// used where a conservative bound must outlive a later downward setting change.
func Maximum(key string) int {
	def, ok := definition(key)
	if !ok {
		panic("unknown setting: " + key)
	}
	return def.Max
}

// Patch is a dynamic settings update: setting names mapped to their raw JSON
// values. Update validates every key against the definition table.
type Patch map[string]json.RawMessage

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
		number, ok := toFloat(raw)
		if !ok || math.IsNaN(number) || math.IsInf(number, 0) || math.Trunc(number) != number ||
			number < float64(def.Min) || number > float64(def.Max) {
			return nil, apierr.New(400, "invalid_setting: "+key+" ("+strconv.Itoa(def.Min)+"-"+strconv.Itoa(def.Max)+")")
		}
		updates = append(updates, update{key: key, value: int(number)})
	}
	if len(updates) == 0 {
		return nil, apierr.New(400, "no_settings_provided")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	next := make(map[string]int, len(s.values))
	for key, value := range s.values {
		next[key] = value
	}
	for _, item := range updates {
		next[item.key] = item.value
	}
	if err := validateValues(next); err != nil {
		return nil, apierr.New(400, err.Error())
	}
	values := make(map[string]string, len(updates))
	for _, item := range updates {
		values[item.key] = strconv.Itoa(item.value)
	}
	if err := s.db.SetSettings(ctx, values, time.Now().Unix()); err != nil {
		return nil, err
	}
	s.values = next
	copyValues := make(map[string]int, len(s.values))
	for key, value := range s.values {
		copyValues[key] = value
	}
	return copyValues, nil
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
