package httpapi

import (
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/store"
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
	limitKey := "rate_limit_" + class + "_per_ip"
	result, err := s.store.HitLimit(r.Context(), store.HitRequest{
		Scope:                class,
		Key:                  ClientIP(r),
		LimitSettingKey:      limitKey,
		WindowSettingKey:     "rate_limit_window_seconds",
		DefaultLimit:         s.settings.Int(limitKey),
		DefaultWindowSeconds: s.settings.Int("rate_limit_window_seconds"),
	})
	if err != nil {
		s.writeJSON(w, http.StatusServiceUnavailable, errorResponse{Error: "database_unavailable"})
		return false
	}
	if result.Allowed {
		return true
	}
	retry := result.RetryAfterSeconds
	if retry < 1 {
		retry = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(retry))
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
