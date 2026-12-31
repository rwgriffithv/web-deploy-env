package httpapi

import (
	"net/http"

	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/store"
)

type audienceMetadataResponse struct {
	ID                string  `json:"id"`
	Kind              string  `json:"kind"`
	State             string  `json:"state"`
	EntryCount        *int    `json:"entryCount,omitempty"`
	GroupID           *string `json:"groupId,omitempty"`
	MembershipVersion *int    `json:"membershipVersion,omitempty"`
	TargetCount       *int    `json:"targetCount,omitempty"`
	CreatedAt         int64   `json:"createdAt"`
	SealedAt          *int64  `json:"sealedAt,omitempty"`
	SentAt            *int64  `json:"sentAt,omitempty"`
	MessageID         *string `json:"messageId,omitempty"`
}

func audienceMetadataFromStore(audience *store.Audience) audienceMetadataResponse {
	response := audienceMetadataResponse{
		ID:          audience.ID,
		Kind:        audience.Kind,
		State:       audience.State,
		TargetCount: audience.TargetCount,
		CreatedAt:   audience.CreatedAt,
		SealedAt:    audience.SealedAt,
		SentAt:      audience.SentAt,
		MessageID:   audience.MessageID,
	}
	if audience.Kind == store.AudienceKindGroup {
		response.GroupID = audience.GroupID
		response.MembershipVersion = audience.MembershipVersion
	} else {
		count := audience.EntryCount
		response.EntryCount = &count
	}
	return response
}

type createAudienceResponse struct {
	Audience audienceMetadataResponse `json:"audience"`
	Created  bool                     `json:"created"`
}

