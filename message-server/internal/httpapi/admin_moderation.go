package httpapi

import (
	"bytes"
	"encoding/json"
	"net/http"

	"github.com/rwgriffithv/web-deploy-env/message-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/message-server/internal/cursor"
	"github.com/rwgriffithv/web-deploy-env/message-server/internal/moderation"
	"github.com/rwgriffithv/web-deploy-env/message-server/internal/store"
)

func validModerationAuthSubPath(value string) bool {
	return visibleString(value, 128) && len(value) <= 128
}

// moderationActor resolves the audit label from the optional actorAuthSub
// field. The service token remains the authorization boundary; the label is
// metadata only.
func moderationActor(fields map[string]json.RawMessage) (string, error) {
	raw, present := fields["actorAuthSub"]
	if !present {
		return store.ServiceModerationActor, nil
	}
	value, err := parseFieldString(raw)
	if err != nil || !validModerationAuthSubPath(value) {
		return "", apierr.New(400, "invalid_request")
	}
	return "admin:" + value, nil
}

func lexiconTermsFromStore(terms []moderation.Term) []lexiconTermResponse {
	items := make([]lexiconTermResponse, 0, len(terms))
	for _, term := range terms {
		items = append(items, lexiconTermResponse{Term: term.Term, Action: term.Action})
	}
	return items
}

func parseLexiconTerms(raw json.RawMessage) ([]moderation.Term, error) {
	if len(bytes.TrimSpace(raw)) == 0 || isJSONNull(raw) {
		return nil, apierr.New(400, "invalid_lexicon")
	}
	var objects []json.RawMessage
	if err := json.Unmarshal(raw, &objects); err != nil || objects == nil {
		return nil, apierr.New(400, "invalid_lexicon")
	}
	if len(objects) > moderation.MaxLexiconTerms {
		return nil, apierr.New(400, "invalid_lexicon")
	}
	terms := make([]moderation.Term, 0, len(objects))
	for _, object := range objects {
		fields, err := parseStrictFields(object)
		if err != nil || rejectUnknownFields(fields, "term", "action") != nil {
			return nil, apierr.New(400, "invalid_lexicon")
		}
		term, err := requiredStringField(fields, "term")
		if err != nil {
			return nil, apierr.New(400, "invalid_lexicon")
		}
		action, err := requiredStringField(fields, "action")
		if err != nil {
			return nil, apierr.New(400, "invalid_lexicon")
		}
		if action != moderation.ActionWarn && action != moderation.ActionBlock {
			return nil, apierr.New(400, "invalid_lexicon")
		}
		terms = append(terms, moderation.Term{Term: term, Action: action})
	}
	return terms, nil
}

func parseDurationSeconds(fields map[string]json.RawMessage) (int, error) {
	raw, present := fields["durationSeconds"]
	if !present {
		return 0, store.ErrInvalidDuration
	}
	value, err := parseStrictInt64(raw)
	if err != nil || value < 1 || value > store.MaxBanDurationSeconds {
		return 0, store.ErrInvalidDuration
	}
	return int(value), nil
}

func moderationBanFromStore(ban *store.ModerationBan) *moderationAdminBanResponse {
	if ban == nil {
		return nil
	}
	return &moderationAdminBanResponse{
		BannedUntil: ban.BannedUntil,
		Reason:      ban.Reason,
		IssuedBy:    ban.IssuedBy,
		IssuedAt:    ban.IssuedAt,
		UpdatedAt:   ban.UpdatedAt,
	}
}

func moderationWarningFromStore(warning *store.ModerationWarning) moderationAdminWarningResponse {
	return moderationAdminWarningResponse{
		ID:             warning.ID,
		Reason:         warning.Reason,
		Source:         warning.Source,
		MatchedTerm:    warning.MatchedTerm,
		MessageID:      warning.MessageID,
		IssuedBy:       warning.IssuedBy,
		CreatedAt:      warning.CreatedAt,
		AcknowledgedAt: warning.AcknowledgedAt,
		RevokedAt:      warning.RevokedAt,
		RevokedBy:      warning.RevokedBy,
	}
}

