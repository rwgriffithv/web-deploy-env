package session

import (
	"errors"
	"sync"

	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/protocol"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/settings"
)

// Manager bounds recognition sessions process-wide. It enforces the live
// max_sessions and max_sessions_per_subject settings with explicit
// Acquire/Release calls; a Session acquires one slot on creation and releases
// it exactly once on close. It is the only process-global mutable state in this
// package.
type Manager struct {
	mu        sync.Mutex
	policy    *settings.Store
	total     int
	bySubject map[string]int
}

// NewManager returns an empty manager reading its caps from policy.
func NewManager(policy *settings.Store) (*Manager, error) {
	if policy == nil {
		return nil, errors.New("session manager requires a settings store")
	}
	return &Manager{policy: policy, bySubject: make(map[string]int)}, nil
}

// Acquire reserves one session slot for subject. It returns a session_limit
// coded error when the global or per-subject cap is already reached. Caps are
// read at acquisition time, so a lowered setting applies to new sessions while
// existing sessions keep their slots until released.
func (m *Manager) Acquire(subject string) error {
	if subject == "" {
		return coded(protocol.ErrorCodeBadMessage, "subject is required")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if limit := m.policy.Int("max_sessions"); m.total >= limit {
		return coded(protocol.ErrorCodeSessionLimit, "global session limit %d reached", limit)
	}
	if limit := m.policy.Int("max_sessions_per_subject"); m.bySubject[subject] >= limit {
		return coded(protocol.ErrorCodeSessionLimit, "subject session limit %d reached", limit)
	}
	m.total++
	m.bySubject[subject]++
	return nil
}

// Release frees one slot acquired for subject. It is idempotent for callers
// that release unconditionally, and it never drives the counters negative when
// called without a matching acquisition.
func (m *Manager) Release(subject string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	count := m.bySubject[subject]
	if count == 0 {
		return
	}
	if count == 1 {
		delete(m.bySubject, subject)
	} else {
		m.bySubject[subject] = count - 1
	}
	m.total--
}

// active reports the current counters. Tests use it; a future metrics layer
// can expose the same numbers.
func (m *Manager) active() (int, map[string]int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	bySubject := make(map[string]int, len(m.bySubject))
	for subject, count := range m.bySubject {
		bySubject[subject] = count
	}
	return m.total, bySubject
}
