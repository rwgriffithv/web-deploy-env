// Package ratelimit provides the media service's route-class and client-IP
// helpers for edge rate limiting. The fixed-window bucket implementation is
// owned by services/go-authkit/ratelimit.
package ratelimit

import (
	"net"
	"net/http"
	"strings"
)

// IsPrivateAddress reports whether an intermediary at this address may be
// trusted to set forwarding headers.
func IsPrivateAddress(address string) bool {
	ip := net.ParseIP(address)
	if ip == nil {
		return false
	}
	return ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast()
}

// ClientIP resolves the caller the same way the TypeScript service does: the
// socket address unless the peer is private, in which case a valid
// CF-Connecting-IP wins. X-Client-IP is never trusted here - this service is
// edge-facing and internal callers are authenticated by tokens instead.
// See docs/client-ip.md.
func ClientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if !IsPrivateAddress(host) {
		return host
	}
	if header := r.Header.Get("CF-Connecting-IP"); header != "" {
		candidate := strings.TrimSpace(strings.Split(header, ",")[0])
		if candidate != "" && net.ParseIP(candidate) != nil {
			return candidate
		}
	}
	return host
}

// Class maps a request path to its rate-limit class (empty means exempt).
func Class(url, method string) string {
	switch {
	case strings.HasPrefix(url, "/healthz"):
		return ""
	case strings.HasPrefix(url, "/media/public"):
		return "public"
	case strings.HasPrefix(url, "/media/private"):
		return "private"
	case strings.HasPrefix(url, "/media/uploads"):
		return "upload"
	case strings.HasPrefix(url, "/media/api/v1/maintenance/gc"):
		return "gc"
	case strings.HasPrefix(url, "/media/api/v1/settings") && method != "GET" && method != "HEAD":
		return "settings_write"
	default:
		return "api"
	}
}
