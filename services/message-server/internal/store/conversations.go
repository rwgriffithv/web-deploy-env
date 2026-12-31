package store

import (
	"context"
	"database/sql"
	"errors"
)

// ConversationContent is the validated opaque envelope and routing metadata
// shared by conversation send routes. The service never parses the envelope.
type ConversationContent struct {
	ContentProtection string
	ContentEnvelope   string
	NotificationPath  *string
	SenderDisplayName *string
}

// ConversationLimits carries runtime settings and capability bounds.
type ConversationLimits struct {
	GrantMaxRecipients               int
	RuntimeMaxGroupRecipients        int
	RuntimeMaxSyncRecipients         int
	MaxGroupBatchRecipients          int
	FanoutMaxPendingDeliveries       int
	FanoutMaxPendingJobsPerPrincipal int
	MaxOpenAudiencesPerPrincipal     int
	MaxGroupMembers                  int
	EmailEnabled                     bool
	Now                              int64
}

type GroupMessageInput struct {
	SourceApp       string
	SenderPrincipal string
	SenderAuthSub   string
	IdempotencyKey  string
	RequestHash     string
	GroupID         string
	ModerationText  string
	Content         ConversationContent
	Limits          ConversationLimits
}

type CreateThreadInput struct {
	SourceApp        string
	SenderPrincipal  string
	SenderAuthSub    string
	IdempotencyKey   string
	RequestHash      string
	RootMessageID    string
	Label            *string
	ReplyToMessageID *string
	ModerationText   string
	Content          ConversationContent
	Limits           ConversationLimits
}

type ThreadMessageInput struct {
	SourceApp        string
	SenderPrincipal  string
	SenderAuthSub    string
	IdempotencyKey   string
	RequestHash      string
	ThreadID         string
	ReplyToMessageID *string
	Recipients       *[]string
	ModerationText   string
	Content          ConversationContent
	Limits           ConversationLimits
}

type ConversationResult struct {
	Message *Message
	Thread  *Thread
	Fanout  *FanoutJob
	Replay  bool
}

func (l ConversationLimits) nowOr() int64 {
	if l.Now != 0 {
		return l.Now
	}
	return nowUnix()
}

func normalizeConversationLimits(l ConversationLimits) ConversationLimits {
	if l.RuntimeMaxSyncRecipients <= 0 {
		l.RuntimeMaxSyncRecipients = 1000
	}
	if l.MaxGroupBatchRecipients <= 0 {
		l.MaxGroupBatchRecipients = 1000
	}
	if l.RuntimeMaxGroupRecipients <= 0 {
		l.RuntimeMaxGroupRecipients = 100000
	}
	if l.MaxGroupMembers <= 0 {
		l.MaxGroupMembers = 100000
	}
	return l
}

func evaluateConversationBudget(target int, sync bool, limits ConversationLimits) (int, error) {
	if target == 0 {
		return 0, ErrNoRecipients
	}
	if target > limits.GrantMaxRecipients {
		return 0, ErrCapabilityScope
	}
	if target > limits.RuntimeMaxGroupRecipients {
		return 0, ErrRecipientLimit
	}
	if sync && target > limits.RuntimeMaxSyncRecipients {
		return 0, ErrRecipientLimit
	}
	effective := limits.GrantMaxRecipients
	if limits.RuntimeMaxGroupRecipients < effective {
		effective = limits.RuntimeMaxGroupRecipients
	}
	return effective, nil
}

func validateRecipientList(values []string, sender string, max int) error {
	if len(values) < 1 || len(values) > max {
		return ErrInvalidRequest
	}
	seen := map[string]bool{}
	for _, value := range values {
		if !visibleOpaque(value) || value == sender || seen[value] {
			return ErrInvalidRequest
		}
		seen[value] = true
	}
	return nil
}

func cloneStringPtr(value *string) *string {
	if value == nil {
		return nil
	}
	copied := *value
	return &copied
}

func normalizeMessageContent(content *ConversationContent, senderKind string) error {
	if content.ContentProtection != ContentProtectionE2EE &&
		content.ContentProtection != ContentProtectionManaged &&
		content.ContentProtection != ContentProtectionPlaintext {
		return ErrContentProtectionUnsupported
	}
	if err := ValidateContentEnvelope(content.ContentEnvelope); err != nil {
		return err
	}
	if content.NotificationPath != nil {
		if err := ValidateNotificationPath(*content.NotificationPath); err != nil {
			return err
		}
	}
	if senderKind == SenderKindService {
		if content.SenderDisplayName != nil {
			return ErrInvalidRequest
		}
		return nil
	}
	if content.SenderDisplayName != nil {
		clean, err := ValidateSenderDisplayName(*content.SenderDisplayName)
		if err != nil {
			return err
		}
		content.SenderDisplayName = &clean
	}
	return nil
}

