package httpapi

import (
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// edgeRouteClass maps a request path to its shared per-IP flood bucket class.
// Health, management, and unknown paths are exempt.
func edgeRouteClass(path string) string {
	switch {
	case strings.HasPrefix(path, clientAssetPrefix):
		return "assets"
	case path == "/speech/recognition":
		return "recognition"
	case path == "/speech/synthesis":
		return "synthesis"
	default:
		return ""
	}
}

// admitEdgeRequest consumes one slot in the edge class bucket before the
// handler runs. Over-limit requests receive a JSON 429 with a computed
// Retry-After; no quota headers are exposed.
func (s *Server) admitEdgeRequest(w http.ResponseWriter, r *http.Request, class string) bool {
	now := s.nowTime()
	limit := s.settings.Int("rate_limit_" + class + "_per_ip")
	window := time.Duration(s.settings.Int("rate_limit_window_seconds")) * time.Second
	maxEntries := s.settings.Int("rate_limit_max_entries")
	result := s.limiter.Hit(class+":"+ClientIP(r), limit, window, maxEntries, now)
	if result.Allowed {
		return true
	}
	w.Header().Set("Retry-After", strconv.Itoa(retryAfterSeconds(now, result.ResetAt)))
	s.writeJSON(w, http.StatusTooManyRequests, errorResponse{Error: "rate_limited"})
	return false
}

// retryAfterSeconds formats a reset delay as whole seconds rounded up, with a
// floor of one second.
func retryAfterSeconds(now, resetAt time.Time) int {
	seconds := int(math.Ceil(resetAt.Sub(now).Seconds()))
	if seconds < 1 {
		return 1
	}
	return seconds
}
