package ratelimit

import (
	"net/http/httptest"
	"testing"
	"time"
)

const maxEntries = 10_000

func TestAllowsUpToLimitAndBlocks(t *testing.T) {
	limiter := New()
	now := time.Unix(1_000_000, 0)
	for i := 0; i < 3; i++ {
		if !limiter.Hit("ip", 3, time.Minute, maxEntries, now).Allowed {
			t.Fatalf("request %d should be allowed", i)
		}
	}
	blocked := limiter.Hit("ip", 3, time.Minute, maxEntries, now)
	if blocked.Allowed || blocked.Remaining != 0 {
		t.Fatalf("blocked = %+v", blocked)
	}
}

func TestResetsAfterWindowAndIsolatesKeys(t *testing.T) {
	limiter := New()
	now := time.Unix(1_000_000, 0)
	limiter.Hit("a", 1, time.Second, maxEntries, now)
	if limiter.Hit("a", 1, time.Second, maxEntries, now).Allowed {
		t.Fatal("second hit should be blocked")
	}
	if !limiter.Hit("b", 1, time.Second, maxEntries, now).Allowed {
		t.Fatal("other key should be allowed")
	}
	if !limiter.Hit("a", 1, time.Second, maxEntries, now.Add(1001*time.Millisecond)).Allowed {
		t.Fatal("window should have reset")
	}
}

func TestCapsTrackedKeys(t *testing.T) {
	limiter := New()
	now := time.Unix(1_000_000, 0)
	limiter.Hit("k0", 1, time.Minute, 1, now)
	// Inserting k1 at capacity evicts k0, so k0's next hit starts fresh.
	limiter.Hit("k1", 1, time.Minute, 1, now)
	if !limiter.Hit("k0", 1, time.Minute, 1, now).Allowed {
		t.Fatal("k0 should have been evicted at capacity")
	}
}

func TestNeverEvictsTheRequestingKey(t *testing.T) {
	limiter := New()
	now := time.Unix(1_000_000, 0)
	for i := 0; i < 3; i++ {
		limiter.Hit("k"+string(rune('0'+i)), 2, time.Minute, 3, now)
	}
	if !limiter.Hit("k0", 2, time.Minute, 3, now).Allowed {
		t.Fatal("first hit for k0 should be allowed")
	}
	if limiter.Hit("k0", 2, time.Minute, 3, now).Allowed {
		t.Fatal("second hit for k0 should be blocked")
	}
}

func TestClass(t *testing.T) {
	cases := []struct {
		url, method, want string
	}{
		{"/healthz", "GET", ""},
		{"/media/public/abc/original.png", "GET", "public"},
		{"/media/private/abc/original.png", "GET", "private"},
		{"/media/uploads/abc", "PATCH", "upload"},
		{"/media/api/v1/media", "GET", "api"},
		{"/media/api/v1/maintenance/gc", "POST", "gc"},
		{"/media/api/v1/settings", "GET", "api"},
		{"/media/api/v1/settings", "PATCH", "settings_write"},
	}
	for _, testCase := range cases {
		if got := Class(testCase.url, testCase.method); got != testCase.want {
			t.Fatalf("Class(%q, %q) = %q, want %q", testCase.url, testCase.method, got, testCase.want)
		}
	}
}

func TestClientIP(t *testing.T) {
	request := httptest.NewRequest("GET", "/", nil)
	request.RemoteAddr = "172.18.0.4:1234"
	request.Header.Set("X-Client-IP", "203.0.113.7")
	if got := ClientIP(request); got != "172.18.0.4" {
		t.Fatalf("X-Client-IP must be ignored, got %q", got)
	}
	request.Header.Set("CF-Connecting-IP", "198.51.100.9")
	if got := ClientIP(request); got != "198.51.100.9" {
		t.Fatalf("CF-Connecting-IP not honored, got %q", got)
	}
	publicPeer := httptest.NewRequest("GET", "/", nil)
	publicPeer.RemoteAddr = "203.0.113.1:1234"
	publicPeer.Header.Set("CF-Connecting-IP", "198.51.100.9")
	if got := ClientIP(publicPeer); got != "203.0.113.1" {
		t.Fatalf("forwarded header trusted from public peer: %q", got)
	}
	invalid := httptest.NewRequest("GET", "/", nil)
	invalid.RemoteAddr = "172.18.0.4:1234"
	invalid.Header.Set("CF-Connecting-IP", "not-an-ip")
	if got := ClientIP(invalid); got != "172.18.0.4" {
		t.Fatalf("invalid header accepted: %q", got)
	}
}

func TestIsPrivateAddress(t *testing.T) {
	for _, address := range []string{"172.17.0.1", "127.0.0.1", "10.0.0.5", "192.168.1.1", "::1", "fd00::1", "::ffff:172.17.0.1"} {
		if !IsPrivateAddress(address) {
			t.Fatalf("%q should be private", address)
		}
	}
	for _, address := range []string{"203.0.113.7", "8.8.8.8", "not-an-ip"} {
		if IsPrivateAddress(address) {
			t.Fatalf("%q should not be private", address)
		}
	}
}
