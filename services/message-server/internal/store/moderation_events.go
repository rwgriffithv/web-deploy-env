package store

import (
	"context"
	"database/sql"
	"time"
)

func scanModerationEvent(row interface{ Scan(dest ...any) error }) (*ModerationEvent, error) {
	var (
		event     ModerationEvent
		authSub   sql.NullString
		detail    sql.NullString
		createdAt time.Time
	)
	if err := row.Scan(&event.Seq, &event.Kind, &authSub, &event.Actor,
		&detail, &createdAt); err != nil {
		return nil, err
	}
	event.CreatedAt = createdAt.Unix()
	if authSub.Valid {
		value := authSub.String
		event.AuthSub = &value
	}
	if detail.Valid {
		value := detail.String
		event.Detail = &value
	}
	return &event, nil
}

func (s *Store) ListModerationEvents(ctx context.Context, limit int, cursor *SeqCursor) ([]ModerationEvent, *SeqCursor, error) {
	if limit < 1 || limit > MaxModerationEventPage {
		return nil, nil, ErrInvalidRequest
	}
	var (
		rows *sql.Rows
		err  error
	)
	if cursor != nil {
		if cursor.Seq <= 0 {
			return nil, nil, ErrInvalidCursor
		}
		rows, err = s.db.QueryContext(ctx,
			`SELECT seq, kind, auth_sub, actor, detail, created_at
			 FROM moderation_events WHERE seq < $1 ORDER BY seq DESC LIMIT $2`,
			cursor.Seq, limit+1,
		)
	} else {
		rows, err = s.db.QueryContext(ctx,
			`SELECT seq, kind, auth_sub, actor, detail, created_at
			 FROM moderation_events ORDER BY seq DESC LIMIT $1`, limit+1,
		)
	}
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rows.Close() }()
	events := []ModerationEvent{}
	for rows.Next() {
		event, err := scanModerationEvent(rows)
		if err != nil {
			return nil, nil, err
		}
		events = append(events, *event)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	var next *SeqCursor
	if len(events) > limit {
		events = events[:limit]
		last := events[len(events)-1]
		next = &SeqCursor{Seq: last.Seq}
	}
	return events, next, nil
}
