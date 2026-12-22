package store

import (
	"context"
	"database/sql"
	"errors"
)

// OutboxSummaryMaxRows is the row cap for computing outbox delivery/email-job
// summary envelopes. Larger fan-out jobs use O(1) fan-out counters instead.
const OutboxSummaryMaxRows = 10000

// GroupRef is the compact group metadata attached to outbox detail.
type GroupRef struct {
	ID               string `json:"id"`
	Label            string `json:"label"`
	Kind             string `json:"kind"`
	PostPolicy       string `json:"postPolicy"`
	MemberVisibility string `json:"memberVisibility"`
}

// ThreadRef is the compact thread metadata attached to outbox detail.
type ThreadRef struct {
	ID            string  `json:"id"`
	Label         *string `json:"label,omitempty"`
	RootMessageID *string `json:"rootMessageId,omitempty"`
}

// FanoutSummary is the operationally visible fan-out state of a message.
type FanoutSummary struct {
	State             string  `json:"state"`
	AudienceKind      string  `json:"audienceKind"`
	GroupID           *string `json:"groupId,omitempty"`
	MembershipVersion *int    `json:"membershipVersion,omitempty"`
	RecipientLimit    int     `json:"recipientLimit"`
	TargetCount       int     `json:"targetCount"`
	DeliveredCount    int     `json:"deliveredCount"`
	Attempts          int     `json:"attempts"`
	LastError         *string `json:"lastError,omitempty"`
	FailedAt          *int64  `json:"failedAt,omitempty"`
}

// DeliverySummary counts deliveries across states, separating soft-deleted
// rows from the state counters. Total always equals the four counters.
type DeliverySummary struct {
	Unread   int `json:"unread"`
	Read     int `json:"read"`
	Archived int `json:"archived"`
	Deleted  int `json:"deleted"`
	Total    int `json:"total"`
}

// EmailJobSummary counts forward email jobs across states.
type EmailJobSummary struct {
	Pending int `json:"pending"`
	Sending int `json:"sending"`
	Sent    int `json:"sent"`
	Failed  int `json:"failed"`
	Skipped int `json:"skipped"`
	Total   int `json:"total"`
}

// OutboxCursorPosition is the decoded keyset position for one outbox page.
// Both outbox delivery and joined email-job pages order by delivery seq.
type OutboxCursorPosition struct {
	Seq int64
}

// OutboxDetailQuery selects one message and page of deliveries/email jobs.
type OutboxDetailQuery struct {
	MessageID        string
	DeliveriesLimit  int
	DeliveriesCursor *OutboxCursorPosition
	EmailJobsLimit   int
	EmailJobsCursor  *OutboxCursorPosition
}

// OutboxDetail is the complete read-transaction view for GET /outbox/{id}.
type OutboxDetail struct {
	Message              *Message
	Deliveries           []Delivery
	EmailJobs            []EmailJob
	Group                *GroupRef
	Thread               *ThreadRef
	Fanout               *FanoutSummary
	DeliverySummary      *DeliverySummary
	EmailJobSummary      *EmailJobSummary
	NextDeliveriesCursor *OutboxCursorPosition
	NextEmailJobsCursor  *OutboxCursorPosition
	DeliveriesHasMore    bool
	EmailJobsHasMore     bool
}

func validateOutboxCursor(cursor *OutboxCursorPosition) (bool, error) {
	if cursor == nil {
		return false, nil
	}
	if cursor.Seq <= 0 {
		return false, ErrInvalidCursor
	}
	return true, nil
}

