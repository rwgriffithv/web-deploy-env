package httpapi

import (
	"encoding/json"
	"net/http"
	"regexp"

	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/cursor"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/store"
)

var threadLabelPattern = regexp.MustCompile(`^[a-z][a-z0-9._-]{0,63}$`)

func validateOptionalLabel(fields map[string]json.RawMessage) (*string, error) {
	raw, present := fields["label"]
	if !present {
		return nil, nil
	}
	value, err := parseFieldString(raw)
	if err != nil || !threadLabelPattern.MatchString(value) {
		return nil, apierr.New(400, "invalid_request")
	}
	return &value, nil
}

func validateOptionalReplyTarget(fields map[string]json.RawMessage) (*string, error) {
	raw, present := fields["replyToMessageId"]
	if !present {
		return nil, nil
	}
	value, err := parseFieldString(raw)
	if err != nil || !visibleString(value, 128) {
		return nil, apierr.New(400, "invalid_request")
	}
	return &value, nil
}

func validateOptionalRecipients(fields map[string]json.RawMessage, sender string, maxBatch int) (*[]string, error) {
	raw, present := fields["recipients"]
	if !present {
		return nil, nil
	}
	values, err := stringArrayField(raw)
	if err != nil {
		return nil, err
	}
	if len(values) < 1 || len(values) > maxBatch {
		return nil, apierr.New(400, "invalid_request")
	}
	seen := map[string]bool{}
	for _, value := range values {
		if !visibleString(value, 128) || value == sender || seen[value] {
			return nil, apierr.New(400, "invalid_request")
		}
		seen[value] = true
	}
	return &values, nil
}

