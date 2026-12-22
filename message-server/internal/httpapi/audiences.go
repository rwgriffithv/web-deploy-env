package httpapi

import (
	"bytes"
	"encoding/json"
	"net/http"

	"github.com/rwgriffithv/web-deploy-env/message-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/message-server/internal/store"
)

// audienceMetadataResponse is the per-kind GET metadata envelope. Explicit
// audiences expose entryCount and an optional targetCount while collecting;
// group audiences expose groupId/membershipVersion and never entryCount.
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

type createAudienceRequest struct {
	ClientKey json.RawMessage `json:"clientKey"`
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
	var request createAudienceRequest
	fields, err := decodeStrictFields(w, r, &request)
	if err != nil {
		return err
	}
	var clientKey *string
	if raw, present := fields["clientKey"]; present {
		value, ok := parseRawString(raw)
		if !ok || !visibleString(value, 128) {
			return apierr.New(400, "invalid_request")
		}
		clientKey = &value
	}
	if err := s.acquireGroupSend(w, grant.Principal); err != nil {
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
	if id == "" {
		return apierr.New(404, "not_found")
	}
	grant, err := s.sendGrant(r)
	if err != nil {
		return err
	}
	switch r.Method {
	case http.MethodGet:
		if err := s.acquire(w, "read", grant.Principal); err != nil {
			return err
		}
		audience, err := s.db.GetAudience(r.Context(), grant.SourceApp, grant.AuthSub, id)
		if err != nil {
			return err
		}
		s.writeJSON(w, http.StatusOK, audienceMetadataFromStore(audience))
		return nil
	case http.MethodDelete:
		if err := s.acquireGroupSend(w, grant.Principal); err != nil {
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

type audienceEntriesRequest struct {
	Add json.RawMessage `json:"add"`
}

func (s *Server) audienceEntries(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodPost {
		return apierr.New(404, "not_found")
	}
	id := r.PathValue("id")
	if id == "" {
		return apierr.New(404, "not_found")
	}
	grant, err := s.sendGrant(r)
	if err != nil {
		return err
	}
	var request audienceEntriesRequest
	fields, err := decodeStrictFields(w, r, &request)
	if err != nil {
		return err
	}
	raw, present := fields["add"]
	if !present {
		return apierr.New(400, "invalid_request")
	}
	entries, ok := parseRawStringArray(raw)
	if !ok {
		return apierr.New(400, "invalid_request")
	}
	maxBatch := s.settings.Get("max_group_batch_recipients")
	if len(entries) < 1 || len(entries) > maxBatch {
		return apierr.New(400, "invalid_request")
	}
	for _, entry := range entries {
		if !visibleString(entry, 128) {
			return apierr.New(400, "invalid_request")
		}
	}
	if err := s.acquireGroupSend(w, grant.Principal); err != nil {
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
	if id == "" {
		return apierr.New(404, "not_found")
	}
	grant, err := s.sendGrant(r)
	if err != nil {
		return err
	}
	if r.Body != nil && r.ContentLength != 0 {
		var empty struct{}
		fields, err := decodeStrictFields(w, r, &empty)
		if err != nil {
			return err
		}
		if len(fields) > 0 {
			return apierr.New(400, "invalid_request")
		}
	}
	if err := s.acquireGroupSend(w, grant.Principal); err != nil {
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

type audienceMessageRequest struct {
	Kind           *string         `json:"kind"`
	Subject        *string         `json:"subject"`
	Body           *string         `json:"body"`
	Data           json.RawMessage `json:"data"`
	ActionURL      *string         `json:"actionUrl"`
	SourceRef      *string         `json:"sourceRef"`
	IdempotencyKey *string         `json:"idempotencyKey"`
	ForwardToEmail *bool           `json:"forwardToEmail"`
}

var audienceContentFields = map[string]bool{
	"kind":           true,
	"subject":        true,
	"body":           true,
	"data":           true,
	"actionUrl":      true,
	"sourceRef":      true,
	"idempotencyKey": true,
	"forwardToEmail": true,
}

func (s *Server) audienceMessages(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodPost {
		return apierr.New(404, "not_found")
	}
	id := r.PathValue("id")
	if id == "" {
		return apierr.New(404, "not_found")
	}
	grant, err := s.sendGrant(r)
	if err != nil {
		return err
	}
	fields, err := readJSONObject(w, r)
	if err != nil {
		return err
	}
	for key := range fields {
		if !audienceContentFields[key] {
			return apierr.New(400, "invalid_request")
		}
	}
	var request audienceMessageRequest
	encoded, err := json.Marshal(fields)
	if err != nil {
		return apierr.New(400, "invalid_json_body")
	}
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		return apierr.New(400, "invalid_json_body")
	}
	content, key, err := parseConversationContent(request.Kind, request.Subject,
		request.Body, request.IdempotencyKey, request.Data, request.ActionURL,
		request.SourceRef, request.ForwardToEmail)
	if err != nil {
		return err
	}
	action, sourceRef := hashActionValues(content)
	hash, err := store.ConversationRequestHash(store.ConversationHashPayload{
		Op:             "audience_message",
		AudienceID:     id,
		Kind:           content.Kind,
		Subject:        content.Subject,
		Body:           content.Body,
		Data:           content.Data,
		ActionURL:      action,
		SourceRef:      sourceRef,
		ForwardToEmail: content.ForwardToEmail,
	})
	if err != nil {
		return apierr.New(400, "invalid_request")
	}
	if err := s.acquireGroupSend(w, grant.Principal); err != nil {
		return err
	}
	result, err := s.db.SendAudienceMessage(r.Context(), store.AudienceMessageInput{
		SourceApp:       grant.SourceApp,
		SenderPrincipal: grant.Principal,
		SenderAuthSub:   grant.AuthSub,
		IdempotencyKey:  key,
		RequestHash:     hash,
		AudienceID:      id,
		Content:         content,
		Limits:          s.conversationLimits(grant),
	})
	if err != nil {
		return err
	}
	return s.writeConversationResult(w, result)
}
