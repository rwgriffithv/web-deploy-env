package ratelimit

import (
	"net/http/httptest"
	"testing"
)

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