func makeConversationMessage(id, sourceApp, principal, authSub, key, hash string,
	content ConversationContent, groupID, threadID, replyTo *string,
	recipientLimit int, now int64) Message {
	sender := authSub
	return Message{
		ID:                id,
		SourceApp:         sourceApp,
		SenderPrincipal:   principal,
		SenderAuthSub:     &sender,
		SenderKind:        SenderKindUser,
		SenderDisplayName: cloneStringPtr(content.SenderDisplayName),
		ContentProtection: content.ContentProtection,
		ContentEnvelope:   content.ContentEnvelope,
		NotificationPath:  cloneStringPtr(content.NotificationPath),
		RequestHash:       hash,
		IdempotencyKey:    key,
		CreatedAt:         now,
		GroupID:           cloneStringPtr(groupID),
		ThreadID:          cloneStringPtr(threadID),
		ReplyToMessageID:  cloneStringPtr(replyTo),
		RecipientLimit:    recipientLimit,
	}
}

func insertMessageRow(ctx context.Context, tx *sql.Tx, message Message) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO messages
		 (id, source_app, sender_principal, sender_auth_sub, sender_kind,
		  sender_display_name, content_protection, content_envelope,
		  notification_path, request_hash, idempotency_key, created_at,
		  group_id, thread_id, reply_to_message_id, recipient_limit)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)`,
		message.ID, message.SourceApp, message.SenderPrincipal,
		nullString(message.SenderAuthSub), message.SenderKind,
		nullString(message.SenderDisplayName), message.ContentProtection,
		message.ContentEnvelope, nullString(message.NotificationPath),
		message.RequestHash, message.IdempotencyKey, unixTimestamp(message.CreatedAt),
		nullString(message.GroupID), nullString(message.ThreadID),
		nullString(message.ReplyToMessageID), message.RecipientLimit,
	)
	return err
}

func insertThreadRow(ctx context.Context, tx *sql.Tx, thread Thread) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO threads
		 (id, source_app, group_id, label, root_message_id,
		  created_by_auth_sub, created_at, updated_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
		thread.ID, thread.SourceApp, nullString(thread.GroupID),
		nullString(thread.Label), thread.RootMessageID,
		thread.CreatedByAuthSub, unixTimestamp(thread.CreatedAt), unixTimestamp(thread.UpdatedAt),
	)
	return err
}

func insertThreadMember(ctx context.Context, tx *sql.Tx, threadID, authSub, actor string, now int64, ignore bool) error {
	query := `INSERT INTO thread_members (thread_id, auth_sub, added_at, added_by_auth_sub)
		VALUES ($1, $2, $3, $4)`
	if ignore {
		query += ` ON CONFLICT(thread_id, auth_sub) DO NOTHING`
	}
	_, err := tx.ExecContext(ctx, query, threadID, authSub, unixTimestamp(now), actor)
	return err
}

func existingConversationResult(ctx context.Context, q queryer, sourceApp, principal, key, hash string, now int64) (*ConversationResult, error) {
	message, err := scanMessage(q.QueryRowContext(ctx,
		`SELECT `+messageColumns+` FROM messages
		 WHERE source_app = $1 AND sender_principal = $2 AND idempotency_key = $3`,
		sourceApp, principal, key,
	))
	if err != nil {
		return nil, err
	}
	if message != nil {
		if message.RequestHash != hash {
			return nil, ErrIdempotencyConflict
		}
		return conversationResultHelper(ctx, q, message)
	}
	var tombstoneHash string
	err = q.QueryRowContext(ctx,
		`SELECT request_hash FROM idempotency_tombstones
		 WHERE source_app = $1 AND sender_principal = $2 AND idempotency_key = $3
		   AND expires_at > $4`,
		sourceApp, principal, key, unixTimestamp(now),
	).Scan(&tombstoneHash)
	if err == nil {
		if tombstoneHash != hash {
			return nil, ErrIdempotencyConflict
		}
		return nil, ErrIdempotencyExpired
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	return nil, nil
}

func conversationResultHelper(ctx context.Context, q queryer, message *Message) (*ConversationResult, error) {
	result := &ConversationResult{Message: message, Replay: true}
	if message.ThreadID != nil {
		thread, err := loadThreadByID(ctx, q, message.SourceApp, *message.ThreadID)
		if err != nil {
			return nil, err
		}
		protection, err := deriveThreadProtection(ctx, q, thread)
		if err != nil {
			return nil, err
		}
		thread.ContentProtection = protection
		result.Thread = thread
	} else if message.GroupID != nil {
		thread, err := loadThreadByRoot(ctx, q, message.SourceApp, message.ID)
		if err != nil {
			return nil, err
		}
		if thread != nil {
			protection, err := deriveThreadProtection(ctx, q, thread)
			if err != nil {
				return nil, err
			}
			thread.ContentProtection = protection
			result.Thread = thread
		}
	}
	job, err := getFanoutJobQ(ctx, q, message.ID)
	if err != nil {
		return nil, err
	}
	result.Fanout = job
	return result, nil
}

func groupSnapshotCount(ctx context.Context, q queryer, groupID string, version int, sender string) (int, error) {
	var count int
	err := q.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM group_memberships
		 WHERE group_id = $1 AND auth_sub <> $2
		   AND added_version <= $3
		   AND (removed_version IS NULL OR removed_version > $4)`,
		groupID, sender, version, version,
	).Scan(&count)
	return count, err
}

