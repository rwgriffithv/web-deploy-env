package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

const (
	SenderKindUser    = "user"
	SenderKindService = "service"

	DeliveryStateUnread   = "unread"
	DeliveryStateRead     = "read"
	DeliveryStateArchived = "archived"

	EmailPurposeVerification = "verification"
	EmailPurposeForward      = "forward"

	EmailStatePending = "pending"
	EmailStateSending = "sending"
	EmailStateSent    = "sent"
	EmailStateFailed  = "failed"
	EmailStateSkipped = "skipped"
)

// Message is immutable message content, one row per send.
type Message struct {
	ID               string          `json:"id"`
	SourceApp        string          `json:"sourceApp"`
	SenderPrincipal  string          `json:"senderPrincipal"`
	SenderAuthSub    *string         `json:"senderAuthSub,omitempty"`
	SenderKind       string          `json:"senderKind"`
	Kind             string          `json:"kind"`
	Subject          string          `json:"subject"`
	Body             string          `json:"body"`
	Data             json.RawMessage `json:"data,omitempty"`
	ActionURL        *string         `json:"actionUrl,omitempty"`
	SourceRef        *string         `json:"sourceRef,omitempty"`
	RequestHash      string          `json:"-"`
	IdempotencyKey   string          `json:"idempotencyKey"`
	CreatedAt        int64           `json:"createdAt"`
	GroupID          *string         `json:"groupId,omitempty"`
	ThreadID         *string         `json:"threadId,omitempty"`
	ReplyToMessageID *string         `json:"replyToMessageId,omitempty"`
	ForwardToEmail   bool            `json:"-"`
	RecipientLimit   int             `json:"-"`
}

// Delivery is the per-recipient inbox state.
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

