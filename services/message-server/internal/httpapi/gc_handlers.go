package httpapi

import (
	"net/http"

	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/store"
)

func gcRunFromStore(run store.GcRun) gcRunResponse {
	return gcRunResponse{
		RunID:      run.RunID,
		Trigger:    run.Trigger,
		State:      run.State,
		StartedAt:  run.StartedAt,
		UpdatedAt:  run.UpdatedAt,
		FinishedAt: run.FinishedAt,
		ErrorCode:  run.ErrorCode,
		Result:     run.Result,
	}
}

func (s *Server) adminGC(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		return apierr.New(404, "not_found")
	}
	if err := s.requireService(r); err != nil {
		return err
	}
	if _, err := queryValues(r); err != nil {
		return err
	}
	if err := requireEmptyBody(w, r); err != nil {
		return err
	}
	if r.Method == http.MethodGet {
		run, err := s.gc.Status(r.Context())
		if err != nil {
			return err
		}
		var response *gcRunResponse
		if run != nil {
			view := gcRunFromStore(*run)
			response = &view
		}
		s.writeJSON(w, http.StatusOK, gcStatusResponse{Run: response})
		return nil
	}
	run, err := s.gc.beginOrGet(r.Context(), store.GcTriggerManual, func() error {
		return s.acquire(r.Context(), "gc", servicePrincipal)
	})
	if err != nil {
		return err
	}
	view := gcRunFromStore(run)
	s.writeJSON(w, http.StatusAccepted, gcStatusResponse{Run: &view})
	return nil
}
