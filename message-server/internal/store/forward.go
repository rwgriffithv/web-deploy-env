package store

import (
	"context"
	"database/sql"
	"errors"
)

// ForwardContent is the immutable message content emailed for one delivery.
// Thread metadata drives RFC 5322 threading headers for thread-bound messages.
type ForwardContent struct {
	Subject    string
	Body       string
	ActionURL  *string
	MessageID  string
	Threaded   bool
	InReplyTo  *string
	References []string
}

// GetForwardContent joins a delivery to its message for the email worker and
// derives bounded, cycle-safe thread header tokens when the message belongs to
// a thread.
func (s *Store) GetForwardContent(ctx context.Context, deliveryID string) (*ForwardContent, error) {
	var (
		content   ForwardContent
		actionURL sql.NullString
		threadID  sql.NullString
		replyTo   sql.NullString
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT m.id, m.subject, m.body, m.action_url, m.thread_id, m.reply_to_message_id
		 FROM deliveries d JOIN messages m ON m.id = d.message_id
		 WHERE d.id = ?`, deliveryID,
	).Scan(&content.MessageID, &content.Subject, &content.Body, &actionURL, &threadID, &replyTo)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if actionURL.Valid {
		value := actionURL.String
		content.ActionURL = &value
	}
	if threadID.Valid {
		content.Threaded = true
		if replyTo.Valid {
			parent := replyTo.String
			content.InReplyTo = &parent
			references, err := s.forwardReferences(ctx, threadID.String, parent)
			if err != nil {
				return nil, err
			}
			content.References = references
		}
	}
	return &content, nil
}

const maxForwardReferenceDepth = 32
const maxForwardReferences = 20

func (s *Store) forwardReferences(ctx context.Context, threadID, parentID string) ([]string, error) {
	var rootID sql.NullString
	err := s.db.QueryRowContext(ctx,
		`SELECT root_message_id FROM threads WHERE id = ?`, threadID,
	).Scan(&rootID)
	if errors.Is(err, sql.ErrNoRows) {
		rootID = sql.NullString{}
	} else if err != nil {
		return nil, err
	}

	// Walk reply_to_message_id upward from the immediate parent. Missing rows
	// (purged ancestors) stop that branch; visited guards malformed cycles.
	ancestorsUp := []string{}
	visited := map[string]bool{parentID: true}
	current := parentID
	for depth := 0; depth < maxForwardReferenceDepth && current != ""; depth++ {
		var (
			exists  bool
			nextRaw sql.NullString
		)
		var foundID string
		err := s.db.QueryRowContext(ctx,
			`SELECT id, reply_to_message_id FROM messages WHERE id = ?`, current,
		).Scan(&foundID, &nextRaw)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return nil, err
		}
		exists = foundID != ""
		if !exists {
			break
		}
		ancestorsUp = append(ancestorsUp, current)
		if !nextRaw.Valid {
			break
		}
		next := nextRaw.String
		if visited[next] {
			break
		}
		visited[next] = true
		current = next
	}

	ordered := make([]string, 0, len(ancestorsUp)+1)
	if rootID.Valid && rootID.String != "" {
		ordered = append(ordered, rootID.String)
	}
	for i := len(ancestorsUp) - 1; i >= 0; i-- {
		ordered = append(ordered, ancestorsUp[i])
	}
	// Deduplicate preserving first (root/most ancestral) occurrence.
	deduped := make([]string, 0, len(ordered))
	seen := map[string]bool{}
	for _, token := range ordered {
		if token == "" || seen[token] {
			continue
		}
		seen[token] = true
		deduped = append(deduped, token)
	}
	if len(deduped) <= maxForwardReferences {
		return deduped, nil
	}
	// Cap to root + most recent tokens, chronological order.
	if rootID.Valid && rootID.String != "" && deduped[0] == rootID.String {
		keep := make([]string, 0, maxForwardReferences)
		keep = append(keep, deduped[0])
		keep = append(keep, deduped[len(deduped)-(maxForwardReferences-1):]...)
		return keep, nil
	}
	return deduped[len(deduped)-maxForwardReferences:], nil
}