func (s *Server) audiences(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodPost {
		return apierr.New(404, "not_found")
	}
	grant, err := s.sendGrant(r)
	if err != nil {
		return err
	}
	if err := s.requireNotBanned(r, grant.AuthSub); err != nil {
		return err
	}
	if _, err := queryValues(r); err != nil {
		return err
	}
	fields, err := readFields(w, r)
	if err != nil {
		return err
	}
	if err := rejectUnknownFields(fields, "clientKey"); err != nil {
		return err
	}
	clientKey, err := optionalStringField(fields, "clientKey")
	if err != nil {
		return err
	}
	if clientKey != nil && !visibleString(*clientKey, 128) {
		return apierr.New(400, "invalid_request")
	}
	if err := s.acquireGroupSend(r.Context(), grant.Principal); err != nil {
		return err
	}
	audience, created, err := s.db.CreateOrGetAudience(r.Context(), store.CreateAudienceInput{
		SourceApp:        grant.SourceApp,
		ClientKey:        clientKey,
		CreatedByAuthSub: grant.AuthSub,
		Limits:           s.conversationLimits(grant),
		Now:              s.nowUnix(),
	})
	if err != nil {
		return err
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	s.writeJSON(w, status, createAudienceResponse{
		Audience: audienceMetadataFromStore(audience),
		Created:  created,
	})
	return nil
}

func (s *Server) audienceItem(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("id")
	if id == "" || !visibleString(id, 128) {
		return apierr.New(404, "not_found")
	}
	if _, err := queryValues(r); err != nil {
		return err
	}
	grant, err := s.sendGrant(r)
	if err != nil {
		return err
	}
	switch r.Method {
	case http.MethodGet:
		if err := s.acquire(r.Context(), "read", grant.Principal); err != nil {
			return err
		}
		audience, err := s.db.GetAudience(r.Context(), grant.SourceApp, grant.AuthSub, id)
		if err != nil {
			return err
		}
		s.writeJSON(w, http.StatusOK, audienceMetadataFromStore(audience))
		return nil
	case http.MethodDelete:
		if err := requireEmptyBody(w, r); err != nil {
			return err
		}
		if err := s.acquireGroupSend(r.Context(), grant.Principal); err != nil {
			return err
		}
		if err := s.db.DeleteAudience(r.Context(), grant.SourceApp, grant.AuthSub, id); err != nil {
			return err
		}
		s.writeJSON(w, http.StatusOK, successResponse{Success: true})
		return nil
	default:
		return apierr.New(404, "not_found")
	}
}

func (s *Server) audienceEntries(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodPost {
		return apierr.New(404, "not_found")
	}
	id := r.PathValue("id")
	if id == "" || !visibleString(id, 128) {
		return apierr.New(404, "not_found")
	}
	grant, err := s.sendGrant(r)
	if err != nil {
		return err
	}
	if err := s.requireNotBanned(r, grant.AuthSub); err != nil {
		return err
	}
	if _, err := queryValues(r); err != nil {
		return err
	}
	fields, err := readFields(w, r)
	if err != nil {
		return err
	}
	if err := rejectUnknownFields(fields, "add"); err != nil {
		return err
	}
	raw, present := fields["add"]
	if !present {
		return apierr.New(400, "invalid_request")
	}
	entries, err := stringArrayField(raw)
	if err != nil {
		return err
	}
	maxBatch := s.settings.Get("max_group_batch_recipients")
	if len(entries) < 1 || len(entries) > maxBatch {
		return apierr.New(400, "invalid_request")
	}
	seen := map[string]bool{}
	for _, entry := range entries {
		if !visibleString(entry, 128) || seen[entry] {
			return apierr.New(400, "invalid_request")
		}
		seen[entry] = true
	}
	if err := s.acquireGroupSend(r.Context(), grant.Principal); err != nil {
		return err
	}
	result, err := s.db.AddAudienceEntries(r.Context(), store.AudienceEntriesInput{
		SourceApp:        grant.SourceApp,
		CreatedByAuthSub: grant.AuthSub,
		AudienceID:       id,
		Add:              entries,
		Limits:           s.conversationLimits(grant),
		Now:              s.nowUnix(),
	})
	if err != nil {
		return err
	}
	s.writeJSON(w, http.StatusOK, result)
	return nil
}

func (s *Server) audienceSeal(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodPost {
		return apierr.New(404, "not_found")
	}
	id := r.PathValue("id")
	if id == "" || !visibleString(id, 128) {
		return apierr.New(404, "not_found")
	}
	grant, err := s.sendGrant(r)
	if err != nil {
		return err
	}
	if err := s.requireNotBanned(r, grant.AuthSub); err != nil {
		return err
	}
	if _, err := queryValues(r); err != nil {
		return err
	}
	if err := requireEmptyBody(w, r); err != nil {
		return err
	}
	if err := s.acquireGroupSend(r.Context(), grant.Principal); err != nil {
		return err
	}
	audience, err := s.db.SealAudience(r.Context(), store.AudienceSealInput{
		SourceApp:        grant.SourceApp,
		CreatedByAuthSub: grant.AuthSub,
		AudienceID:       id,
		Limits:           s.conversationLimits(grant),
		Now:              s.nowUnix(),
	})
	if err != nil {
		return err
	}
	s.writeJSON(w, http.StatusOK, audienceMetadataFromStore(audience))
	return nil
}

func (s *Server) audienceMessages(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodPost {
		return apierr.New(404, "not_found")
	}
	id := r.PathValue("id")
	if id == "" || !visibleString(id, 128) {
		return apierr.New(404, "not_found")
	}
	grant, err := s.sendGrant(r)
	if err != nil {
		return err
	}
	if err := s.requireNotBanned(r, grant.AuthSub); err != nil {
		return err
	}
	if _, err := queryValues(r); err != nil {
		return err
	}
	fields, err := readFields(w, r)
	if err != nil {
		return err
	}
	if err := rejectUnknownFields(fields, "idempotencyKey", "contentProtection",
		"contentEnvelope", "notificationPath", "senderDisplayName", "moderationText"); err != nil {
		return err
	}
	content, key, err := parseEnvelopeContent(fields, true)
	if err != nil {
		return err
	}
	if content.ContentProtection != store.ContentProtectionPlaintext {
		return store.ErrContentProtectionUnsupported
	}
	moderationText, err := parseCapabilityModerationText(fields, content.ContentProtection)
	if err != nil {
		return err
	}
	hash, err := computeMessageHash(store.MessageSendHashPayload{
		SourceApp:         grant.SourceApp,
		AudienceID:        id,
		ContentProtection: content.ContentProtection,
		ContentEnvelope:   content.ContentEnvelope,
		NotificationPath:  content.NotificationPath,
	})
	if err != nil {
		return err
	}
	if err := s.acquireGroupSend(r.Context(), grant.Principal); err != nil {
		return err
	}
	result, err := s.db.SendAudienceMessage(r.Context(), store.AudienceMessageInput{
		SourceApp:       grant.SourceApp,
		SenderPrincipal: grant.Principal,
		SenderAuthSub:   grant.AuthSub,
		IdempotencyKey:  key,
		RequestHash:     hash,
		AudienceID:      id,
		ModerationText:  moderationText,
		Content:         content,
		Limits:          s.conversationLimits(grant),
	})
	if err != nil {
		return err
	}
	return s.writeConversationResult(w, result)
}
