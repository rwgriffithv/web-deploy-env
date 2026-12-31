package httpapi

import (
	"context"
	"math"
	"net/http"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/store"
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

func (s *Server) hitBucketed(ctx context.Context, scope, key string, limit int) (store.RateLimitResult, error) {
	window := s.settings.Get("rate_limit_window_seconds")
	limitSetting := "rate_limit_" + scope
	result, err := s.db.HitRateLimit(ctx, scope, key, limitSetting, limit, window)
	if err != nil {
		return store.RateLimitResult{}, err
	}
	return result, nil
}

func (s *Server) rateLimited(result store.RateLimitResult) error {
	retry := result.RetryAfterSeconds
	if retry < 1 {
		retry = 1
	}
	return apierr.NewRetryAfter(http.StatusTooManyRequests, "rate_limited", retry)
}

// acquire applies one class bucket keyed by verified principal.
func (s *Server) acquire(ctx context.Context, class, principal string) error {
	limit := s.settings.Get("rate_limit_" + class)
	result, err := s.hitBucketed(ctx, class, principal, limit)
	if err != nil {
		return err
	}
	if !result.Allowed {
		return s.rateLimited(result)
	}
	return nil
}

// acquireSend applies the per-principal send bucket and the shared global send
// bucket.
func (s *Server) acquireSend(ctx context.Context, principal string) error {
	limit := s.settings.Get("rate_limit_send")
	result, err := s.hitBucketed(ctx, "send", principal, limit)
	if err != nil {
		return err
	}
	if !result.Allowed {
		return s.rateLimited(result)
	}
	globalLimit := s.settings.Get("rate_limit_send_global")
	globalResult, err := s.hitBucketed(ctx, "send_global", "global", globalLimit)
	if err != nil {
		return err
	}
	if !globalResult.Allowed {
		return s.rateLimited(globalResult)
	}
	return nil
}

// acquireGroupSend isolates groups/threads from direct sends with their own
// per-principal and shared global buckets.
func (s *Server) acquireGroupSend(ctx context.Context, principal string) error {
	limit := s.settings.Get("rate_limit_group_send")
	result, err := s.hitBucketed(ctx, "group_send", principal, limit)
	if err != nil {
		return err
	}
	if !result.Allowed {
		return s.rateLimited(result)
	}
	globalLimit := s.settings.Get("rate_limit_group_send_global")
	globalResult, err := s.hitBucketed(ctx, "group_send_global", "global", globalLimit)
	if err != nil {
		return err
	}
	if !globalResult.Allowed {
		return s.rateLimited(globalResult)
	}
	return nil
}

func (s *Server) requireService(r *http.Request) error {
	return token.RequireAPIToken(r, s.cfg.APIToken)
}
