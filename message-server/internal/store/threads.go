package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

// Thread is a durable standalone or group-bound thread view.
type Thread struct {
	ID               string  `json:"id"`
	SourceApp        string  `json:"-"`
	GroupID          *string `json:"groupId,omitempty"`
	Label            *string `json:"label,omitempty"`
	RootMessageID    *string `json:"rootMessageId,omitempty"`
	CreatedByAuthSub string  `json:"-"`
	CreatedAt        int64   `json:"createdAt"`
	UpdatedAt        int64   `json:"updatedAt"`
}

// ThreadSummary is the optional thread metadata on a message list item.
type ThreadSummary struct {
	ID            string  `json:"id"`
	Label         *string `json:"label,omitempty"`
	RootMessageID *string `json:"rootMessageId,omitempty"`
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

// MessageListRow is one visible message plus optional caller delivery and thread metadata.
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
		rootMsgID sql.NullString
	)
	if err := row.Scan(
		&thread.ID, &thread.SourceApp, &groupID, &label, &rootMsgID,
		&thread.CreatedByAuthSub, &thread.CreatedAt, &thread.UpdatedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	if groupID.Valid {
		value := groupID.String
		thread.GroupID = &value
	}
	if label.Valid {
		value := label.String
		thread.Label = &value
	}
	if rootMsgID.Valid {
		value := rootMsgID.String
		thread.RootMessageID = &value
	}
	return &thread, nil
}

