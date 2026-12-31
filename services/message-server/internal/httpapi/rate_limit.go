package httpapi

import (
	"math"
	"net/http"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/go-authkit/ratelimit"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/token"
)

func (s *Server) nowTime() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *Server) nowUnix() int64 { return s.nowTime().Unix() }

func secondsUntil(at, now time.Time) int {
	seconds := at.Sub(now).Seconds()
	if seconds <= 0 {
		return 0
	}
	return int(math.Ceil(seconds))
}

func (s *Server) hitBucketed(key string, limit int, now time.Time) (ratelimit.Result, bool) {
	window := time.Duration(s.settings.Get("rate_limit_window_seconds")) * time.Second
	maxEntries := s.settings.Get("rate_limit_max_entries")
	result := s.limiter.Hit(key, limit, window, maxEntries, now)
	return result, result.Allowed
}

func (s *Server) rateLimited(result ratelimit.Result, now time.Time) error {
	retry := secondsUntil(result.ResetAt, now)
	if retry < 1 {
		retry = 1
	}
	return apierr.NewRetryAfter(http.StatusTooManyRequests, "rate_limited", retry)
}

// acquire applies one class bucket keyed by verified principal.
func (s *Server) acquire(class, principal string) error {
	now := s.nowTime()
	limit := s.settings.Get("rate_limit_" + class)
	result, allowed := s.hitBucketed(class+":"+principal, limit, now)
	if !allowed {
		return s.rateLimited(result, now)
	}
	return nil
}

// acquireSend applies the per-principal send bucket and the shared global send
// bucket.
func (s *Server) acquireSend(principal string) error {
	now := s.nowTime()
	limit := s.settings.Get("rate_limit_send")
	result, allowed := s.hitBucketed("send:"+principal, limit, now)
	if !allowed {
		return s.rateLimited(result, now)
	}
	globalLimit := s.settings.Get("rate_limit_send_global")
	globalResult, globalAllowed := s.hitBucketed("send_global", globalLimit, now)
	if !globalAllowed {
		return s.rateLimited(globalResult, now)
	}
	return nil
}

// acquireGroupSend isolates groups/threads from direct sends with their own
// per-principal and shared global buckets.
func (s *Server) acquireGroupSend(principal string) error {
	now := s.nowTime()
	limit := s.settings.Get("rate_limit_group_send")
	result, allowed := s.hitBucketed("group_send:"+principal, limit, now)
	if !allowed {
		return s.rateLimited(result, now)
	}
	globalLimit := s.settings.Get("rate_limit_group_send_global")
	globalResult, globalAllowed := s.hitBucketed("group_send_global", globalLimit, now)
	if !globalAllowed {
		return s.rateLimited(globalResult, now)
	}
	return nil
}

func (s *Server) requireService(r *http.Request) error {
	return token.RequireAPIToken(r, s.cfg.APIToken)
}
