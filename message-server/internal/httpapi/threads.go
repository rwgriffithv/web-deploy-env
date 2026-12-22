package httpapi

import (
	"encoding/json"
	"net/http"

	"github.com/rwgriffithv/web-deploy-env/message-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/message-server/internal/store"
)

type threadCreateRequest struct {
	RootMessageID  *string         `json:"rootMessageId"`
	Label          *string         `json:"label"`
	Recipients     json.RawMessage `json:"recipients"`
	Kind           *string         `json:"kind"`
	Subject        *string         `json:"subject"`
	Body           *string         `json:"body"`
	Data           json.RawMessage `json:"data"`
	ActionURL      *string         `json:"actionUrl"`
	SourceRef      *string         `json:"sourceRef"`
	IdempotencyKey *string         `json:"idempotencyKey"`
	ForwardToEmail *bool           `json:"forwardToEmail"`
	SourceApp      *string         `json:"sourceApp"`
}

type threadReplyRequest struct {
	ReplyToMessageID *string         `json:"replyToMessageId"`
	Recipients       json.RawMessage `json:"recipients"`
	Kind             *string         `json:"kind"`
	Subject          *string         `json:"subject"`
	Body             *string         `json:"body"`
	Data             json.RawMessage `json:"data"`
	ActionURL        *string         `json:"actionUrl"`
	SourceRef        *string         `json:"sourceRef"`
	IdempotencyKey   *string         `json:"idempotencyKey"`
	ForwardToEmail   *bool           `json:"forwardToEmail"`
	SourceApp        *string         `json:"sourceApp"`
}

func (s *Server) createThreads(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodPost {
		return apierr.New(404, "not_found")
	}
	grant, err := s.sendGrant(r)
	if err != nil {
		return err
	}
	var request threadCreateRequest
	fields, err := decodeStrictFields(w, r, &request)
	if err != nil {
		return err
	}
	if err := rejectPresentFields(fields, "sourceApp"); err != nil {
		return err
	}
	if err := rejectNullFields(fields, "rootMessageId", "label"); err != nil {
		return err
	}
	var recipients *[]string
	if raw, present := fields["recipients"]; present {
		parsed, ok := parseRawStringArray(raw)
		if !ok {
			return apierr.New(400, "invalid_request")
		}
		maxBatch := s.settings.Get("max_group_batch_recipients")
		if err := validateConversationRecipients(parsed, grant.AuthSub, maxBatch); err != nil {
			return err
		}
		recipients = &parsed
	}
	if request.RootMessageID == nil && recipients == nil {
		return apierr.New(400, "invalid_request")
	}
	if request.RootMessageID != nil && !visibleString(*request.RootMessageID, 128) {
		return apierr.New(400, "invalid_request")
	}
	if request.Label != nil && !labelPattern.MatchString(*request.Label) {
		return apierr.New(400, "invalid_request")
	}
	content, key, err := parseConversationContent(request.Kind, request.Subject,
		request.Body, request.IdempotencyKey, request.Data, request.ActionURL,
		request.SourceRef, request.ForwardToEmail)
	if err != nil {
		return err
	}
	action, sourceRef := hashActionValues(content)
	payload := store.ConversationHashPayload{
		Label:          request.Label,
		Kind:           content.Kind,
		Subject:        content.Subject,
		Body:           content.Body,
		Data:           content.Data,
		ActionURL:      action,
		SourceRef:      sourceRef,
		ForwardToEmail: content.ForwardToEmail,
	}
	if request.RootMessageID != nil {
		payload.Op = "thread_create_root"
		payload.RootMessageID = *request.RootMessageID
	} else {
		payload.Op = "thread_create_standalone"
	}
	if recipients != nil {
		payload.Recipients = append([]string(nil), (*recipients)...)
	}
	hash, err := store.ConversationRequestHash(payload)
	if err != nil {
		return apierr.New(400, "invalid_request")
	}
	if err := s.acquireGroupSend(w, grant.Principal); err != nil {
		return err
	}
	result, err := s.db.CreateThread(r.Context(), store.CreateThreadInput{
		SourceApp:       grant.SourceApp,
		SenderPrincipal: grant.Principal,
		SenderAuthSub:   grant.AuthSub,
		IdempotencyKey:  key,
		RequestHash:     hash,
		RootMessageID:   request.RootMessageID,
		Label:           request.Label,
		Recipients:      recipients,
		Content:         content,
		Limits:          s.conversationLimits(grant),
	})
	if err != nil {
		return err
	}
	return s.writeConversationResult(w, result)
}

func (s *Server) threadItem(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodGet {
		return apierr.New(404, "not_found")
	}
	id := r.PathValue("id")
	if id == "" {
		return apierr.New(404, "not_found")
	}
	grant, err := s.readGrant(r)
	if err != nil {
		return err
	}
	if err := requireGroupScope(grant); err != nil {
		return err
	}
	if err := s.acquire(w, "read", grant.Principal); err != nil {
		return err
	}
	thread, err := s.db.GetThread(r.Context(), grant.SourceApp, id, grant.AuthSub, grant.GroupScope)
	if err != nil {
		return err
	}
	response := threadResponse{Thread: *thread}
	if thread.GroupID == nil {
		participant, err := s.db.IsThreadParticipant(r.Context(), thread.ID, grant.AuthSub)
		if err != nil {
			return err
		}
		response.CallerIsParticipant = &participant
	}
	s.writeJSON(w, http.StatusOK, response)
	return nil
}