func (s *Server) adminModerationLexicon(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodGet && r.Method != http.MethodPut {
		return apierr.New(404, "not_found")
	}
	if err := s.requireService(r); err != nil {
		return err
	}
	if _, err := queryValues(r); err != nil {
		return err
	}
	if r.Method == http.MethodGet {
		lexicon, err := s.db.GetLexicon(r.Context())
		if err != nil {
			return err
		}
		s.writeJSON(w, http.StatusOK, lexiconResponse{
			Revision:  lexicon.Revision,
			UpdatedAt: lexicon.UpdatedAt,
			Terms:     lexiconTermsFromStore(lexicon.Terms),
		})
		return nil
	}
	fields, err := readFields(w, r)
	if err != nil {
		return err
	}
	if err := rejectUnknownFields(fields, "expectedRevision", "terms", "actorAuthSub"); err != nil {
		return err
	}
	expectedRevision, err := requiredIntField(fields, "expectedRevision")
	if err != nil || expectedRevision < 1 {
		return apierr.New(400, "invalid_request")
	}
	rawTerms, present := fields["terms"]
	if !present {
		return apierr.New(400, "invalid_lexicon")
	}
	terms, err := parseLexiconTerms(rawTerms)
	if err != nil {
		return err
	}
	actor, err := moderationActor(fields)
	if err != nil {
		return err
	}
	if err := s.acquire("moderation_write", servicePrincipal); err != nil {
		return err
	}
	lexicon, err := s.db.ReplaceLexicon(r.Context(), expectedRevision, terms, actor, s.nowUnix())
	if err != nil {
		return err
	}
	s.writeJSON(w, http.StatusOK, lexiconResponse{
		Revision:  lexicon.Revision,
		UpdatedAt: lexicon.UpdatedAt,
		Terms:     lexiconTermsFromStore(lexicon.Terms),
	})
	return nil
}

func (s *Server) adminModerationUser(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodGet {
		return apierr.New(404, "not_found")
	}
	if err := s.requireService(r); err != nil {
		return err
	}
	authSub := r.PathValue("auth_sub")
	if !validModerationAuthSubPath(authSub) {
		return apierr.New(400, "invalid_request")
	}
	if _, err := queryValues(r); err != nil {
		return err
	}
	detail, err := s.db.ModerationUserDetail(r.Context(), authSub, s.nowUnix())
	if err != nil {
		return err
	}
	warnings := make([]moderationAdminWarningResponse, 0, len(detail.Warnings))
	for i := range detail.Warnings {
		warnings = append(warnings, moderationWarningFromStore(&detail.Warnings[i]))
	}
	s.writeJSON(w, http.StatusOK, moderationUserDetailResponse{
		AuthSub:        detail.AuthSub,
		ActiveBan:      moderationBanFromStore(detail.ActiveBan),
		WarningSummary: moderationWarningSummaryResponse(detail.WarningSummary),
		Warnings:       warnings,
	})
	return nil
}

func (s *Server) adminModerationSummaries(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodPost {
		return apierr.New(404, "not_found")
	}
	if err := s.requireService(r); err != nil {
		return err
	}
	if _, err := queryValues(r); err != nil {
		return err
	}
	fields, err := readFields(w, r)
	if err != nil {
		return err
	}
	if err := rejectUnknownFields(fields, "authSubs"); err != nil {
		return err
	}
	raw, present := fields["authSubs"]
	if !present {
		return apierr.New(400, "invalid_request")
	}
	authSubs, err := stringArrayField(raw)
	if err != nil {
		return err
	}
	if len(authSubs) > store.MaxAdminWarningList {
		return apierr.New(400, "invalid_request")
	}
	seen := map[string]bool{}
	for _, authSub := range authSubs {
		if !validModerationAuthSubPath(authSub) || seen[authSub] {
			return apierr.New(400, "invalid_request")
		}
		seen[authSub] = true
	}
	summaries, err := s.db.ModerationSummaries(r.Context(), authSubs, s.nowUnix())
	if err != nil {
		return err
	}
	users := make([]moderationUserSummaryResponse, 0, len(summaries))
	for _, summary := range summaries {
		users = append(users, moderationUserSummaryResponse{
			AuthSub:                summary.AuthSub,
			ActiveBan:              moderationBanFromStore(summary.ActiveBan),
			UnacknowledgedWarnings: summary.UnacknowledgedWarnings,
			TotalWarnings:          summary.TotalWarnings,
		})
	}
	s.writeJSON(w, http.StatusOK, moderationSummariesResponse{Users: users})
	return nil
}

func (s *Server) adminModerationCreateWarning(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodPost {
		return apierr.New(404, "not_found")
	}
	if err := s.requireService(r); err != nil {
		return err
	}
	authSub := r.PathValue("auth_sub")
	if !validModerationAuthSubPath(authSub) {
		return apierr.New(400, "invalid_request")
	}
	if _, err := queryValues(r); err != nil {
		return err
	}
	fields, err := readFields(w, r)
	if err != nil {
		return err
	}
	if err := rejectUnknownFields(fields, "reason", "actorAuthSub"); err != nil {
		return err
	}
	reason, err := requiredStringField(fields, "reason")
	if err != nil {
		return err
	}
	actor, err := moderationActor(fields)
	if err != nil {
		return err
	}
	if err := s.acquire("moderation_write", servicePrincipal); err != nil {
		return err
	}
	warning, err := s.db.CreateManualWarning(r.Context(), authSub, reason, actor, s.nowUnix())
	if err != nil {
		return err
	}
	s.writeJSON(w, http.StatusCreated, moderationWarningEnvelope{
		Warning: moderationWarningFromStore(warning),
	})
	return nil
}

