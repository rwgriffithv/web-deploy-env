// Package profiles owns the database-backed keyword profiles and their
// compiled buffers. Every enabled profile is compiled against the loaded KWS
// tokenizer; a profile that no longer compiles is recorded as invalid instead
// of killing the process, so an operator can fix or disable it through the
// management API. Profile keywords and compiled token lines are never logged.
package profiles

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/keywords"
	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/session"
	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/store"
)

// ErrNotFound reports a profile that does not exist.
var ErrNotFound = errors.New("keyword profile not found")

// ErrIDMismatch reports a body profile ID that differs from the path ID.
var ErrIDMismatch = errors.New("keyword profile id does not match the path")

// Input is one management API profile write. Empty match and confirm take the
// profile defaults (standalone/asr); a nil Enabled defaults to true.
type Input struct {
	ID       string   `json:"id,omitempty"`
	Label    string   `json:"label"`
	Purpose  string   `json:"purpose"`
	Match    string   `json:"match"`
	Confirm  string   `json:"confirm"`
	Enabled  *bool    `json:"enabled"`
	Keywords []string `json:"keywords"`
}

// Profile is the public profile shape. It deliberately omits the revision,
// updated_at, compiled lines, and tokens, which are internal compile state.
type Profile struct {
	ID       string   `json:"id"`
	Label    string   `json:"label"`
	Purpose  string   `json:"purpose"`
	Match    string   `json:"match"`
	Confirm  string   `json:"confirm"`
	Enabled  bool     `json:"enabled"`
	Keywords []string `json:"keywords"`
}

// Invalid is one profile that failed to compile. Reason is a stable,
// non-sensitive code; it never contains keyword or token text.
type Invalid struct {
	ID     string `json:"id"`
	Reason string `json:"reason"`
}

type entry struct {
	profile keywords.Profile
	buffer  *keywords.CompileBuffer
}

// Service owns the in-memory profiles and their compiled buffers.
type Service struct {
	compiler *keywords.Compiler
	db       *store.Store

	// writeMu serializes mutations so the database revision order matches the
	// in-memory replacement order.
	writeMu sync.Mutex

	mu      sync.RWMutex
	entries map[string]*entry
	invalid map[string]string
}

// New returns an empty service. Load must run before snapshots are served.
func New(db *store.Store, compiler *keywords.Compiler) (*Service, error) {
	if db == nil {
		return nil, errors.New("keyword profiles require a store")
	}
	if compiler == nil {
		return nil, errors.New("keyword profiles require a KWS compiler")
	}
	return &Service{
		compiler: compiler,
		db:       db,
		entries:  make(map[string]*entry),
		invalid:  make(map[string]string),
	}, nil
}

// Load replaces the in-memory state from the database. Every enabled profile
// is compiled with the current score and threshold; failures are recorded per
// profile and never returned as an error. A database failure leaves the old
// state untouched.
func (s *Service) Load(ctx context.Context, score, threshold float64) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	stored, err := s.db.ListKeywordProfiles(ctx)
	if err != nil {
		return err
	}
	entries := make(map[string]*entry, len(stored))
	invalid := make(map[string]string)
	for _, row := range stored {
		profile := keywordProfile(row)
		if !profile.Enabled {
			entries[profile.ID] = &entry{profile: profile}
			continue
		}
		buffer, err := s.compiler.Compile(profile, score, threshold)
		if err != nil {
			entries[profile.ID] = &entry{profile: profile}
			invalid[profile.ID] = reasonFor(err)
			continue
		}
		entries[profile.ID] = &entry{profile: profile, buffer: buffer}
	}
	s.mu.Lock()
	s.entries = entries
	s.invalid = invalid
	s.mu.Unlock()
	return nil
}

