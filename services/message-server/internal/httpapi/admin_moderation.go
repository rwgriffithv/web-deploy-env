package httpapi

import (
	"bytes"
	"encoding/json"
	"net/http"

	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/cursor"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/moderation"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/store"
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

func parseLexiconTerms(raw json.RawMessage) ([]string, error) {
	if len(bytes.TrimSpace(raw)) == 0 || isJSONNull(raw) {
		return nil, apierr.New(400, "invalid_lexicon")
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil || items == nil {
		return nil, apierr.New(400, "invalid_lexicon")
	}
	if len(items) > moderation.MaxLexiconTerms {
		return nil, apierr.New(400, "invalid_lexicon")
	}
	terms := make([]string, 0, len(items))
	for _, item := range items {
		if len(bytes.TrimSpace(item)) == 0 || isJSONNull(item) {
			return nil, apierr.New(400, "invalid_lexicon")
		}
		var term string
		if err := json.Unmarshal(item, &term); err != nil {
			return nil, apierr.New(400, "invalid_lexicon")
		}
		terms = append(terms, term)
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
			Terms:     lexicon.Terms,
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
	if err := s.acquire(r.Context(), "moderation_write", servicePrincipal); err != nil {
		return err
	}
	lexicon, err := s.db.ReplaceLexicon(r.Context(), expectedRevision, terms, actor, s.nowUnix())
	if err != nil {
		return err
	}
	s.writeJSON(w, http.StatusOK, lexiconResponse{
		Revision:  lexicon.Revision,
		UpdatedAt: lexicon.UpdatedAt,
		Terms:     lexicon.Terms,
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

func directoryOptionalString(fields map[string]json.RawMessage, key, fallback string) (string, error) {
	raw, present := fields[key]
	if !present {
		return fallback, nil
	}
	return parseFieldString(raw)
}

func directoryOptionalInt(fields map[string]json.RawMessage, key string, fallback, min, max int) (int, error) {
	raw, present := fields[key]
	if !present {
		return fallback, nil
	}
	value, err := parseStrictInt64(raw)
	if err != nil || value < int64(min) || value > int64(max) {
		return 0, apierr.New(400, "invalid_request")
	}
	return int(value), nil
}

func (s *Server) adminModerationDirectory(w http.ResponseWriter, r *http.Request) error {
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
	if err := rejectUnknownFields(fields, "authSubs", "limit", "offset", "banStatus",
		"warningStatus", "minWarnings", "sort", "direction"); err != nil {
		return err
	}
	var authSubs []string
	if raw, present := fields["authSubs"]; present {
		parsed, err := stringArrayField(raw)
		if err != nil {
			return err
		}
		if len(parsed) > store.MaxAdminWarningList {
			return apierr.New(400, "invalid_request")
		}
		seen := map[string]bool{}
		for _, authSub := range parsed {
			if !validModerationAuthSubPath(authSub) || seen[authSub] {
				return apierr.New(400, "invalid_request")
			}
			seen[authSub] = true
		}
		authSubs = parsed
	}
	limit, err := directoryOptionalInt(fields, "limit", store.DefaultDirectoryPageSize, 1, store.MaxDirectoryPageSize)
	if err != nil {
		return err
	}
	offset, err := directoryOptionalInt(fields, "offset", 0, 0, store.MaxDirectoryOffset)
	if err != nil {
		return err
	}
	banStatus, err := directoryOptionalString(fields, "banStatus", "any")
	if err != nil {
		return err
	}
	warningStatus, err := directoryOptionalString(fields, "warningStatus", "any")
	if err != nil {
		return err
	}
	minWarnings, err := directoryOptionalInt(fields, "minWarnings", 0, 0, store.MaxDirectoryMinWarnings)
	if err != nil {
		return err
	}
	sortBy, err := directoryOptionalString(fields, "sort", "last_warning")
	if err != nil {
		return err
	}
	direction, err := directoryOptionalString(fields, "direction", "desc")
	if err != nil {
		return err
	}
	page, err := s.db.ModerationDirectory(r.Context(), store.ModerationDirectoryQuery{
		AuthSubs:      authSubs,
		Limit:         limit,
		Offset:        offset,
		BanStatus:     banStatus,
		WarningStatus: warningStatus,
		MinWarnings:   minWarnings,
		Sort:          sortBy,
		Direction:     direction,
	}, s.nowUnix())
	if err != nil {
		return err
	}
	users := make([]moderationDirectoryUserResponse, 0, len(page.Users))
	for i := range page.Users {
		user := &page.Users[i]
		users = append(users, moderationDirectoryUserResponse{
			AuthSub:                user.AuthSub,
			ActiveBan:              moderationBanFromStore(user.ActiveBan),
			UnacknowledgedWarnings: user.UnacknowledgedWarnings,
			TotalWarnings:          user.TotalWarnings,
			LastWarningAt:          user.LastWarningAt,
			LastBannedAt:           user.LastBannedAt,
		})
	}
	s.writeJSON(w, http.StatusOK, moderationDirectoryResponse{
		Users: users, Total: page.Total, Limit: page.Limit, Offset: page.Offset,
	})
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
	if err := s.acquire(r.Context(), "moderation_write", servicePrincipal); err != nil {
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
	if err := s.acquire(r.Context(), "moderation_write", servicePrincipal); err != nil {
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
	if err := s.acquire(r.Context(), "moderation_write", servicePrincipal); err != nil {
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
	if err := s.acquire(r.Context(), "moderation_write", servicePrincipal); err != nil {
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
