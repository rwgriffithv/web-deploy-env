// Package settings owns the runtime policy stored in SQLite. Environment
// values only seed the first boot; afterwards the database is authoritative.
package settings

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"strconv"
	"sync"

	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/store"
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
	{Key: "access_ttl_seconds", Label: "Access token lifetime", Default: 28800, Min: 60, Max: 604800, Unit: "seconds"},
	{Key: "refresh_ttl_seconds", Label: "Refresh token lifetime", Default: 2592000, Min: 3600, Max: 7776000, Unit: "seconds"},
	{Key: "token_ttl_seconds", Label: "Default account-token lifetime", Default: 3600, Min: 60, Max: 3600, Unit: "seconds"},
	{Key: "password_min_length", Label: "Minimum password length", Default: 8, Min: 1, Max: 128},
	{Key: "login_rate_limit_per_ip", Label: "Login attempts per IP", Default: 10, Min: 1, Max: 100000, Unit: "req/window"},
	{Key: "login_rate_limit_per_identifier", Label: "Login attempts per username", Default: 10, Min: 1, Max: 100000, Unit: "req/window"},
	{Key: "refresh_rate_limit_per_ip", Label: "Refresh attempts per IP", Default: 30, Min: 1, Max: 100000, Unit: "req/window"},
	{Key: "token_confirm_rate_limit_per_ip", Label: "Token confirm attempts per IP", Default: 30, Min: 1, Max: 100000, Unit: "req/window"},
	{Key: "change_password_rate_limit_per_ip", Label: "Password change attempts per IP", Default: 10, Min: 1, Max: 100000, Unit: "req/window"},
	{Key: "change_password_rate_limit_per_identifier", Label: "Password change failures per account", Default: 10, Min: 1, Max: 100000, Unit: "req/window"},
	{Key: "account_mutation_rate_limit_per_ip", Label: "Account mutation requests per IP", Default: 60, Min: 1, Max: 100000, Unit: "req/window"},
	{Key: "account_mutation_rate_limit_per_identifier", Label: "Account mutation requests per account", Default: 60, Min: 1, Max: 100000, Unit: "req/window"},
	{Key: "rate_limit_window_seconds", Label: "Rate limit window", Default: 60, Min: 1, Max: 3600, Unit: "seconds"},
	{Key: "audit_retention_days", Label: "Audit event retention (0 = keep forever)", Default: 365, Min: 0, Max: 3650, Unit: "days"},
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
// values. A row that already exists is never rewritten.
func New(ctx context.Context, db *store.Store, seeds map[string]string) (*Store, error) {
	for _, def := range definitions {
		existing, err := db.GetSetting(ctx, def.Key)
		if err != nil {
			return nil, err
		}
		if existing != nil {
			continue
		}
		raw, ok := seeds[def.Key]
		parsed := def.Default
		if ok && raw != "" {
			if n, err := strconv.Atoi(raw); err == nil {
				parsed = n
			}
		}
		if err := db.SetSetting(ctx, def.Key, strconv.Itoa(clamp(def, parsed))); err != nil {
			return nil, err
		}
	}
	s := &Store{db: db, values: map[string]int{}}
	for _, def := range definitions {
		raw, err := db.GetSetting(ctx, def.Key)
		if err != nil {
			return nil, err
		}
		value := def.Default
		if raw != nil {
			if n, err := strconv.Atoi(*raw); err == nil {
				value = n
			}
		}
		s.values[def.Key] = clamp(def, value)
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
	copyValues := make(map[string]int, len(s.values))
	for key, value := range s.values {
		copyValues[key] = value
	}
	return copyValues
}

func (s *Store) Definitions() []Definition {
	return append([]Definition(nil), definitions...)
}

// Patch is a dynamic settings update: setting names mapped to their raw JSON
// values. Update validates every key against the definition table, so a struct
// cannot model this payload.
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
		if !ok || math.IsNaN(number) || math.IsInf(number, 0) || number < float64(def.Min) || number > float64(def.Max) {
			return nil, apierr.New(400, "invalid_setting: "+key+" ("+strconv.Itoa(def.Min)+"-"+strconv.Itoa(def.Max)+")")
		}
		value := int(math.Round(number))
		updates = append(updates, update{key: key, value: value})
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
	copyValues := make(map[string]int, len(s.values))
	for key, value := range s.values {
		copyValues[key] = value
	}
	return copyValues, nil
}

// toFloat accepts JSON numbers only; numeric strings have never been valid
// setting values in this service.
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

func clamp(def Definition, value int) int {
	if value < def.Min {
		return def.Min
	}
	if value > def.Max {
		return def.Max
	}
	return value
}
