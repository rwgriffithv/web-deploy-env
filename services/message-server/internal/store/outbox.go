package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// OutboxSummaryMaxRows caps rows used to compute delivery summary counts.
const OutboxSummaryMaxRows = 10000

// GroupRef is compact group metadata attached to outbox detail.
type GroupRef struct {
	ID                string `json:"id"`
	Label             string `json:"label"`
	DisplayName       string `json:"displayName"`
	ContentProtection string `json:"contentProtection"`
	PostPolicy        string `json:"postPolicy"`
	MemberVisibility  string `json:"memberVisibility"`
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
// rows from state counters.
type DeliverySummary struct {
	Unread   int `json:"unread"`
	Read     int `json:"read"`
	Archived int `json:"archived"`
	Deleted  int `json:"deleted"`
	Total    int `json:"total"`
}

// OutboxCursorPosition is the decoded delivery seq keyset position.
type OutboxCursorPosition struct {
	Seq int64
}

type OutboxDetailQuery struct {
	MessageID        string
	DeliveriesLimit  int
	DeliveriesCursor *OutboxCursorPosition
}

// OutboxDetail is the sender-facing read view. It never exposes notification
// email jobs, skip reasons, or recipient preference outcomes.
type OutboxDetail struct {
	Message              *Message
	Deliveries           []Delivery
	Group                *GroupRef
	Thread               *ThreadSummary
	Fanout               *FanoutSummary
	DeliverySummary      *DeliverySummary
	NextDeliveriesCursor *OutboxCursorPosition
	DeliveriesHasMore    bool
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

// GetOutboxDetail reads sender-owned message metadata, paged deliveries, and
// group/thread/fan-out metadata in one read transaction.
func (s *Store) GetOutboxDetail(ctx context.Context, sourceApp, senderPrincipal string, query OutboxDetailQuery) (*OutboxDetail, error) {
	if query.DeliveriesLimit < 1 || query.DeliveriesLimit > 100 {
		return nil, ErrInvalidRequest
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	message, err := scanMessage(tx.QueryRowContext(ctx,
		`SELECT `+messageColumns+` FROM messages
		 WHERE id = $1 AND source_app = $2 AND sender_principal = $3`,
		query.MessageID, sourceApp, senderPrincipal,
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
	if job != nil {
		summary := &FanoutSummary{
			State: job.State, AudienceKind: job.AudienceKind,
			RecipientLimit: message.RecipientLimit,
			TargetCount:    job.TargetCount, DeliveredCount: job.DeliveredCount,
			Attempts: job.Attempts, LastError: job.LastError, FailedAt: job.FailedAt,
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
			`SELECT id, label, display_name, content_protection,
			        post_policy, member_visibility
			 FROM groups WHERE id = $1`,
			*message.GroupID,
		).Scan(&ref.ID, &ref.Label, &ref.DisplayName,
			&ref.ContentProtection, &ref.PostPolicy, &ref.MemberVisibility)
		if err == nil {
			detail.Group = &ref
		} else if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	if message.ThreadID != nil {
		summary, err := threadSummaryForID(ctx, tx, sourceApp, *message.ThreadID)
		if err != nil {
			return nil, err
		}
		detail.Thread = summary
	} else if message.GroupID != nil {
		summary, err := threadSummaryForRoot(ctx, tx, sourceApp, message.ID)
		if err != nil {
			return nil, err
		}
		detail.Thread = summary
	}
	hasCursor, err := validateOutboxCursor(query.DeliveriesCursor)
	if err != nil {
		return nil, err
	}
	deliveryClauses := []string{"message_id = $1"}
	deliveryArgs := []any{message.ID}
	if hasCursor {
		deliveryArgs = append(deliveryArgs, query.DeliveriesCursor.Seq)
		deliveryClauses = append(deliveryClauses,
			fmt.Sprintf("seq > $%d", len(deliveryArgs)))
	}
	deliveryArgs = append(deliveryArgs, query.DeliveriesLimit+1)
	rows, err := tx.QueryContext(ctx,
		`SELECT `+deliveryColumns+` FROM deliveries
		 WHERE `+joinClauses(deliveryClauses)+
			fmt.Sprintf(` ORDER BY seq ASC LIMIT $%d`, len(deliveryArgs)),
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

	var count int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM deliveries WHERE message_id = $1`, message.ID,
	).Scan(&count); err != nil {
		return nil, err
	}
	if count <= OutboxSummaryMaxRows {
		var summary DeliverySummary
		err := tx.QueryRowContext(ctx,
			`SELECT
				COALESCE(SUM(CASE WHEN deleted_at IS NULL AND state = 'unread' THEN 1 ELSE 0 END), 0),
				COALESCE(SUM(CASE WHEN deleted_at IS NULL AND state = 'read' THEN 1 ELSE 0 END), 0),
				COALESCE(SUM(CASE WHEN deleted_at IS NULL AND state = 'archived' THEN 1 ELSE 0 END), 0),
				COALESCE(SUM(CASE WHEN deleted_at IS NOT NULL THEN 1 ELSE 0 END), 0)
			 FROM deliveries WHERE message_id = $1`,
			message.ID,
		).Scan(&summary.Unread, &summary.Read, &summary.Archived, &summary.Deleted)
		if err != nil {
			return nil, err
		}
		summary.Total = summary.Unread + summary.Read + summary.Archived + summary.Deleted
		detail.DeliverySummary = &summary
	}
	return detail, nil
}
