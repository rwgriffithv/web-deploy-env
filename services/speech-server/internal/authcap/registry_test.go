package authcap_test

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/authcap"
)

func TestRegistryConflictRollsBackPartialClaim(t *testing.T) {
	registry := authcap.NewRegistry()
	if err := registry.Claim([]string{"jti-a", "jti-b"}); err != nil {
		t.Fatal(err)
	}

	err := registry.Claim([]string{"jti-c", "jti-b"})
	if !errors.Is(err, authcap.ErrInUse) {
		t.Fatalf("err = %v, want ErrInUse", err)
	}
	// The conflicting claim must not leave jti-c claimed.
	if registry.Active("jti-c") {
		t.Fatal("jti-c stayed claimed after a conflicting claim")
	}
	if !registry.Active("jti-a") || !registry.Active("jti-b") {
		t.Fatal("existing claims were disturbed")
	}
}

func TestRegistryReleaseAllowsReconnect(t *testing.T) {
	registry := authcap.NewRegistry()
	if err := registry.Claim([]string{"jti-a", "jti-b"}); err != nil {
		t.Fatal(err)
	}
	registry.Release([]string{"jti-a", "jti-b"})
	if registry.Active("jti-a") || registry.Active("jti-b") {
		t.Fatal("release left a JTI claimed")
	}
	// Reconnect after close is allowed while the token is unexpired.
	if err := registry.Claim([]string{"jti-a", "jti-b"}); err != nil {
		t.Fatalf("reconnect: %v", err)
	}
}

func TestRegistryDuplicateJTIsClaimOnce(t *testing.T) {
	registry := authcap.NewRegistry()
	if err := registry.Claim([]string{"jti-a", "jti-a"}); err != nil {
		t.Fatal(err)
	}
	registry.Release([]string{"jti-a", "jti-a"})
	if registry.Active("jti-a") {
		t.Fatal("duplicate release left the JTI claimed")
	}
}

func TestRegistryRejectsEmptyJTI(t *testing.T) {
	registry := authcap.NewRegistry()
	if err := registry.Claim([]string{""}); err == nil {
		t.Fatal("empty JTI was claimed")
	}
	if err := registry.Claim([]string{"jti-a", ""}); err == nil {
		t.Fatal("claim with an empty JTI succeeded")
	}
	if registry.Active("jti-a") {
		t.Fatal("partially claimed JTI after a validation error")
	}
}

func TestRegistryConcurrentClaims(t *testing.T) {
	registry := authcap.NewRegistry()
	const contenders = 16
	var (
		wins  atomic.Int32
		start = make(chan struct{})
		wg    sync.WaitGroup
	)
	for range contenders {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if err := registry.Claim([]string{"shared-jti"}); err == nil {
				wins.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("winners = %d, want 1", wins.Load())
	}
}

func TestSessionCap(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	grant := func(maxSession int, expiresAt int64) *authcap.StreamGrant {
		return &authcap.StreamGrant{MaxSessionSeconds: maxSession, ExpiresAt: expiresAt}
	}
	cases := []struct {
		name     string
		grants   []*authcap.StreamGrant
		settings int
		want     time.Duration
	}{
		{name: "no grants", settings: 3600, want: 0},
		{name: "claim is smallest", grants: []*authcap.StreamGrant{
			grant(600, now.Add(time.Hour).Unix()), grant(300, now.Add(time.Hour).Unix()),
		}, settings: 3600, want: 300 * time.Second},
		{name: "expiry is smallest", grants: []*authcap.StreamGrant{
			grant(600, now.Add(90*time.Second).Unix()),
		}, settings: 3600, want: 90 * time.Second},
		{name: "settings is smallest", grants: []*authcap.StreamGrant{
			grant(600, now.Add(time.Hour).Unix()),
		}, settings: 120, want: 120 * time.Second},
		{name: "expired", grants: []*authcap.StreamGrant{
			grant(600, now.Add(-time.Second).Unix()),
		}, settings: 3600, want: 0},
		{name: "nil grant", grants: []*authcap.StreamGrant{nil}, settings: 3600, want: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := authcap.SessionCap(tc.grants, tc.settings, now); got != tc.want {
				t.Fatalf("SessionCap = %s, want %s", got, tc.want)
			}
		})
	}
}
