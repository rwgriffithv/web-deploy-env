// Package uploadguard owns durable upload session admission, fixed-profile
// concurrency/rate limits, per-upload request/claim coordination, and the
// completion-safe tusd locker wrapper.
package uploadguard

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"math"
	"sync"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/store"
)

const (
	// ServicePrincipal is the fixed backend-only management upload principal.
	ServicePrincipal = "service:management"
	// ProfileCapability is the fixed profile for verified capability subjects.
	ProfileCapability = "capability"
	// ProfileService is the fixed profile for the internal service principal.
	ProfileService = "service"

	maxRetryAfterSeconds = 300
	uploadMB             = 1024 * 1024
)

// Profile is one code-owned policy profile.
type Profile struct {
	Name            string
	PrincipalKey    string
	MaxSessions     int
	RateBytesPerMin int64
	BurstBytes      int64
}

// Guard coordinates all upload limits. One instance is shared by the tus and
// internal HTTP upload paths.
type Guard struct {
	db       *store.Store
	settings *settings.Store
	now      func() time.Time

	requests *requestTracker
	streams  *streamLimiter
	buckets  *bucketManager
}

// New constructs a Guard using the live clock.
func New(db *store.Store, policy *settings.Store) *Guard {
	return NewWithClock(db, policy, time.Now)
}

// NewWithClock constructs a Guard with an injected clock (tests).
func NewWithClock(db *store.Store, policy *settings.Store, now func() time.Time) *Guard {
	if now == nil {
		now = time.Now
	}
	return &Guard{
		db:       db,
		settings: policy,
		now:      now,
		requests: newRequestTracker(),
		streams:  &streamLimiter{},
		buckets:  newBucketManager(now),
	}
}

// Now returns the guard's current UTC clock value.
func (g *Guard) Now() time.Time {
	return g.now().UTC()
}

// Expiration returns the live creation-based upload expiration window.
func (g *Guard) Expiration() time.Duration {
	return time.Duration(g.settings.Get("tus_expiration_hours")) * time.Hour
}

// ProfileFor selects the fixed profile for a verified principal class.
func (g *Guard) ProfileFor(principal string) Profile {
	if principal == ServicePrincipal {
		return Profile{
			Name:            ProfileService,
			PrincipalKey:    principal,
			MaxSessions:     g.settings.Get("upload_service_sessions"),
			RateBytesPerMin: int64(g.settings.Get("upload_service_rate_mb_per_min")) * uploadMB,
			BurstBytes:      int64(g.settings.Get("upload_service_rate_burst_mb")) * uploadMB,
		}
	}
	return Profile{
		Name:            ProfileCapability,
		PrincipalKey:    principal,
		MaxSessions:     g.settings.Get("upload_sessions_per_subject"),
		RateBytesPerMin: int64(g.settings.Get("upload_rate_mb_per_min")) * uploadMB,
		BurstBytes:      int64(g.settings.Get("upload_rate_burst_mb")) * uploadMB,
	}
}

func (g *Guard) maxTotalBytes() int64 {
	maxGB := g.settings.Get("max_total_gb")
	if maxGB <= 0 {
		return 0
	}
	return int64(maxGB) * 1024 * 1024 * 1024
}

// NewUploadID returns an opaque random upload identifier.
func NewUploadID() (string, error) {
	buffer := make([]byte, 16)
	if _, err := rand.Read(buffer); err != nil {
		return "", err
	}
	return hex.EncodeToString(buffer), nil
}

// AdmitTus atomically admits a new bounded capability upload session.
func (g *Guard) AdmitTus(
	ctx context.Context,
	uploadID, jti, principal string,
	declaredBytes int64,
) (*store.UploadSession, error) {
	profile := g.ProfileFor(principal)
	session, err := g.db.AdmitUploadSession(ctx, store.UploadAdmissionRequest{
		UploadID:             uploadID,
		GrantJTI:             &jti,
		Principal:            principal,
		DeclaredBytes:        declaredBytes,
		MaxPrincipalSessions: profile.MaxSessions,
		MaxTotalSessions:     g.settings.Get("upload_sessions_total"),
		MaxTotalBytes:        g.maxTotalBytes(),
		CheckQuota:           true,
		Expiration:           g.Expiration(),
		Now:                  g.Now(),
	})
	return session, g.mapAdmissionError(err, principal)
}

// AdmitInternal atomically admits a new internal upload session. Internal
// bodies may have unknown length, so no upfront quota reservation is checked.
func (g *Guard) AdmitInternal(ctx context.Context, uploadID string) (*store.UploadSession, error) {
	profile := g.ProfileFor(ServicePrincipal)
	session, err := g.db.AdmitUploadSession(ctx, store.UploadAdmissionRequest{
		UploadID:             uploadID,
		GrantJTI:             nil,
		Principal:            ServicePrincipal,
		DeclaredBytes:        0,
		MaxPrincipalSessions: profile.MaxSessions,
		MaxTotalSessions:     g.settings.Get("upload_sessions_total"),
		CheckQuota:           false,
		Expiration:           g.Expiration(),
		Now:                  g.Now(),
	})
	return session, g.mapAdmissionError(err, ServicePrincipal)
}