func (s *Server) threadMessages(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("id")
	if id == "" {
		return apierr.New(404, "not_found")
	}
	switch r.Method {
	case http.MethodGet:
		return s.listThreadMessages(w, r, id)
	case http.MethodPost:
		return s.sendThreadMessage(w, r, id)
	default:
		return apierr.New(404, "not_found")
	}
}

func (s *Server) listThreadMessages(w http.ResponseWriter, r *http.Request, id string) error {
	grant, err := s.readGrant(r)
	if err != nil {
		return err
	}
	if err := requireGroupScope(grant); err != nil {
		return err
	}
	if err := s.acquire(w, "read", grant.Principal); err != nil {
		return err
	}
	values := r.URL.Query()
	limit, err := parseGroupLimit(values.Get("limit"), 20, 50)
	if err != nil {
		return err
	}
	var cursor *store.Cursor
	if raw := values.Get("cursor"); raw != "" {
		cursor, err = s.decodeCreatedCursor("thread_messages", raw)
		if err != nil {
			return err
		}
	}
	rows, hasMore, err := s.db.ListThreadMessages(r.Context(), grant.SourceApp, id,
		grant.AuthSub, grant.GroupScope, limit, cursor)
	if err != nil {
		return err
	}
	return s.writeThreadMessagePage(w, rows, hasMore)
}

func (s *Server) sendThreadMessage(w http.ResponseWriter, r *http.Request, id string) error {
	grant, err := s.sendGrant(r)
	if err != nil {
		return err
	}
	var request threadReplyRequest
	fields, err := decodeStrictFields(w, r, &request)
	if err != nil {
		return err
	}
	if err := rejectPresentFields(fields, "sourceApp"); err != nil {
		return err
	}
	if err := rejectNullFields(fields, "replyToMessageId"); err != nil {
		return err
	}
	if request.ReplyToMessageID != nil && !visibleString(*request.ReplyToMessageID, 128) {
		return apierr.New(400, "invalid_request")
	}
	var recipients *[]string
	if raw, present := fields["recipients"]; present {
		parsed, ok := parseRawStringArray(raw)
		if !ok {
			return apierr.New(400, "invalid_request")
		}
		maxBatch := s.settings.Get("max_group_batch_recipients")
		if err := validateConversationRecipients(parsed, grant.AuthSub, maxBatch); err != nil {
			return err
		}
		recipients = &parsed
	}
	content, key, err := parseConversationContent(request.Kind, request.Subject,
		request.Body, request.IdempotencyKey, request.Data, request.ActionURL,
		request.SourceRef, request.ForwardToEmail)
	if err != nil {
		return err
	}
	action, sourceRef := hashActionValues(content)
	payload := store.ConversationHashPayload{
		Op:               "thread_reply",
		ThreadID:         id,
		ReplyToMessageID: request.ReplyToMessageID,
		Kind:             content.Kind,
		Subject:          content.Subject,
		Body:             content.Body,
		Data:             content.Data,
		ActionURL:        action,
		SourceRef:        sourceRef,
		ForwardToEmail:   content.ForwardToEmail,
	}
	if recipients != nil {
		payload.Recipients = append([]string(nil), (*recipients)...)
	}
	hash, err := store.ConversationRequestHash(payload)
	if err != nil {
		return apierr.New(400, "invalid_request")
	}
	if err := s.acquireGroupSend(w, grant.Principal); err != nil {
		return err
	}
	result, err := s.db.SendThreadMessage(r.Context(), store.ThreadMessageInput{
		SourceApp:        grant.SourceApp,
		SenderPrincipal:  grant.Principal,
		SenderAuthSub:    grant.AuthSub,
		IdempotencyKey:   key,
		RequestHash:      hash,
		ThreadID:         id,
		ReplyToMessageID: request.ReplyToMessageID,
		Recipients:       recipients,
		Content:          content,
		Limits:           s.conversationLimits(grant),
	})
	if err != nil {
		return err
	}
	return s.writeConversationResult(w, result)
}

func (s *Server) threadParticipants(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodGet {
		return apierr.New(404, "not_found")
	}
	id := r.PathValue("id")
	if id == "" {
		return apierr.New(404, "not_found")
	}
	grant, err := s.readGrant(r)
	if err != nil {
		return err
	}
	if err := requireGroupScope(grant); err != nil {
		return err
	}
	if err := s.acquire(w, "read", grant.Principal); err != nil {
		return err
	}
	values := r.URL.Query()
	limit, err := parseGroupLimit(values.Get("limit"), 50, 200)
	if err != nil {
		return err
	}
	var cursorAuthSub *string
	if raw := values.Get("cursor"); raw != "" {
		value, err := s.decodeAuthSubCursor("thread_participants", raw)
		if err != nil {
			return err
		}
		cursorAuthSub = &value
	}
	items, next, err := s.db.ListThreadParticipants(r.Context(), grant.SourceApp, id,
		grant.AuthSub, grant.GroupScope, limit, cursorAuthSub)
	if err != nil {
		return err
	}
	if items == nil {
		items = []store.ThreadParticipant{}
	}
	response := threadParticipantsResponse{Participants: items}
	if next != nil {
		encoded, err := s.encodeAuthSubCursor("thread_participants", *next)
		if err != nil {
			return err
		}
		response.NextCursor = &encoded
	}
	s.writeJSON(w, http.StatusOK, response)
	return nil
}
