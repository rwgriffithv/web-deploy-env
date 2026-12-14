package httpapi

import (
	"errors"
	"net/http"

	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/authcontract"
	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/keywords"
	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/profiles"
	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/settings"
)

func (s *Server) capabilityContract(w http.ResponseWriter, _ *http.Request) {
	contract := authcontract.Phase1Contract()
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

// patchSettings validates and persists a flat settings object. A KWS score or
// threshold change recompiles every enabled profile with the new values; any
// other setting leaves the compile buffers and their revisions alone. A failed
// recompile never rolls back the committed settings write; it degrades health
// through the profile service instead.
func (s *Server) patchSettings(w http.ResponseWriter, r *http.Request) {
	patch, err := decodeStrict[settings.Patch](w, r)
	if err != nil {
		s.writeError(w, err)
		return
	}
	recompile := false
	for key := range patch {
		if key == "kws_score" || key == "kws_threshold" {
			recompile = true
			break
		}
	}
	updated, err := s.settings.Update(r.Context(), patch)
	if err != nil {
		s.writeJSON(w, http.StatusBadRequest, errorResponse{Error: "invalid_settings"})
		return
	}
	if recompile {
		if err := s.profiles.Recompile(r.Context(), s.settings.Float("kws_score"), s.settings.Float("kws_threshold")); err != nil {
			s.logger.Error("recompile keyword profiles after settings update", "error", "recompile_failed")
		}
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
		s.writeError(w, err)
		return
	}
	profile, err := s.profiles.Put(r.Context(), r.PathValue("id"), input,
		s.settings.Float("kws_score"), s.settings.Float("kws_threshold"))
	if err != nil {
		switch {
		case errors.Is(err, profiles.ErrIDMismatch):
			s.writeJSON(w, http.StatusBadRequest, errorResponse{Error: "profile_id_mismatch"})
		case errors.Is(err, keywords.ErrInvalidProfile), errors.Is(err, keywords.ErrUnknownToken):
			s.writeJSON(w, http.StatusBadRequest, errorResponse{Error: "invalid_keyword_profile"})
		default:
			s.writeError(w, err)
		}
		return
	}
	s.writeJSON(w, http.StatusOK, profile)
}

func (s *Server) deleteProfile(w http.ResponseWriter, r *http.Request) {
	deleted, err := s.profiles.Delete(r.Context(), r.PathValue("id"))
	if err != nil {
		s.writeError(w, err)
		return
	}
	if !deleted {
		s.writeJSON(w, http.StatusNotFound, errorResponse{Error: "not_found"})
		return
	}
	s.writeJSON(w, http.StatusOK, deleteProfileResponse{Deleted: true})
}

// health is unauthenticated readiness: the database must answer and every
// enabled profile must compile. A bad stored profile reports its stable ID so
// an operator can fix or disable it through the management API.
func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	if !s.store.Ping(r.Context()) {
		s.writeJSON(w, http.StatusServiceUnavailable, healthResponse{
			Status: "degraded",
			Reason: "database_unavailable",
		})
		return
	}
	if invalid := s.profiles.Invalid(); len(invalid) > 0 {
		s.writeJSON(w, http.StatusServiceUnavailable, healthResponse{
			Status:  "degraded",
			Reason:  "kws_profile_invalid",
			Profile: invalid[0].ID,
		})
		return
	}
	s.writeJSON(w, http.StatusOK, healthResponse{Status: "ok"})
}
