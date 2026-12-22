package store

import (
	"context"
	"database/sql"
	"errors"
)

// ConversationContent is the validated immutable content shared by all
// conversation send routes.
type ConversationContent struct {
	Kind           string
	Subject        string
	Body           string
	Data           []byte
	ActionURL      *string
	SourceRef      *string
	ForwardToEmail bool
}

// ConversationLimits carries current runtime settings and capability bounds.
type ConversationLimits struct {
	GrantMaxRecipients               int
	RuntimeMaxGroupRecipients        int
	RuntimeMaxSyncRecipients         int
	MaxGroupBatchRecipients          int
	FanoutMaxPendingDeliveries       int
	FanoutMaxPendingJobsPerPrincipal int
	MaxOpenAudiencesPerPrincipal     int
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
	ThreadLabel     *string
	Content         ConversationContent
	Limits          ConversationLimits
}

type CreateThreadInput struct {
	SourceApp       string
	SenderPrincipal string
	SenderAuthSub   string
	IdempotencyKey  string
	RequestHash     string
	RootMessageID   *string
	Label           *string
	Recipients      *[]string
	Content         ConversationContent
	Limits          ConversationLimits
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

func makeConversationMessage(id, sourceApp, principal, authSub, key, hash string,
	content ConversationContent, groupID, threadID, replyTo *string,
	recipientLimit int, now int64) Message {
	sender := authSub
	return Message{
		ID:               id,
		SourceApp:        sourceApp,
		SenderPrincipal:  principal,
		SenderAuthSub:    &sender,
		SenderKind:       SenderKindUser,
		Kind:             content.Kind,
		Subject:          content.Subject,
		Body:             content.Body,
		Data:             content.Data,
		ActionURL:        cloneStringPtr(content.ActionURL),
		SourceRef:        cloneStringPtr(content.SourceRef),
		RequestHash:      hash,
		IdempotencyKey:   key,
		CreatedAt:        now,
		GroupID:          cloneStringPtr(groupID),
		ThreadID:         cloneStringPtr(threadID),
		ReplyToMessageID: cloneStringPtr(replyTo),
		ForwardToEmail:   content.ForwardToEmail,
		RecipientLimit:   recipientLimit,
	}
}

func insertMessageRow(ctx context.Context, tx *sql.Tx, message Message) error {
	var dataArg any
	if len(message.Data) > 0 {
		dataArg = string(message.Data)
	}
	_, err := tx.ExecContext(ctx,
		`INSERT INTO messages
		 (id, source_app, sender_principal, sender_auth_sub, sender_kind, kind,
		  subject, body, data, action_url, source_ref, request_hash, idempotency_key, created_at,
		  group_id, thread_id, reply_to_message_id, forward_to_email, recipient_limit)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		message.ID, message.SourceApp, message.SenderPrincipal, nullString(message.SenderAuthSub),
		message.SenderKind, message.Kind, message.Subject, message.Body, dataArg,
		nullString(message.ActionURL), nullString(message.SourceRef),
		message.RequestHash, message.IdempotencyKey, message.CreatedAt,
		nullString(message.GroupID), nullString(message.ThreadID),
		nullString(message.ReplyToMessageID), boolInt(message.ForwardToEmail),
		message.RecipientLimit,
	)
	return err
}

func insertThreadRow(ctx context.Context, tx *sql.Tx, thread Thread) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO threads
		 (id, source_app, group_id, label, root_message_id, created_by_auth_sub, created_at, updated_at)
		 VALUES (?, ?, ?, ?, NULL, ?, ?, ?)`,
		thread.ID, thread.SourceApp, nullString(thread.GroupID), nullString(thread.Label),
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
		thread, err := scanThread(q.QueryRowContext(ctx,
			`SELECT `+threadColumns+` FROM threads WHERE id = ?`, *message.ThreadID))
		if err != nil {
			return nil, err
		}
		result.Thread = thread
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
			return ErrFanoutBacklogFull
		}
	}
	return nil
}

// groupFanoutPlan is the prepared group-snapshot audience and budget shared
// by all asynchronous group fan-out send sites.
type groupFanoutPlan struct {
	AudienceID        string
	TargetCount       int
	RecipientLimit    int
	MembershipVersion int
}

// prepareGroupFanout resolves a group membership snapshot, enforces the
// budget and fan-out admission, and inserts a group audience directly in sent
// state inside the caller's transaction. It runs before message construction.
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

