package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

const (
	AudienceKindGroup    = "group"
	AudienceKindExplicit = "explicit"

	AudienceStateCollecting = "collecting"
	AudienceStateSealed     = "sealed"
	AudienceStateSent       = "sent"
)

// Audience is the concrete service-side audience record. Kind-specific and
// conditional fields are converted to optional response fields by HTTP.
type Audience struct {
	ID                string
	SourceApp         string
	ClientKey         *string
	Kind              string
	GroupID           *string
	MembershipVersion *int
	State             string
	TargetCount       *int
	EntryCount        int
	CreatedByAuthSub  string
	CreatedAt         int64
	SealedAt          *int64
	SentAt            *int64
	UpdatedAt         int64
	MessageID         *string
}

// CreateAudienceInput is a validated create-or-get request.
type CreateAudienceInput struct {
	SourceApp        string
	ClientKey        *string
	CreatedByAuthSub string
	Limits           ConversationLimits
	Now              int64
}

// AudienceEntriesInput is a validated bounded entry-add batch.
type AudienceEntriesInput struct {
	SourceApp        string
	CreatedByAuthSub string
	AudienceID       string
	Add              []string
	Limits           ConversationLimits
	Now              int64
}

// AudienceSealInput is a validated explicit-audience seal request.
type AudienceSealInput struct {
	SourceApp        string
	CreatedByAuthSub string
	AudienceID       string
	Limits           ConversationLimits
	Now              int64
}

// AudienceEntriesResult reports one idempotent entry batch outcome.
type AudienceEntriesResult struct {
	Added      int `json:"added"`
	Unchanged  int `json:"unchanged"`
	EntryCount int `json:"entryCount"`
}

// AudienceMessageInput is one explicit-audience send request.
type AudienceMessageInput struct {
	SourceApp       string
	SenderPrincipal string
	SenderAuthSub   string
	IdempotencyKey  string
	RequestHash     string
	AudienceID      string
	ModerationText  string
	Content         ConversationContent
	Limits          ConversationLimits
}

const audienceSelect = `SELECT a.id, a.source_app, a.client_key, a.kind, a.group_id,
	a.membership_version, a.state, a.target_count, a.created_by_auth_sub,
	a.created_at, a.sealed_at, a.sent_at, a.updated_at,
	(SELECT COUNT(*) FROM audience_entries ae WHERE ae.audience_id = a.id),
	fj.message_id
	FROM audiences a
	LEFT JOIN fanout_jobs fj ON fj.audience_id = a.id`

