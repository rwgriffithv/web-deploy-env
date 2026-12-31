package uploadguard

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/store"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/testdb"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(delta time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(delta)
}

func newGuard(t *testing.T, seeds map[string]string) *Guard {
	t.Helper()
	db, err := store.Open(context.Background(), store.DBConfig{URL: testdb.DSN(t)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	policy, err := settings.New(context.Background(), db, nil, seeds)
	if err != nil {
		t.Fatal(err)
	}
	return NewWithClock(db, policy, newFakeClock().Now)
}

func TestProfileSelectionIsFixedByPrincipalClass(t *testing.T) {
	guard := newGuard(t, map[string]string{
		"upload_sessions_per_subject":    "5",
		"upload_rate_mb_per_min":         "100",
		"upload_rate_burst_mb":           "20",
		"upload_service_sessions":        "6",
		"upload_service_rate_mb_per_min": "240",
		"upload_service_rate_burst_mb":   "64",
		"tus_expiration_hours":           "3",
	})

	for _, principal := range []string{"user:alice", "client:app", "service:management:extra"} {
		profile := guard.ProfileFor(principal)
		if profile.Name != ProfileCapability || profile.PrincipalKey != principal {
			t.Fatalf("profile for %q = %+v", principal, profile)
		}
		if profile.MaxSessions != 5 ||
			profile.RateBytesPerMin != 100*uploadMB ||
			profile.BurstBytes != 20*uploadMB {
			t.Fatalf("capability profile values = %+v", profile)
		}
	}

	service := guard.ProfileFor(ServicePrincipal)
	if service.Name != ProfileService || service.PrincipalKey != ServicePrincipal {
		t.Fatalf("service profile = %+v", service)
	}
	if service.MaxSessions != 6 ||
		service.RateBytesPerMin != 240*uploadMB ||
		service.BurstBytes != 64*uploadMB {
		t.Fatalf("service profile values = %+v", service)
	}
	if guard.Expiration() != 3*time.Hour {
		t.Fatalf("expiration = %s", guard.Expiration())
	}
}

func TestProfileDefaultsMatchApprovedValues(t *testing.T) {
	guard := newGuard(t, nil)
	capability := guard.ProfileFor("user:alice")
	if capability.MaxSessions != 3 ||
		capability.RateBytesPerMin != 120*uploadMB ||
		capability.BurstBytes != 32*uploadMB {
		t.Fatalf("capability defaults = %+v", capability)
	}
	service := guard.ProfileFor(ServicePrincipal)
	if service.MaxSessions != 4 ||
		service.RateBytesPerMin != 240*uploadMB ||
		service.BurstBytes != 64*uploadMB {
		t.Fatalf("service defaults = %+v", service)
	}
	if guard.Expiration() != time.Hour {
		t.Fatalf("default expiration = %s", guard.Expiration())
	}
}

func TestBoundedRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name     string
		earliest time.Time
		want     int
	}{
		{"missing expiry", time.Time{}, 1},
		{"already expired", now.Add(-time.Minute), 1},
		{"sub-second", now.Add(200 * time.Millisecond), 1},
		{"exact seconds", now.Add(10 * time.Second), 10},
		{"capped", now.Add(10 * time.Minute), maxRetryAfterSeconds},
	}
	for _, testCase := range cases {
		if got := boundedRetryAfter(testCase.earliest, now); got != testCase.want {
			t.Fatalf("%s = %d, want %d", testCase.name, got, testCase.want)
		}
	}
}

func TestAdmissionErrorMapping(t *testing.T) {
	guard := newGuard(t, nil)
	now := guard.Now()

	capability := &store.ActiveUploadLimitError{
		Scope: "principal", EarliestExpiry: now.Add(12 * time.Second),
	}
	err := guard.mapAdmissionError(capability, "user:alice")
	var apiErr *apierr.Error
	if !errors.As(err, &apiErr) {
		t.Fatalf("capability error = %v", err)
	}
	if apiErr.Status != 429 || apiErr.Message != "too_many_active_uploads" || apiErr.RetryAfter != 12 {
		t.Fatalf("capability error = %+v", apiErr)
	}

	service := &store.ActiveUploadLimitError{
		Scope: "principal", EarliestExpiry: now.Add(12 * time.Second),
	}
	err = guard.mapAdmissionError(service, ServicePrincipal)
	if !errors.As(err, &apiErr) {
		t.Fatalf("service error = %v", err)
	}
	if apiErr.Status != 429 || apiErr.RetryAfter != 1 {
		t.Fatalf("service error = %+v", apiErr)
	}

	global := &store.ActiveUploadLimitError{
		Scope: "global", EarliestExpiry: now.Add(45 * time.Second),
	}
	err = guard.mapAdmissionError(global, "user:alice")
	if !errors.As(err, &apiErr) {
		t.Fatalf("global error = %v", err)
	}
	if apiErr.Status != 503 || apiErr.Message != "upload_capacity_exhausted" || apiErr.RetryAfter != 45 {
		t.Fatalf("global error = %+v", apiErr)
	}

	err = guard.mapAdmissionError(store.ErrUploadGrantReused, "user:alice")
	if !errors.As(err, &apiErr) || apiErr.Status != 403 || apiErr.Message != "upload_grant_reused" {
		t.Fatalf("reuse error = %+v", apiErr)
	}

	err = guard.mapAdmissionError(store.ErrStorageQuotaExceeded, "user:alice")
	if !errors.As(err, &apiErr) || apiErr.Status != 507 || apiErr.Message != "storage_quota_exceeded" {
		t.Fatalf("quota error = %+v", apiErr)
	}
}

func TestRequestTrackerClaimsOnlyWhenIdle(t *testing.T) {
	tracker := newRequestTracker()
	releaseFirst := tracker.begin("upload")
	releaseSecond := tracker.begin("upload")
	if _, ok := tracker.tryClaim("upload"); ok {
		t.Fatal("claim succeeded with in-flight requests")
	}
	releaseFirst()
	releaseFirst()
	if _, ok := tracker.tryClaim("upload"); ok {
		t.Fatal("claim succeeded while a request is still in flight")
	}
	releaseSecond()
	claim, ok := tracker.tryClaim("upload")
	if !ok {
		t.Fatal("claim refused for idle upload")
	}
	if _, ok := tracker.tryClaim("upload"); ok {
		t.Fatal("second claim succeeded")
	}
	claim()
	claim()
	release := tracker.begin("upload")
	release()
	if claim, ok := tracker.tryClaim("upload"); !ok {
		t.Fatal("claim refused after release")
	} else {
		claim()
	}
}

func TestStreamLimiterRejectsAndReleases(t *testing.T) {
	limiter := &streamLimiter{}
	releaseFirst, ok := limiter.tryAcquire(2)
	if !ok {
		t.Fatal("first slot refused")
	}
	releaseSecond, ok := limiter.tryAcquire(2)
	if !ok {
		t.Fatal("second slot refused")
	}
	if _, ok := limiter.tryAcquire(2); ok {
		t.Fatal("third slot admitted")
	}
	releaseFirst()
	releaseFirst()
	releaseThird, ok := limiter.tryAcquire(2)
	if !ok {
		t.Fatal("released slot not reusable")
	}
	releaseSecond()
	releaseThird()

	limiter = &streamLimiter{}
	releaseOnly, ok := limiter.tryAcquire(0)
	if !ok {
		t.Fatal("zero limit must behave as one slot")
	}
	if _, ok := limiter.tryAcquire(0); ok {
		t.Fatal("zero limit admitted two slots")
	}
	releaseOnly()
}
