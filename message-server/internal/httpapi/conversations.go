package httpapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"unicode/utf8"

	"github.com/rwgriffithv/web-deploy-env/message-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/message-server/internal/authcap"
	"github.com/rwgriffithv/web-deploy-env/message-server/internal/store"
)

const maxMessagePageBytes = 1024 * 1024

func (s *Server) sendGrant(r *http.Request) (*authcap.SendGrant, error) {
	tokenValue, err := authcap.CapabilityFromHeader(r.Header.Get("Authorization"))
	if err != nil {
		return nil, err
	}
	return s.verifier.VerifySend(r.Context(), tokenValue)
}

func (s *Server) conversationLimits(grant *authcap.SendGrant) store.ConversationLimits {
	return store.ConversationLimits{
		GrantMaxRecipients:               grant.MaxRecipients,
		RuntimeMaxGroupRecipients:        s.settings.Get("max_group_recipients"),
		RuntimeMaxSyncRecipients:         s.settings.Get("max_sync_recipients"),
		MaxGroupBatchRecipients:          s.settings.Get("max_group_batch_recipients"),
		FanoutMaxPendingDeliveries:       s.settings.Get("fanout_max_pending_deliveries"),
		FanoutMaxPendingJobsPerPrincipal: s.settings.Get("fanout_max_pending_jobs_per_principal"),
		MaxOpenAudiencesPerPrincipal:     s.settings.Get("max_open_audiences_per_principal"),
		EmailEnabled:                     s.cfg.SMTP.Enabled(),
		Now:                              s.nowUnix(),
	}
}

func parseConversationContent(
	kindPtr, subjectPtr, bodyPtr, idempotencyKeyPtr *string,
	dataRaw json.RawMessage,
	actionURLPtr, sourceRefPtr *string,
	forwardPtr *bool,
) (store.ConversationContent, string, error) {
	content := store.ConversationContent{}
	if kindPtr == nil || subjectPtr == nil || bodyPtr == nil || idempotencyKeyPtr == nil {
		return content, "", apierr.New(400, "invalid_request")
	}
	kind := *kindPtr
	if !kindPattern.MatchString(kind) {
		return content, "", apierr.New(400, "invalid_request")
	}
	subject := *subjectPtr
	if !runeLenBetween(subject, 1, 200) {
		return content, "", apierr.New(400, "invalid_request")
	}
	body := *bodyPtr
	if !runeLenBetween(body, 1, 65536) {
		return content, "", apierr.New(400, "invalid_request")
	}
	key := *idempotencyKeyPtr
	if !visibleString(key, 128) || utf8.RuneCountInString(key) < 8 {
		return content, "", apierr.New(400, "invalid_request")
	}
	var data []byte
	trimmedData := bytes.TrimSpace(dataRaw)
	if len(trimmedData) > 0 && string(trimmedData) != "null" {
		if len(trimmedData) > 16384 {
			return content, "", apierr.New(400, "invalid_request")
		}
		canonical, err := store.CanonicalizeDataJSON(trimmedData)
		if err != nil || len(canonical) > 16384 {
			return content, "", apierr.New(400, "invalid_request")
		}
		data = canonical
	}
	var actionURL *string
	if actionURLPtr != nil && *actionURLPtr != "" {
		value := *actionURLPtr
		if !validHTTPURL(value, 2048) {
			return content, "", apierr.New(400, "invalid_request")
		}
		actionURL = &value
	}
	var sourceRef *string
	if sourceRefPtr != nil && *sourceRefPtr != "" {
		value := *sourceRefPtr
		if !runeLenBetween(value, 1, 128) {
			return content, "", apierr.New(400, "invalid_request")
		}
		sourceRef = &value
	}
	forward := false
	if forwardPtr != nil {
		forward = *forwardPtr
	}
	content.Kind = kind
	content.Subject = subject
	content.Body = body
	content.Data = data
	content.ActionURL = actionURL
	content.SourceRef = sourceRef
	content.ForwardToEmail = forward
	return content, key, nil
}

func validateConversationRecipients(list []string, sender string, max int) error {
	if len(list) < 1 || len(list) > max {
		return apierr.New(400, "invalid_request")
	}
	seen := map[string]bool{}
	for _, value := range list {
		if !visibleString(value, 128) || value == sender || seen[value] {
			return apierr.New(400, "invalid_request")
		}
		seen[value] = true
	}
	return nil
}

func hashActionValues(content store.ConversationContent) (string, string) {
	action := ""
	if content.ActionURL != nil {
		action = *content.ActionURL
	}
	sourceRef := ""
	if content.SourceRef != nil {
		sourceRef = *content.SourceRef
	}
	return action, sourceRef
}