func (s *Server) adminModerationRevokeWarning(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodPost {
		return apierr.New(404, "not_found")
	}
	if err := s.requireService(r); err != nil {
		return err
	}
	authSub := r.PathValue("auth_sub")
	warningID := r.PathValue("warning_id")
	if !validModerationAuthSubPath(authSub) {
		return apierr.New(400, "invalid_request")
	}
	if !visibleString(warningID, 128) || len(warningID) > 128 {
		return apierr.New(404, "not_found")
	}
	if _, err := queryValues(r); err != nil {
		return err
	}
	fields, err := readFields(w, r)
	if err != nil {
		return err
	}
	if err := rejectUnknownFields(fields, "actorAuthSub"); err != nil {
		return err
	}
	actor, err := moderationActor(fields)
	if err != nil {
		return err
	}
	if err := s.acquire("moderation_write", servicePrincipal); err != nil {
		return err
	}
	warning, err := s.db.RevokeWarning(r.Context(), authSub, warningID, actor, s.nowUnix())
	if err != nil {
		return err
	}
	s.writeJSON(w, http.StatusOK, moderationWarningEnvelope{
		Warning: moderationWarningFromStore(warning),
	})
	return nil
}

func (s *Server) adminModerationBan(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodPost {
		return apierr.New(404, "not_found")
	}
	if err := s.requireService(r); err != nil {
		return err
	}
	authSub := r.PathValue("auth_sub")
	if !validModerationAuthSubPath(authSub) {
		return apierr.New(400, "invalid_request")
	}
	if _, err := queryValues(r); err != nil {
		return err
	}
	fields, err := readFields(w, r)
	if err != nil {
		return err
	}
	if err := rejectUnknownFields(fields, "durationSeconds", "reason", "actorAuthSub"); err != nil {
		return err
	}
	duration, err := parseDurationSeconds(fields)
	if err != nil {
		return err
	}
	reason, err := optionalStringField(fields, "reason")
	if err != nil {
		return err
	}
	actor, err := moderationActor(fields)
	if err != nil {
		return err
	}
	if err := s.acquire("moderation_write", servicePrincipal); err != nil {
		return err
	}
	ban, err := s.db.BanUser(r.Context(), authSub, duration, reason, actor, s.nowUnix())
	if err != nil {
		return err
	}
	s.writeJSON(w, http.StatusOK, moderationBanEnvelope{Ban: *moderationBanFromStore(ban)})
	return nil
}

func (s *Server) adminModerationUnban(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodPost {
		return apierr.New(404, "not_found")
	}
	if err := s.requireService(r); err != nil {
		return err
	}
	authSub := r.PathValue("auth_sub")
	if !validModerationAuthSubPath(authSub) {
		return apierr.New(400, "invalid_request")
	}
	if _, err := queryValues(r); err != nil {
		return err
	}
	fields, err := readFields(w, r)
	if err != nil {
		return err
	}
	if err := rejectUnknownFields(fields, "actorAuthSub"); err != nil {
		return err
	}
	actor, err := moderationActor(fields)
	if err != nil {
		return err
	}
	if err := s.acquire("moderation_write", servicePrincipal); err != nil {
		return err
	}
	if err := s.db.UnbanUser(r.Context(), authSub, actor, s.nowUnix()); err != nil {
		return err
	}
	s.writeJSON(w, http.StatusOK, successResponse{Success: true})
	return nil
}

func (s *Server) adminModerationEvents(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodGet {
		return apierr.New(404, "not_found")
	}
	if err := s.requireService(r); err != nil {
		return err
	}
	values, err := queryValues(r, "limit", "cursor")
	if err != nil {
		return err
	}
	limit, err := parsePositiveLimit(values.Get("limit"), 50, store.MaxModerationEventPage)
	if err != nil {
		return err
	}
	var seqCursor *store.SeqCursor
	if raw := values.Get("cursor"); raw != "" {
		seqCursor, err = s.decodeSeqCursor(cursor.RouteAdminModerationEvents, raw)
		if err != nil {
			return err
		}
	}
	events, next, err := s.db.ListModerationEvents(r.Context(), limit, seqCursor)
	if err != nil {
		return err
	}
	items := make([]moderationEventResponse, 0, len(events))
	for _, event := range events {
		items = append(items, moderationEventResponse{
			Seq:       event.Seq,
			Kind:      event.Kind,
			AuthSub:   event.AuthSub,
			Actor:     event.Actor,
			Detail:    event.Detail,
			CreatedAt: event.CreatedAt,
		})
	}
	response := moderationEventsResponse{Events: items}
	if next != nil {
		encoded, err := s.encodeSeqCursor(cursor.RouteAdminModerationEvents, next.Seq)
		if err != nil {
			return err
		}
		response.NextCursor = &encoded
	}
	s.writeJSON(w, http.StatusOK, response)
	return nil
}
