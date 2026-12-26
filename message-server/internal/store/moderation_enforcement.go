package store

import (
	"context"
	"database/sql"

	"github.com/rwgriffithv/web-deploy-env/message-server/internal/moderation"
)

func insertWarningForVerdictTx(ctx context.Context, tx *sql.Tx, authSub string,
	verdict moderation.Verdict, messageID *string, now int64) error {
	if verdict.Action != moderation.ActionWarn {
		return nil
	}
	return issueSensitiveWarningTx(ctx, tx, authSub, verdict.MatchedTerm, messageID, now)
}

func (s *Store) evaluateModeration(segments []string) (moderation.Verdict, error) {
	verdict := s.currentLexicon().Scan(segments)
	if verdict.Action == moderation.ActionBlock {
		return verdict, ErrContentBlocked
	}
	return verdict, nil
}

func messageModerationSegments(moderationText string, senderDisplayName *string) []string {
	segments := []string{moderationText}
	if senderDisplayName != nil {
		segments = append(segments, *senderDisplayName)
	}
	return segments
}
