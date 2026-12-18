package store

import (
	"context"
	"database/sql"
	"errors"
)

// ForwardContent is the immutable message content emailed for one delivery.
type ForwardContent struct {
	Subject   string
	Body      string
	ActionURL *string
}

// GetForwardContent joins a delivery to its message for the email worker.
func (s *Store) GetForwardContent(ctx context.Context, deliveryID string) (*ForwardContent, error) {
	var (
		content   ForwardContent
		actionURL sql.NullString
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT m.subject, m.body, m.action_url
		 FROM deliveries d JOIN messages m ON m.id = d.message_id
		 WHERE d.id = ?`, deliveryID,
	).Scan(&content.Subject, &content.Body, &actionURL)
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
	return &content, nil
}