func conversationResponseFor(result *store.ConversationResult) conversationResponse {
	response := conversationResponse{
		Message:          *result.Message,
		Thread:           result.Thread,
		IdempotentReplay: result.Replay,
	}
	if result.Fanout != nil {
		view := &fanoutView{
			State:          result.Fanout.State,
			AudienceKind:   result.Fanout.AudienceKind,
			RecipientLimit: result.Message.RecipientLimit,
			TargetCount:    result.Fanout.TargetCount,
			DeliveredCount: result.Fanout.DeliveredCount,
			Attempts:       result.Fanout.Attempts,
		}
		if result.Fanout.AudienceKind == store.AudienceKindGroup {
			groupID := result.Fanout.GroupID
			version := result.Fanout.MembershipVersion
			view.GroupID = &groupID
			view.MembershipVersion = &version
		}
		response.Fanout = view
	}
	return response
}

func (s *Server) writeConversationResult(w http.ResponseWriter, result *store.ConversationResult) error {
	status := http.StatusCreated
	if result.Replay {
		status = http.StatusOK
	}
	s.writeJSON(w, status, conversationResponseFor(result))
	return nil
}

func (s *Server) sendGroupMessage(w http.ResponseWriter, r *http.Request, id string) error {
	grant, err := s.sendGrant(r)
	if err != nil {
		return err
	}
	var request groupMessageRequest
	fields, err := decodeStrictFields(w, r, &request)
	if err != nil {
		return err
	}
	if err := rejectPresentFields(fields, "sourceApp", "recipients"); err != nil {
		return err
	}
	if err := rejectNullFields(fields, "threadLabel"); err != nil {
		return err
	}
	content, key, err := parseConversationContent(request.Kind, request.Subject,
		request.Body, request.IdempotencyKey, request.Data, request.ActionURL,
		request.SourceRef, request.ForwardToEmail)
	if err != nil {
		return err
	}
	if request.ThreadLabel != nil && !labelPattern.MatchString(*request.ThreadLabel) {
		return apierr.New(400, "invalid_request")
	}
	action, sourceRef := hashActionValues(content)
	hash, err := store.ConversationRequestHash(store.ConversationHashPayload{
		Op:             "group_message",
		GroupID:        id,
		Label:          request.ThreadLabel,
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
	result, err := s.db.SendGroupMessage(r.Context(), store.GroupMessageInput{
		SourceApp:       grant.SourceApp,
		SenderPrincipal: grant.Principal,
		SenderAuthSub:   grant.AuthSub,
		IdempotencyKey:  key,
		RequestHash:     hash,
		GroupID:         id,
		ThreadLabel:     request.ThreadLabel,
		Content:         content,
		Limits:          s.conversationLimits(grant),
	})
	if err != nil {
		return err
	}
	return s.writeConversationResult(w, result)
}

func messageItemFromRow(row store.MessageListRow) messageItemResponse {
	item := messageItemResponse{
		Message:  row.Message,
		Delivery: row.Delivery,
		Thread:   row.Thread,
	}
	return item
}

type messagePageEnvelope struct {
	Messages   []messageItemResponse `json:"messages"`
	NextCursor *string               `json:"nextCursor,omitempty"`
}

func (s *Server) boundedMessagePage(rows []store.MessageListRow, hasMore bool, route string) ([]messageItemResponse, *string, error) {
	items := []messageItemResponse{}
	var next *string
	for i, row := range rows {
		candidate := append(append([]messageItemResponse(nil), items...), messageItemFromRow(row))
		more := hasMore || i < len(rows)-1
		var candidateNext *string
		if more {
			encoded, err := s.encodeCreatedCursor(route, store.Cursor{
				CreatedAt: row.Message.CreatedAt,
				ID:        row.Message.ID,
			})
			if err != nil {
				return nil, nil, err
			}
			candidateNext = &encoded
		}
		encoded, err := json.Marshal(messagePageEnvelope{
			Messages:   candidate,
			NextCursor: candidateNext,
		})
		if err != nil {
			return nil, nil, err
		}
		if len(encoded) > maxMessagePageBytes && len(items) > 0 {
			break
		}
		items = candidate
		next = candidateNext
	}
	return items, next, nil
}

func (s *Server) writeGroupMessagePage(w http.ResponseWriter, rows []store.MessageListRow, hasMore bool) error {
	items, next, err := s.boundedMessagePage(rows, hasMore, "group_messages")
	if err != nil {
		return err
	}
	s.writeJSON(w, http.StatusOK, groupMessagesResponse{
		Messages:   items,
		NextCursor: next,
	})
	return nil
}

func (s *Server) writeThreadMessagePage(w http.ResponseWriter, rows []store.MessageListRow, hasMore bool) error {
	items, next, err := s.boundedMessagePage(rows, hasMore, "thread_messages")
	if err != nil {
		return err
	}
	s.writeJSON(w, http.StatusOK, threadMessagesResponse{
		Messages:   items,
		NextCursor: next,
	})
	return nil
}