func groupActiveMember(ctx context.Context, q queryer, groupID, authSub string) (bool, error) {
	var exists bool
	err := q.QueryRowContext(ctx,
		`SELECT EXISTS (
			SELECT 1 FROM group_memberships
			WHERE group_id = $1 AND auth_sub = $2 AND removed_version IS NULL
		)`, groupID, authSub,
	).Scan(&exists)
	return exists, err
}

func checkFanoutAdmission(ctx context.Context, tx *sql.Tx, principal string, target int, limits ConversationLimits) error {
	if limits.FanoutMaxPendingJobsPerPrincipal > 0 {
		var count int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM fanout_jobs fj
			 JOIN messages m ON m.id = fj.message_id
			 WHERE fj.state IN ('pending', 'sending') AND m.sender_principal = $1`,
			principal,
		).Scan(&count); err != nil {
			return err
		}
		if count+1 > limits.FanoutMaxPendingJobsPerPrincipal {
			return ErrFanoutBacklogFull
		}
	}
	if limits.FanoutMaxPendingDeliveries > 0 {
		var remaining int64
		if err := tx.QueryRowContext(ctx,
			`SELECT COALESCE(SUM(GREATEST(a.target_count - fj.delivered_count, 0)), 0)
			 FROM fanout_jobs fj
			 JOIN audiences a ON a.id = fj.audience_id
			 WHERE fj.state IN ('pending', 'sending')`,
		).Scan(&remaining); err != nil {
			return err
		}
		if remaining+int64(target) > int64(limits.FanoutMaxPendingDeliveries) {
			return ErrFanoutCapacityExhausted
		}
	}
	return nil
}

type groupFanoutPlan struct {
	AudienceID        string
	TargetCount       int
	RecipientLimit    int
	MembershipVersion int
}

func prepareGroupFanout(ctx context.Context, tx *sql.Tx, group *Group,
	senderAuthSub, senderPrincipal string, limits ConversationLimits) (*groupFanoutPlan, error) {
	now := limits.nowOr()
	target, err := groupSnapshotCount(ctx, tx, group.ID, group.MembershipVersion, senderAuthSub)
	if err != nil {
		return nil, err
	}
	recipientLimit, err := evaluateConversationBudget(target, false, limits)
	if err != nil {
		return nil, err
	}
	if err := checkFanoutAdmission(ctx, tx, senderPrincipal, target, limits); err != nil {
		return nil, err
	}
	audienceID := NewID()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO audiences
		 (id, source_app, client_key, kind, group_id, membership_version,
		  state, target_count, created_by_auth_sub, created_at,
		  sealed_at, sent_at, updated_at)
		 VALUES ($1, $2, NULL, 'group', $3, $4, 'sent', $5, $6, $7, $8, $9, $10)`,
		audienceID, group.SourceApp, group.ID, group.MembershipVersion,
		target, senderAuthSub, unixTimestamp(now), unixTimestamp(now),
		unixTimestamp(now), unixTimestamp(now),
	); err != nil {
		return nil, err
	}
	return &groupFanoutPlan{
		AudienceID:        audienceID,
		TargetCount:       target,
		RecipientLimit:    recipientLimit,
		MembershipVersion: group.MembershipVersion,
	}, nil
}

func finalizeGroupFanout(ctx context.Context, tx *sql.Tx, plan *groupFanoutPlan, messageID string, now int64) error {
	return insertAudienceFanoutJob(ctx, tx, messageID, plan.AudienceID, now)
}

func insertAudienceFanoutJob(ctx context.Context, tx *sql.Tx, messageID, audienceID string, now int64) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO fanout_jobs
		 (message_id, audience_id, cursor_auth_sub, delivered_count,
		  state, attempts, next_attempt_at, leased_until, claim_token,
		  last_error, created_at, updated_at, failed_at, completed_at)
		 VALUES ($1, $2, NULL, 0, 'pending', 0, $3, NULL, NULL, NULL, $4, $5, NULL, NULL)`,
		messageID, audienceID, unixTimestamp(now), unixTimestamp(now), unixTimestamp(now),
	)
	return err
}

func insertSyncDeliveries(ctx context.Context, tx *sql.Tx, message *Message, recipients []string, limits ConversationLimits, now int64) error {
	for _, recipient := range recipients {
		delivery := Delivery{
			ID:               NewID(),
			MessageID:        message.ID,
			RecipientAuthSub: recipient,
			State:            DeliveryStateUnread,
			CreatedAt:        now,
			UpdatedAt:        now,
		}
		if err := insertDelivery(ctx, tx, delivery); err != nil {
			return err
		}
		if err := prepareNotificationJob(ctx, tx, message, delivery.ID, recipient, now, limits.EmailEnabled); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) existingConversationAfterConflict(ctx context.Context, sourceApp, principal, key, hash string, now int64) (*ConversationResult, error) {
	existing, err := existingConversationResult(ctx, s.db, sourceApp, principal, key, hash, now)
	if err != nil {
		return nil, err
	}
	if existing == nil {
		return nil, ErrIdempotencyConflict
	}
	return existing, nil
}
