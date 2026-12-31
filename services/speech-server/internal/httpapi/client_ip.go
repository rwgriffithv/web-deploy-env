package httpapi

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

// ClientIP resolves the caller for edge flood buckets. The socket address wins
// unless the peer is private, in which case a valid CF-Connecting-IP is
// trusted. X-Client-IP and X-Forwarded-For are never trusted here; speech is
// edge-facing and capability/session identity still governs authorization. See
// docs/client-ip.md.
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