func scanAudience(row interface{ Scan(dest ...any) error }) (*Audience, error) {
	var (
		audience          Audience
		clientKey         sql.NullString
		groupID           sql.NullString
		membershipVersion sql.NullInt64
		targetCount       sql.NullInt64
		sealedAt          sql.NullTime
		sentAt            sql.NullTime
		messageID         sql.NullString
		createdAt         time.Time
		updatedAt         time.Time
	)
	if err := row.Scan(
		&audience.ID, &audience.SourceApp, &clientKey, &audience.Kind,
		&groupID, &membershipVersion, &audience.State, &targetCount,
		&audience.CreatedByAuthSub, &createdAt, &sealedAt, &sentAt,
		&updatedAt, &audience.EntryCount, &messageID,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	audience.CreatedAt = createdAt.Unix()
	audience.UpdatedAt = updatedAt.Unix()
	if clientKey.Valid {
		value := clientKey.String
		audience.ClientKey = &value
	}
	if groupID.Valid {
		value := groupID.String
		audience.GroupID = &value
	}
	if membershipVersion.Valid {
		value := int(membershipVersion.Int64)
		audience.MembershipVersion = &value
	}
	if targetCount.Valid {
		value := int(targetCount.Int64)
		audience.TargetCount = &value
	}
	audience.SealedAt = nullableTimeUnix(sealedAt)
	audience.SentAt = nullableTimeUnix(sentAt)
	if messageID.Valid {
		value := messageID.String
		audience.MessageID = &value
	}
	return &audience, nil
}

func loadAudienceQ(ctx context.Context, q queryer, sourceApp, createdByAuthSub, id string) (*Audience, error) {
	audience, err := scanAudience(q.QueryRowContext(ctx,
		audienceSelect+` WHERE a.id = $1 AND a.source_app = $2 AND a.created_by_auth_sub = $3`,
		id, sourceApp, createdByAuthSub))
	if err != nil {
		return nil, err
	}
	if audience == nil {
		return nil, ErrNotFound
	}
	return audience, nil
}

func loadAudienceByClientKeyQ(ctx context.Context, q queryer, sourceApp, createdByAuthSub, clientKey string) (*Audience, error) {
	audience, err := scanAudience(q.QueryRowContext(ctx,
		audienceSelect+` WHERE a.source_app = $1 AND a.created_by_auth_sub = $2 AND a.client_key = $3`,
		sourceApp, createdByAuthSub, clientKey))
	if err != nil {
		return nil, err
	}
	if audience == nil {
		return nil, nil
	}
	return audience, nil
}

// GetAudience returns one audience scoped to source_app and its creator.
func (s *Store) GetAudience(ctx context.Context, sourceApp, createdByAuthSub, id string) (*Audience, error) {
	return loadAudienceQ(ctx, s.db, sourceApp, createdByAuthSub, id)
}

// CreateOrGetAudience creates an explicit collecting audience, or returns the
// existing audience for (source_app, created_by_auth_sub, client_key) before
// cap accounting.
func (s *Store) CreateOrGetAudience(ctx context.Context, input CreateAudienceInput) (*Audience, bool, error) {
	input.Limits = normalizeConversationLimits(input.Limits)
	now := input.Now
	if now == 0 {
		now = input.Limits.nowOr()
	}
	if !visibleOpaque(input.SourceApp) {
		return nil, false, ErrInvalidRequest
	}
	if !visibleOpaque(input.CreatedByAuthSub) {
		return nil, false, ErrInvalidRequest
	}
	if input.ClientKey != nil && !visibleOpaque(*input.ClientKey) {
		return nil, false, ErrInvalidRequest
	}
	for {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return nil, false, err
		}
		if input.ClientKey != nil {
			existing, err := loadAudienceByClientKeyQ(ctx, tx, input.SourceApp, input.CreatedByAuthSub, *input.ClientKey)
			if err != nil {
				_ = tx.Rollback()
				return nil, false, err
			}
			if existing != nil {
				if err := tx.Commit(); err != nil {
					return nil, false, err
				}
				return existing, false, nil
			}
		}
		if input.Limits.MaxOpenAudiencesPerPrincipal > 0 {
			var open int
			if err := tx.QueryRowContext(ctx,
				`SELECT COUNT(*) FROM audiences
				 WHERE source_app = $1 AND created_by_auth_sub = $2
				   AND kind = 'explicit' AND state IN ('collecting', 'sealed')`,
				input.SourceApp, input.CreatedByAuthSub,
			).Scan(&open); err != nil {
				_ = tx.Rollback()
				return nil, false, err
			}
			if open >= input.Limits.MaxOpenAudiencesPerPrincipal {
				_ = tx.Rollback()
				return nil, false, ErrAudienceLimit
			}
		}
		audienceID := NewID()
		_, err = tx.ExecContext(ctx,
			`INSERT INTO audiences
			 (id, source_app, client_key, kind, group_id, membership_version,
			  state, target_count, created_by_auth_sub, created_at,
			  sealed_at, sent_at, updated_at)
			 VALUES ($1, $2, $3, 'explicit', NULL, NULL, 'collecting', NULL, $4, $5, NULL, NULL, $6)`,
			audienceID, input.SourceApp, nullString(input.ClientKey),
			input.CreatedByAuthSub, unixTimestamp(now), unixTimestamp(now),
		)
		if err != nil {
			_ = tx.Rollback()
			if input.ClientKey != nil && IsUniqueViolation(err) {
				continue
			}
			return nil, false, err
		}
		audience, err := loadAudienceQ(ctx, tx, input.SourceApp, input.CreatedByAuthSub, audienceID)
		if err != nil {
			_ = tx.Rollback()
			return nil, false, err
		}
		if err := tx.Commit(); err != nil {
			return nil, false, err
		}
		return audience, true, nil
	}
}

