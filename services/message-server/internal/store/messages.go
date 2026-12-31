package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	SenderKindUser    = "user"
	SenderKindService = "service"

	DeliveryStateUnread   = "unread"
	DeliveryStateRead     = "read"
	DeliveryStateArchived = "archived"

	EmailPurposeVerification = "verification"
	EmailPurposeNotification = "notification"

	EmailStatePending = "pending"
	EmailStateSending = "sending"
	EmailStateSent    = "sent"
	EmailStateFailed  = "failed"
	EmailStateSkipped = "skipped"
)

// Message is an immutable message with one opaque content envelope. Seq is
// internal monotonic ordering, sender display is internal notification
// context, request hash is internal, and ContentEnvelope is omitted from
// metadata-only projections.
type Message struct {
	Seq               int64   `json:"-"`
	ID                string  `json:"id"`
	SourceApp         string  `json:"sourceApp"`
	SenderPrincipal   string  `json:"senderPrincipal"`
	SenderAuthSub     *string `json:"senderAuthSub,omitempty"`
	SenderKind        string  `json:"senderKind"`
	SenderDisplayName *string `json:"-"`
	ContentProtection string  `json:"contentProtection"`
	ContentEnvelope   string  `json:"contentEnvelope,omitempty"`
	NotificationPath  *string `json:"notificationPath,omitempty"`
	RequestHash       string  `json:"-"`
	IdempotencyKey    string  `json:"idempotencyKey"`
	CreatedAt         int64   `json:"createdAt"`
	GroupID           *string `json:"groupId,omitempty"`
	ThreadID          *string `json:"threadId,omitempty"`
	ReplyToMessageID  *string `json:"replyToMessageId,omitempty"`
	RecipientLimit    int     `json:"-"`
}

type Delivery struct {
	Seq              int64  `json:"-"`
	ID               string `json:"id"`
	MessageID        string `json:"messageId"`
	RecipientAuthSub string `json:"recipientAuthSub"`
	State            string `json:"state"`
	ReadAt           *int64 `json:"readAt,omitempty"`
	ArchivedAt       *int64 `json:"archivedAt,omitempty"`
	DeletedAt        *int64 `json:"deletedAt,omitempty"`
	CreatedAt        int64  `json:"createdAt"`
	UpdatedAt        int64  `json:"updatedAt"`
}

type EmailJob struct {
	ID              string  `json:"id"`
	Purpose         string  `json:"purpose"`
	AuthSub         string  `json:"authSub"`
	DeliveryID      *string `json:"deliveryId,omitempty"`
	ToAddress       *string `json:"-"`
	VerificationURL *string `json:"-"`
	State           string  `json:"state"`
	SkipReason      *string `json:"skipReason,omitempty"`
	Attempts        int     `json:"attempts"`
	NextAttemptAt   *int64  `json:"nextAttemptAt,omitempty"`
	LeasedUntil     *int64  `json:"leasedUntil,omitempty"`
	SentAt          *int64  `json:"sentAt,omitempty"`
	ClaimToken      *string `json:"-"`
	LastError       *string `json:"lastError,omitempty"`
	CreatedAt       int64   `json:"createdAt"`
	UpdatedAt       int64   `json:"updatedAt"`
}

type EmailAddress struct {
	AuthSub               string  `json:"authSub"`
	Address               string  `json:"address"`
	VerifiedAt            *int64  `json:"verifiedAt,omitempty"`
	VerificationHash      *string `json:"-"`
	VerificationExpiresAt *int64  `json:"verificationExpiresAt,omitempty"`
	LastVerificationAt    *int64  `json:"lastVerificationAt,omitempty"`
	CreatedAt             int64   `json:"createdAt"`
	UpdatedAt             int64   `json:"updatedAt"`
}

type Cursor struct {
	CreatedAt int64
	ID        string
}

type SeqCursor struct {
	Seq int64
}