func (s *Server) createThreads(w http.ResponseWriter, r *http.Request) error {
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
	if err := rejectUnknownFields(fields, "rootMessageId", "label", "replyToMessageId",
		"idempotencyKey", "contentProtection", "contentEnvelope",
		"notificationPath", "senderDisplayName", "moderationText"); err != nil {
		return err
	}
	rootMessageID, err := requiredStringField(fields, "rootMessageId")
	if err != nil || !visibleString(rootMessageID, 128) {
		return apierr.New(400, "invalid_request")
	}
	label, err := validateOptionalLabel(fields)
	if err != nil {
		return err
	}
	replyToMessageID, err := validateOptionalReplyTarget(fields)
	if err != nil {
		return err
	}
	content, key, err := parseEnvelopeContent(fields, true)
	if err != nil {
		return err
	}
	moderationText, err := parseCapabilityModerationText(fields, content.ContentProtection)
	if err != nil {
		return err
	}
	hash, err := computeMessageHash(store.MessageSendHashPayload{
		SourceApp:         grant.SourceApp,
		RootMessageID:     rootMessageID,
		ReplyToMessageID:  valueOrEmpty(replyToMessageID),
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
	result, err := s.db.CreateThread(r.Context(), store.CreateThreadInput{
		SourceApp:        grant.SourceApp,
		SenderPrincipal:  grant.Principal,
		SenderAuthSub:    grant.AuthSub,
		IdempotencyKey:   key,
		RequestHash:      hash,
		RootMessageID:    rootMessageID,
		Label:            label,
		ReplyToMessageID: replyToMessageID,
		ModerationText:   moderationText,
		Content:          content,
		Limits:           s.conversationLimits(grant),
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
	if id == "" || !visibleString(id, 128) {
		return apierr.New(404, "not_found")
	}
	grant, err := s.readGrant(r)
	if err != nil {
		return err
	}
	if err := requireGroupScope(grant); err != nil {
		return err
	}
	if _, err := queryValues(r); err != nil {
		return err
	}
	if err := s.acquire(r.Context(), "read", grant.Principal); err != nil {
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
	if id == "" || !visibleString(id, 128) {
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
	values, err := queryValues(r, "limit", "cursor", "includeContent")
	if err != nil {
		return err
	}
	limit, err := parsePositiveLimit(values.Get("limit"), 20, 50)
	if err != nil {
		return err
	}
	includeContent, err := parseIncludeContent(values)
	if err != nil {
		return err
	}
	var seqCursor *store.SeqCursor
	if raw := values.Get("cursor"); raw != "" {
		seqCursor, err = s.decodeSeqCursor(cursor.RouteThreadMessages, raw)
		if err != nil {
			return err
		}
	}
	if err := s.acquire(r.Context(), "read", grant.Principal); err != nil {
		return err
	}
	rows, next, err := s.db.ListThreadMessages(r.Context(), grant.SourceApp, id,
		grant.AuthSub, grant.GroupScope, includeContent, limit, seqCursor)
	if err != nil {
		return err
	}
	return s.writeThreadMessagePage(w, rows, next)
}

func (s *Server) sendThreadMessage(w http.ResponseWriter, r *http.Request, id string) error {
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
	if err := rejectUnknownFields(fields, "replyToMessageId", "recipients",
		"idempotencyKey", "contentProtection", "contentEnvelope",
		"notificationPath", "senderDisplayName", "moderationText"); err != nil {
		return err
	}
	replyToMessageID, err := validateOptionalReplyTarget(fields)
	if err != nil {
		return err
	}
	maxBatch := s.settings.Get("max_group_batch_recipients")
	recipients, err := validateOptionalRecipients(fields, grant.AuthSub, maxBatch)
	if err != nil {
		return err
	}
	content, key, err := parseEnvelopeContent(fields, true)
	if err != nil {
		return err
	}
	moderationText, err := parseCapabilityModerationText(fields, content.ContentProtection)
	if err != nil {
		return err
	}
	payload := store.MessageSendHashPayload{
		SourceApp:         grant.SourceApp,
		ThreadID:          id,
		ReplyToMessageID:  valueOrEmpty(replyToMessageID),
		ContentProtection: content.ContentProtection,
		ContentEnvelope:   content.ContentEnvelope,
		NotificationPath:  content.NotificationPath,
	}
	if recipients != nil {
		payload.Recipients = append([]string(nil), (*recipients)...)
	}
	hash, err := computeMessageHash(payload)
	if err != nil {
		return err
	}
	if err := s.acquireGroupSend(r.Context(), grant.Principal); err != nil {
		return err
	}
	result, err := s.db.SendThreadMessage(r.Context(), store.ThreadMessageInput{
		SourceApp:        grant.SourceApp,
		SenderPrincipal:  grant.Principal,
		SenderAuthSub:    grant.AuthSub,
		IdempotencyKey:   key,
		RequestHash:      hash,
		ThreadID:         id,
		ReplyToMessageID: replyToMessageID,
		Recipients:       recipients,
		ModerationText:   moderationText,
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
	if id == "" || !visibleString(id, 128) {
		return apierr.New(404, "not_found")
	}
	grant, err := s.readGrant(r)
	if err != nil {
		return err
	}
	if err := requireGroupScope(grant); err != nil {
		return err
	}
	values, err := queryValues(r, "limit", "cursor")
	if err != nil {
		return err
	}
	limit, err := parsePositiveLimit(values.Get("limit"), 50, 200)
	if err != nil {
		return err
	}
	var cursorAuthSub *string
	if raw := values.Get("cursor"); raw != "" {
		value, err := s.decodeAuthSubCursor(cursor.RouteThreadParticipants, raw)
		if err != nil {
			return err
		}
		cursorAuthSub = &value
	}
	if err := s.acquire(r.Context(), "read", grant.Principal); err != nil {
		return err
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
		encoded, err := s.encodeAuthSubCursor(cursor.RouteThreadParticipants, *next)
		if err != nil {
			return err
		}
		response.NextCursor = &encoded
	}
	s.writeJSON(w, http.StatusOK, response)
	return nil
}

func valueOrEmpty(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}