// List returns every stored profile ordered by ID.
func (s *Service) List() []Profile {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Profile, 0, len(s.entries))
	for _, item := range s.entries {
		out = append(out, publicProfile(item.profile))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// Get returns one profile.
func (s *Service) Get(id string) (Profile, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	item, ok := s.entries[id]
	if !ok {
		return Profile{}, false
	}
	return publicProfile(item.profile), true
}

// Put validates, compiles, and stores one profile. Invalid grammar or tokens
// fail the write and leave the previous profile and buffer unchanged. A
// disabled profile is stored without compiling so an operator can always
// disable a profile that no longer tokenizes.
func (s *Service) Put(ctx context.Context, id string, input Input, score, threshold float64) (Profile, error) {
	if input.ID != "" && input.ID != id {
		return Profile{}, ErrIDMismatch
	}
	profile := keywords.Profile{
		ID:       id,
		Label:    strings.TrimSpace(input.Label),
		Purpose:  strings.TrimSpace(input.Purpose),
		Match:    keywords.MatchMode(strings.TrimSpace(input.Match)),
		Confirm:  keywords.ConfirmMode(strings.TrimSpace(input.Confirm)),
		Enabled:  true,
		Keywords: make([]string, 0, len(input.Keywords)),
	}
	if profile.Match == "" {
		profile.Match = keywords.MatchStandalone
	}
	if profile.Confirm == "" {
		profile.Confirm = keywords.ConfirmASR
	}
	if input.Enabled != nil {
		profile.Enabled = *input.Enabled
	}
	for _, phrase := range input.Keywords {
		profile.Keywords = append(profile.Keywords, keywords.NormalizePhrase(phrase))
	}
	if err := profile.Validate(); err != nil {
		return Profile{}, err
	}

	var buffer *keywords.CompileBuffer
	if profile.Enabled {
		compiled, err := s.compiler.Compile(profile, score, threshold)
		if err != nil {
			return Profile{}, err
		}
		buffer = compiled
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	row := store.KeywordProfile{
		ID:       profile.ID,
		Label:    profile.Label,
		Purpose:  profile.Purpose,
		Match:    string(profile.Match),
		Confirm:  string(profile.Confirm),
		Enabled:  profile.Enabled,
		Keywords: append([]string(nil), profile.Keywords...),
		Revision: 1,
	}
	if _, err := s.db.UpsertKeywordProfile(ctx, row); err != nil {
		return Profile{}, err
	}
	s.mu.Lock()
	s.entries[id] = &entry{profile: profile, buffer: buffer}
	delete(s.invalid, id)
	s.mu.Unlock()
	return publicProfile(profile), nil
}

// Delete removes one profile. It reports whether the profile existed.
func (s *Service) Delete(ctx context.Context, id string) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	deleted, err := s.db.DeleteKeywordProfile(ctx, id)
	if err != nil {
		return false, err
	}
	if deleted {
		s.mu.Lock()
		delete(s.entries, id)
		delete(s.invalid, id)
		s.mu.Unlock()
	}
	return deleted, nil
}

// Snapshot returns the pinned profile and compiled buffer for the session
// layer. A disabled or invalid profile is returned with a nil buffer so the
// session can reject it with the precise reason.
func (s *Service) Snapshot(id string) (*session.ProfileSnapshot, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	item, ok := s.entries[id]
	if !ok {
		return nil, false
	}
	profile := item.profile
	profile.Keywords = append([]string(nil), profile.Keywords...)
	return &session.ProfileSnapshot{Profile: profile, Buffer: item.buffer}, true
}

// HasUsable reports whether at least one enabled profile has a compiled
// buffer. A deployment with no usable profile still serves STT and TTS but
// rejects KWS sessions with no_keyword_profile.
func (s *Service) HasUsable() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, item := range s.entries {
		if item.profile.Enabled && item.buffer != nil {
			return true
		}
	}
	return false
}

// Invalid returns every enabled profile that failed to compile, ordered by ID.
func (s *Service) Invalid() []Invalid {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Invalid, 0, len(s.invalid))
	for id, reason := range s.invalid {
		out = append(out, Invalid{ID: id, Reason: reason})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// Recompile rebuilds every enabled profile with a new KWS score and threshold,
// bumps each successful profile's stored revision, and records failures. It
// returns an error only for a database failure; a compile failure is recorded
// in Invalid instead.
func (s *Service) Recompile(ctx context.Context, score, threshold float64) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	s.mu.RLock()
	ids := make([]string, 0, len(s.entries))
	for id := range s.entries {
		ids = append(ids, id)
	}
	s.mu.RUnlock()
	sort.Strings(ids)

	for _, id := range ids {
		s.mu.RLock()
		item := s.entries[id]
		profile := item.profile
		buffer := item.buffer
		s.mu.RUnlock()
		if !profile.Enabled {
			s.mu.Lock()
			delete(s.invalid, id)
			s.mu.Unlock()
			continue
		}
		if buffer != nil {
			buffer.Rebuild(score, threshold)
			s.mu.Lock()
			delete(s.invalid, id)
			s.mu.Unlock()
		} else {
			compiled, err := s.compiler.Compile(profile, score, threshold)
			if err != nil {
				s.mu.Lock()
				s.invalid[id] = reasonFor(err)
				s.mu.Unlock()
				continue
			}
			s.mu.Lock()
			s.entries[id] = &entry{profile: profile, buffer: compiled}
			delete(s.invalid, id)
			s.mu.Unlock()
		}
		if _, err := s.db.BumpKeywordProfileRevision(ctx, id); err != nil {
			return fmt.Errorf("recompile keyword profile %s: %w", id, err)
		}
	}
	return nil
}

// keywordProfile converts a stored row to the compile model.
func keywordProfile(row store.KeywordProfile) keywords.Profile {
	return keywords.Profile{
		ID:       row.ID,
		Label:    row.Label,
		Purpose:  row.Purpose,
		Match:    keywords.MatchMode(row.Match),
		Confirm:  keywords.ConfirmMode(row.Confirm),
		Enabled:  row.Enabled,
		Keywords: append([]string(nil), row.Keywords...),
	}
}

// publicProfile converts the compile model to the wire shape.
func publicProfile(profile keywords.Profile) Profile {
	return Profile{
		ID:       profile.ID,
		Label:    profile.Label,
		Purpose:  profile.Purpose,
		Match:    string(profile.Match),
		Confirm:  string(profile.Confirm),
		Enabled:  profile.Enabled,
		Keywords: append([]string(nil), profile.Keywords...),
	}
}

// reasonFor maps a compile error to a stable, non-sensitive code.
func reasonFor(err error) string {
	switch {
	case errors.Is(err, keywords.ErrUnknownToken):
		return "unknown_token"
	case errors.Is(err, keywords.ErrInvalidProfile):
		return "invalid_profile"
	default:
		return "compile_failed"
	}
}
