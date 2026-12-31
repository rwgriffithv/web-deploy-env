package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	NotificationCategoryDirect = "direct"
	NotificationCategoryGroup  = "group"
	NotificationCategoryThread = "thread"
)

// NotificationPreferences is the strict six-field recipient preference shape.
type NotificationPreferences struct {
	Direct      bool     `json:"direct"`
	Group       bool     `json:"group"`
	Thread      bool     `json:"thread"`
	MutedDirect []string `json:"mutedDirect"`
	MutedGroup  []string `json:"mutedGroup"`
	MutedThread []string `json:"mutedThread"`
}

func defaultNotificationPreferences() NotificationPreferences {
	return NotificationPreferences{
		Direct: true, Group: true, Thread: true,
		MutedDirect: []string{}, MutedGroup: []string{}, MutedThread: []string{},
	}
}

// GetNotificationPreferences returns defaults when no row exists.
func (s *Store) GetNotificationPreferences(ctx context.Context, authSub string) (NotificationPreferences, error) {
	prefs := defaultNotificationPreferences()
	var (
		direct, group, thread                bool
		mutedDirect, mutedGroup, mutedThread string
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT notify_direct, notify_group, notify_thread,
		        muted_direct, muted_group, muted_thread
		 FROM email_preferences WHERE auth_sub = $1`, authSub,
	).Scan(&direct, &group, &thread, &mutedDirect, &mutedGroup, &mutedThread)
	if errors.Is(err, sql.ErrNoRows) {
		return prefs, nil
	}
	if err != nil {
		return prefs, err
	}
	parsedDirect, err := parseMuteList(mutedDirect)
	if err != nil {
		return prefs, err
	}
	parsedGroup, err := parseMuteList(mutedGroup)
	if err != nil {
		return prefs, err
	}
	parsedThread, err := parseMuteList(mutedThread)
	if err != nil {
		return prefs, err
	}
	return NotificationPreferences{
		Direct: direct, Group: group, Thread: thread,
		MutedDirect: parsedDirect, MutedGroup: parsedGroup, MutedThread: parsedThread,
	}, nil
}

// PutNotificationPreferences strictly replaces all six fields, canonicalizing
// mute arrays by UTF-8 byte sort and uniqueness. Last-write-wins.
func (s *Store) PutNotificationPreferences(ctx context.Context, authSub string, prefs NotificationPreferences, now int64) (NotificationPreferences, error) {
	if !visibleOpaque(authSub) {
		return NotificationPreferences{}, ErrInvalidRequest
	}
	mutedDirect, err := NormalizeMuteList(prefs.MutedDirect)
	if err != nil {
		return NotificationPreferences{}, err
	}
	mutedGroup, err := NormalizeMuteList(prefs.MutedGroup)
	if err != nil {
		return NotificationPreferences{}, err
	}
	mutedThread, err := NormalizeMuteList(prefs.MutedThread)
	if err != nil {
		return NotificationPreferences{}, err
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO email_preferences
		 (auth_sub, notify_direct, notify_group, notify_thread,
		  muted_direct, muted_group, muted_thread, updated_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		 ON CONFLICT(auth_sub) DO UPDATE SET
		   notify_direct = excluded.notify_direct,
		   notify_group = excluded.notify_group,
		   notify_thread = excluded.notify_thread,
		   muted_direct = excluded.muted_direct,
		   muted_group = excluded.muted_group,
		   muted_thread = excluded.muted_thread,
		   updated_at = excluded.updated_at`,
		authSub, prefs.Direct, prefs.Group, prefs.Thread,
		mutedDirect, mutedGroup, mutedThread, unixTimestamp(now),
	)
	if err != nil {
		return NotificationPreferences{}, err
	}
	return s.GetNotificationPreferences(ctx, authSub)
}

// notificationCategory classifies by current routing metadata: thread_id
// precedence, then direct for reserved direct-label groups and group-less
// messages, else group for top-level general-group messages.
func notificationCategory(ctx context.Context, q queryer, messageID string) (string, error) {
	var threadID, groupID, groupLabel sql.NullString
	err := q.QueryRowContext(ctx,
		`SELECT m.thread_id, m.group_id, g.label
		 FROM messages m LEFT JOIN groups g ON g.id = m.group_id
		 WHERE m.id = $1`, messageID,
	).Scan(&threadID, &groupID, &groupLabel)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	if threadID.Valid && threadID.String != "" {
		return NotificationCategoryThread, nil
	}
	if !groupID.Valid || (groupLabel.Valid && groupLabel.String == ReservedDirectLabel) {
		return NotificationCategoryDirect, nil
	}
	return NotificationCategoryGroup, nil
}

