package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Thread is a durable standalone or group-bound thread view. ContentProtection
// is derived and never stored on the thread row.
type Thread struct {
	ID                string  `json:"id"`
	SourceApp         string  `json:"-"`
	GroupID           *string `json:"groupId,omitempty"`
	Label             *string `json:"label,omitempty"`
	RootMessageID     string  `json:"rootMessageId"`
	ContentProtection *string `json:"contentProtection,omitempty"`
	CreatedByAuthSub  string  `json:"-"`
	CreatedAt         int64   `json:"createdAt"`
	UpdatedAt         int64   `json:"updatedAt"`
}

// ThreadSummary is the optional thread metadata on a message list item.
type ThreadSummary struct {
	ID                string  `json:"id"`
	Label             *string `json:"label,omitempty"`
	RootMessageID     *string `json:"rootMessageId,omitempty"`
	ContentProtection *string `json:"contentProtection,omitempty"`
	ReplyCount        *int    `json:"replyCount,omitempty"`
}

// ThreadParticipant is one standalone thread participant directory entry.
type ThreadParticipant struct {
	AuthSub string `json:"authSub"`
	AddedAt int64  `json:"addedAt"`
}

// DeliveryProjection is the optional per-caller delivery state on a message
// list item; it intentionally omits the recipient and message identifiers.
type DeliveryProjection struct {
	ID         string `json:"id"`
	State      string `json:"state"`
	ReadAt     *int64 `json:"readAt,omitempty"`
	ArchivedAt *int64 `json:"archivedAt,omitempty"`
	CreatedAt  int64  `json:"createdAt"`
	UpdatedAt  int64  `json:"updatedAt"`
}

// MessageListRow is one visible message plus optional caller delivery and
// thread metadata.
type MessageListRow struct {
	Message  Message
	Delivery *DeliveryProjection
	Thread   *ThreadSummary
}

const threadColumns = `id, source_app, group_id, label, root_message_id,
	created_by_auth_sub, created_at, updated_at`

