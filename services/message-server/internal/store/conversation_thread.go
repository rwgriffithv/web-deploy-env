package store

import (
	"context"
)

func validateReplyTo(ctx context.Context, q queryer, sourceApp, threadID, rootMessageID, actor, targetID string) error {
	target, err := scanMessage(q.QueryRowContext(ctx,
		`SELECT `+messageColumns+` FROM messages WHERE id = $1 AND source_app = $2`,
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
		`SELECT `+messageColumns+` FROM messages WHERE id = $1 AND source_app = $2`,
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
	if err := s.evaluateModeration(segments); err != nil {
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
			 WHERE message_id = $1 AND deleted_at IS NULL ORDER BY recipient_auth_sub ASC`, root.ID)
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
	var exists bool
	err := q.QueryRowContext(ctx,
		`SELECT EXISTS (
			SELECT 1 FROM deliveries
			WHERE message_id = $1 AND recipient_auth_sub = $2 AND deleted_at IS NULL
		)`, message.ID, actor,
	).Scan(&exists)
	return exists, err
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
		var member bool
		if err := tx.QueryRowContext(ctx,
			`SELECT EXISTS (
				SELECT 1 FROM thread_members WHERE thread_id = $1 AND auth_sub = $2
			)`, thread.ID, input.SenderAuthSub,
		).Scan(&member); err != nil {
			return nil, err
		}
		if !member {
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
	if err := s.evaluateModeration(messageModerationSegments(input.ModerationText, input.Content.SenderDisplayName)); err != nil {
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
		`UPDATE threads SET updated_at = $1 WHERE id = $2`, unixTimestamp(now), thread.ID,
	); err != nil {
		return nil, err
	}
	if !async {
		if err := insertSyncDeliveries(ctx, tx, &message, deliveries, input.Limits, now); err != nil {
			return nil, err
		}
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
		`SELECT auth_sub FROM thread_members WHERE thread_id = $1 ORDER BY auth_sub ASC`, threadID)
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