// EmailJob is one durable verification or forwarding email job. The address,
// verification URL, and claim token are internal-only and never serialized.
type EmailJob struct {
	ID              string  `json:"id"`
	Purpose         string  `json:"purpose"`
	AuthSub         string  `json:"authSub"`
	DeliveryID      *string `json:"deliveryId,omitempty"`
	ToAddress       string  `json:"-"`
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

// EmailAddress is one subject's forwarding address. The verification hash is
// internal-only.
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

// Cursor is the keyset position for created-at list pagination.
type Cursor struct {
	CreatedAt int64
	ID        string
}

// SeqCursor is the delivery sequence keyset position for inbox pagination.
type SeqCursor struct {
	Seq int64
}

// SendInput is one validated send request ready for the transactional store.
type SendInput struct {
	ID              string
	SourceApp       string
	SenderPrincipal string
	SenderKind      string
	SenderAuthSub   *string
	Kind            string
	Subject         string
	Body            string
	Data            []byte
	ActionURL       *string
	SourceRef       *string
	RequestHash     string
	IdempotencyKey  string
	Recipients      []string
	ForwardToEmail  bool
	EmailEnabled    bool
	Now             int64
}

type SendResult struct {
	Message    *Message
	Deliveries []Delivery
	EmailJobs  []EmailJob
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

const messageColumns = `id, source_app, sender_principal, sender_auth_sub,
	sender_kind, kind, subject, body, data, action_url, source_ref, request_hash,
	idempotency_key, created_at, group_id, thread_id, reply_to_message_id,
	forward_to_email, recipient_limit`

func scanMessage(row interface{ Scan(dest ...any) error }) (*Message, error) {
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
		message.Data = json.RawMessage(data.String)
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

const deliveryColumns = `seq, id, message_id, recipient_auth_sub, state, read_at,
	archived_at, deleted_at, created_at, updated_at`

func scanDelivery(row interface{ Scan(dest ...any) error }) (*Delivery, error) {
	var (
		delivery   Delivery
		readAt     sql.NullInt64
		archivedAt sql.NullInt64
		deletedAt  sql.NullInt64
	)
	if err := row.Scan(
		&delivery.Seq, &delivery.ID, &delivery.MessageID, &delivery.RecipientAuthSub,
		&delivery.State, &readAt, &archivedAt, &deletedAt,
		&delivery.CreatedAt, &delivery.UpdatedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	if readAt.Valid {
		value := readAt.Int64
		delivery.ReadAt = &value
	}
	if archivedAt.Valid {
		value := archivedAt.Int64
		delivery.ArchivedAt = &value
	}
	if deletedAt.Valid {
		value := deletedAt.Int64
		delivery.DeletedAt = &value
	}
	return &delivery, nil
}

func insertDelivery(ctx context.Context, tx *sql.Tx, delivery Delivery) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO deliveries
		 (id, message_id, recipient_auth_sub, state, read_at, archived_at, deleted_at, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		delivery.ID, delivery.MessageID, delivery.RecipientAuthSub, delivery.State,
		nullInt(delivery.ReadAt), nullInt(delivery.ArchivedAt), nullInt(delivery.DeletedAt),
		delivery.CreatedAt, delivery.UpdatedAt,
	)
	return err
}

func nullInt(value *int64) any {
	if value == nil {
		return nil
	}
	return *value
}

func nullString(value *string) any {
	if value == nil {
		return nil
	}
	return *value
}

func ptrInt(value int64) *int64 { return &value }

func boolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

func (s *Store) existingSendResult(ctx context.Context, q queryer, sourceApp, principal, key, hash string, now int64) (*SendResult, error) {
	message, err := scanMessage(q.QueryRowContext(ctx,
		`SELECT `+messageColumns+` FROM messages
		 WHERE source_app = ? AND sender_principal = ? AND idempotency_key = ?`,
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
			`SELECT `+deliveryColumns+` FROM deliveries WHERE message_id = ? ORDER BY seq ASC`,
			message.ID,
		)
		if err != nil {
			return nil, err
		}
		jobs, err := queryEmailJobs(ctx, q,
			`SELECT `+prefixedEmailJobColumns("ej")+` FROM email_jobs ej
			 JOIN deliveries d ON d.id = ej.delivery_id
			 WHERE d.message_id = ? ORDER BY d.seq ASC, ej.id ASC`,
			message.ID,
		)
		if err != nil {
			return nil, err
		}
		return &SendResult{Message: message, Deliveries: deliveries, EmailJobs: jobs, Replay: true}, nil
	}
	var tombstoneHash string
	// Check only live tombstones; expired tombstones are inert until GC.
	err = q.QueryRowContext(ctx,
		`SELECT request_hash FROM idempotency_tombstones
		 WHERE source_app = ? AND sender_principal = ? AND idempotency_key = ?
		   AND expires_at > ?`,
		sourceApp, principal, key, now,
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

// SendMessage creates a message, its deliveries, and any forward jobs in one
// transaction. Idempotent replay and conflict checks happen under the same
// write transaction; a concurrent unique violation is re-read and compared.
func (s *Store) SendMessage(ctx context.Context, input SendInput) (*SendResult, error) {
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
	rollback := func() { _ = tx.Rollback() }
	committed := false
	defer func() {
		if !committed {
			rollback()
		}
	}()

	// Re-check inside the write transaction to serialize concurrent replays.
	existing, err = s.existingSendResult(ctx, tx, input.SourceApp, input.SenderPrincipal, input.IdempotencyKey, input.RequestHash, input.Now)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		committed = true
		return existing, nil
	}

	var dataArg any
	if len(input.Data) > 0 {
		dataArg = string(input.Data)
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO messages
		 (id, source_app, sender_principal, sender_auth_sub, sender_kind, kind,
		  subject, body, data, action_url, source_ref, request_hash, idempotency_key, created_at,
		  forward_to_email, recipient_limit)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		input.ID, input.SourceApp, input.SenderPrincipal, nullString(input.SenderAuthSub),
		input.SenderKind, input.Kind, input.Subject, input.Body, dataArg,
		nullString(input.ActionURL), nullString(input.SourceRef),
		input.RequestHash, input.IdempotencyKey, input.Now,
		boolInt(input.ForwardToEmail), len(input.Recipients),
	)
	if err != nil {
		if IsUniqueViolation(err) {
			_ = tx.Rollback()
			committed = true
			existing, readErr := s.existingSendResult(ctx, s.db, input.SourceApp, input.SenderPrincipal, input.IdempotencyKey, input.RequestHash, input.Now)
			if readErr != nil {
				return nil, readErr
			}
			if existing != nil {
				return existing, nil
			}
			return nil, fmt.Errorf("send unique violation without existing row: %w", err)
		}
		return nil, err
	}

	deliveries := make([]Delivery, 0, len(input.Recipients))
	jobs := []EmailJob{}
	for _, recipient := range input.Recipients {
		delivery := Delivery{
			ID:               NewID(),
			MessageID:        input.ID,
			RecipientAuthSub: recipient,
			State:            DeliveryStateUnread,
			CreatedAt:        input.Now,
			UpdatedAt:        input.Now,
		}
		if err := insertDelivery(ctx, tx, delivery); err != nil {
			return nil, err
		}
		deliveries = append(deliveries, delivery)
		if !input.ForwardToEmail {
			continue
		}
		job, err := prepareForwardJob(ctx, tx, recipient, delivery.ID, input)
		if err != nil {
			return nil, err
		}
		if job == nil {
			continue
		}
		if err := insertEmailJob(ctx, tx, *job); err != nil {
			return nil, err
		}
		jobs = append(jobs, *job)
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	committed = true
	message, err := scanMessage(s.db.QueryRowContext(ctx,
		`SELECT `+messageColumns+` FROM messages WHERE id = ?`, input.ID))
	if err != nil {
		return nil, err
	}
	storedDeliveries, err := s.GetDeliveriesForMessage(ctx, input.ID)
	if err != nil {
		return nil, err
	}
	storedJobs, err := s.GetEmailJobsForMessage(ctx, input.ID)
	if err != nil {
		return nil, err
	}
	if len(storedDeliveries) > 0 {
		deliveries = storedDeliveries
	}
	if len(storedJobs) > 0 {
		jobs = storedJobs
	}
	return &SendResult{Message: message, Deliveries: deliveries, EmailJobs: jobs}, nil
}

func prepareForwardJob(ctx context.Context, tx *sql.Tx, authSub, deliveryID string, input SendInput) (*EmailJob, error) {
	return prepareForwardJobForDelivery(ctx, tx, authSub, deliveryID, input.Now, input.EmailEnabled)
}

func prepareForwardJobForDelivery(ctx context.Context, tx *sql.Tx, authSub, deliveryID string, now int64, emailEnabled bool) (*EmailJob, error) {
	job := &EmailJob{
		Purpose:    EmailPurposeForward,
		AuthSub:    authSub,
		DeliveryID: &deliveryID,
		State:      EmailStatePending,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	var address string
	err := tx.QueryRowContext(ctx,
		`SELECT address FROM email_addresses WHERE auth_sub = ? AND verified_at IS NOT NULL`,
		authSub,
	).Scan(&address)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var forward int
	err = tx.QueryRowContext(ctx,
		`SELECT forward_to_email FROM email_preferences WHERE auth_sub = ?`, authSub,
	).Scan(&forward)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if forward != 1 {
		return nil, nil
	}
	job.ID = NewID()
	job.ToAddress = address
	if !emailEnabled {
		job.State = EmailStateSkipped
		reason := "email_disabled"
		job.SkipReason = &reason
		return job, nil
	}
	next := now
	job.NextAttemptAt = &next
	return job, nil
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
		`SELECT `+messageColumns+` FROM messages WHERE id = ?`, id))
}

func (s *Store) GetDeliveriesForMessage(ctx context.Context, messageID string) ([]Delivery, error) {
	return queryDeliveries(ctx, s.db,
		`SELECT `+deliveryColumns+` FROM deliveries WHERE message_id = ? ORDER BY seq ASC`,
		messageID,
	)
}

func (s *Store) GetEmailJobsForMessage(ctx context.Context, messageID string) ([]EmailJob, error) {
	return queryEmailJobs(ctx, s.db,
		`SELECT `+prefixedEmailJobColumns("ej")+` FROM email_jobs ej
		 JOIN deliveries d ON d.id = ej.delivery_id
		 WHERE d.message_id = ? ORDER BY d.seq ASC, ej.id ASC`,
		messageID,
	)
}

const inboxSelect = `SELECT
	d.seq, d.id, d.message_id, d.recipient_auth_sub, d.state, d.read_at, d.archived_at,
	d.deleted_at, d.created_at, d.updated_at,
	m.id, m.source_app, m.sender_principal, m.sender_auth_sub, m.sender_kind,
	m.kind, m.subject, m.body, m.data, m.action_url, m.source_ref, m.request_hash,
	m.idempotency_key, m.created_at, m.group_id, m.thread_id, m.reply_to_message_id,
	m.forward_to_email, m.recipient_limit
	FROM deliveries d JOIN messages m ON m.id = d.message_id`

func scanInboxRow(row interface{ Scan(dest ...any) error }) (*InboxRow, error) {
	var (
		delivery      Delivery
		readAt        sql.NullInt64
		archivedAt    sql.NullInt64
		deletedAt     sql.NullInt64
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
		&delivery.Seq, &delivery.ID, &delivery.MessageID, &delivery.RecipientAuthSub, &delivery.State,
		&readAt, &archivedAt, &deletedAt, &delivery.CreatedAt, &delivery.UpdatedAt,
		&message.ID, &message.SourceApp, &message.SenderPrincipal, &senderSub,
		&message.SenderKind, &message.Kind, &message.Subject, &message.Body,
		&data, &actionURL, &sourceRef, &message.RequestHash, &message.IdempotencyKey,
		&message.CreatedAt, &groupID, &threadID, &replyTo, &forwardToMail, &message.RecipientLimit,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	if readAt.Valid {
		delivery.ReadAt = ptrInt(readAt.Int64)
	}
	if archivedAt.Valid {
		delivery.ArchivedAt = ptrInt(archivedAt.Int64)
	}
	if deletedAt.Valid {
		delivery.DeletedAt = ptrInt(deletedAt.Int64)
	}
	if senderSub.Valid {
		value := senderSub.String
		message.SenderAuthSub = &value
	}
	if data.Valid {
		message.Data = json.RawMessage(data.String)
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
	return &InboxRow{Delivery: delivery, Message: message}, nil
}

// ListInbox returns active, archived, or all non-deleted deliveries for a
// subject using the monotonic delivery sequence order (seq DESC).
func (s *Store) ListInbox(ctx context.Context, recipientAuthSub, stateFilter string, limit int, cursor *SeqCursor) ([]InboxRow, *SeqCursor, error) {
	clauses := []string{"d.recipient_auth_sub = ?", "d.deleted_at IS NULL"}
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
		clauses = append(clauses, "d.seq < ?")
		args = append(args, cursor.Seq)
	}
	args = append(args, limit+1)
	query := inboxSelect + " WHERE " + strings.Join(clauses, " AND ") +
		" ORDER BY d.seq DESC LIMIT ?"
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
		inboxSelect+` WHERE d.id = ? AND d.recipient_auth_sub = ? AND d.deleted_at IS NULL`,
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
		 WHERE id = ? AND recipient_auth_sub = ? AND deleted_at IS NULL`,
		deliveryID, recipientAuthSub,
	))
	if err != nil {
		return nil, err
	}
	if delivery == nil {
		return nil, ErrNotFound
	}
	var readAt, archivedAt *int64
	readAt, archivedAt = delivery.ReadAt, delivery.ArchivedAt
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
		case DeliveryStateRead:
			readAt = nil
			archivedAt = nil
		case DeliveryStateArchived:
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
		`UPDATE deliveries SET state = ?, read_at = ?, archived_at = ?, updated_at = ?
		 WHERE id = ? AND recipient_auth_sub = ? AND deleted_at IS NULL`,
		target, nullInt(readAt), nullInt(archivedAt), now, deliveryID, recipientAuthSub,
	); err != nil {
		return nil, err
	}
	updated, err := scanDelivery(tx.QueryRowContext(ctx,
		`SELECT `+deliveryColumns+` FROM deliveries WHERE id = ?`, deliveryID))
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
		`UPDATE deliveries SET deleted_at = ?, updated_at = ?
		 WHERE id = ? AND recipient_auth_sub = ? AND deleted_at IS NULL`,
		now, now, deliveryID, recipientAuthSub,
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

func (s *Store) ListOutbox(ctx context.Context, senderPrincipal string, limit int, cursor *Cursor) ([]Message, *Cursor, error) {
	clauses := []string{"sender_principal = ?"}
	args := []any{senderPrincipal}
	if cursor != nil {
		clauses = append(clauses, "(created_at < ? OR (created_at = ? AND id < ?))")
		args = append(args, cursor.CreatedAt, cursor.CreatedAt, cursor.ID)
	}
	args = append(args, limit+1)
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+messageColumns+` FROM messages WHERE `+strings.Join(clauses, " AND ")+
			` ORDER BY created_at DESC, id DESC LIMIT ?`,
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

func (s *Store) GetOutboxMessage(ctx context.Context, senderPrincipal, messageID string) (*Message, error) {
	message, err := scanMessage(s.db.QueryRowContext(ctx,
		`SELECT `+messageColumns+` FROM messages WHERE id = ? AND sender_principal = ?`,
		messageID, senderPrincipal,
	))
	if err != nil {
		return nil, err
	}
	if message == nil {
		return nil, ErrNotFound
	}
	return message, nil
}