// AddAudienceEntries appends a bounded, de-duplicated batch of auth_sub
// entries to a collecting explicit audience under the cumulative recipient cap.
func (s *Store) AddAudienceEntries(ctx context.Context, input AudienceEntriesInput) (*AudienceEntriesResult, error) {
	input.Limits = normalizeConversationLimits(input.Limits)
	now := input.Now
	if now == 0 {
		now = input.Limits.nowOr()
	}
	maxBatch := input.Limits.MaxGroupBatchRecipients
	if len(input.Add) < 1 || len(input.Add) > maxBatch {
		return nil, ErrInvalidRequest
	}
	for _, authSub := range input.Add {
		if !visibleOpaque(authSub) {
			return nil, ErrInvalidRequest
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	audience, err := loadAudienceQ(ctx, tx, input.SourceApp, input.CreatedByAuthSub, input.AudienceID)
	if err != nil {
		return nil, err
	}
	if audience.State != AudienceStateCollecting {
		return nil, ErrInvalidState
	}
	existingCount := audience.EntryCount
	seen := map[string]bool{}
	unchanged := 0
	toInsert := []string{}
	for _, authSub := range input.Add {
		if seen[authSub] {
			unchanged++
			continue
		}
		seen[authSub] = true
		var exists bool
		if err := tx.QueryRowContext(ctx,
			`SELECT EXISTS (
				SELECT 1 FROM audience_entries WHERE audience_id = $1 AND auth_sub = $2
			)`, audience.ID, authSub,
		).Scan(&exists); err != nil {
			return nil, err
		}
		if exists {
			unchanged++
			continue
		}
		toInsert = append(toInsert, authSub)
	}
	if len(toInsert) == 0 {
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return &AudienceEntriesResult{
			Added: 0, Unchanged: unchanged, EntryCount: existingCount,
		}, nil
	}
	resulting := existingCount + len(toInsert)
	if err := checkAudienceEntryCap(resulting, input.Limits); err != nil {
		return nil, err
	}
	added := 0
	for _, authSub := range toInsert {
		res, err := tx.ExecContext(ctx,
			`INSERT INTO audience_entries (audience_id, auth_sub, added_at)
			 VALUES ($1, $2, $3)
			 ON CONFLICT(audience_id, auth_sub) DO NOTHING`,
			audience.ID, authSub, unixTimestamp(now),
		)
		if err != nil {
			return nil, err
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return nil, err
		}
		if affected == 1 {
			added++
		} else {
			unchanged++
		}
	}
	if added > 0 {
		if _, err := tx.ExecContext(ctx,
			`UPDATE audiences SET updated_at = $1
			 WHERE id = $2 AND source_app = $3 AND created_by_auth_sub = $4`,
			unixTimestamp(now), audience.ID, input.SourceApp, input.CreatedByAuthSub,
		); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &AudienceEntriesResult{
		Added: added, Unchanged: unchanged, EntryCount: existingCount + added,
	}, nil
}

func checkAudienceEntryCap(entryCount int, limits ConversationLimits) error {
	if entryCount > limits.GrantMaxRecipients {
		return ErrCapabilityScope
	}
	if entryCount > limits.RuntimeMaxGroupRecipients {
		return ErrRecipientLimit
	}
	return nil
}

// SealAudience freezes the service-counted target and is idempotent for
// sealed/sent audiences. A collecting audience is re-checked against the
// current grant/runtime entry cap before the transition.
func (s *Store) SealAudience(ctx context.Context, input AudienceSealInput) (*Audience, error) {
	input.Limits = normalizeConversationLimits(input.Limits)
	now := input.Now
	if now == 0 {
		now = input.Limits.nowOr()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	audience, err := loadAudienceQ(ctx, tx, input.SourceApp, input.CreatedByAuthSub, input.AudienceID)
	if err != nil {
		return nil, err
	}
	if audience.State == AudienceStateCollecting {
		count := audience.EntryCount
		if err := checkAudienceEntryCap(count, input.Limits); err != nil {
			return nil, err
		}
		res, err := tx.ExecContext(ctx,
			`UPDATE audiences
			 SET state = 'sealed', target_count = $1, sealed_at = $2, updated_at = $3
			 WHERE id = $4 AND source_app = $5 AND created_by_auth_sub = $6 AND state = 'collecting'`,
			count, unixTimestamp(now), unixTimestamp(now), audience.ID, input.SourceApp, input.CreatedByAuthSub,
		)
		if err != nil {
			return nil, err
		}
		changed, err := res.RowsAffected()
		if err != nil {
			return nil, err
		}
		if changed != 1 {
			return nil, ErrInvalidState
		}
		audience, err = loadAudienceQ(ctx, tx, input.SourceApp, input.CreatedByAuthSub, audience.ID)
		if err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return audience, nil
}

// DeleteAudience deletes a collecting or sealed explicit audience. Missing
// rows, other source apps, and other creators return ErrNotFound; the owner's
// sent audiences are invalid.
func (s *Store) DeleteAudience(ctx context.Context, sourceApp, createdByAuthSub, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx,
		`DELETE FROM audiences
		 WHERE id = $1 AND source_app = $2 AND created_by_auth_sub = $3 AND state IN ('collecting', 'sealed')`,
		id, sourceApp, createdByAuthSub,
	)
	if err != nil {
		return err
	}
	changed, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if changed == 0 {
		audience, err := loadAudienceQ(ctx, tx, sourceApp, createdByAuthSub, id)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				return ErrNotFound
			}
			return err
		}
		if audience.State == AudienceStateSent {
			return ErrInvalidState
		}
		return ErrNotFound
	}
	return tx.Commit()
}

// SendAudienceMessage checks idempotency before audience state inside one
// write transaction, then binds the sealed audience to one message and job.
func (s *Store) SendAudienceMessage(ctx context.Context, input AudienceMessageInput) (*ConversationResult, error) {
	input.Limits = normalizeConversationLimits(input.Limits)
	if input.Content.ContentProtection != ContentProtectionPlaintext {
		return nil, ErrContentProtectionUnsupported
	}
	if err := normalizeMessageContent(&input.Content, SenderKindUser); err != nil {
		return nil, err
	}
	now := input.Limits.nowOr()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	existing, err := existingConversationResult(ctx, tx, input.SourceApp, input.SenderPrincipal,
		input.IdempotencyKey, input.RequestHash, now)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		_ = tx.Rollback()
		return existing, nil
	}
	audience, err := loadAudienceQ(ctx, tx, input.SourceApp, input.SenderAuthSub, input.AudienceID)
	if err != nil {
		return nil, err
	}
	if audience.State != AudienceStateSealed || audience.TargetCount == nil {
		return nil, ErrInvalidState
	}
	target := *audience.TargetCount
	if target == 0 {
		return nil, ErrNoRecipients
	}
	recipientLimit, err := evaluateConversationBudget(target, false, input.Limits)
	if err != nil {
		return nil, err
	}
	if err := checkFanoutAdmission(ctx, tx, input.SenderPrincipal, target, input.Limits); err != nil {
		return nil, err
	}
	if err := s.evaluateModeration(messageModerationSegments(input.ModerationText, input.Content.SenderDisplayName)); err != nil {
		return nil, err
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE audiences
		 SET state = 'sent', sealed_at = COALESCE(sealed_at, $1), sent_at = $2, updated_at = $3
		 WHERE id = $4 AND source_app = $5 AND created_by_auth_sub = $6 AND state = 'sealed'`,
		unixTimestamp(now), unixTimestamp(now), unixTimestamp(now), audience.ID, input.SourceApp, input.SenderAuthSub,
	)
	if err != nil {
		return nil, err
	}
	changed, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if changed != 1 {
		return nil, ErrInvalidState
	}
	messageID := NewID()
	message := makeConversationMessage(messageID, input.SourceApp, input.SenderPrincipal,
		input.SenderAuthSub, input.IdempotencyKey, input.RequestHash, input.Content,
		nil, nil, nil, recipientLimit, now)
	if err := insertMessageRow(ctx, tx, message); err != nil {
		if IsUniqueViolation(err) {
			_ = tx.Rollback()
			return s.existingConversationAfterConflict(ctx, input.SourceApp, input.SenderPrincipal,
				input.IdempotencyKey, input.RequestHash, now)
		}
		return nil, err
	}
	if err := insertAudienceFanoutJob(ctx, tx, messageID, audience.ID, now); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	job, err := s.GetFanoutJob(ctx, messageID)
	if err != nil {
		return nil, err
	}
	return &ConversationResult{Message: &message, Fanout: job}, nil
}
