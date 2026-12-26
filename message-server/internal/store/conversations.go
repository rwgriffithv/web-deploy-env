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
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		message.ID, message.SourceApp, message.SenderPrincipal,
		nullString(message.SenderAuthSub), message.SenderKind,
		nullString(message.SenderDisplayName), message.ContentProtection,
		message.ContentEnvelope, nullString(message.NotificationPath),
		message.RequestHash, message.IdempotencyKey, message.CreatedAt,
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
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		thread.ID, thread.SourceApp, nullString(thread.GroupID),
		nullString(thread.Label), thread.RootMessageID,
		thread.CreatedByAuthSub, thread.CreatedAt, thread.UpdatedAt,
	)
	return err
}

func insertThreadMember(ctx context.Context, tx *sql.Tx, threadID, authSub, actor string, now int64, ignore bool) error {
	query := `INSERT INTO thread_members (thread_id, auth_sub, added_at, added_by_auth_sub)
		VALUES (?, ?, ?, ?)`
	if ignore {
		query += ` ON CONFLICT(thread_id, auth_sub) DO NOTHING`
	}
	_, err := tx.ExecContext(ctx, query, threadID, authSub, now, actor)
	return err
}

func existingConversationResult(ctx context.Context, q queryer, sourceApp, principal, key, hash string, now int64) (*ConversationResult, error) {
	message, err := scanMessage(q.QueryRowContext(ctx,
		`SELECT `+messageColumns+` FROM messages
		 WHERE source_app = ? AND sender_principal = ? AND idempotency_key = ?`,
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
		 WHERE source_app = ? AND sender_principal = ? AND idempotency_key = ?
		   AND expires_at > ?`,
		sourceApp, principal, key, now,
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
		 WHERE group_id = ? AND auth_sub <> ?
		   AND added_version <= ?
		   AND (removed_version IS NULL OR removed_version > ?)`,
		groupID, sender, version, version,
	).Scan(&count)
	return count, err
}

func groupActiveMember(ctx context.Context, q queryer, groupID, authSub string) (bool, error) {
	var exists int
	err := q.QueryRowContext(ctx,
		`SELECT EXISTS (
			SELECT 1 FROM group_memberships
			WHERE group_id = ? AND auth_sub = ? AND removed_version IS NULL
		)`, groupID, authSub,
	).Scan(&exists)
	return exists == 1, err
}

func checkFanoutAdmission(ctx context.Context, tx *sql.Tx, principal string, target int, limits ConversationLimits) error {
	if limits.FanoutMaxPendingJobsPerPrincipal > 0 {
		var count int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM fanout_jobs fj
			 JOIN messages m ON m.id = fj.message_id
			 WHERE fj.state IN ('pending', 'sending') AND m.sender_principal = ?`,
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
			`SELECT COALESCE(SUM(MAX(a.target_count - fj.delivered_count, 0)), 0)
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
		 VALUES (?, ?, NULL, 'group', ?, ?, 'sent', ?, ?, ?, ?, ?, ?)`,
		audienceID, group.SourceApp, group.ID, group.MembershipVersion,
		target, senderAuthSub, now, now, now, now,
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
		 VALUES (?, ?, NULL, 0, 'pending', 0, ?, NULL, NULL, NULL, ?, ?, NULL, NULL)`,
		messageID, audienceID, now, now, now,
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

// SendGroupMessage creates a top-level group message (no inline thread).
func (s *Store) SendGroupMessage(ctx context.Context, input GroupMessageInput) (*ConversationResult, error) {
	input.Limits = normalizeConversationLimits(input.Limits)
	now := input.Limits.nowOr()
	input.Limits.Now = now
	if err := normalizeMessageContent(&input.Content, SenderKindUser); err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	existing, err := existingConversationResult(ctx, tx, input.SourceApp, input.SenderPrincipal,
		input.IdempotencyKey, input.RequestHash, now)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		_ = tx.Rollback()
		return existing, nil
	}
	group, err := loadGroupByID(ctx, tx, input.SourceApp, input.GroupID)
	if err != nil {
		return nil, err
	}
	if group.DeletedAt != nil {
		return nil, ErrNotFound
	}
	if input.Content.ContentProtection != group.ContentProtection {
		return nil, ErrContentProtectionMismatch
	}
	role, err := activeRole(ctx, tx, group.ID, input.SenderAuthSub)
	if err != nil {
		return nil, err
	}
	if role == nil {
		return nil, ErrNotFound
	}
	if group.PostPolicy == GroupPostPolicyOwners && *role != GroupRoleOwner {
		return nil, ErrGroupPostForbidden
	}
	verdict, err := s.evaluateModeration(messageModerationSegments(input.ModerationText, input.Content.SenderDisplayName))
	if err != nil {
		return nil, err
	}
	plan, err := prepareGroupFanout(ctx, tx, group, input.SenderAuthSub, input.SenderPrincipal, input.Limits)
	if err != nil {
		return nil, err
	}
	messageID := NewID()
	message := makeConversationMessage(messageID, input.SourceApp, input.SenderPrincipal,
		input.SenderAuthSub, input.IdempotencyKey, input.RequestHash, input.Content,
		&group.ID, nil, nil, plan.RecipientLimit, now)
	if err := insertMessageRow(ctx, tx, message); err != nil {
		if IsUniqueViolation(err) {
			_ = tx.Rollback()
			return s.existingConversationAfterConflict(ctx, input.SourceApp, input.SenderPrincipal,
				input.IdempotencyKey, input.RequestHash, now)
		}
		return nil, err
	}
	if err := finalizeGroupFanout(ctx, tx, plan, messageID, now); err != nil {
		return nil, err
	}
	if err := insertWarningForVerdictTx(ctx, tx, input.SenderAuthSub, verdict, &messageID, now); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	job, err := s.GetFanoutJob(ctx, messageID)
	if err != nil {
		return nil, err
	}
	return &ConversationResult{Message: &message, Fanout: job}, nil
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

func validateReplyTo(ctx context.Context, q queryer, sourceApp, threadID, rootMessageID, actor, targetID string) error {
	target, err := scanMessage(q.QueryRowContext(ctx,
		`SELECT `+messageColumns+` FROM messages WHERE id = ? AND source_app = ?`,
		targetID, sourceApp,
	))
	if err != nil {
		return err
	}
	if target == nil {
		return ErrInvalidRequest
	}
	if target.ID != rootMessageID && (target.ThreadID == nil || *target.ThreadID != threadID) {
		return ErrInvalidRequest
	}
	visible, err := messageVisibleTo(ctx, q, target, actor)
	if err != nil {
		return err
	}
	if !visible {
		return ErrInvalidRequest
	}
	return nil
}

// CreateThread creates a thread anchored to an existing visible root and
// inserts its first reply atomically. Root messages stay top-level.
func (s *Store) CreateThread(ctx context.Context, input CreateThreadInput) (*ConversationResult, error) {
	input.Limits = normalizeConversationLimits(input.Limits)
	now := input.Limits.nowOr()
	input.Limits.Now = now
	if !visibleOpaque(input.RootMessageID) {
		return nil, ErrInvalidRequest
	}
	if err := normalizeMessageContent(&input.Content, SenderKindUser); err != nil {
		return nil, err
	}
	if input.Label != nil && !labelPattern.MatchString(*input.Label) {
		return nil, ErrInvalidRequest
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	existing, err := existingConversationResult(ctx, tx, input.SourceApp, input.SenderPrincipal,
		input.IdempotencyKey, input.RequestHash, now)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		_ = tx.Rollback()
		return existing, nil
	}
	root, err := scanMessage(tx.QueryRowContext(ctx,
		`SELECT `+messageColumns+` FROM messages WHERE id = ? AND source_app = ?`,
		input.RootMessageID, input.SourceApp,
	))
	if err != nil {
		return nil, err
	}
	if root == nil || root.ThreadID != nil {
		return nil, ErrNotFound
	}
	var group *Group
	if root.GroupID != nil {
		group, err = loadGroupByID(ctx, tx, input.SourceApp, *root.GroupID)
		if err != nil {
			return nil, err
		}
		if group.DeletedAt != nil {
			return nil, ErrNotFound
		}
		role, err := activeRole(ctx, tx, group.ID, input.SenderAuthSub)
		if err != nil {
			return nil, err
		}
		if role == nil {
			return nil, ErrNotFound
		}
		if group.PostPolicy == GroupPostPolicyOwners && *role != GroupRoleOwner {
			return nil, ErrGroupPostForbidden
		}
		if input.Content.ContentProtection != group.ContentProtection {
			return nil, ErrContentProtectionMismatch
		}
	} else {
		visible, err := messageVisibleTo(ctx, tx, root, input.SenderAuthSub)
		if err != nil {
			return nil, err
		}
		if !visible {
			return nil, ErrNotFound
		}
		if input.Content.ContentProtection == ContentProtectionE2EE || root.ContentProtection == ContentProtectionE2EE {
			return nil, ErrContentProtectionUnsupported
		}
		if input.Content.ContentProtection != root.ContentProtection {
			return nil, ErrContentProtectionMismatch
		}
	}
	existingThread, err := loadThreadByRoot(ctx, tx, input.SourceApp, root.ID)
	if err != nil {
		return nil, err
	}
	if existingThread != nil {
		return nil, ErrThreadExists
	}
	segments := messageModerationSegments(input.ModerationText, input.Content.SenderDisplayName)
	if input.Label != nil {
		segments = append(segments, *input.Label)
	}
	verdict, err := s.evaluateModeration(segments)
	if err != nil {
		return nil, err
	}

	threadID := NewID()
	thread := &Thread{
		ID:               threadID,
		SourceApp:        input.SourceApp,
		Label:            cloneStringPtr(input.Label),
		RootMessageID:    root.ID,
		CreatedByAuthSub: input.SenderAuthSub,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	if group != nil {
		thread.GroupID = cloneStringPtr(&group.ID)
	}

	var (
		plan           *groupFanoutPlan
		recipientLimit int
		deliveries     []string
		participants   []string
		async          bool
	)
	if group != nil {
		plan, err = prepareGroupFanout(ctx, tx, group, input.SenderAuthSub, input.SenderPrincipal, input.Limits)
		if err != nil {
			return nil, err
		}
		recipientLimit = plan.RecipientLimit
		async = true
	} else {
		participantLimit := input.Limits.MaxGroupBatchRecipients
		if input.Limits.RuntimeMaxSyncRecipients < participantLimit {
			participantLimit = input.Limits.RuntimeMaxSyncRecipients
		}
		seed := map[string]bool{}
		if root.SenderAuthSub != nil {
			seed[*root.SenderAuthSub] = true
		}
		rows, err := tx.QueryContext(ctx,
			`SELECT recipient_auth_sub FROM deliveries
			 WHERE message_id = ? AND deleted_at IS NULL ORDER BY recipient_auth_sub ASC`, root.ID)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var recipient string
			if err := rows.Scan(&recipient); err != nil {
				_ = rows.Close()
				return nil, err
			}
			seed[recipient] = true
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
		seed[input.SenderAuthSub] = true
		if len(seed) > participantLimit {
			return nil, ErrThreadParticipantLimit
		}
		for participant := range seed {
			participants = append(participants, participant)
		}
		sortStrings(participants)
		for _, participant := range participants {
			if participant != input.SenderAuthSub {
				deliveries = append(deliveries, participant)
			}
		}
		// A standalone thread rooted in a message delivered only to the
		// caller has no other participant to notify; it still validates the
		// grant/runtime limits used to populate recipient_limit.
		if len(deliveries) == 0 {
			recipientLimit, err = evaluateConversationBudget(1, true, input.Limits)
		} else {
			recipientLimit, err = evaluateConversationBudget(len(deliveries), true, input.Limits)
		}
		if err != nil {
			return nil, err
		}
	}

	if err := insertThreadRow(ctx, tx, *thread); err != nil {
		if IsUniqueViolation(err) {
			return nil, ErrThreadExists
		}
		return nil, err
	}
	messageID := NewID()
	message := makeConversationMessage(messageID, input.SourceApp, input.SenderPrincipal,
		input.SenderAuthSub, input.IdempotencyKey, input.RequestHash, input.Content,
		thread.GroupID, &threadID, &root.ID, recipientLimit, now)
	if input.ReplyToMessageID != nil {
		if err := validateReplyTo(ctx, tx, input.SourceApp, threadID, root.ID,
			input.SenderAuthSub, *input.ReplyToMessageID); err != nil {
			return nil, err
		}
		message.ReplyToMessageID = cloneStringPtr(input.ReplyToMessageID)
	}
	if err := insertMessageRow(ctx, tx, message); err != nil {
		if IsUniqueViolation(err) {
			_ = tx.Rollback()
			return s.existingConversationAfterConflict(ctx, input.SourceApp, input.SenderPrincipal,
				input.IdempotencyKey, input.RequestHash, now)
		}
		return nil, err
	}
	if async {
		if err := finalizeGroupFanout(ctx, tx, plan, messageID, now); err != nil {
			return nil, err
		}
	} else {
		for _, participant := range participants {
			if err := insertThreadMember(ctx, tx, threadID, participant, input.SenderAuthSub, now, false); err != nil {
				return nil, err
			}
		}
		if err := insertSyncDeliveries(ctx, tx, &message, deliveries, input.Limits, now); err != nil {
			return nil, err
		}
	}
	if err := insertWarningForVerdictTx(ctx, tx, input.SenderAuthSub, verdict, &messageID, now); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	thread.ContentProtection = cloneStringPtr(&message.ContentProtection)
	var job *FanoutJob
	if async {
		job, err = s.GetFanoutJob(ctx, messageID)
		if err != nil {
			return nil, err
		}
	}
	return &ConversationResult{Message: &message, Thread: thread, Fanout: job}, nil
}

func messageVisibleTo(ctx context.Context, q queryer, message *Message, actor string) (bool, error) {
	if message.SenderAuthSub != nil && *message.SenderAuthSub == actor {
		return true, nil
	}
	var exists int
	err := q.QueryRowContext(ctx,
		`SELECT EXISTS (
			SELECT 1 FROM deliveries
			WHERE message_id = ? AND recipient_auth_sub = ? AND deleted_at IS NULL
		)`, message.ID, actor,
	).Scan(&exists)
	return exists == 1, err
}

// SendThreadMessage posts a flat reply in an existing thread.
func (s *Store) SendThreadMessage(ctx context.Context, input ThreadMessageInput) (*ConversationResult, error) {
	input.Limits = normalizeConversationLimits(input.Limits)
	now := input.Limits.nowOr()
	input.Limits.Now = now
	if err := normalizeMessageContent(&input.Content, SenderKindUser); err != nil {
		return nil, err
	}
	if input.Recipients != nil {
		if err := validateRecipientList(*input.Recipients, input.SenderAuthSub, input.Limits.MaxGroupBatchRecipients); err != nil {
			return nil, err
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	existing, err := existingConversationResult(ctx, tx, input.SourceApp, input.SenderPrincipal,
		input.IdempotencyKey, input.RequestHash, now)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		_ = tx.Rollback()
		return existing, nil
	}
	thread, err := loadThreadByID(ctx, tx, input.SourceApp, input.ThreadID)
	if err != nil {
		return nil, err
	}
	var group *Group
	if thread.GroupID != nil {
		group, err = loadGroupByID(ctx, tx, input.SourceApp, *thread.GroupID)
		if err != nil {
			return nil, err
		}
		if group.DeletedAt != nil {
			return nil, ErrNotFound
		}
		role, err := activeRole(ctx, tx, group.ID, input.SenderAuthSub)
		if err != nil {
			return nil, err
		}
		if role == nil {
			return nil, ErrNotFound
		}
		if group.PostPolicy == GroupPostPolicyOwners && *role != GroupRoleOwner {
			return nil, ErrGroupPostForbidden
		}
	} else {
		var member int
		if err := tx.QueryRowContext(ctx,
			`SELECT EXISTS (
				SELECT 1 FROM thread_members WHERE thread_id = ? AND auth_sub = ?
			)`, thread.ID, input.SenderAuthSub,
		).Scan(&member); err != nil {
			return nil, err
		}
		if member == 0 {
			return nil, ErrNotFound
		}
	}
	protection, err := deriveThreadProtection(ctx, tx, thread)
	if err != nil {
		return nil, err
	}
	if protection == nil {
		return nil, ErrInvalidState
	}
	if group == nil && *protection == ContentProtectionE2EE {
		return nil, ErrContentProtectionUnsupported
	}
	if input.Content.ContentProtection != *protection {
		return nil, ErrContentProtectionMismatch
	}
	if input.ReplyToMessageID != nil {
		if err := validateReplyTo(ctx, tx, input.SourceApp, thread.ID, thread.RootMessageID,
			input.SenderAuthSub, *input.ReplyToMessageID); err != nil {
			return nil, err
		}
	}
	verdict, err := s.evaluateModeration(messageModerationSegments(input.ModerationText, input.Content.SenderDisplayName))
	if err != nil {
		return nil, err
	}

	var (
		plan           *groupFanoutPlan
		recipientLimit int
		deliveries     []string
		async          bool
	)
	if thread.GroupID != nil {
		if input.Recipients != nil {
			deliveries = append([]string(nil), (*input.Recipients)...)
			for _, recipient := range deliveries {
				ok, err := groupActiveMember(ctx, tx, group.ID, recipient)
				if err != nil {
					return nil, err
				}
				if !ok {
					return nil, ErrRecipientNotMember
				}
			}
			recipientLimit, err = evaluateConversationBudget(len(deliveries), true, input.Limits)
			if err != nil {
				return nil, err
			}
		} else {
			plan, err = prepareGroupFanout(ctx, tx, group, input.SenderAuthSub, input.SenderPrincipal, input.Limits)
			if err != nil {
				return nil, err
			}
			recipientLimit = plan.RecipientLimit
			async = true
		}
	} else {
		participantLimit := input.Limits.MaxGroupBatchRecipients
		if input.Limits.RuntimeMaxSyncRecipients < participantLimit {
			participantLimit = input.Limits.RuntimeMaxSyncRecipients
		}
		if input.Recipients != nil {
			deliveries = append([]string(nil), (*input.Recipients)...)
			existingParticipants, err := loadThreadParticipants(ctx, tx, thread.ID)
			if err != nil {
				return nil, err
			}
			resulting := map[string]bool{}
			for _, participant := range existingParticipants {
				resulting[participant] = true
			}
			for _, recipient := range deliveries {
				resulting[recipient] = true
			}
			if len(resulting) > participantLimit {
				return nil, ErrThreadParticipantLimit
			}
			recipientLimit, err = evaluateConversationBudget(len(deliveries), true, input.Limits)
			if err != nil {
				return nil, err
			}
			for _, recipient := range deliveries {
				if err := insertThreadMember(ctx, tx, thread.ID, recipient, input.SenderAuthSub, now, true); err != nil {
					return nil, err
				}
			}
		} else {
			participants, err := loadThreadParticipants(ctx, tx, thread.ID)
			if err != nil {
				return nil, err
			}
			for _, participant := range participants {
				if participant != input.SenderAuthSub {
					deliveries = append(deliveries, participant)
				}
			}
			if len(deliveries) == 0 {
				recipientLimit, err = evaluateConversationBudget(1, true, input.Limits)
			} else {
				recipientLimit, err = evaluateConversationBudget(len(deliveries), true, input.Limits)
			}
			if err != nil {
				return nil, err
			}
		}
	}

	messageID := NewID()
	message := makeConversationMessage(messageID, input.SourceApp, input.SenderPrincipal,
		input.SenderAuthSub, input.IdempotencyKey, input.RequestHash, input.Content,
		thread.GroupID, &thread.ID, input.ReplyToMessageID, recipientLimit, now)
	if err := insertMessageRow(ctx, tx, message); err != nil {
		if IsUniqueViolation(err) {
			_ = tx.Rollback()
			return s.existingConversationAfterConflict(ctx, input.SourceApp, input.SenderPrincipal,
				input.IdempotencyKey, input.RequestHash, now)
		}
		return nil, err
	}
	if async {
		if err := finalizeGroupFanout(ctx, tx, plan, messageID, now); err != nil {
			return nil, err
		}
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE threads SET updated_at = ? WHERE id = ?`, now, thread.ID,
	); err != nil {
		return nil, err
	}
	if !async {
		if err := insertSyncDeliveries(ctx, tx, &message, deliveries, input.Limits, now); err != nil {
			return nil, err
		}
	}
	if err := insertWarningForVerdictTx(ctx, tx, input.SenderAuthSub, verdict, &messageID, now); err != nil {
		return nil, err
	}
	thread.UpdatedAt = now
	thread.ContentProtection = cloneStringPtr(protection)
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	var job *FanoutJob
	if async {
		job, err = s.GetFanoutJob(ctx, messageID)
		if err != nil {
			return nil, err
		}
	}
	return &ConversationResult{Message: &message, Thread: thread, Fanout: job}, nil
}

func loadThreadParticipants(ctx context.Context, q queryer, threadID string) ([]string, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT auth_sub FROM thread_members WHERE thread_id = ? ORDER BY auth_sub ASC`, threadID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	participants := []string{}
	for rows.Next() {
		var authSub string
		if err := rows.Scan(&authSub); err != nil {
			return nil, err
		}
		participants = append(participants, authSub)
	}
	return participants, rows.Err()
}

func sortStrings(values []string) {
	for i := 1; i < len(values); i++ {
		for j := i; j > 0 && values[j] < values[j-1]; j-- {
			values[j], values[j-1] = values[j-1], values[j]
		}
	}
}