func scanThread(row interface{ Scan(dest ...any) error }) (*Thread, error) {
	var (
		thread    Thread
		groupID   sql.NullString
		label     sql.NullString
		createdAt time.Time
		updatedAt time.Time
	)
	if err := row.Scan(
		&thread.ID, &thread.SourceApp, &groupID, &label, &thread.RootMessageID,
		&thread.CreatedByAuthSub, &createdAt, &updatedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	thread.CreatedAt = createdAt.Unix()
	thread.UpdatedAt = updatedAt.Unix()
	if groupID.Valid {
		value := groupID.String
		thread.GroupID = &value
	}
	if label.Valid {
		value := label.String
		thread.Label = &value
	}
	return &thread, nil
}

func loadThreadByID(ctx context.Context, q queryer, sourceApp, threadID string) (*Thread, error) {
	thread, err := scanThread(q.QueryRowContext(ctx,
		`SELECT `+threadColumns+` FROM threads WHERE id = $1 AND source_app = $2`,
		threadID, sourceApp,
	))
	if err != nil {
		return nil, err
	}
	if thread == nil {
		return nil, ErrNotFound
	}
	return thread, nil
}

func loadThreadByRoot(ctx context.Context, q queryer, sourceApp, rootMessageID string) (*Thread, error) {
	return scanThread(q.QueryRowContext(ctx,
		`SELECT `+threadColumns+` FROM threads WHERE source_app = $1 AND root_message_id = $2`,
		sourceApp, rootMessageID,
	))
}

// deriveThreadProtection derives protection in approved order: owning group,
// then root message when present, then earliest surviving thread reply. All
// surviving messages must agree; no survivors yields nil (unknown).
func deriveThreadProtection(ctx context.Context, q queryer, thread *Thread) (*string, error) {
	value := ""
	found := false
	if thread.GroupID != nil {
		err := q.QueryRowContext(ctx,
			`SELECT content_protection FROM groups WHERE id = $1`, *thread.GroupID,
		).Scan(&value)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		if err != nil {
			return nil, err
		}
		found = true
	}
	var rootProtection sql.NullString
	err := q.QueryRowContext(ctx,
		`SELECT content_protection FROM messages
		 WHERE id = $1 AND source_app = $2`, thread.RootMessageID, thread.SourceApp,
	).Scan(&rootProtection)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if !found && rootProtection.Valid {
		value = rootProtection.String
		found = true
	}
	if !found {
		var earliest sql.NullString
		err := q.QueryRowContext(ctx,
			`SELECT content_protection FROM messages
			 WHERE thread_id = $1 AND source_app = $2
			 ORDER BY seq ASC LIMIT 1`, thread.ID, thread.SourceApp,
		).Scan(&earliest)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if earliest.Valid {
			value = earliest.String
			found = true
		}
	}
	if !found {
		return nil, nil
	}
	if rootProtection.Valid && rootProtection.String != value {
		return nil, ErrInvalidState
	}
	rows, err := q.QueryContext(ctx,
		`SELECT DISTINCT content_protection FROM messages
		 WHERE thread_id = $1 AND source_app = $2`, thread.ID, thread.SourceApp)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var protection string
		if err := rows.Scan(&protection); err != nil {
			return nil, err
		}
		if protection != value {
			return nil, ErrInvalidState
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return &value, nil
}

func threadReplyCount(ctx context.Context, q queryer, threadID string) (int, error) {
	var count int
	err := q.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM messages WHERE thread_id = $1`, threadID).Scan(&count)
	return count, err
}

func threadSummaryFor(ctx context.Context, q queryer, thread *Thread) (*ThreadSummary, error) {
	protection, err := deriveThreadProtection(ctx, q, thread)
	if err != nil {
		return nil, err
	}
	count, err := threadReplyCount(ctx, q, thread.ID)
	if err != nil {
		return nil, err
	}
	rootID := thread.RootMessageID
	return &ThreadSummary{
		ID:                thread.ID,
		Label:             cloneStringPtr(thread.Label),
		RootMessageID:     &rootID,
		ContentProtection: protection,
		ReplyCount:        &count,
	}, nil
}

func threadSummaryForID(ctx context.Context, q queryer, sourceApp, threadID string) (*ThreadSummary, error) {
	thread, err := loadThreadByID(ctx, q, sourceApp, threadID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return threadSummaryFor(ctx, q, thread)
}

func threadSummaryForRoot(ctx context.Context, q queryer, sourceApp, rootMessageID string) (*ThreadSummary, error) {
	thread, err := loadThreadByRoot(ctx, q, sourceApp, rootMessageID)
	if err != nil {
		return nil, err
	}
	if thread == nil {
		return nil, nil
	}
	return threadSummaryFor(ctx, q, thread)
}

func threadHasVisibleMessage(ctx context.Context, q queryer, threadID, actor string) (bool, error) {
	var exists int
	err := q.QueryRowContext(ctx,
		`SELECT EXISTS (
			SELECT 1 FROM messages m
			WHERE m.thread_id = $1 AND (
				m.sender_auth_sub = $2 OR EXISTS (
					SELECT 1 FROM deliveries d
					WHERE d.message_id = m.id AND d.recipient_auth_sub = $3 AND d.deleted_at IS NULL
				)
			)
		)`, threadID, actor, actor,
	).Scan(&exists)
	return exists == 1, err
}

func threadBaseAccess(ctx context.Context, q queryer, thread *Thread, actor string) (bool, error) {
	if thread.GroupID != nil {
		return groupActiveMember(ctx, q, *thread.GroupID, actor)
	}
	var participant int
	if err := q.QueryRowContext(ctx,
		`SELECT EXISTS (
			SELECT 1 FROM thread_members WHERE thread_id = $1 AND auth_sub = $2
		)`, thread.ID, actor,
	).Scan(&participant); err != nil {
		return false, err
	}
	if participant == 1 {
		return true, nil
	}
	return threadHasVisibleMessage(ctx, q, thread.ID, actor)
}

func groupContentAccess(ctx context.Context, q queryer, groupID, actor string) (bool, error) {
	return groupActiveMember(ctx, q, groupID, actor)
}

// GetThread returns thread metadata under the read access matrix.
func (s *Store) GetThread(ctx context.Context, sourceApp, threadID, actor, scope string) (*Thread, error) {
	thread, err := loadThreadByID(ctx, s.db, sourceApp, threadID)
	if err != nil {
		return nil, err
	}
	if scope != GroupScopeAll {
		allowed, err := threadBaseAccess(ctx, s.db, thread, actor)
		if err != nil {
			return nil, err
		}
		if !allowed {
			return nil, ErrNotFound
		}
	}
	protection, err := deriveThreadProtection(ctx, s.db, thread)
	if err != nil {
		return nil, err
	}
	thread.ContentProtection = protection
	return thread, nil
}

// IsThreadParticipant reports whether authSub is in a standalone thread's
// participant set. Group-bound threads have no participant rows.
func (s *Store) IsThreadParticipant(ctx context.Context, threadID, authSub string) (bool, error) {
	var exists int
	err := s.db.QueryRowContext(ctx,
		`SELECT EXISTS (
			SELECT 1 FROM thread_members WHERE thread_id = $1 AND auth_sub = $2
		)`, threadID, authSub,
	).Scan(&exists)
	return exists == 1, err
}

func deliveryProjectionFor(ctx context.Context, q queryer, messageID, actor string) (*DeliveryProjection, error) {
	var (
		item       DeliveryProjection
		readAt     sql.NullTime
		archivedAt sql.NullTime
		createdAt  time.Time
		updatedAt  time.Time
	)
	err := q.QueryRowContext(ctx,
		`SELECT id, state, read_at, archived_at, created_at, updated_at
		 FROM deliveries
		 WHERE message_id = $1 AND recipient_auth_sub = $2 AND deleted_at IS NULL`,
		messageID, actor,
	).Scan(&item.ID, &item.State, &readAt, &archivedAt, &createdAt, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	item.CreatedAt = createdAt.Unix()
	item.UpdatedAt = updatedAt.Unix()
	item.ReadAt = nullableTimeUnix(readAt)
	item.ArchivedAt = nullableTimeUnix(archivedAt)
	return &item, nil
}

func prefixedMessageColumns(alias string) string {
	columns := strings.Split(messageColumns, ",")
	for i, column := range columns {
		columns[i] = alias + "." + strings.TrimSpace(column)
	}
	return strings.Join(columns, ", ")
}

func scanPrefixedMessage(row interface{ Scan(dest ...any) error }) (*Message, error) {
	return scanMessage(row)
}

func listItemThread(ctx context.Context, q queryer, sourceApp string, message *Message) (*ThreadSummary, error) {
	if message.ThreadID != nil {
		return threadSummaryForID(ctx, q, sourceApp, *message.ThreadID)
	}
	if message.GroupID != nil {
		return threadSummaryForRoot(ctx, q, sourceApp, message.ID)
	}
	return nil, nil
}

// ListGroupMessages returns group messages newest-first by seq.
func (s *Store) ListGroupMessages(ctx context.Context, sourceApp, groupID, actor, scope string,
	includeContent bool, limit int, cursor *SeqCursor) ([]MessageListRow, *SeqCursor, error) {
	group, err := loadGroupByID(ctx, s.db, sourceApp, groupID)
	if err != nil {
		return nil, nil, err
	}
	_ = group
	if scope != GroupScopeAll {
		allowed, err := groupContentAccess(ctx, s.db, groupID, actor)
		if err != nil {
			return nil, nil, err
		}
		if !allowed {
			return nil, nil, ErrNotFound
		}
	}
	clauses := []string{"m.source_app = $1", "m.group_id = $2"}
	args := []any{sourceApp, groupID}
	if scope != GroupScopeAll {
		ph := len(args) + 1
		clauses = append(clauses, fmt.Sprintf(`(m.sender_auth_sub = $%d OR EXISTS (
			SELECT 1 FROM deliveries d
			WHERE d.message_id = m.id AND d.recipient_auth_sub = $%d AND d.deleted_at IS NULL
		))`, ph, ph+1))
		args = append(args, actor, actor)
	}
	if cursor != nil {
		if cursor.Seq <= 0 {
			return nil, nil, ErrInvalidCursor
		}
		ph := len(args) + 1
		clauses = append(clauses, fmt.Sprintf("m.seq < $%d", ph))
		args = append(args, cursor.Seq)
	}
	limitIdx := len(args) + 1
	args = append(args, limit+1)
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+prefixedMessageColumns("m")+` FROM messages m
		 WHERE `+strings.Join(clauses, " AND ")+`
		 ORDER BY m.seq DESC LIMIT $`+itoa(limitIdx),
		args...,
	)
	if err != nil {
		return nil, nil, err
	}
	messages := []Message{}
	for rows.Next() {
		message, err := scanPrefixedMessage(rows)
		if err != nil {
			_ = rows.Close()
			return nil, nil, err
		}
		messages = append(messages, *message)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, nil, err
	}
	_ = rows.Close()
	var next *SeqCursor
	if len(messages) > limit {
		messages = messages[:limit]
		last := messages[len(messages)-1]
		next = &SeqCursor{Seq: last.Seq}
	}
	items := make([]MessageListRow, 0, len(messages))
	for i := range messages {
		message := messages[i]
		message.ContentEnvelope = ""
		if includeContent {
			full, err := s.GetMessage(ctx, message.ID)
			if err != nil {
				return nil, nil, err
			}
			if full != nil {
				message = *full
			}
		}
		delivery, err := deliveryProjectionFor(ctx, s.db, message.ID, actor)
		if err != nil {
			return nil, nil, err
		}
		summary, err := listItemThread(ctx, s.db, sourceApp, &message)
		if err != nil {
			return nil, nil, err
		}
		items = append(items, MessageListRow{Message: message, Delivery: delivery, Thread: summary})
	}
	return items, next, nil
}

// ListThreadMessages returns thread replies oldest-first by seq.
func (s *Store) ListThreadMessages(ctx context.Context, sourceApp, threadID, actor, scope string,
	includeContent bool, limit int, cursor *SeqCursor) ([]MessageListRow, *SeqCursor, error) {
	thread, err := loadThreadByID(ctx, s.db, sourceApp, threadID)
	if err != nil {
		return nil, nil, err
	}
	if scope != GroupScopeAll {
		allowed, err := threadBaseAccess(ctx, s.db, thread, actor)
		if err != nil {
			return nil, nil, err
		}
		if !allowed {
			return nil, nil, ErrNotFound
		}
	}
	clauses := []string{"m.source_app = $1", "m.thread_id = $2"}
	args := []any{sourceApp, threadID}
	if scope != GroupScopeAll {
		ph := len(args) + 1
		clauses = append(clauses, fmt.Sprintf(`(m.sender_auth_sub = $%d OR EXISTS (
			SELECT 1 FROM deliveries d
			WHERE d.message_id = m.id AND d.recipient_auth_sub = $%d AND d.deleted_at IS NULL
		))`, ph, ph+1))
		args = append(args, actor, actor)
	}
	if cursor != nil {
		if cursor.Seq <= 0 {
			return nil, nil, ErrInvalidCursor
		}
		ph := len(args) + 1
		clauses = append(clauses, fmt.Sprintf("m.seq > $%d", ph))
		args = append(args, cursor.Seq)
	}
	limitIdx := len(args) + 1
	args = append(args, limit+1)
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+prefixedMessageColumns("m")+` FROM messages m
		 WHERE `+strings.Join(clauses, " AND ")+`
		 ORDER BY m.seq ASC LIMIT $`+itoa(limitIdx),
		args...,
	)
	if err != nil {
		return nil, nil, err
	}
	messages := []Message{}
	for rows.Next() {
		message, err := scanPrefixedMessage(rows)
		if err != nil {
			_ = rows.Close()
			return nil, nil, err
		}
		messages = append(messages, *message)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, nil, err
	}
	_ = rows.Close()
	var next *SeqCursor
	if len(messages) > limit {
		messages = messages[:limit]
		last := messages[len(messages)-1]
		next = &SeqCursor{Seq: last.Seq}
	}
	summary, err := threadSummaryFor(ctx, s.db, thread)
	if err != nil {
		return nil, nil, err
	}
	items := make([]MessageListRow, 0, len(messages))
	for i := range messages {
		message := messages[i]
		message.ContentEnvelope = ""
		if includeContent {
			full, err := s.GetMessage(ctx, message.ID)
			if err != nil {
				return nil, nil, err
			}
			if full != nil {
				message = *full
			}
		}
		delivery, err := deliveryProjectionFor(ctx, s.db, message.ID, actor)
		if err != nil {
			return nil, nil, err
		}
		items = append(items, MessageListRow{Message: message, Delivery: delivery, Thread: summary})
	}
	return items, next, nil
}

// ListThreadParticipants returns standalone thread participants under the access matrix.
func (s *Store) ListThreadParticipants(ctx context.Context, sourceApp, threadID, actor, scope string, limit int, cursorAuthSub *string) ([]ThreadParticipant, *string, error) {
	thread, err := loadThreadByID(ctx, s.db, sourceApp, threadID)
	if err != nil {
		return nil, nil, err
	}
	if scope != GroupScopeAll {
		allowed, err := threadBaseAccess(ctx, s.db, thread, actor)
		if err != nil {
			return nil, nil, err
		}
		if !allowed {
			return nil, nil, ErrNotFound
		}
	}
	if thread.GroupID != nil {
		return nil, nil, ErrInvalidRequest
	}
	clauses := []string{"thread_id = $1"}
	args := []any{threadID}
	if cursorAuthSub != nil {
		clauses = append(clauses, "auth_sub > $2")
		args = append(args, *cursorAuthSub)
	}
	limitIdx := len(args) + 1
	args = append(args, limit+1)
	rows, err := s.db.QueryContext(ctx,
		`SELECT auth_sub, added_at FROM thread_members
		 WHERE `+strings.Join(clauses, " AND ")+`
		 ORDER BY auth_sub ASC LIMIT $`+itoa(limitIdx),
		args...,
	)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rows.Close() }()
	items := []ThreadParticipant{}
	for rows.Next() {
		var (
			item    ThreadParticipant
			addedAt time.Time
		)
		if err := rows.Scan(&item.AuthSub, &addedAt); err != nil {
			return nil, nil, err
		}
		item.AddedAt = addedAt.Unix()
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	var next *string
	if len(items) > limit {
		items = items[:limit]
		value := items[len(items)-1].AuthSub
		next = &value
	}
	return items, next, nil
}