func loadThreadByID(ctx context.Context, q queryer, sourceApp, threadID string) (*Thread, error) {
	thread, err := scanThread(q.QueryRowContext(ctx,
		`SELECT `+threadColumns+` FROM threads WHERE id = ? AND source_app = ?`,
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

func threadHasVisibleMessage(ctx context.Context, q queryer, threadID, actor string) (bool, error) {
	var exists int
	err := q.QueryRowContext(ctx,
		`SELECT EXISTS (
			SELECT 1 FROM messages m
			WHERE m.thread_id = ? AND (
				m.sender_auth_sub = ? OR EXISTS (
					SELECT 1 FROM deliveries d
					WHERE d.message_id = m.id AND d.recipient_auth_sub = ? AND d.deleted_at IS NULL
				)
			)
		)`, threadID, actor, actor,
	).Scan(&exists)
	return exists == 1, err
}

func threadBaseAccess(ctx context.Context, q queryer, thread *Thread, actor string) (bool, error) {
	if thread.GroupID != nil {
		var member int
		if err := q.QueryRowContext(ctx,
			`SELECT EXISTS (
				SELECT 1 FROM group_memberships
				WHERE group_id = ? AND auth_sub = ? AND removed_version IS NULL
			)`, *thread.GroupID, actor,
		).Scan(&member); err != nil {
			return false, err
		}
		if member == 1 {
			return true, nil
		}
		return threadHasVisibleMessage(ctx, q, thread.ID, actor)
	}
	var participant int
	if err := q.QueryRowContext(ctx,
		`SELECT EXISTS (
			SELECT 1 FROM thread_members WHERE thread_id = ? AND auth_sub = ?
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
	var access int
	err := q.QueryRowContext(ctx,
		`SELECT (
			EXISTS (
				SELECT 1 FROM group_memberships
				WHERE group_id = ? AND auth_sub = ? AND removed_version IS NULL
			) OR EXISTS (
				SELECT 1 FROM messages m
				WHERE m.group_id = ? AND (
					m.sender_auth_sub = ? OR EXISTS (
						SELECT 1 FROM deliveries d
						WHERE d.message_id = m.id AND d.recipient_auth_sub = ? AND d.deleted_at IS NULL
					)
				)
			)
		)`, groupID, actor, groupID, actor, actor,
	).Scan(&access)
	return access == 1, err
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
	return thread, nil
}

// IsThreadParticipant reports whether authSub is in a standalone thread's
// participant set. Group-bound threads have no participant rows.
func (s *Store) IsThreadParticipant(ctx context.Context, threadID, authSub string) (bool, error) {
	var exists int
	err := s.db.QueryRowContext(ctx,
		`SELECT EXISTS (
			SELECT 1 FROM thread_members WHERE thread_id = ? AND auth_sub = ?
		)`, threadID, authSub,
	).Scan(&exists)
	return exists == 1, err
}

func deliveryProjectionFor(ctx context.Context, q queryer, messageID, actor string) (*DeliveryProjection, error) {
	var (
		item       DeliveryProjection
		readAt     sql.NullInt64
		archivedAt sql.NullInt64
	)
	err := q.QueryRowContext(ctx,
		`SELECT id, state, read_at, archived_at, created_at, updated_at
		 FROM deliveries
		 WHERE message_id = ? AND recipient_auth_sub = ? AND deleted_at IS NULL`,
		messageID, actor,
	).Scan(&item.ID, &item.State, &readAt, &archivedAt, &item.CreatedAt, &item.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if readAt.Valid {
		item.ReadAt = ptrInt(readAt.Int64)
	}
	if archivedAt.Valid {
		item.ArchivedAt = ptrInt(archivedAt.Int64)
	}
	return &item, nil
}

func threadSummaryFor(ctx context.Context, q queryer, threadID string) (*ThreadSummary, error) {
	var (
		summary ThreadSummary
		label   sql.NullString
		rootID  sql.NullString
	)
	err := q.QueryRowContext(ctx,
		`SELECT id, label, root_message_id FROM threads WHERE id = ?`, threadID,
	).Scan(&summary.ID, &label, &rootID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if label.Valid {
		value := label.String
		summary.Label = &value
	}
	if rootID.Valid {
		value := rootID.String
		summary.RootMessageID = &value
	}
	return &summary, nil
}

// ListGroupMessages returns delivery-filtered group messages newest-first.
func (s *Store) ListGroupMessages(ctx context.Context, sourceApp, groupID, actor string, limit int, cursor *Cursor) ([]MessageListRow, bool, error) {
	if _, err := loadGroupByID(ctx, s.db, sourceApp, groupID); err != nil {
		return nil, false, err
	}
	allowed, err := groupContentAccess(ctx, s.db, groupID, actor)
	if err != nil {
		return nil, false, err
	}
	if !allowed {
		return nil, false, ErrNotFound
	}
	clauses := []string{
		"m.source_app = ?",
		"m.group_id = ?",
		`(m.sender_auth_sub = ? OR EXISTS (
			SELECT 1 FROM deliveries d
			WHERE d.message_id = m.id AND d.recipient_auth_sub = ? AND d.deleted_at IS NULL
		))`,
	}
	args := []any{sourceApp, groupID, actor, actor}
	if cursor != nil {
		clauses = append(clauses, "(m.created_at < ? OR (m.created_at = ? AND m.id < ?))")
		args = append(args, cursor.CreatedAt, cursor.CreatedAt, cursor.ID)
	}
	args = append(args, limit+1)
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+prefixedMessageColumns("m")+` FROM messages m
		 WHERE `+strings.Join(clauses, " AND ")+`
		 ORDER BY m.created_at DESC, m.id DESC LIMIT ?`,
		args...,
	)
	if err != nil {
		return nil, false, err
	}
	messages := []Message{}
	for rows.Next() {
		message, err := scanPrefixedMessage(rows)
		if err != nil {
			_ = rows.Close()
			return nil, false, err
		}
		messages = append(messages, *message)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, false, err
	}
	_ = rows.Close()
	hasMore := len(messages) > limit
	if hasMore {
		messages = messages[:limit]
	}
	items := make([]MessageListRow, 0, len(messages))
	for _, message := range messages {
		delivery, err := deliveryProjectionFor(ctx, s.db, message.ID, actor)
		if err != nil {
			return nil, false, err
		}
		var summary *ThreadSummary
		if message.ThreadID != nil {
			summary, err = threadSummaryFor(ctx, s.db, *message.ThreadID)
			if err != nil {
				return nil, false, err
			}
		}
		items = append(items, MessageListRow{Message: message, Delivery: delivery, Thread: summary})
	}
	return items, hasMore, nil
}

// ListThreadMessages returns delivery-filtered thread messages oldest-first.
func (s *Store) ListThreadMessages(ctx context.Context, sourceApp, threadID, actor, scope string, limit int, cursor *Cursor) ([]MessageListRow, bool, error) {
	thread, err := loadThreadByID(ctx, s.db, sourceApp, threadID)
	if err != nil {
		return nil, false, err
	}
	allowed, err := threadBaseAccess(ctx, s.db, thread, actor)
	if err != nil {
		return nil, false, err
	}
	if !allowed {
		return nil, false, ErrNotFound
	}
	clauses := []string{
		"m.source_app = ?",
		"m.thread_id = ?",
		`(m.sender_auth_sub = ? OR EXISTS (
			SELECT 1 FROM deliveries d
			WHERE d.message_id = m.id AND d.recipient_auth_sub = ? AND d.deleted_at IS NULL
		))`,
	}
	args := []any{sourceApp, threadID, actor, actor}
	if cursor != nil {
		clauses = append(clauses, "(m.created_at > ? OR (m.created_at = ? AND m.id > ?))")
		args = append(args, cursor.CreatedAt, cursor.CreatedAt, cursor.ID)
	}
	args = append(args, limit+1)
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+prefixedMessageColumns("m")+` FROM messages m
		 WHERE `+strings.Join(clauses, " AND ")+`
		 ORDER BY m.created_at ASC, m.id ASC LIMIT ?`,
		args...,
	)
	if err != nil {
		return nil, false, err
	}
	messages := []Message{}
	for rows.Next() {
		message, err := scanPrefixedMessage(rows)
		if err != nil {
			_ = rows.Close()
			return nil, false, err
		}
		messages = append(messages, *message)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, false, err
	}
	_ = rows.Close()
	hasMore := len(messages) > limit
	if hasMore {
		messages = messages[:limit]
	}
	items := make([]MessageListRow, 0, len(messages))
	for _, message := range messages {
		delivery, err := deliveryProjectionFor(ctx, s.db, message.ID, actor)
		if err != nil {
			return nil, false, err
		}
		summary, err := threadSummaryFor(ctx, s.db, thread.ID)
		if err != nil {
			return nil, false, err
		}
		items = append(items, MessageListRow{Message: message, Delivery: delivery, Thread: summary})
	}
	return items, hasMore, nil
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
	clauses := []string{"thread_id = ?"}
	args := []any{threadID}
	if cursorAuthSub != nil {
		clauses = append(clauses, "auth_sub > ?")
		args = append(args, *cursorAuthSub)
	}
	args = append(args, limit+1)
	rows, err := s.db.QueryContext(ctx,
		`SELECT auth_sub, added_at FROM thread_members
		 WHERE `+strings.Join(clauses, " AND ")+`
		 ORDER BY auth_sub ASC LIMIT ?`,
		args...,
	)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rows.Close() }()
	items := []ThreadParticipant{}
	for rows.Next() {
		var item ThreadParticipant
		if err := rows.Scan(&item.AuthSub, &item.AddedAt); err != nil {
			return nil, nil, err
		}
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

func prefixedMessageColumns(alias string) string {
	columns := strings.Split(messageColumns, ",")
	for i, column := range columns {
		columns[i] = alias + "." + strings.TrimSpace(column)
	}
	return strings.Join(columns, ", ")
}

func scanPrefixedMessage(row interface{ Scan(dest ...any) error }) (*Message, error) {
	var (
		message       Message
		senderSub     sql.NullString
		data          sql.NullString
		actionURL     sql.NullString
		sourceRef     sql.NullString
		groupID       sql.NullString
		threadID      sql.NullString
		replyTo       sql.NullString
		forwardToMail int
	)
	if err := row.Scan(
		&message.ID, &message.SourceApp, &message.SenderPrincipal, &senderSub,
		&message.SenderKind, &message.Kind, &message.Subject, &message.Body,
		&data, &actionURL, &sourceRef, &message.RequestHash,
		&message.IdempotencyKey, &message.CreatedAt, &groupID, &threadID, &replyTo,
		&forwardToMail, &message.RecipientLimit,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	if senderSub.Valid {
		value := senderSub.String
		message.SenderAuthSub = &value
	}
	if data.Valid {
		message.Data = []byte(data.String)
	}
	if actionURL.Valid {
		value := actionURL.String
		message.ActionURL = &value
	}
	if sourceRef.Valid {
		value := sourceRef.String
		message.SourceRef = &value
	}
	if groupID.Valid {
		value := groupID.String
		message.GroupID = &value
	}
	if threadID.Valid {
		value := threadID.String
		message.ThreadID = &value
	}
	if replyTo.Valid {
		value := replyTo.String
		message.ReplyToMessageID = &value
	}
	message.ForwardToEmail = forwardToMail == 1
	return &message, nil
}
