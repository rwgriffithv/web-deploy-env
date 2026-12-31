package httpapi

import (
	"encoding/json"
	"net/http"

	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/authcap"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/cursor"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/store"
)

const maxMessagePageBytes = 1024 * 1024

func (s *Server) conversationLimits(grant *authcap.SendGrant) store.ConversationLimits {
	return store.ConversationLimits{
		GrantMaxRecipients:               grant.MaxRecipients,
		RuntimeMaxGroupRecipients:        s.settings.Get("max_group_recipients"),
		RuntimeMaxSyncRecipients:         s.settings.Get("max_sync_recipients"),
		MaxGroupBatchRecipients:          s.settings.Get("max_group_batch_recipients"),
		FanoutMaxPendingDeliveries:       s.settings.Get("fanout_max_pending_deliveries"),
		FanoutMaxPendingJobsPerPrincipal: s.settings.Get("fanout_max_pending_jobs_per_principal"),
		MaxOpenAudiencesPerPrincipal:     s.settings.Get("max_open_audiences_per_principal"),
		MaxGroupMembers:                  s.settings.Get("max_group_members"),
		EmailEnabled:                     s.cfg.SMTP.Enabled(),
		Now:                              s.nowUnix(),
	}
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
	moderationText, err := parseCapabilityModerationText(fields, content.ContentProtection)
	if err != nil {
		return err
	}
	hash, err := computeMessageHash(store.MessageSendHashPayload{
		SourceApp:         grant.SourceApp,
		GroupID:           id,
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
	result, err := s.db.SendGroupMessage(r.Context(), store.GroupMessageInput{
		SourceApp:       grant.SourceApp,
		SenderPrincipal: grant.Principal,
		SenderAuthSub:   grant.AuthSub,
		IdempotencyKey:  key,
		RequestHash:     hash,
		GroupID:         id,
		ModerationText:  moderationText,
		Content:         content,
		Limits:          s.conversationLimits(grant),
	})
	if err != nil {
		return err
	}
	return s.writeConversationResult(w, result)
}

func messageItemFromRow(row store.MessageListRow) messageItemResponse {
	return messageItemResponse{
		Message:  row.Message,
		Delivery: row.Delivery,
		Thread:   row.Thread,
	}
}

type messagePageEnvelope struct {
	Messages   []messageItemResponse `json:"messages"`
	NextCursor *string               `json:"nextCursor,omitempty"`
}

func (s *Server) boundedMessagePage(rows []store.MessageListRow, next *store.SeqCursor, route string) ([]messageItemResponse, *string, error) {
	items := []messageItemResponse{}
	var nextCursor *string
	for i, row := range rows {
		candidate := append(append([]messageItemResponse(nil), items...), messageItemFromRow(row))
		more := next != nil || i < len(rows)-1
		var candidateNext *string
		if more {
			seq := row.Message.Seq
			if seq <= 0 {
				return nil, nil, apierr.New(500, "internal_error")
			}
			encoded, err := s.encodeSeqCursor(route, seq)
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
		nextCursor = candidateNext
	}
	return items, nextCursor, nil
}

func (s *Server) writeGroupMessagePage(w http.ResponseWriter, rows []store.MessageListRow, next *store.SeqCursor) error {
	items, nextCursor, err := s.boundedMessagePage(rows, next, cursor.RouteGroupMessages)
	if err != nil {
		return err
	}
	s.writeJSON(w, http.StatusOK, groupMessagesResponse{
		Messages:   items,
		NextCursor: nextCursor,
	})
	return nil
}

func (s *Server) writeThreadMessagePage(w http.ResponseWriter, rows []store.MessageListRow, next *store.SeqCursor) error {
	items, nextCursor, err := s.boundedMessagePage(rows, next, cursor.RouteThreadMessages)
	if err != nil {
		return err
	}
	s.writeJSON(w, http.StatusOK, threadMessagesResponse{
		Messages:   items,
		NextCursor: nextCursor,
	})
	return nil
}
