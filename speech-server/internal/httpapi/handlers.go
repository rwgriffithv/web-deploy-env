package httpapi

import (
	"errors"
	"net/http"

	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/authcontract"
	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/phrases"
	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/profiles"
	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/settings"
)

func (s *Server) capabilityContract(w http.ResponseWriter, _ *http.Request) {
	contract := authcontract.RecognitionContract()
	if s.tts != nil {
		contract = authcontract.ReleaseContract()
	}
	s.writeJSON(w, http.StatusOK, contract)
}

func (s *Server) getSettings(w http.ResponseWriter, _ *http.Request) {
	s.writeJSON(w, http.StatusOK, settingsResponse{
		Settings:    s.settings.All(),
		Definitions: settings.Definitions(),
	})
}

// patchSettings validates and persists a flat settings object. No settings
// write triggers a profile compile or recompile; the ASR-only interrupt path
// has no model-bound tuning values.
func (s *Server) patchSettings(w http.ResponseWriter, r *http.Request) {
	patch, err := decodeStrict[settings.Patch](w, r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	updated, err := s.settings.Update(r.Context(), patch)
	if err != nil {
		s.writeJSON(w, http.StatusBadRequest, errorResponse{Error: "invalid_settings"})
		return
	}
	s.writeJSON(w, http.StatusOK, settingsUpdateResponse{Settings: updated})
}

func (s *Server) listProfiles(w http.ResponseWriter, _ *http.Request) {
	s.writeJSON(w, http.StatusOK, profilesResponse{Profiles: s.profiles.List()})
}

func (s *Server) getProfile(w http.ResponseWriter, r *http.Request) {
	profile, ok := s.profiles.Get(r.PathValue("id"))
	if !ok {
		s.writeJSON(w, http.StatusNotFound, errorResponse{Error: "not_found"})
		return
	}
	s.writeJSON(w, http.StatusOK, profile)
}

func (s *Server) putProfile(w http.ResponseWriter, r *http.Request) {
	input, err := decodeStrict[profiles.Input](w, r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	profile, err := s.profiles.Put(r.Context(), r.PathValue("id"), input)
	if err != nil {
		switch {
		case errors.Is(err, phrases.ErrInvalidProfile):
			s.writeJSON(w, http.StatusBadRequest, errorResponse{Error: "invalid_phrase_profile"})
		default:
			s.writeError(w, r, err)
		}
		return
	}
	s.writeJSON(w, http.StatusOK, profile)
}

func (s *Server) deleteProfile(w http.ResponseWriter, r *http.Request) {
	deleted, err := s.profiles.Delete(r.Context(), r.PathValue("id"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if !deleted {
		s.writeJSON(w, http.StatusNotFound, errorResponse{Error: "not_found"})
		return
	}
	s.writeJSON(w, http.StatusOK, deleteProfileResponse{Deleted: true})
}

// health is unauthenticated readiness: the database must answer. Profile
// grammar is validated at startup; a bad enabled profile stops the service
// rather than degrading health.
func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	if !s.store.Ping(r.Context()) {
		s.writeJSON(w, http.StatusServiceUnavailable, healthResponse{
			Status: "degraded",
			Reason: "database_unavailable",
		})
		return
	}
	s.writeJSON(w, http.StatusOK, healthResponse{Status: "ok"})
}
