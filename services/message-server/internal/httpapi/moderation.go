package httpapi

import (
	"net/http"

	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/authcap"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/store"
)

// requireNotBanned enforces a messaging-scoped ban from verified capability
// identity. Callers invoke it after capability verification and before any
// mutation or rate-limit/quota acquisition.
func (s *Server) requireNotBanned(r *http.Request, authSub string) error {
	ban, err := s.db.GetActiveBan(r.Context(), authSub, s.nowUnix())
	if err != nil {
		return err
	}
	if ban != nil {
		return store.ErrMessagingBanned
	}
	return nil
}

func (s *Server) moderationGrant(r *http.Request, action string) (*authcap.ModerationGrant, error) {
	tokenValue, err := authcap.CapabilityFromHeader(r.Header)
	if err != nil {
		return nil, err
	}
	grant, err := s.verifier.VerifyModeration(r.Context(), tokenValue)
	if err != nil {
		return nil, err
	}
	if grant.Action != action {
		return nil, authcap.ErrScope
	}
	return grant, nil
}

func moderationActiveBanView(ban *store.ModerationBan) *moderationActiveBanResponse {
	if ban == nil {
		return nil
	}
	return &moderationActiveBanResponse{BannedUntil: ban.BannedUntil, Reason: ban.Reason}
}

func (s *Server) moderationStatus(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodGet {
		return apierr.New(404, "not_found")
	}
	grant, err := s.moderationGrant(r, "status")
	if err != nil {
		return err
	}
	if _, err := queryValues(r); err != nil {
		return err
	}
	if err := s.acquire(r.Context(), "read", grant.Principal); err != nil {
		return err
	}
	now := s.nowUnix()
	ban, err := s.db.GetActiveBan(r.Context(), grant.AuthSub, now)
	if err != nil {
		return err
	}
	warnings, err := s.db.ListActiveWarnings(r.Context(), grant.AuthSub)
	if err != nil {
		return err
	}
	items := make([]moderationUserWarningResponse, 0, len(warnings))
	for _, warning := range warnings {
		items = append(items, moderationUserWarningResponse{
			ID: warning.ID, Reason: warning.Reason, CreatedAt: warning.CreatedAt,
		})
	}
	s.writeJSON(w, http.StatusOK, moderationStatusResponse{
		ActiveBan: moderationActiveBanView(ban),
		Warnings:  items,
	})
	return nil
}

func (s *Server) moderationAcknowledgeWarning(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodPost {
		return apierr.New(404, "not_found")
	}
	grant, err := s.moderationGrant(r, "acknowledge")
	if err != nil {
		return err
	}
	id := r.PathValue("id")
	if id == "" || !visibleString(id, 128) {
		return apierr.New(404, "not_found")
	}
	if _, err := queryValues(r); err != nil {
		return err
	}
	if err := requireEmptyBody(w, r); err != nil {
		return err
	}
	if err := s.acquire(r.Context(), "read", grant.Principal); err != nil {
		return err
	}
	if err := s.db.AcknowledgeWarning(r.Context(), grant.AuthSub, id, s.nowUnix()); err != nil {
		return err
	}
	s.writeJSON(w, http.StatusOK, successResponse{Success: true})
	return nil
}
