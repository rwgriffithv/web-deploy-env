package store

import (
	"context"
)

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
	if err := s.evaluateModeration(messageModerationSegments(input.ModerationText, input.Content.SenderDisplayName)); err != nil {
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
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	job, err := s.GetFanoutJob(ctx, messageID)
	if err != nil {
		return nil, err
	}
	return &ConversationResult{Message: &message, Fanout: job}, nil
}
