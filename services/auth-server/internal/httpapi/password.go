package httpapi

import (
	"context"
	"errors"

	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/password"
	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/settings"
)

func newPasswordGate(policy *settings.Store) *password.Gate {
	return password.NewGate(func() (int, int) {
		values := policy.All()
		return values["password_concurrency"], values["password_queue"]
	})
}

// acquirePasswordSlot maps only gate saturation to password_busy. Context
// cancellation and other errors pass through unchanged.
func (s *Server) acquirePasswordSlot(ctx context.Context) (func(), error) {
	release, err := s.passwordGate.Acquire(ctx)
	if err == nil {
		return release, nil
	}
	if errors.Is(err, password.ErrBusy) {
		return nil, apierr.NewRetryAfter(503, "password_busy", 1)
	}
	return nil, err
}