// finalizeGroupFanout inserts the single fan-out job after the message row.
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
		if !message.ForwardToEmail {
			continue
		}
		job, err := prepareForwardJobForDelivery(ctx, tx, recipient, delivery.ID, now, limits.EmailEnabled)
		if err != nil {
			return err
		}
		if job == nil {
			continue
		}
		if err := insertEmailJob(ctx, tx, *job); err != nil {
			return err
		}
	}
	return nil
}

// SendGroupMessage creates a group top-level message or starts a group thread.
func (s *Store) SendGroupMessage(ctx context.Context, input GroupMessageInput) (*ConversationResult, error) {
	input.Limits = normalizeConversationLimits(input.Limits)
	now := input.Limits.nowOr()
	input.Limits.Now = now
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
	plan, err := prepareGroupFanout(ctx, tx, group, input.SenderAuthSub, input.SenderPrincipal, input.Limits)
	if err != nil {
		return nil, err
	}
	messageID := NewID()
	var thread *Thread
	var threadID *string
	if input.ThreadLabel != nil {
		id := NewID()
		threadID = &id
		thread = &Thread{
			ID:               id,
			SourceApp:        input.SourceApp,
			GroupID:          cloneStringPtr(&group.ID),
			Label:            cloneStringPtr(input.ThreadLabel),
			CreatedByAuthSub: input.SenderAuthSub,
			CreatedAt:        now,
			UpdatedAt:        now,
		}
		if err := insertThreadRow(ctx, tx, *thread); err != nil {
			return nil, err
		}
	}
	message := makeConversationMessage(messageID, input.SourceApp, input.SenderPrincipal,
		input.SenderAuthSub, input.IdempotencyKey, input.RequestHash, input.Content,
		&group.ID, threadID, nil, plan.RecipientLimit, now)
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
	if thread != nil {
		if _, err := tx.ExecContext(ctx,
			`UPDATE threads SET root_message_id = ?, updated_at = ? WHERE id = ?`,
			messageID, now, thread.ID,
		); err != nil {
			return nil, err
		}
		thread.RootMessageID = &messageID
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	job, err := s.GetFanoutJob(ctx, messageID)
	if err != nil {
		return nil, err
	}
	return &ConversationResult{Message: &message, Thread: thread, Fanout: job}, nil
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

// CreateThread creates a standalone thread or attaches an existing root message.
func (s *Store) CreateThread(ctx context.Context, input CreateThreadInput) (*ConversationResult, error) {
	input.Limits = normalizeConversationLimits(input.Limits)
	now := input.Limits.nowOr()
	input.Limits.Now = now
	if input.Recipients != nil {
		if err := validateRecipientList(*input.Recipients, input.SenderAuthSub, input.Limits.MaxGroupBatchRecipients); err != nil {
			return nil, err
		}
	}
	if input.RootMessageID == nil && input.Recipients == nil {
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

	if input.RootMessageID == nil {
		recipients := append([]string(nil), (*input.Recipients)...)
		participants := make([]string, 0, len(recipients)+1)
		participants = append(participants, input.SenderAuthSub)
		participants = append(participants, recipients...)
		participantLimit := input.Limits.MaxGroupBatchRecipients
		if input.Limits.RuntimeMaxSyncRecipients < participantLimit {
			participantLimit = input.Limits.RuntimeMaxSyncRecipients
		}
		if len(participants) > participantLimit {
			return nil, ErrThreadParticipantLimit
		}
		recipientLimit, err := evaluateConversationBudget(len(recipients), true, input.Limits)
		if err != nil {
			return nil, err
		}
		threadID := NewID()
		thread := &Thread{
			ID:               threadID,
			SourceApp:        input.SourceApp,
			Label:            cloneStringPtr(input.Label),
			CreatedByAuthSub: input.SenderAuthSub,
			CreatedAt:        now,
			UpdatedAt:        now,
		}
		if err := insertThreadRow(ctx, tx, *thread); err != nil {
			return nil, err
		}
		messageID := NewID()
		message := makeConversationMessage(messageID, input.SourceApp, input.SenderPrincipal,
			input.SenderAuthSub, input.IdempotencyKey, input.RequestHash, input.Content,
			nil, &threadID, nil, recipientLimit, now)
		if err := insertMessageRow(ctx, tx, message); err != nil {
			if IsUniqueViolation(err) {
				_ = tx.Rollback()
				return s.existingConversationAfterConflict(ctx, input.SourceApp, input.SenderPrincipal,
					input.IdempotencyKey, input.RequestHash, now)
			}
			return nil, err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE threads SET root_message_id = ?, updated_at = ? WHERE id = ?`,
			messageID, now, threadID,
		); err != nil {
			return nil, err
		}
		thread.RootMessageID = &messageID
		for _, participant := range participants {
			if err := insertThreadMember(ctx, tx, threadID, participant, input.SenderAuthSub, now, false); err != nil {
				return nil, err
			}
		}
		if err := insertSyncDeliveries(ctx, tx, &message, recipients, input.Limits, now); err != nil {
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return &ConversationResult{Message: &message, Thread: thread}, nil
	}

	rootID := *input.RootMessageID
	root, err := scanMessage(tx.QueryRowContext(ctx,
		`SELECT `+messageColumns+` FROM messages WHERE id = ?`, rootID))
	if err != nil {
		return nil, err
	}
	if root == nil || root.SourceApp != input.SourceApp {
		return nil, ErrNotFound
	}
	visible, err := messageVisibleTo(ctx, tx, root, input.SenderAuthSub)
	if err != nil {
		return nil, err
	}
	if !visible {
		return nil, ErrNotFound
	}
	if root.ThreadID != nil {
		return nil, ErrThreadExists
	}

	if root.GroupID != nil {
		group, err := loadGroupByID(ctx, tx, input.SourceApp, *root.GroupID)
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

		if input.Recipients != nil {
			for _, recipient := range *input.Recipients {
				ok, err := groupActiveMember(ctx, tx, group.ID, recipient)
				if err != nil {
					return nil, err
				}
				if !ok {
					return nil, ErrRecipientNotMember
				}
			}
			return s.createGroupThreadWithRoot(ctx, tx, input, group, root, now, false)
		}
		return s.createGroupThreadWithRoot(ctx, tx, input, group, root, now, true)
	}

	// Standalone thread attached to a visible root message.
	seed := map[string]bool{}
	if root.SenderAuthSub != nil {
		seed[*root.SenderAuthSub] = true
	}
	rows, err := tx.QueryContext(ctx,
		`SELECT recipient_auth_sub FROM deliveries
		 WHERE message_id = ? AND deleted_at IS NULL ORDER BY recipient_auth_sub ASC`, rootID)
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
	participantLimit := input.Limits.MaxGroupBatchRecipients
	if input.Limits.RuntimeMaxSyncRecipients < participantLimit {
		participantLimit = input.Limits.RuntimeMaxSyncRecipients
	}
	if len(seed) > participantLimit {
		return nil, ErrThreadParticipantLimit
	}
	participants := make([]string, 0, len(seed))
	for participant := range seed {
		participants = append(participants, participant)
	}
	sortStrings(participants)
	allParticipants := append([]string(nil), participants...)
	if input.Recipients != nil {
		for _, recipient := range *input.Recipients {
			if !seed[recipient] {
				allParticipants = append(allParticipants, recipient)
				seed[recipient] = true
			}
		}
		sortStrings(allParticipants)
		if len(allParticipants) > participantLimit {
			return nil, ErrThreadParticipantLimit
		}
	}
	var deliveries []string
	if input.Recipients != nil {
		deliveries = append([]string(nil), (*input.Recipients)...)
	} else {
		for _, participant := range participants {
			if participant != input.SenderAuthSub {
				deliveries = append(deliveries, participant)
			}
		}
	}
	recipientLimit, err := evaluateConversationBudget(len(deliveries), true, input.Limits)
	if err != nil {
		return nil, err
	}
	threadID := NewID()
	thread := &Thread{
		ID:               threadID,
		SourceApp:        input.SourceApp,
		Label:            cloneStringPtr(input.Label),
		RootMessageID:    &rootID,
		CreatedByAuthSub: input.SenderAuthSub,
		CreatedAt:        now,
		UpdatedAt:        now,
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
		nil, &threadID, &rootID, recipientLimit, now)
	if err := insertMessageRow(ctx, tx, message); err != nil {
		if IsUniqueViolation(err) {
			_ = tx.Rollback()
			return s.existingConversationAfterConflict(ctx, input.SourceApp, input.SenderPrincipal,
				input.IdempotencyKey, input.RequestHash, now)
		}
		return nil, err
	}
	if err := attachRootMessage(ctx, tx, rootID, threadID); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE threads SET root_message_id = ?, updated_at = ? WHERE id = ?`,
		rootID, now, threadID,
	); err != nil {
		return nil, err
	}
	for _, participant := range allParticipants {
		if err := insertThreadMember(ctx, tx, threadID, participant, input.SenderAuthSub, now, false); err != nil {
			return nil, err
		}
	}
	if err := insertSyncDeliveries(ctx, tx, &message, deliveries, input.Limits, now); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &ConversationResult{Message: &message, Thread: thread}, nil
}

func (s *Store) createGroupThreadWithRoot(ctx context.Context, tx *sql.Tx, input CreateThreadInput,
	group *Group, root *Message, now int64, async bool) (*ConversationResult, error) {
	var (
		plan           *groupFanoutPlan
		recipientLimit int
		deliveries     []string
		fanoutJob      *FanoutJob
	)
	if async {
		var err error
		plan, err = prepareGroupFanout(ctx, tx, group, input.SenderAuthSub, input.SenderPrincipal, input.Limits)
		if err != nil {
			return nil, err
		}
		recipientLimit = plan.RecipientLimit
	} else {
		deliveries = append([]string(nil), (*input.Recipients)...)
		var err error
		recipientLimit, err = evaluateConversationBudget(len(deliveries), true, input.Limits)
		if err != nil {
			return nil, err
		}
	}
	threadID := NewID()
	thread := &Thread{
		ID:               threadID,
		SourceApp:        input.SourceApp,
		GroupID:          cloneStringPtr(&group.ID),
		Label:            cloneStringPtr(input.Label),
		RootMessageID:    cloneStringPtr(&root.ID),
		CreatedByAuthSub: input.SenderAuthSub,
		CreatedAt:        now,
		UpdatedAt:        now,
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
		&group.ID, &threadID, &root.ID, recipientLimit, now)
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
	if err := attachRootMessage(ctx, tx, root.ID, threadID); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE threads SET root_message_id = ?, updated_at = ? WHERE id = ?`,
		root.ID, now, threadID,
	); err != nil {
		return nil, err
	}
	if !async {
		if err := insertSyncDeliveries(ctx, tx, &message, deliveries, input.Limits, now); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if async {
		job, err := s.GetFanoutJob(ctx, messageID)
		if err != nil {
			return nil, err
		}
		fanoutJob = job
	}
	return &ConversationResult{Message: &message, Thread: thread, Fanout: fanoutJob}, nil
}

func attachRootMessage(ctx context.Context, tx *sql.Tx, rootID, threadID string) error {
	result, err := tx.ExecContext(ctx,
		`UPDATE messages SET thread_id = ? WHERE id = ? AND thread_id IS NULL`,
		threadID, rootID,
	)
	if err != nil {
		if IsUniqueViolation(err) {
			return ErrThreadExists
		}
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if changed == 0 {
		return ErrThreadExists
	}
	return nil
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

// SendThreadMessage posts a reply in an existing group-bound or standalone thread.
func (s *Store) SendThreadMessage(ctx context.Context, input ThreadMessageInput) (*ConversationResult, error) {
	input.Limits = normalizeConversationLimits(input.Limits)
	now := input.Limits.nowOr()
	input.Limits.Now = now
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
	if input.ReplyToMessageID != nil {
		var visible int
		err := tx.QueryRowContext(ctx,
			`SELECT EXISTS (
				SELECT 1 FROM messages m
				WHERE m.id = ? AND m.thread_id = ? AND m.source_app = ? AND (
					m.sender_auth_sub = ? OR EXISTS (
						SELECT 1 FROM deliveries d
						WHERE d.message_id = m.id AND d.recipient_auth_sub = ? AND d.deleted_at IS NULL
					)
				)
			)`, *input.ReplyToMessageID, thread.ID, input.SourceApp, input.SenderAuthSub, input.SenderAuthSub,
		).Scan(&visible)
		if err != nil {
			return nil, err
		}
		if visible == 0 {
			return nil, ErrInvalidRequest
		}
	}

	var (
		plan           *groupFanoutPlan
		recipientLimit int
		deliveries     []string
	)
	asyncGroup := thread.GroupID != nil && input.Recipients == nil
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
			recipientLimit, err = evaluateConversationBudget(len(deliveries), true, input.Limits)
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
	if asyncGroup {
		if err := finalizeGroupFanout(ctx, tx, plan, messageID, now); err != nil {
			return nil, err
		}
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE threads SET updated_at = ? WHERE id = ?`, now, thread.ID,
	); err != nil {
		return nil, err
	}
	if !asyncGroup {
		if err := insertSyncDeliveries(ctx, tx, &message, deliveries, input.Limits, now); err != nil {
			return nil, err
		}
	}
	thread.UpdatedAt = now
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	var job *FanoutJob
	if asyncGroup {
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