func (g *Guard) mapAdmissionError(err error, principal string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, store.ErrUploadGrantReused) {
		return apierr.New(403, "upload_grant_reused")
	}
	if errors.Is(err, store.ErrStorageQuotaExceeded) {
		return apierr.New(507, "storage_quota_exceeded")
	}
	var limit *store.ActiveUploadLimitError
	if errors.As(err, &limit) {
		if limit.Scope == "principal" {
			retryAfter := 1
			if principal != ServicePrincipal {
				retryAfter = boundedRetryAfter(limit.EarliestExpiry, g.Now())
			}
			return apierr.NewRetryAfter(429, "too_many_active_uploads", retryAfter)
		}
		return apierr.NewRetryAfter(503, "upload_capacity_exhausted",
			boundedRetryAfter(limit.EarliestExpiry, g.Now()))
	}
	return err
}

func boundedRetryAfter(earliest, now time.Time) int {
	if earliest.IsZero() {
		return 1
	}
	seconds := int(math.Ceil(earliest.Sub(now).Seconds()))
	if seconds < 1 {
		seconds = 1
	}
	if seconds > maxRetryAfterSeconds {
		seconds = maxRetryAfterSeconds
	}
	return seconds
}

// LookupBoundSession verifies that jti is bound to uploadID.
func (g *Guard) LookupBoundSession(ctx context.Context, jti, uploadID string) (*store.UploadSession, error) {
	session, err := g.db.GetUploadSessionByJTI(ctx, jti)
	if err != nil {
		return nil, err
	}
	if session == nil || session.UploadID != uploadID {
		return nil, apierr.New(403, "upload_grant_mismatch")
	}
	return session, nil
}

// IsExpired reports whether an active session is at or past expiry.
func (g *Guard) IsExpired(session *store.UploadSession) (bool, error) {
	expires, err := session.ExpiresAt(g.Expiration())
	if err != nil {
		return false, err
	}
	return !g.Now().Before(expires), nil
}

// Transition CASes an active session to a terminal state.
func (g *Guard) Transition(ctx context.Context, uploadID string, to store.UploadState) (bool, error) {
	return g.db.TransitionActiveUploadSession(ctx, uploadID, to, g.Now())
}

// FailSession CASes an active session to failed.
func (g *Guard) FailSession(ctx context.Context, uploadID string) (bool, error) {
	return g.Transition(ctx, uploadID, store.UploadFailed)
}

// AddBytes persists a delivered byte increment.
func (g *Guard) AddBytes(ctx context.Context, uploadID string, delta int64) error {
	if delta <= 0 {
		return nil
	}
	return g.db.AddUploadBytesReceived(ctx, uploadID, delta, g.Now())
}

// BeginRequest registers one in-flight request for an upload. The returned
// function must be called when the request finishes.
func (g *Guard) BeginRequest(uploadID string) func() {
	return g.requests.begin(uploadID)
}

// TryClaimExclusive obtains an exclusive maintenance claim only when no
// request is in flight for the upload and no other claim is held.
func (g *Guard) TryClaimExclusive(uploadID string) (func(), bool) {
	return g.requests.tryClaim(uploadID)
}

// TryAcquireStream reserves one nonblocking instance byte-transfer slot.
func (g *Guard) TryAcquireStream() (func(), bool) {
	return g.streams.tryAcquire(g.settings.Get("upload_stream_concurrency"))
}

type requestTracker struct {
	mu      sync.Mutex
	uploads map[string]*uploadTrack
}

type uploadTrack struct {
	requests int
	claim    bool
}

func newRequestTracker() *requestTracker {
	return &requestTracker{uploads: map[string]*uploadTrack{}}
}

func (t *requestTracker) begin(uploadID string) func() {
	t.mu.Lock()
	track := t.uploads[uploadID]
	if track == nil {
		track = &uploadTrack{}
		t.uploads[uploadID] = track
	}
	track.requests++
	t.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			t.mu.Lock()
			if current := t.uploads[uploadID]; current == track {
				if track.requests > 0 {
					track.requests--
				}
				if track.requests == 0 && !track.claim {
					delete(t.uploads, uploadID)
				}
			}
			t.mu.Unlock()
		})
	}
}

func (t *requestTracker) tryClaim(uploadID string) (func(), bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	track := t.uploads[uploadID]
	if track == nil {
		track = &uploadTrack{claim: true}
		t.uploads[uploadID] = track
		return t.claimRelease(uploadID, track), true
	}
	if track.claim || track.requests > 0 {
		return nil, false
	}
	track.claim = true
	return t.claimRelease(uploadID, track), true
}

func (t *requestTracker) claimRelease(uploadID string, track *uploadTrack) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			t.mu.Lock()
			if current := t.uploads[uploadID]; current == track {
				track.claim = false
				if track.requests == 0 {
					delete(t.uploads, uploadID)
				}
			}
			t.mu.Unlock()
		})
	}
}