func preferenceAllows(prefs NotificationPreferences, category string, senderAuthSub *string) bool {
	var enabled bool
	var muted []string
	switch category {
	case NotificationCategoryThread:
		enabled, muted = prefs.Thread, prefs.MutedThread
	case NotificationCategoryDirect:
		enabled, muted = prefs.Direct, prefs.MutedDirect
	default:
		enabled, muted = prefs.Group, prefs.MutedGroup
	}
	if !enabled {
		return false
	}
	if senderAuthSub == nil {
		// Service-token senders have no authSub: category toggle only.
		return true
	}
	for _, value := range muted {
		if value == *senderAuthSub {
			return false
		}
	}
	return true
}

// prepareNotificationJob evaluates eligibility at creation time. Ineligible
// recipients produce no job (recipient-only suppression). SMTP-disabled sends
// produce an internal skipped row.
func prepareNotificationJob(ctx context.Context, tx *sql.Tx, message *Message, deliveryID, recipientAuthSub string, now int64, emailEnabled bool) error {
	if message.SenderAuthSub != nil && *message.SenderAuthSub == recipientAuthSub {
		return nil
	}
	var address string
	err := tx.QueryRowContext(ctx,
		`SELECT address FROM email_addresses
		 WHERE auth_sub = $1 AND verified_at IS NOT NULL`, recipientAuthSub,
	).Scan(&address)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	category, err := notificationCategory(ctx, tx, message.ID)
	if err != nil {
		return err
	}
	prefs, err := getPreferencesQ(ctx, tx, recipientAuthSub)
	if err != nil {
		return err
	}
	if !preferenceAllows(prefs, category, message.SenderAuthSub) {
		return nil
	}
	var toAddress *string
	if emailEnabled {
		toAddress = &address
	}
	job := EmailJob{
		ID:         NewID(),
		Purpose:    EmailPurposeNotification,
		AuthSub:    recipientAuthSub,
		DeliveryID: &deliveryID,
		ToAddress:  toAddress,
		State:      EmailStatePending,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	if !emailEnabled {
		job.State = EmailStateSkipped
		reason := "email_disabled"
		job.SkipReason = &reason
	} else {
		next := now
		job.NextAttemptAt = &next
	}
	return insertEmailJobIgnoreConflict(ctx, tx, job)
}

func getPreferencesQ(ctx context.Context, q queryer, authSub string) (NotificationPreferences, error) {
	prefs := defaultNotificationPreferences()
	var (
		direct, group, thread                bool
		mutedDirect, mutedGroup, mutedThread string
	)
	err := q.QueryRowContext(ctx,
		`SELECT notify_direct, notify_group, notify_thread,
		        muted_direct, muted_group, muted_thread
		 FROM email_preferences WHERE auth_sub = $1`, authSub,
	).Scan(&direct, &group, &thread, &mutedDirect, &mutedGroup, &mutedThread)
	if errors.Is(err, sql.ErrNoRows) {
		return prefs, nil
	}
	if err != nil {
		return prefs, err
	}
	parsedDirect, err := parseMuteList(mutedDirect)
	if err != nil {
		return prefs, err
	}
	parsedGroup, err := parseMuteList(mutedGroup)
	if err != nil {
		return prefs, err
	}
	parsedThread, err := parseMuteList(mutedThread)
	if err != nil {
		return prefs, err
	}
	return NotificationPreferences{
		Direct: direct, Group: group, Thread: thread,
		MutedDirect: parsedDirect, MutedGroup: parsedGroup, MutedThread: parsedThread,
	}, nil
}

// NotificationContent is metadata-only. It never selects content_envelope or
// content columns, and thread context uses threads.label only.
type NotificationContent struct {
	SenderDisplayName string
	SenderKind        string
	GroupDisplayName  string
	ThreadLabel       *string
	NotificationPath  *string
	MessageID         string
}

func sanitizeSingleLine(raw string, maxRunes int) string {
	var b strings.Builder
	count := 0
	for _, r := range raw {
		if r == '\r' || r == '\n' || r == '\u2028' || r == '\u2029' ||
			unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || unicode.In(r, unicode.Zl, unicode.Zp) {
			b.WriteByte(' ')
			continue
		}
		if r == '\t' {
			b.WriteByte(' ')
			continue
		}
		if count >= maxRunes {
			break
		}
		b.WriteRune(r)
		count++
	}
	out := strings.Join(strings.Fields(b.String()), " ")
	return strings.TrimSpace(out)
}

func truncateUTF8(raw string, maxRunes, maxBytes int) string {
	if utf8.RuneCountInString(raw) <= maxRunes && len(raw) <= maxBytes {
		return raw
	}
	var b strings.Builder
	count := 0
	for _, r := range raw {
		if count >= maxRunes || b.Len()+utf8.RuneLen(r) > maxBytes {
			break
		}
		b.WriteRune(r)
		count++
	}
	return strings.TrimSpace(b.String())
}

// GetNotificationContent loads only visible notification metadata for a
// queued notification delivery. Missing/deleted source fails closed.
func (s *Store) GetNotificationContent(ctx context.Context, deliveryID string) (*NotificationContent, error) {
	var (
		content        NotificationContent
		senderDisplay  sql.NullString
		groupName      sql.NullString
		threadLabel    sql.NullString
		notification   sql.NullString
		messageID      string
		deliveryDelete sql.NullTime
		groupDelete    sql.NullTime
		threadID       sql.NullString
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT m.id, m.sender_kind, m.sender_display_name, m.notification_path,
		        g.display_name, g.deleted_at, m.thread_id, t.label, d.deleted_at
		 FROM deliveries d
		 JOIN messages m ON m.id = d.message_id
		 LEFT JOIN groups g ON g.id = m.group_id
		 LEFT JOIN threads t ON t.id = m.thread_id
		 WHERE d.id = $1`, deliveryID,
	).Scan(&messageID, &content.SenderKind, &senderDisplay, &notification,
		&groupName, &groupDelete, &threadID, &threadLabel, &deliveryDelete)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if deliveryDelete.Valid || groupDelete.Valid {
		return nil, nil
	}
	if threadID.Valid && threadID.String != "" {
		// Thread notification context uses only the catalog label; root
		// message subject/title is never selected.
	}
	content.MessageID = messageID
	if senderDisplay.Valid {
		content.SenderDisplayName = sanitizeSingleLine(senderDisplay.String, SenderDisplayNameMax)
	}
	if content.SenderDisplayName == "" {
		if content.SenderKind == SenderKindService {
			content.SenderDisplayName = "Automated service"
		} else {
			content.SenderDisplayName = "Message sender"
		}
	}
	if groupName.Valid {
		clean := sanitizeSingleLine(groupName.String, GroupDisplayNameMaxRunes)
		clean = truncateUTF8(clean, GroupDisplayNameMaxRunes, GroupDisplayNameMaxBytes)
		if clean != "" {
			content.GroupDisplayName = clean
		}
	}
	if content.GroupDisplayName == "" {
		content.GroupDisplayName = "Direct message"
	}
	if threadLabel.Valid {
		clean := sanitizeSingleLine(threadLabel.String, 64)
		if clean != "" {
			content.ThreadLabel = &clean
		}
	}
	if notification.Valid {
		clean := strings.TrimSpace(notification.String)
		if ValidateNotificationPath(clean) == nil {
			content.NotificationPath = &clean
		} else {
			return nil, ErrInvalidNotificationPath
		}
	}
	return &content, nil
}

// NotificationLink builds the default PUBLIC_ORIGIN root or origin+path at
// claim time. The origin is canonical (no trailing slash).
func NotificationLink(origin string, path *string) string {
	if path == nil {
		return origin
	}
	return origin + *path
}

// RetrySenderFailedFanout is the sender-only failed -> pending transition.
// Already queued states are returned idempotently; delivered/expired states
// are fanout_not_retryable. Service-token messages are not retryable.
func (s *Store) RetrySenderFailedFanout(ctx context.Context, sourceApp, principal, authSub, messageID string, retentionDays int, now int64) (*FanoutJob, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	var (
		messageSource, messagePrincipal, senderKind string
		messageAuth                                 sql.NullString
	)
	err = tx.QueryRowContext(ctx,
		`SELECT source_app, sender_principal, sender_auth_sub, sender_kind
		 FROM messages WHERE id = $1`, messageID,
	).Scan(&messageSource, &messagePrincipal, &messageAuth, &senderKind)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if messageSource != sourceApp || messagePrincipal != principal || senderKind != SenderKindUser ||
		!messageAuth.Valid || messageAuth.String != authSub {
		return nil, ErrNotFound
	}
	job, err := getFanoutJobQ(ctx, tx, messageID)
	if err != nil {
		return nil, err
	}
	if job == nil {
		return nil, ErrNotFound
	}
	switch job.State {
	case FanoutStatePending, FanoutStateSending:
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return job, nil
	case FanoutStateComplete:
		return nil, ErrFanoutNotRetryable
	case FanoutStateFailed:
		if job.FailedAt == nil {
			return nil, ErrFanoutNotRetryable
		}
		if retentionDays > 0 && now > *job.FailedAt+int64(retentionDays)*86400 {
			return nil, ErrFanoutNotRetryable
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE fanout_jobs
			 SET state = 'pending', attempts = 0, next_attempt_at = $1,
			     leased_until = NULL, claim_token = NULL, last_error = NULL,
			     failed_at = NULL, updated_at = $2
			 WHERE message_id = $3 AND state = 'failed'`,
			unixTimestamp(now), unixTimestamp(now), messageID,
		); err != nil {
			return nil, err
		}
		updated, err := getFanoutJobQ(ctx, tx, messageID)
		if err != nil {
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return updated, nil
	default:
		return nil, ErrFanoutNotRetryable
	}
}
