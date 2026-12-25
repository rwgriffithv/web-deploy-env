package httpapi

import (
	"net/http/httptest"
	"testing"
)

func TestIsPrivateAddress(t *testing.T) {
	for _, address := range []string{
		"172.17.0.1", "127.0.0.1", "10.0.0.5", "192.168.1.1", "169.254.1.1",
		"::1", "fd00::1", "fe80::1", "::ffff:172.17.0.1",
	} {
		if !IsPrivateAddress(address) {
			t.Fatalf("%q should be private", address)
		}
	}
	for _, address := range []string{"203.0.113.7", "8.8.8.8", "not-an-ip", ""} {
		if IsPrivateAddress(address) {
			t.Fatalf("%q should not be private", address)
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
	request.Header.Set("X-Forwarded-For", "198.51.100.9")
	if got := ClientIP(request); got != "172.18.0.4" {
		t.Fatalf("X-Forwarded-For must be ignored, got %q", got)
	}
	request.Header.Set("CF-Connecting-IP", "198.51.100.9")
	if got := ClientIP(request); got != "198.51.100.9" {
		t.Fatalf("CF-Connecting-IP from private peer not honored, got %q", got)
	}
	request.Header.Set("CF-Connecting-IP", "not-an-ip")
	if got := ClientIP(request); got != "172.18.0.4" {
		t.Fatalf("invalid CF-Connecting-IP accepted, got %q", got)
	}
	request.Header.Set("CF-Connecting-IP", "203.0.113.8, 172.18.0.4")
	if got := ClientIP(request); got != "203.0.113.8" {
		t.Fatalf("first valid CF-Connecting-IP entry = %q", got)
	}

	publicPeer := httptest.NewRequest("GET", "/", nil)
	publicPeer.RemoteAddr = "203.0.113.1:1234"
	publicPeer.Header.Set("CF-Connecting-IP", "198.51.100.9")
	if got := ClientIP(publicPeer); got != "203.0.113.1" {
		t.Fatalf("forwarded header trusted from public peer: %q", got)
	}

	ipv6Peer := httptest.NewRequest("GET", "/", nil)
	ipv6Peer.RemoteAddr = "[fd00::4]:1234"
	ipv6Peer.Header.Set("CF-Connecting-IP", "2001:db8::9")
	if got := ClientIP(ipv6Peer); got != "2001:db8::9" {
		t.Fatalf("IPv6 private peer trust = %q", got)
	}
}
