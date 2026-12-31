// Package profiles owns the database-backed phrase profiles. Grammar is
// validated on write and on load; an enabled stored profile that no longer
// validates stops startup instead of silently disabling phrase-bearing modes.
// Phrase text is never logged by this package.
package profiles

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/phrases"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/session"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/store"
)

// ErrNotFound reports a profile that does not exist.
var ErrNotFound = errors.New("phrase profile not found")

// LoadError reports an enabled stored profile that failed validation. Reason is
// a stable, non-sensitive code; it never contains phrase text.
type LoadError struct {
	ID     string
	Reason string
}

// Error implements error.
func (e *LoadError) Error() string {
	return fmt.Sprintf("phrase profile %q is invalid: %s", e.ID, e.Reason)
}

// Input is one management API profile write. A nil Enabled defaults to true.
// The profile ID is path-only and is not part of the JSON body.
type Input struct {
	Label   string   `json:"label"`
	Enabled *bool    `json:"enabled"`
	Phrases []string `json:"phrases"`
}

// Profile is the public profile shape. It omits updated_at, which is internal.
type Profile struct {
	ID      string   `json:"id"`
	Label   string   `json:"label"`
	Enabled bool     `json:"enabled"`
	Phrases []string `json:"phrases"`
}

// Service owns the in-memory profiles.
type Service struct {
	db *store.Store

	// writeMu serializes mutations so the database write order matches the
	// in-memory replacement order.
	writeMu sync.Mutex

	mu      sync.RWMutex
	entries map[string]phrases.Profile
}

// New returns an empty service. Load must run before snapshots are served.
func New(db *store.Store) (*Service, error) {
	if db == nil {
		return nil, errors.New("phrase profiles require a store")
	}
	return &Service{
		db:      db,
		entries: make(map[string]phrases.Profile),
	}, nil
}

// Load replaces the in-memory state from the database. Every enabled profile
// must validate; the first invalid enabled profile fails the load with a
// stable reason and leaves the old state untouched. Disabled profiles remain
// storable so an operator can fix or delete them.
func (s *Service) Load(ctx context.Context) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	stored, err := s.db.ListPhraseProfiles(ctx)
	if err != nil {
		return err
	}
	entries := make(map[string]phrases.Profile, len(stored))
	for _, row := range stored {
		profile := phraseProfile(row)
		if profile.Enabled {
			if err := profile.Validate(); err != nil {
				return &LoadError{ID: profile.ID, Reason: phrases.ValidationReason(err)}
			}
		}
		entries[profile.ID] = profile
	}
	s.mu.Lock()
	s.entries = entries
	s.mu.Unlock()
	return nil
}

// ApplyStored replaces the in-memory state from a settings snapshot. Every
// enabled profile must validate; the first invalid enabled profile fails with a
// stable reason and leaves the old state untouched.
func (s *Service) ApplyStored(stored []store.PhraseProfile) error {
	entries := make(map[string]phrases.Profile, len(stored))
	for _, row := range stored {
		profile := phraseProfile(row)
		if profile.Enabled {
			if err := profile.Validate(); err != nil {
				return &LoadError{ID: profile.ID, Reason: phrases.ValidationReason(err)}
			}
		}
		entries[profile.ID] = profile
	}
	s.mu.Lock()
	s.entries = entries
	s.mu.Unlock()
	return nil
}

// List returns every stored profile ordered by ID.
func (s *Service) List() []Profile {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Profile, 0, len(s.entries))
	for _, profile := range s.entries {
		out = append(out, publicProfile(profile))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// Get returns one profile.
func (s *Service) Get(id string) (Profile, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	profile, ok := s.entries[id]
	if !ok {
		return Profile{}, false
	}
	return publicProfile(profile), true
}

// Put validates and stores one profile. Invalid grammar fails the write and
// leaves the previous profile unchanged.
func (s *Service) Put(ctx context.Context, id string, input Input) (Profile, error) {
	profile := phrases.Profile{
		ID:      id,
		Label:   strings.TrimSpace(input.Label),
		Enabled: true,
		Phrases: make([]string, 0, len(input.Phrases)),
	}
	if input.Enabled != nil {
		profile.Enabled = *input.Enabled
	}
	for _, phrase := range input.Phrases {
		profile.Phrases = append(profile.Phrases, phrases.NormalizePhrase(phrase))
	}
	// An enabled profile must be usable now. A disabled profile stays storable
	// even with invalid grammar so an operator can capture a draft or turn off
	// a profile that no longer validates; enabling it validates on the next
	// write.
	if profile.Enabled {
		if err := profile.Validate(); err != nil {
			return Profile{}, err
		}
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	row := store.PhraseProfile{
		ID:      profile.ID,
		Label:   profile.Label,
		Enabled: profile.Enabled,
		Phrases: append([]string(nil), profile.Phrases...),
	}
	if err := s.db.UpsertPhraseProfile(ctx, row); err != nil {
		return Profile{}, err
	}
	s.mu.Lock()
	s.entries[id] = profile
	s.mu.Unlock()
	return publicProfile(profile), nil
}

// Delete removes one profile. It reports whether the profile existed.
func (s *Service) Delete(ctx context.Context, id string) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	deleted, err := s.db.DeletePhraseProfile(ctx, id)
	if err != nil {
		return false, err
	}
	if deleted {
		s.mu.Lock()
		delete(s.entries, id)
		s.mu.Unlock()
	}
	return deleted, nil
}

// Snapshot returns the pinned profile for the session layer. A disabled profile
// is returned so the session can reject it with the precise reason.
func (s *Service) Snapshot(id string) (*session.ProfileSnapshot, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	profile, ok := s.entries[id]
	if !ok {
		return nil, false
	}
	profile.Phrases = append([]string(nil), profile.Phrases...)
	return &session.ProfileSnapshot{Profile: profile}, true
}

// HasUsable reports whether at least one enabled profile exists. A deployment
// with no usable profile still serves STT and TTS but rejects phrase-bearing
// sessions (interrupt and phrases) with no_phrase_profile.
func (s *Service) HasUsable() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, profile := range s.entries {
		if profile.Enabled {
			return true
		}
	}
	return false
}

// phraseProfile converts a stored row to the validation model.
func phraseProfile(row store.PhraseProfile) phrases.Profile {
	return phrases.Profile{
		ID:      row.ID,
		Label:   row.Label,
		Enabled: row.Enabled,
		Phrases: append([]string(nil), row.Phrases...),
	}
}

// publicProfile converts the validation model to the wire shape.
func publicProfile(profile phrases.Profile) Profile {
	return Profile{
		ID:      profile.ID,
		Label:   profile.Label,
		Enabled: profile.Enabled,
		Phrases: append([]string(nil), profile.Phrases...),
	}
}