// GetOutboxDetail reads the message, paged deliveries/jobs, bounded summaries,
// and group/thread/fan-out metadata in one read transaction.
func (s *Store) GetOutboxDetail(ctx context.Context, senderPrincipal string, query OutboxDetailQuery) (*OutboxDetail, error) {
	if query.DeliveriesLimit < 1 || query.DeliveriesLimit > 100 ||
		query.EmailJobsLimit < 1 || query.EmailJobsLimit > 100 {
		return nil, ErrInvalidRequest
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	message, err := scanMessage(tx.QueryRowContext(ctx,
		`SELECT `+messageColumns+` FROM messages WHERE id = ? AND sender_principal = ?`,
		query.MessageID, senderPrincipal,
	))
	if err != nil {
		return nil, err
	}
	if message == nil {
		return nil, ErrNotFound
	}
	detail := &OutboxDetail{Message: message}

	job, err := getFanoutJobQ(ctx, tx, message.ID)
	if err != nil {
		return nil, err
	}
	fanoutMode := job != nil
	if fanoutMode {
		summary := &FanoutSummary{
			State:          job.State,
			AudienceKind:   job.AudienceKind,
			RecipientLimit: message.RecipientLimit,
			TargetCount:    job.TargetCount,
			DeliveredCount: job.DeliveredCount,
			Attempts:       job.Attempts,
			LastError:      job.LastError,
			FailedAt:       job.FailedAt,
		}
		if job.AudienceKind == AudienceKindGroup {
			groupID := job.GroupID
			version := job.MembershipVersion
			summary.GroupID = &groupID
			summary.MembershipVersion = &version
		}
		detail.Fanout = summary
	}
	if message.GroupID != nil {
		var ref GroupRef
		err := tx.QueryRowContext(ctx,
			`SELECT id, label, kind, post_policy, member_visibility FROM groups WHERE id = ?`,
			*message.GroupID,
		).Scan(&ref.ID, &ref.Label, &ref.Kind, &ref.PostPolicy, &ref.MemberVisibility)
		if err == nil {
			detail.Group = &ref
		} else if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	if message.ThreadID != nil {
		var (
			ref    ThreadRef
			label  sql.NullString
			rootID sql.NullString
		)
		err := tx.QueryRowContext(ctx,
			`SELECT id, label, root_message_id FROM threads WHERE id = ?`,
			*message.ThreadID,
		).Scan(&ref.ID, &label, &rootID)
		if err == nil {
			if label.Valid {
				value := label.String
				ref.Label = &value
			}
			if rootID.Valid {
				value := rootID.String
				ref.RootMessageID = &value
			}
			detail.Thread = &ref
		} else if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}

	// Deliveries page, ordered by the monotonic delivery seq.
	hasCursor, err := validateOutboxCursor(query.DeliveriesCursor)
	if err != nil {
		return nil, err
	}
	deliveryClauses := []string{"message_id = ?"}
	deliveryArgs := []any{message.ID}
	if hasCursor {
		deliveryClauses = append(deliveryClauses, "seq > ?")
		deliveryArgs = append(deliveryArgs, query.DeliveriesCursor.Seq)
	}
	deliveryArgs = append(deliveryArgs, query.DeliveriesLimit+1)
	rows, err := tx.QueryContext(ctx,
		`SELECT `+deliveryColumns+` FROM deliveries
		 WHERE `+joinClauses(deliveryClauses)+`
		 ORDER BY seq ASC LIMIT ?`,
		deliveryArgs...,
	)
	if err != nil {
		return nil, err
	}
	deliveries := []Delivery{}
	for rows.Next() {
		delivery, err := scanDelivery(rows)
		if err != nil {
			_ = rows.Close()
			return nil, err
		}
		deliveries = append(deliveries, *delivery)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()
	if len(deliveries) > query.DeliveriesLimit {
		deliveries = deliveries[:query.DeliveriesLimit]
		detail.DeliveriesHasMore = true
		last := deliveries[len(deliveries)-1]
		detail.NextDeliveriesCursor = &OutboxCursorPosition{Seq: last.Seq}
	}
	detail.Deliveries = deliveries

	// Joined email jobs page ordered by their delivery seq.
	hasJobsCursor, err := validateOutboxCursor(query.EmailJobsCursor)
	if err != nil {
		return nil, err
	}
	jobClauses := []string{"d.message_id = ?"}
	jobArgs := []any{message.ID}
	if hasJobsCursor {
		jobClauses = append(jobClauses, "d.seq > ?")
		jobArgs = append(jobArgs, query.EmailJobsCursor.Seq)
	}
	jobArgs = append(jobArgs, query.EmailJobsLimit+1)
	jobRows, err := tx.QueryContext(ctx,
		`SELECT `+prefixedEmailJobColumns("ej")+`, d.seq
		 FROM email_jobs ej JOIN deliveries d ON d.id = ej.delivery_id
		 WHERE `+joinClauses(jobClauses)+`
		 ORDER BY d.seq ASC, ej.id ASC LIMIT ?`,
		jobArgs...,
	)
	if err != nil {
		return nil, err
	}
	emailJobs := []EmailJob{}
	jobSeqs := []int64{}
	for jobRows.Next() {
		joined, err := scanJoinedEmailJob(jobRows)
		if err != nil {
			_ = jobRows.Close()
			return nil, err
		}
		emailJobs = append(emailJobs, *joined.job)
		jobSeqs = append(jobSeqs, joined.deliverySeq)
	}
	if err := jobRows.Err(); err != nil {
		_ = jobRows.Close()
		return nil, err
	}
	_ = jobRows.Close()
	if len(emailJobs) > query.EmailJobsLimit {
		emailJobs = emailJobs[:query.EmailJobsLimit]
		detail.EmailJobsHasMore = true
		detail.NextEmailJobsCursor = &OutboxCursorPosition{
			Seq: jobSeqs[query.EmailJobsLimit-1],
		}
	}
	detail.EmailJobs = emailJobs

	// Summaries are capped at OutboxSummaryMaxRows deliveries/rows. For
	// fan-out messages the immutable target_count is the O(1) cap input.
	summaryEligible := false
	if fanoutMode {
		summaryEligible = job.TargetCount <= OutboxSummaryMaxRows
	} else {
		var count int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM deliveries WHERE message_id = ?`, message.ID,
		).Scan(&count); err != nil {
			return nil, err
		}
		summaryEligible = count <= OutboxSummaryMaxRows
	}
	if summaryEligible {
		var summary DeliverySummary
		err := tx.QueryRowContext(ctx,
			`SELECT
				COALESCE(SUM(CASE WHEN deleted_at IS NULL AND state = 'unread' THEN 1 ELSE 0 END), 0),
				COALESCE(SUM(CASE WHEN deleted_at IS NULL AND state = 'read' THEN 1 ELSE 0 END), 0),
				COALESCE(SUM(CASE WHEN deleted_at IS NULL AND state = 'archived' THEN 1 ELSE 0 END), 0),
				COALESCE(SUM(CASE WHEN deleted_at IS NOT NULL THEN 1 ELSE 0 END), 0)
			 FROM deliveries WHERE message_id = ?`,
			message.ID,
		).Scan(&summary.Unread, &summary.Read, &summary.Archived, &summary.Deleted)
		if err != nil {
			return nil, err
		}
		summary.Total = summary.Unread + summary.Read + summary.Archived + summary.Deleted
		detail.DeliverySummary = &summary

		var jobsSummary EmailJobSummary
		err = tx.QueryRowContext(ctx,
			`SELECT
				COALESCE(SUM(CASE WHEN ej.state = 'pending' THEN 1 ELSE 0 END), 0),
				COALESCE(SUM(CASE WHEN ej.state = 'sending' THEN 1 ELSE 0 END), 0),
				COALESCE(SUM(CASE WHEN ej.state = 'sent' THEN 1 ELSE 0 END), 0),
				COALESCE(SUM(CASE WHEN ej.state = 'failed' THEN 1 ELSE 0 END), 0),
				COALESCE(SUM(CASE WHEN ej.state = 'skipped' THEN 1 ELSE 0 END), 0)
			 FROM email_jobs ej JOIN deliveries d ON d.id = ej.delivery_id
			 WHERE d.message_id = ?`,
			message.ID,
		).Scan(&jobsSummary.Pending, &jobsSummary.Sending, &jobsSummary.Sent,
			&jobsSummary.Failed, &jobsSummary.Skipped)
		if err != nil {
			return nil, err
		}
		jobsSummary.Total = jobsSummary.Pending + jobsSummary.Sending +
			jobsSummary.Sent + jobsSummary.Failed + jobsSummary.Skipped
		detail.EmailJobSummary = &jobsSummary
	}
	return detail, nil
}

func prefixedEmailJobColumns(alias string) string {
	columns := []string{
		"id", "purpose", "auth_sub", "delivery_id", "to_address",
		"verification_url", "state", "skip_reason", "attempts", "next_attempt_at",
		"leased_until", "sent_at", "claim_token", "last_error", "created_at", "updated_at",
	}
	out := ""
	for i, column := range columns {
		if i > 0 {
			out += ", "
		}
		out += alias + "." + column
	}
	return out
}

type joinedEmailJob struct {
	job         *EmailJob
	deliverySeq int64
}

func scanJoinedEmailJob(row interface{ Scan(dest ...any) error }) (*joinedEmailJob, error) {
	var (
		job             EmailJob
		deliveryID      sql.NullString
		verificationURL sql.NullString
		skipReason      sql.NullString
		nextAttemptAt   sql.NullInt64
		leasedUntil     sql.NullInt64
		sentAt          sql.NullInt64
		claimToken      sql.NullString
		lastError       sql.NullString
		deliverySeq     int64
	)
	if err := row.Scan(
		&job.ID, &job.Purpose, &job.AuthSub, &deliveryID, &job.ToAddress,
		&verificationURL, &job.State, &skipReason, &job.Attempts,
		&nextAttemptAt, &leasedUntil, &sentAt, &claimToken, &lastError,
		&job.CreatedAt, &job.UpdatedAt, &deliverySeq,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	if deliveryID.Valid {
		value := deliveryID.String
		job.DeliveryID = &value
	}
	if verificationURL.Valid {
		value := verificationURL.String
		job.VerificationURL = &value
	}
	if skipReason.Valid {
		value := skipReason.String
		job.SkipReason = &value
	}
	job.NextAttemptAt = nullInt64Ptr(nextAttemptAt)
	job.LeasedUntil = nullInt64Ptr(leasedUntil)
	job.SentAt = nullInt64Ptr(sentAt)
	if claimToken.Valid {
		value := claimToken.String
		job.ClaimToken = &value
	}
	if lastError.Valid {
		value := lastError.String
		job.LastError = &value
	}
	return &joinedEmailJob{job: &job, deliverySeq: deliverySeq}, nil
}
