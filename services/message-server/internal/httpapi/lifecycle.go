package httpapi

import (
	"context"

	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/email"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/worker"
)

func (s *Server) StartMaintenance(ctx context.Context) {
	s.gc.StartMaintenance(ctx)
}

func (s *Server) ShutdownMaintenance(ctx context.Context) error {
	return s.gc.ShutdownMaintenance(ctx)
}

// StartWorkers launches the durable email worker with the given sender (nil
// when SMTP is not configured, in which case pending jobs become skipped).
func (s *Server) StartWorkers(ctx context.Context, sender email.Sender) {
	s.lifecycle.Lock()
	if s.worker != nil || s.fanout != nil {
		s.lifecycle.Unlock()
		return
	}
	w := worker.New(worker.Deps{
		DB:           s.db,
		Settings:     s.settings,
		Sender:       sender,
		Logger:       s.logger,
		Now:          s.nowTime,
		PublicOrigin: s.cfg.PublicOrigin,
		Counters:     s.counters,
	})
	f := worker.NewFanout(worker.FanoutDeps{
		DB:           s.db,
		Settings:     s.settings,
		Logger:       s.logger,
		Now:          s.nowTime,
		EmailEnabled: sender != nil,
		Counters:     s.counters,
	})
	s.worker = w
	s.fanout = f
	s.lifecycle.Unlock()
	w.Start(ctx)
	f.Start(ctx)
}

func (s *Server) ShutdownWorkers(ctx context.Context) error {
	s.lifecycle.Lock()
	w := s.worker
	f := s.fanout
	s.lifecycle.Unlock()
	if w == nil && f == nil {
		return nil
	}
	var firstErr error
	if w != nil {
		if err := w.Shutdown(ctx); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if f != nil {
		if err := f.Shutdown(ctx); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if firstErr == nil {
		s.lifecycle.Lock()
		if s.worker == w {
			s.worker = nil
		}
		if s.fanout == f {
			s.fanout = nil
		}
		s.lifecycle.Unlock()
	}
	return firstErr
}

func (s *Server) CloseDB() error {
	if s.settings != nil {
		_ = s.settings.Close()
	}
	return s.db.Close()
}
