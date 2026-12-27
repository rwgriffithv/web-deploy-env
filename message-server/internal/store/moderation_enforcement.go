package store

func (s *Store) evaluateModeration(segments []string) error {
	if s.currentLexicon().Scan(segments).Blocked {
		return ErrContentBlocked
	}
	return nil
}

func messageModerationSegments(moderationText string, senderDisplayName *string) []string {
	segments := []string{moderationText}
	if senderDisplayName != nil {
		segments = append(segments, *senderDisplayName)
	}
	return segments
}
