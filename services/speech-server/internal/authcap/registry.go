package authcap

import (
	"errors"
	"fmt"
	"sync"
	"time"
)

// ErrInUse reports that a presented JTI is already claimed by another active
// session. The registry never evicts a live claim: the client closes the old
// socket (or waits for its ping-death timeout) and reconnects.
var ErrInUse = errors.New("capability in use")

// Registry is the in-memory active-session registry. It claims every JTI
// presented by a recognition handshake so one capability cannot be active in
// two connections at once. It is process-local: a restart clears it, and a
// token may be reused after restart until it expires. The zero value is not
// usable; call NewRegistry.
type Registry struct {
	mu     sync.Mutex
	active map[string]struct{}
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry {
	return &Registry{active: make(map[string]struct{})}
}

// Claim atomically claims every JTI. If any JTI is already claimed, no JTI is
// claimed and the error wraps ErrInUse with the conflicting JTI. Duplicate JTIs
// in one presentation are claimed once. An empty JTI is rejected because a
// verified grant always carries one.
func (r *Registry) Claim(jtis []string) error {
	unique := make([]string, 0, len(jtis))
	seen := make(map[string]struct{}, len(jtis))
	for _, jti := range jtis {
		if jti == "" {
			return errors.New("JTI is required")
		}
		if _, duplicate := seen[jti]; duplicate {
			continue
		}
		seen[jti] = struct{}{}
		unique = append(unique, jti)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, jti := range unique {
		if _, taken := r.active[jti]; taken {
			return fmt.Errorf("%w: %s", ErrInUse, jti)
		}
	}
	for _, jti := range unique {
		r.active[jti] = struct{}{}
	}
	return nil
}

// Release frees every JTI. It is idempotent and ignores JTIs that are not
// claimed, so a close path can release unconditionally.
func (r *Registry) Release(jtis []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, jti := range jtis {
		delete(r.active, jti)
	}
}

// Active reports whether jti is currently claimed.
func (r *Registry) Active(jti string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.active[jti]
	return ok
}

// SessionCap returns the maximum recognition-session duration allowed by the
// presented grants: the minimum of every grant's max_session_seconds claim,
// every token expiry, and the settings max_session_seconds. It returns zero
// when no grants are presented or a token is already expired.
func SessionCap(grants []*StreamGrant, maxSessionSeconds int, now time.Time) time.Duration {
	if len(grants) == 0 {
		return 0
	}
	limit := time.Duration(maxSessionSeconds) * time.Second
	for _, grant := range grants {
		if grant == nil {
			return 0
		}
		if claim := time.Duration(grant.MaxSessionSeconds) * time.Second; claim < limit {
			limit = claim
		}
		if expiry := time.Unix(grant.ExpiresAt, 0).Sub(now); expiry < limit {
			limit = expiry
		}
	}
	if limit < 0 {
		return 0
	}
	return limit
}
