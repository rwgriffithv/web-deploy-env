package settings

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"

	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/store"
)

// Store holds the effective settings in memory and persists updates
// atomically. Values are float64 internally; Kind decides how they are
// formatted and returned.
type Store struct {
	mu     sync.RWMutex
	db     *store.Store
	values map[string]float64
}

func definition(key string) (Definition, bool) {
	for _, def := range definitions {
		if def.Key == key {
			return def, true
		}
	}
	return Definition{}, false
}

// New applies the one-time seed gate and loads stored values. When the database
// has not been seeded it validates the env seeds and writes them with the
// profile seed in one transaction; afterwards env values are ignored. A
// definition row that is missing after the gate is treated as its default in
// memory and is never re-inserted.
func New(ctx context.Context, db *store.Store, cfg config.Config) (*Store, error) {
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
	return load(ctx, db)
}

func load(ctx context.Context, db *store.Store) (*Store, error) {
	stored, err := db.AllSettings(ctx)
	if err != nil {
		return nil, err
	}
	values := make(map[string]float64, len(definitions))
	for _, def := range definitions {
		raw, ok := stored[def.Key]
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
	return &Store{db: db, values: values}, nil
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
	s.mu.RLock()
	defer s.mu.RUnlock()
	value, ok := s.values[key]
	if !ok {
		panic("unknown setting: " + key)
	}
	return int(value)
}

// Float returns a float setting.
func (s *Store) Float(key string) float64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	value, ok := s.values[key]
	if !ok {
		panic("unknown setting: " + key)
	}
	return value
}

// All returns the effective values shaped for JSON: integers for int settings
// and numbers for float settings.
func (s *Store) All() map[string]any {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.allLocked()
}

func (s *Store) allLocked() map[string]any {
	out := make(map[string]any, len(s.values))
	for _, def := range definitions {
		value := s.values[def.Key]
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

// Update validates the whole patch before writing anything. Unknown keys,
// wrong types, out-of-range values, and cross-field violations leave every
// stored value unchanged.
func (s *Store) Update(ctx context.Context, patch Patch) (map[string]any, error) {
	type update struct {
		def   Definition
		value float64
	}
	updates := make([]update, 0, len(patch))
	for key, raw := range patch {
		def, ok := definition(key)
		if !ok {
			return nil, fmt.Errorf("unknown setting %q", key)
		}
		value, ok := toNumber(raw)
		if !ok {
			return nil, fmt.Errorf("invalid setting %q: expected a number", key)
		}
		if def.Type == KindInt && math.Trunc(value) != value {
			return nil, fmt.Errorf("invalid setting %q: expected an integer", key)
		}
		if value < def.Min || value > def.Max {
			return nil, fmt.Errorf("invalid setting %q: must be between %g and %g", key, def.Min, def.Max)
		}
		updates = append(updates, update{def: def, value: value})
	}
	if len(updates) == 0 {
		return nil, errors.New("no settings provided")
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	next := make(map[string]float64, len(s.values))
	for key, value := range s.values {
		next[key] = value
	}
	for _, item := range updates {
		next[item.def.Key] = item.value
	}
	if err := validateValues(next); err != nil {
		return nil, err
	}
	values := make(map[string]string, len(updates))
	for _, item := range updates {
		values[item.def.Key] = formatValue(item.def, item.value)
	}
	if err := s.db.SetSettings(ctx, values); err != nil {
		return nil, err
	}
	s.values = next
	return s.allLocked(), nil
}