// SendInput is one validated service-token point-to-point plaintext send.
type SendInput struct {
	ID                string
	SourceApp         string
	SenderPrincipal   string
	SenderKind        string
	SenderAuthSub     *string
	SenderDisplayName *string
	ContentProtection string
	ContentEnvelope   string
	NotificationPath  *string
	RequestHash       string
	IdempotencyKey    string
	Recipients        []string
	EmailEnabled      bool
	Now               int64
}

type SendResult struct {
	Message    *Message
	Deliveries []Delivery
	Replay     bool
}

type InboxRow struct {
	Delivery Delivery
	Message  Message
}

type queryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

const messageColumns = `seq, id, source_app, sender_principal, sender_auth_sub,
	sender_kind, sender_display_name, content_protection, content_envelope,
	notification_path, request_hash, idempotency_key, created_at, group_id,
	thread_id, reply_to_message_id, recipient_limit`

func scanMessage(row interface{ Scan(dest ...any) error }) (*Message, error) {
	var (
		message      Message
		senderSub    sql.NullString
		displayName  sql.NullString
		notification sql.NullString
		groupID      sql.NullString
		threadID     sql.NullString
		replyTo      sql.NullString
		createdAt    time.Time
	)
	if err := row.Scan(
		&message.Seq, &message.ID, &message.SourceApp, &message.SenderPrincipal, &senderSub,
		&message.SenderKind, &displayName, &message.ContentProtection,
		&message.ContentEnvelope, &notification, &message.RequestHash,
		&message.IdempotencyKey, &createdAt, &groupID, &threadID, &replyTo,
		&message.RecipientLimit,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	message.CreatedAt = createdAt.Unix()
	if senderSub.Valid {
		value := senderSub.String
		message.SenderAuthSub = &value
	}
	if displayName.Valid {
		value := displayName.String
		message.SenderDisplayName = &value
	}
	if notification.Valid {
		value := notification.String
		message.NotificationPath = &value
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
	return &message, nil
}

const deliveryColumns = `seq, id, message_id, recipient_auth_sub, state, read_at,
	archived_at, deleted_at, created_at, updated_at`

func scanDelivery(row interface{ Scan(dest ...any) error }) (*Delivery, error) {
	var (
		delivery   Delivery
		readAt     sql.NullTime
		archivedAt sql.NullTime
		deletedAt  sql.NullTime
		createdAt  time.Time
		updatedAt  time.Time
	)
	if err := row.Scan(
		&delivery.Seq, &delivery.ID, &delivery.MessageID, &delivery.RecipientAuthSub,
		&delivery.State, &readAt, &archivedAt, &deletedAt,
		&createdAt, &updatedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	delivery.ReadAt = nullableTimeUnix(readAt)
	delivery.ArchivedAt = nullableTimeUnix(archivedAt)
	delivery.DeletedAt = nullableTimeUnix(deletedAt)
	delivery.CreatedAt = createdAt.Unix()
	delivery.UpdatedAt = updatedAt.Unix()
	return &delivery, nil
}

func insertDelivery(ctx context.Context, tx *sql.Tx, delivery Delivery) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO deliveries
		 (id, message_id, recipient_auth_sub, state, read_at, archived_at, deleted_at, created_at, updated_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		delivery.ID, delivery.MessageID, delivery.RecipientAuthSub, delivery.State,
		nullableUnixTimestamp(delivery.ReadAt), nullableUnixTimestamp(delivery.ArchivedAt),
		nullableUnixTimestamp(delivery.DeletedAt), unixTimestamp(delivery.CreatedAt),
		unixTimestamp(delivery.UpdatedAt),
	)
	return err
}

func nullString(value *string) any {
	if value == nil {
		return nil
	}
	return *value
}

func (s *Store) existingSendResult(ctx context.Context, q queryer, sourceApp, principal, key, hash string, now int64) (*SendResult, error) {
	message, err := scanMessage(q.QueryRowContext(ctx,
		`SELECT `+messageColumns+` FROM messages
		 WHERE source_app = $1 AND sender_principal = $2 AND idempotency_key = $3`,
		sourceApp, principal, key,
	))
	if err != nil {
		return nil, err
	}
	if message != nil {
		if message.RequestHash != hash {
			return nil, ErrIdempotencyConflict
		}
		deliveries, err := queryDeliveries(ctx, q,
			`SELECT `+deliveryColumns+` FROM deliveries WHERE message_id = $1 ORDER BY seq ASC`,
			message.ID,
		)
		if err != nil {
			return nil, err
		}
		return &SendResult{Message: message, Deliveries: deliveries, Replay: true}, nil
	}
	var tombstoneHash string
	err = q.QueryRowContext(ctx,
		`SELECT request_hash FROM idempotency_tombstones
		 WHERE source_app = $1 AND sender_principal = $2 AND idempotency_key = $3
		   AND expires_at > $4`,
		sourceApp, principal, key, unixTimestamp(now),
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

// SendMessage creates a service-token group-less sync plaintext message with
// explicit envelope and deliveries. It also records a completed explicit
// audience/fanout row so admin read-only failed-fanout discovery can see the
// service message without exposing a new archive route.
func (s *Store) SendMessage(ctx context.Context, input SendInput) (*SendResult, error) {
	if input.ContentProtection != ContentProtectionPlaintext {
		return nil, ErrContentProtectionUnsupported
	}
	if err := ValidateContentEnvelope(input.ContentEnvelope); err != nil {
		return nil, err
	}
	if input.NotificationPath != nil {
		if err := ValidateNotificationPath(*input.NotificationPath); err != nil {
			return nil, err
		}
	}
	if input.SenderKind != SenderKindService || input.SenderAuthSub != nil || input.SenderDisplayName != nil {
		return nil, ErrInvalidRequest
	}
	if len(input.Recipients) < 1 {
		return nil, ErrInvalidRequest
	}
	seen := map[string]bool{}
	for _, recipient := range input.Recipients {
		if !visibleOpaque(recipient) || seen[recipient] {
			return nil, ErrInvalidRequest
		}
		seen[recipient] = true
	}
	if input.ID == "" {
		input.ID = NewID()
	}
	if input.Now == 0 {
		input.Now = nowUnix()
	}
	existing, err := s.existingSendResult(ctx, s.db, input.SourceApp, input.SenderPrincipal, input.IdempotencyKey, input.RequestHash, input.Now)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		return existing, nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	existing, err = s.existingSendResult(ctx, tx, input.SourceApp, input.SenderPrincipal, input.IdempotencyKey, input.RequestHash, input.Now)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return existing, nil
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO messages
		 (id, source_app, sender_principal, sender_auth_sub, sender_kind,
		  sender_display_name, content_protection, content_envelope,
		  notification_path, request_hash, idempotency_key, created_at,
		  recipient_limit)
		 VALUES ($1, $2, $3, NULL, $4, NULL, $5, $6, $7, $8, $9, $10, $11)`,
		input.ID, input.SourceApp, input.SenderPrincipal,
		SenderKindService, input.ContentProtection, input.ContentEnvelope,
		nullString(input.NotificationPath), input.RequestHash,
		input.IdempotencyKey, unixTimestamp(input.Now), len(input.Recipients),
	)
	if err != nil {
		if IsUniqueViolation(err) {
			_ = tx.Rollback()
			existing, readErr := s.existingSendResult(ctx, s.db, input.SourceApp, input.SenderPrincipal, input.IdempotencyKey, input.RequestHash, input.Now)
			if readErr != nil {
				return nil, readErr
			}
			if existing != nil {
				return existing, nil
			}
			return nil, err
		}
		return nil, err
	}
	audienceID := NewID()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO audiences
		 (id, source_app, client_key, kind, group_id, membership_version,
		  state, target_count, created_by_auth_sub, created_at,
		  sealed_at, sent_at, updated_at)
		 VALUES ($1, $2, NULL, 'explicit', NULL, NULL, 'sent', $3, $4, $5, $6, $7, $8)`,
		audienceID, input.SourceApp, len(input.Recipients),
		"service:api", unixTimestamp(input.Now), unixTimestamp(input.Now),
		unixTimestamp(input.Now), unixTimestamp(input.Now),
	); err != nil {
		return nil, err
	}
	for _, recipient := range input.Recipients {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO audience_entries (audience_id, auth_sub, added_at)
			 VALUES ($1, $2, $3)`, audienceID, recipient, unixTimestamp(input.Now),
		); err != nil {
			return nil, err
		}
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO fanout_jobs
		 (message_id, audience_id, cursor_auth_sub, delivered_count,
		  state, attempts, next_attempt_at, leased_until, claim_token,
		  last_error, created_at, updated_at, failed_at, completed_at)
		 VALUES ($1, $2, NULL, $3, 'complete', 0, NULL, NULL, NULL, NULL, $4, $5, NULL, $6)`,
		input.ID, audienceID, len(input.Recipients), unixTimestamp(input.Now),
		unixTimestamp(input.Now), unixTimestamp(input.Now), unixTimestamp(input.Now),
	); err != nil {
		return nil, err
	}
	message := &Message{ID: input.ID, SenderAuthSub: nil, ContentProtection: input.ContentProtection}
	for _, recipient := range input.Recipients {
		deliveryID := NewID()
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO deliveries
			 (id, message_id, recipient_auth_sub, state, read_at, archived_at,
			  deleted_at, created_at, updated_at)
			 VALUES ($1, $2, $3, 'unread', NULL, NULL, NULL, $4, $5)`,
			deliveryID, input.ID, recipient, unixTimestamp(input.Now), unixTimestamp(input.Now),
		); err != nil {
			return nil, err
		}
		if err := prepareNotificationJob(ctx, tx, message, deliveryID, recipient, input.Now, input.EmailEnabled); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	stored, err := s.GetMessage(ctx, input.ID)
	if err != nil {
		return nil, err
	}
	deliveries, err := s.GetDeliveriesForMessage(ctx, input.ID)
	if err != nil {
		return nil, err
	}
	return &SendResult{Message: stored, Deliveries: deliveries}, nil
}

func queryDeliveries(ctx context.Context, q queryer, query string, args ...any) ([]Delivery, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	deliveries := []Delivery{}
	for rows.Next() {
		delivery, err := scanDelivery(rows)
		if err != nil {
			return nil, err
		}
		deliveries = append(deliveries, *delivery)
	}
	return deliveries, rows.Err()
}

func (s *Store) GetMessage(ctx context.Context, id string) (*Message, error) {
	return scanMessage(s.db.QueryRowContext(ctx,
		`SELECT `+messageColumns+` FROM messages WHERE id = $1`, id))
}

func (s *Store) GetDeliveriesForMessage(ctx context.Context, messageID string) ([]Delivery, error) {
	return queryDeliveries(ctx, s.db,
		`SELECT `+deliveryColumns+` FROM deliveries WHERE message_id = $1 ORDER BY seq ASC`,
		messageID,
	)
}

const inboxSelect = `SELECT
	d.seq, d.id, d.message_id, d.recipient_auth_sub, d.state, d.read_at, d.archived_at,
	d.deleted_at, d.created_at, d.updated_at,
	m.seq, m.id, m.source_app, m.sender_principal, m.sender_auth_sub, m.sender_kind,
	m.sender_display_name, m.content_protection, m.content_envelope, m.notification_path,
	m.request_hash, m.idempotency_key, m.created_at, m.group_id, m.thread_id,
	m.reply_to_message_id, m.recipient_limit
	FROM deliveries d JOIN messages m ON m.id = d.message_id`

func scanInboxRow(row interface{ Scan(dest ...any) error }) (*InboxRow, error) {
	var (
		delivery        Delivery
		readAt          sql.NullTime
		archivedAt      sql.NullTime
		deletedAt       sql.NullTime
		deliveryCreated time.Time
		deliveryUpdated time.Time
		message         Message
		senderSub       sql.NullString
		displayName     sql.NullString
		notification    sql.NullString
		groupID         sql.NullString
		threadID        sql.NullString
		replyTo         sql.NullString
		messageCreated  time.Time
	)
	if err := row.Scan(
		&delivery.Seq, &delivery.ID, &delivery.MessageID, &delivery.RecipientAuthSub, &delivery.State,
		&readAt, &archivedAt, &deletedAt, &deliveryCreated, &deliveryUpdated,
		&message.Seq, &message.ID, &message.SourceApp, &message.SenderPrincipal, &senderSub,
		&message.SenderKind, &displayName, &message.ContentProtection,
		&message.ContentEnvelope, &notification, &message.RequestHash,
		&message.IdempotencyKey, &messageCreated, &groupID, &threadID, &replyTo,
		&message.RecipientLimit,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	delivery.ReadAt = nullableTimeUnix(readAt)
	delivery.ArchivedAt = nullableTimeUnix(archivedAt)
	delivery.DeletedAt = nullableTimeUnix(deletedAt)
	delivery.CreatedAt = deliveryCreated.Unix()
	delivery.UpdatedAt = deliveryUpdated.Unix()
	message.CreatedAt = messageCreated.Unix()
	if senderSub.Valid {
		value := senderSub.String
		message.SenderAuthSub = &value
	}
	if displayName.Valid {
		value := displayName.String
		message.SenderDisplayName = &value
	}
	if notification.Valid {
		value := notification.String
		message.NotificationPath = &value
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
	return &InboxRow{Delivery: delivery, Message: message}, nil
}

func (s *Store) ListInbox(ctx context.Context, recipientAuthSub, stateFilter string, limit int, cursor *SeqCursor) ([]InboxRow, *SeqCursor, error) {
	clauses := []string{"d.recipient_auth_sub = $1", "d.deleted_at IS NULL"}
	args := []any{recipientAuthSub}
	switch stateFilter {
	case "active":
		clauses = append(clauses, "d.state IN ('unread', 'read')")
	case "archived":
		clauses = append(clauses, "d.state = 'archived'")
	case "all":
	default:
		return nil, nil, ErrInvalidState
	}
	if cursor != nil {
		if cursor.Seq <= 0 {
			return nil, nil, ErrInvalidCursor
		}
		args = append(args, cursor.Seq)
		clauses = append(clauses, fmt.Sprintf("d.seq < $%d", len(args)))
	}
	args = append(args, limit+1)
	query := inboxSelect + " WHERE " + strings.Join(clauses, " AND ") +
		fmt.Sprintf(" ORDER BY d.seq DESC LIMIT $%d", len(args))
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rows.Close() }()
	items := []InboxRow{}
	for rows.Next() {
		row, err := scanInboxRow(rows)
		if err != nil {
			return nil, nil, err
		}
		items = append(items, *row)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	var next *SeqCursor
	if len(items) > limit {
		items = items[:limit]
		last := items[len(items)-1]
		next = &SeqCursor{Seq: last.Delivery.Seq}
	}
	return items, next, nil
}

func (s *Store) GetInboxDelivery(ctx context.Context, recipientAuthSub, deliveryID string) (*InboxRow, error) {
	row, err := scanInboxRow(s.db.QueryRowContext(ctx,
		inboxSelect+` WHERE d.id = $1 AND d.recipient_auth_sub = $2 AND d.deleted_at IS NULL`,
		deliveryID, recipientAuthSub,
	))
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, nil
	}
	return row, nil
}

func (s *Store) UpdateInboxState(ctx context.Context, recipientAuthSub, deliveryID, target string, now int64) (*Delivery, error) {
	if target != DeliveryStateRead && target != DeliveryStateUnread && target != DeliveryStateArchived {
		return nil, ErrInvalidState
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	delivery, err := scanDelivery(tx.QueryRowContext(ctx,
		`SELECT `+deliveryColumns+` FROM deliveries
		 WHERE id = $1 AND recipient_auth_sub = $2 AND deleted_at IS NULL`,
		deliveryID, recipientAuthSub,
	))
	if err != nil {
		return nil, err
	}
	if delivery == nil {
		return nil, ErrNotFound
	}
	readAt, archivedAt := delivery.ReadAt, delivery.ArchivedAt
	switch target {
	case DeliveryStateRead:
		switch delivery.State {
		case DeliveryStateUnread:
			value := now
			readAt = &value
			archivedAt = nil
		case DeliveryStateArchived:
			archivedAt = nil
			if readAt == nil {
				value := now
				readAt = &value
			}
		default:
			return nil, ErrInvalidState
		}
	case DeliveryStateUnread:
		switch delivery.State {
		case DeliveryStateRead, DeliveryStateArchived:
			readAt = nil
			archivedAt = nil
		default:
			return nil, ErrInvalidState
		}
	case DeliveryStateArchived:
		switch delivery.State {
		case DeliveryStateUnread, DeliveryStateRead:
			value := now
			archivedAt = &value
		default:
			return nil, ErrInvalidState
		}
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE deliveries SET state = $1, read_at = $2, archived_at = $3, updated_at = $4
		 WHERE id = $5 AND recipient_auth_sub = $6 AND deleted_at IS NULL`,
		target, nullableUnixTimestamp(readAt), nullableUnixTimestamp(archivedAt),
		unixTimestamp(now), deliveryID, recipientAuthSub,
	); err != nil {
		return nil, err
	}
	updated, err := scanDelivery(tx.QueryRowContext(ctx,
		`SELECT `+deliveryColumns+` FROM deliveries WHERE id = $1`, deliveryID))
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return updated, nil
}

func (s *Store) SoftDeleteDelivery(ctx context.Context, recipientAuthSub, deliveryID string, now int64) error {
	result, err := s.db.ExecContext(ctx,
		`UPDATE deliveries SET deleted_at = $1, updated_at = $2
		 WHERE id = $3 AND recipient_auth_sub = $4 AND deleted_at IS NULL`,
		unixTimestamp(now), unixTimestamp(now), deliveryID, recipientAuthSub,
	)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if changed == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) ListOutbox(ctx context.Context, sourceApp, senderPrincipal string, limit int, cursor *Cursor) ([]Message, *Cursor, error) {
	clauses := []string{"source_app = $1", "sender_principal = $2"}
	args := []any{sourceApp, senderPrincipal}
	if cursor != nil {
		createdAt := unixTimestamp(cursor.CreatedAt)
		args = append(args, createdAt, createdAt, cursor.ID)
		clauses = append(clauses, fmt.Sprintf(
			"(created_at < $%d OR (created_at = $%d AND id < $%d))",
			len(args)-2, len(args)-1, len(args)))
	}
	args = append(args, limit+1)
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+messageColumns+` FROM messages WHERE `+strings.Join(clauses, " AND ")+
			fmt.Sprintf(` ORDER BY created_at DESC, id DESC LIMIT $%d`, len(args)),
		args...,
	)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rows.Close() }()
	messages := []Message{}
	for rows.Next() {
		message, err := scanMessage(rows)
		if err != nil {
			return nil, nil, err
		}
		messages = append(messages, *message)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	var next *Cursor
	if len(messages) > limit {
		messages = messages[:limit]
		last := messages[len(messages)-1]
		next = &Cursor{CreatedAt: last.CreatedAt, ID: last.ID}
	}
	return messages, next, nil
}
