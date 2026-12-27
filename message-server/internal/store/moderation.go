package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/rwgriffithv/web-deploy-env/message-server/internal/moderation"
)

const (
	ModerationEventWarningIssued   = "warning_issued"
	ModerationEventWarningRevoked  = "warning_revoked"
	ModerationEventBanIssued       = "ban_issued"
	ModerationEventBanLifted       = "ban_lifted"
	ModerationEventLexiconReplaced = "lexicon_replaced"

	ServiceModerationActor = "service:api"

	MaxWarningReasonBytes    = 256
	MaxBanDurationSeconds    = 315360000
	MaxAdminWarningList      = 100
	MaxActiveWarningList     = 100
	MaxModerationEventPage   = 100
	DefaultDirectoryPageSize = 20
	MaxDirectoryPageSize     = 100
	MaxDirectoryOffset       = 1000000
	MaxDirectoryMinWarnings  = 1000000
)

// ModerationLexicon is the stored block-term list current shape plus its CAS
// revision.
type ModerationLexicon struct {
	Revision  int      `json:"revision"`
	UpdatedAt int64    `json:"updatedAt"`
	UpdatedBy string   `json:"-"`
	Terms     []string `json:"terms"`
}

type ModerationWarning struct {
	ID             string
	AuthSub        string
	Reason         string
	IssuedBy       string
	CreatedAt      int64
	AcknowledgedAt *int64
	RevokedAt      *int64
	RevokedBy      *string
}

type ModerationBan struct {
	AuthSub     string
	BannedUntil int64
	Reason      *string
	IssuedBy    string
	IssuedAt    int64
	UpdatedAt   int64
}

type ModerationEvent struct {
	Seq       int64
	Kind      string
	AuthSub   *string
	Actor     string
	Detail    *string
	CreatedAt int64
}

type ModerationWarningSummary struct {
	Active       int `json:"active"`
	Acknowledged int `json:"acknowledged"`
	Revoked      int `json:"revoked"`
	Total        int `json:"total"`
}

type ModerationUserSummary struct {
	AuthSub                string
	ActiveBan              *ModerationBan
	UnacknowledgedWarnings int
	TotalWarnings          int
}

type ModerationUserDetail struct {
	AuthSub        string
	ActiveBan      *ModerationBan
	Warnings       []ModerationWarning
	WarningSummary ModerationWarningSummary
}

type ModerationDirectoryQuery struct {
	// AuthSubs filters the directory to the listed auth subjects. A nil slice
	// applies no auth-sub filter; a non-nil empty slice matches no users.
	AuthSubs      []string
	Limit         int
	Offset        int
	BanStatus     string
	WarningStatus string
	MinWarnings   int
	Sort          string
	Direction     string
}

type ModerationDirectoryUser struct {
	AuthSub                string
	ActiveBan              *ModerationBan
	UnacknowledgedWarnings int
	TotalWarnings          int
	LastWarningAt          *int64
	LastBannedAt           *int64
}

type ModerationDirectoryPage struct {
	Users  []ModerationDirectoryUser
	Total  int
	Limit  int
	Offset int
}

func validModerationAuthSub(value string) bool {
	if value == "" || len(value) > 128 || !utf8.ValidString(value) {
		return false
	}
	for _, r := range value {
		if unicode.IsSpace(r) || unicode.IsControl(r) || !unicode.IsPrint(r) {
			return false
		}
	}
	return true
}

func validModerationActor(value string) bool {
	if value == "" || len(value) > 160 || strings.TrimSpace(value) != value || !utf8.ValidString(value) {
		return false
	}
	for _, r := range value {
		if unicode.IsSpace(r) || unicode.IsControl(r) || !unicode.IsPrint(r) {
			return false
		}
	}
	return true
}

func normalizeModerationReason(raw string) (string, error) {
	if !utf8.ValidString(raw) {
		return "", ErrInvalidReason
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > MaxWarningReasonBytes {
		return "", ErrInvalidReason
	}
	for _, r := range trimmed {
		if unicode.IsControl(r) {
			return "", ErrInvalidReason
		}
	}
	return trimmed, nil
}

func normalizeOptionalModerationReason(raw *string) (*string, error) {
	if raw == nil {
		return nil, nil
	}
	clean, err := normalizeModerationReason(*raw)
	if err != nil {
		return nil, err
	}
	return &clean, nil
}

func (s *Store) initModeration(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx,
		`INSERT OR IGNORE INTO moderation_lexicon (id, revision, updated_at, updated_by)
		 VALUES (1, 1, 0, 'system:initial')`,
	); err != nil {
		return err
	}
	lexicon, err := s.loadModerationLexicon(ctx)
	if err != nil {
		return err
	}
	s.lexicon.Store(lexicon)
	return nil
}

func (s *Store) loadModerationLexicon(ctx context.Context) (*moderation.Lexicon, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT raw_term FROM moderation_terms ORDER BY term ASC`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	terms := []string{}
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		terms = append(terms, raw)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	lexicon, err := moderation.Compile(terms)
	if err != nil {
		return nil, ErrInvalidLexicon
	}
	return lexicon, nil
}

func (s *Store) currentLexicon() *moderation.Lexicon {
	return s.lexicon.Load()
}

// GetLexicon returns the stored lexicon metadata and raw terms.
func (s *Store) GetLexicon(ctx context.Context) (*ModerationLexicon, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	var meta ModerationLexicon
	if err := tx.QueryRowContext(ctx,
		`SELECT revision, updated_at, updated_by FROM moderation_lexicon WHERE id = 1`,
	).Scan(&meta.Revision, &meta.UpdatedAt, &meta.UpdatedBy); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx,
		`SELECT raw_term FROM moderation_terms ORDER BY term ASC`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	meta.Terms = []string{}
	for rows.Next() {
		var term string
		if err := rows.Scan(&term); err != nil {
			return nil, err
		}
		meta.Terms = append(meta.Terms, term)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &meta, nil
}

// ReplaceLexicon validates and compiles the full replacement before a CAS
// transaction updates lexical rows and appends one audit event, then swaps
// the live matcher.
func (s *Store) ReplaceLexicon(ctx context.Context, expectedRevision int, terms []string, actor string, now int64) (*ModerationLexicon, error) {
	if !validModerationActor(actor) {
		return nil, ErrInvalidRequest
	}
	if expectedRevision < 1 {
		return nil, ErrInvalidLexicon
	}
	compiled, err := moderation.Compile(terms)
	if err != nil {
		return nil, ErrInvalidLexicon
	}
	if now == 0 {
		now = nowUnix()
	}
	entries := compiled.Entries()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	var current int
	if err := tx.QueryRowContext(ctx,
		`SELECT revision FROM moderation_lexicon WHERE id = 1`,
	).Scan(&current); err != nil {
		return nil, err
	}
	if current != expectedRevision {
		return nil, ErrLexiconConflict
	}
	revision := current + 1
	if _, err := tx.ExecContext(ctx,
		`UPDATE moderation_lexicon SET revision = ?, updated_at = ?, updated_by = ? WHERE id = 1`,
		revision, now, actor,
	); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM moderation_terms`); err != nil {
		return nil, err
	}
	statement, err := tx.PrepareContext(ctx,
		`INSERT INTO moderation_terms (term, raw_term) VALUES (?, ?)`)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if _, err := statement.ExecContext(ctx, entry.Normalized, entry.Raw); err != nil {
			_ = statement.Close()
			return nil, err
		}
	}
	if err := statement.Close(); err != nil {
		return nil, err
	}
	detail := "revision=" + itoa(revision) + " terms=" + itoa(len(entries))
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO moderation_events (kind, auth_sub, actor, detail, created_at)
		 VALUES (?, NULL, ?, ?, ?)`,
		ModerationEventLexiconReplaced, actor, detail, now,
	); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	s.lexicon.Store(compiled)
	apiTerms := make([]string, 0, len(entries))
	for _, entry := range entries {
		apiTerms = append(apiTerms, entry.Raw)
	}
	return &ModerationLexicon{
		Revision: revision, UpdatedAt: now, UpdatedBy: actor, Terms: apiTerms,
	}, nil
}

func itoa(value int) string {
	if value == 0 {
		return "0"
	}
	negative := value < 0
	if negative {
		value = -value
	}
	var buf [20]byte
	index := len(buf)
	for value > 0 {
		index--
		buf[index] = byte('0' + value%10)
		value /= 10
	}
	if negative {
		index--
		buf[index] = '-'
	}
	return string(buf[index:])
}

const moderationWarningColumns = `id, auth_sub, reason, issued_by, created_at,
	acknowledged_at, revoked_at, revoked_by`

func scanModerationWarning(row interface{ Scan(dest ...any) error }) (*ModerationWarning, error) {
	var (
		warning   ModerationWarning
		ackAt     sql.NullInt64
		revokedAt sql.NullInt64
		revokedBy sql.NullString
	)
	if err := row.Scan(
		&warning.ID, &warning.AuthSub, &warning.Reason,
		&warning.IssuedBy, &warning.CreatedAt,
		&ackAt, &revokedAt, &revokedBy,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	if ackAt.Valid {
		value := ackAt.Int64
		warning.AcknowledgedAt = &value
	}
	if revokedAt.Valid {
		value := revokedAt.Int64
		warning.RevokedAt = &value
	}
	if revokedBy.Valid {
		value := revokedBy.String
		warning.RevokedBy = &value
	}
	return &warning, nil
}

func insertModerationWarningTx(ctx context.Context, tx *sql.Tx, authSub, reason, issuedBy string,
	now int64) (*ModerationWarning, error) {
	warning := &ModerationWarning{
		ID:        NewID(),
		AuthSub:   authSub,
		Reason:    reason,
		IssuedBy:  issuedBy,
		CreatedAt: now,
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO moderation_warnings
		 (id, auth_sub, reason, issued_by, created_at, acknowledged_at, revoked_at, revoked_by)
		 VALUES (?, ?, ?, ?, ?, NULL, NULL, NULL)`,
		warning.ID, warning.AuthSub, warning.Reason, warning.IssuedBy, warning.CreatedAt,
	); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO moderation_events (kind, auth_sub, actor, detail, created_at)
		 VALUES (?, ?, ?, NULL, ?)`,
		ModerationEventWarningIssued, authSub, issuedBy, now,
	); err != nil {
		return nil, err
	}
	return warning, nil
}

func (s *Store) CreateManualWarning(ctx context.Context, authSub, reason, actor string, now int64) (*ModerationWarning, error) {
	if !validModerationAuthSub(authSub) || !validModerationActor(actor) {
		return nil, ErrInvalidRequest
	}
	cleanReason, err := normalizeModerationReason(reason)
	if err != nil {
		return nil, err
	}
	if now == 0 {
		now = nowUnix()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	warning, err := insertModerationWarningTx(ctx, tx, authSub, cleanReason, actor, now)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return warning, nil
}

func (s *Store) ListActiveWarnings(ctx context.Context, authSub string) ([]ModerationWarning, error) {
	if !validModerationAuthSub(authSub) {
		return nil, ErrInvalidRequest
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+moderationWarningColumns+` FROM moderation_warnings
		 WHERE auth_sub = ? AND acknowledged_at IS NULL AND revoked_at IS NULL
		 ORDER BY created_at DESC, id DESC LIMIT ?`,
		authSub, MaxActiveWarningList,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	warnings := []ModerationWarning{}
	for rows.Next() {
		warning, err := scanModerationWarning(rows)
		if err != nil {
			return nil, err
		}
		warnings = append(warnings, *warning)
	}
	return warnings, rows.Err()
}

func (s *Store) ListUserWarnings(ctx context.Context, authSub string) ([]ModerationWarning, error) {
	if !validModerationAuthSub(authSub) {
		return nil, ErrInvalidRequest
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+moderationWarningColumns+` FROM moderation_warnings
		 WHERE auth_sub = ? ORDER BY created_at DESC, id DESC LIMIT ?`,
		authSub, MaxAdminWarningList,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	warnings := []ModerationWarning{}
	for rows.Next() {
		warning, err := scanModerationWarning(rows)
		if err != nil {
			return nil, err
		}
		warnings = append(warnings, *warning)
	}
	return warnings, rows.Err()
}

func (s *Store) AcknowledgeWarning(ctx context.Context, authSub, warningID string, now int64) error {
	if !validModerationAuthSub(authSub) || warningID == "" || len(warningID) > 128 {
		return ErrNotFound
	}
	if now == 0 {
		now = nowUnix()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	warning, err := scanModerationWarning(tx.QueryRowContext(ctx,
		`SELECT `+moderationWarningColumns+` FROM moderation_warnings
		 WHERE id = ? AND auth_sub = ?`, warningID, authSub))
	if err != nil {
		return err
	}
	if warning == nil || warning.RevokedAt != nil {
		return ErrNotFound
	}
	if warning.AcknowledgedAt == nil {
		if _, err := tx.ExecContext(ctx,
			`UPDATE moderation_warnings SET acknowledged_at = ? WHERE id = ? AND auth_sub = ?`,
			now, warningID, authSub,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) RevokeWarning(ctx context.Context, authSub, warningID, actor string, now int64) (*ModerationWarning, error) {
	if !validModerationAuthSub(authSub) || !validModerationActor(actor) {
		return nil, ErrInvalidRequest
	}
	if warningID == "" || len(warningID) > 128 {
		return nil, ErrNotFound
	}
	if now == 0 {
		now = nowUnix()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	warning, err := scanModerationWarning(tx.QueryRowContext(ctx,
		`SELECT `+moderationWarningColumns+` FROM moderation_warnings
		 WHERE id = ? AND auth_sub = ?`, warningID, authSub))
	if err != nil {
		return nil, err
	}
	if warning == nil {
		return nil, ErrNotFound
	}
	if warning.RevokedAt != nil || warning.AcknowledgedAt != nil {
		return nil, ErrWarningNotActive
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE moderation_warnings SET revoked_at = ?, revoked_by = ?
		 WHERE id = ? AND auth_sub = ?`, now, actor, warningID, authSub,
	); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO moderation_events (kind, auth_sub, actor, detail, created_at)
		 VALUES (?, ?, ?, NULL, ?)`,
		ModerationEventWarningRevoked, authSub, actor, now,
	); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	warning.RevokedAt = &now
	warning.RevokedBy = &actor
	return warning, nil
}

const moderationBanColumns = `auth_sub, banned_until, reason, issued_by, issued_at, updated_at`

func scanModerationBan(row interface{ Scan(dest ...any) error }) (*ModerationBan, error) {
	var (
		ban    ModerationBan
		reason sql.NullString
	)
	if err := row.Scan(&ban.AuthSub, &ban.BannedUntil, &reason, &ban.IssuedBy,
		&ban.IssuedAt, &ban.UpdatedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	if reason.Valid {
		value := reason.String
		ban.Reason = &value
	}
	return &ban, nil
}

func (s *Store) GetActiveBan(ctx context.Context, authSub string, now int64) (*ModerationBan, error) {
	if !validModerationAuthSub(authSub) {
		return nil, ErrInvalidRequest
	}
	if now == 0 {
		now = nowUnix()
	}
	return scanModerationBan(s.db.QueryRowContext(ctx,
		`SELECT `+moderationBanColumns+` FROM moderation_bans
		 WHERE auth_sub = ? AND banned_until > ?`, authSub, now))
}

func (s *Store) BanUser(ctx context.Context, authSub string, durationSeconds int, reason *string, actor string, now int64) (*ModerationBan, error) {
	if !validModerationAuthSub(authSub) {
		return nil, ErrInvalidRequest
	}
	if durationSeconds < 1 || durationSeconds > MaxBanDurationSeconds {
		return nil, ErrInvalidDuration
	}
	if !validModerationActor(actor) {
		return nil, ErrInvalidRequest
	}
	cleanReason, err := normalizeOptionalModerationReason(reason)
	if err != nil {
		return nil, err
	}
	if now == 0 {
		now = nowUnix()
	}
	bannedUntil := now + int64(durationSeconds)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO moderation_bans
		 (auth_sub, banned_until, reason, issued_by, issued_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT(auth_sub) DO UPDATE SET
		   banned_until = excluded.banned_until,
		   reason = excluded.reason,
		   issued_by = excluded.issued_by,
		   issued_at = excluded.issued_at,
		   updated_at = excluded.updated_at`,
		authSub, bannedUntil, nullString(cleanReason), actor, now, now,
	); err != nil {
		return nil, err
	}
	detail := "durationSeconds=" + itoa(durationSeconds)
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO moderation_events (kind, auth_sub, actor, detail, created_at)
		 VALUES (?, ?, ?, ?, ?)`,
		ModerationEventBanIssued, authSub, actor, detail, now,
	); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &ModerationBan{
		AuthSub: authSub, BannedUntil: bannedUntil, Reason: cleanReason,
		IssuedBy: actor, IssuedAt: now, UpdatedAt: now,
	}, nil
}

func (s *Store) UnbanUser(ctx context.Context, authSub, actor string, now int64) error {
	if !validModerationAuthSub(authSub) || !validModerationActor(actor) {
		return ErrInvalidRequest
	}
	if now == 0 {
		now = nowUnix()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var bannedUntil int64
	if err := tx.QueryRowContext(ctx,
		`SELECT banned_until FROM moderation_bans WHERE auth_sub = ?`, authSub,
	).Scan(&bannedUntil); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrUserNotBanned
		}
		return err
	}
	if bannedUntil <= now {
		return ErrUserNotBanned
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM moderation_bans WHERE auth_sub = ?`, authSub,
	); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO moderation_events (kind, auth_sub, actor, detail, created_at)
		 VALUES (?, ?, ?, NULL, ?)`,
		ModerationEventBanLifted, authSub, actor, now,
	); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) moderationWarningSummaryQ(ctx context.Context, q queryer, authSub string) (ModerationWarningSummary, error) {
	var summary ModerationWarningSummary
	err := q.QueryRowContext(ctx,
		`SELECT COUNT(*),
		        COALESCE(SUM(CASE WHEN acknowledged_at IS NULL AND revoked_at IS NULL THEN 1 ELSE 0 END), 0),
		        COALESCE(SUM(CASE WHEN acknowledged_at IS NOT NULL THEN 1 ELSE 0 END), 0),
		        COALESCE(SUM(CASE WHEN revoked_at IS NOT NULL THEN 1 ELSE 0 END), 0)
		 FROM moderation_warnings WHERE auth_sub = ?`, authSub,
	).Scan(&summary.Total, &summary.Active, &summary.Acknowledged, &summary.Revoked)
	return summary, err
}

func (s *Store) ModerationUserSummary(ctx context.Context, authSub string, now int64) (ModerationUserSummary, error) {
	if !validModerationAuthSub(authSub) {
		return ModerationUserSummary{}, ErrInvalidRequest
	}
	if now == 0 {
		now = nowUnix()
	}
	ban, err := s.GetActiveBan(ctx, authSub, now)
	if err != nil {
		return ModerationUserSummary{}, err
	}
	summary := ModerationUserSummary{AuthSub: authSub, ActiveBan: ban}
	err = s.db.QueryRowContext(ctx,
		`SELECT COUNT(*),
		        COALESCE(SUM(CASE WHEN acknowledged_at IS NULL AND revoked_at IS NULL THEN 1 ELSE 0 END), 0)
		 FROM moderation_warnings WHERE auth_sub = ?`, authSub,
	).Scan(&summary.TotalWarnings, &summary.UnacknowledgedWarnings)
	if err != nil {
		return ModerationUserSummary{}, err
	}
	return summary, nil
}

func (s *Store) ModerationSummaries(ctx context.Context, authSubs []string, now int64) ([]ModerationUserSummary, error) {
	if len(authSubs) > MaxAdminWarningList {
		return nil, ErrInvalidRequest
	}
	if now == 0 {
		now = nowUnix()
	}
	summaries := make([]ModerationUserSummary, 0, len(authSubs))
	for _, authSub := range authSubs {
		summary, err := s.ModerationUserSummary(ctx, authSub, now)
		if err != nil {
			return nil, err
		}
		summaries = append(summaries, summary)
	}
	return summaries, nil
}

func (s *Store) ModerationUserDetail(ctx context.Context, authSub string, now int64) (*ModerationUserDetail, error) {
	if !validModerationAuthSub(authSub) {
		return nil, ErrInvalidRequest
	}
	if now == 0 {
		now = nowUnix()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	ban, err := scanModerationBan(tx.QueryRowContext(ctx,
		`SELECT `+moderationBanColumns+` FROM moderation_bans
		 WHERE auth_sub = ? AND banned_until > ?`, authSub, now))
	if err != nil {
		return nil, err
	}
	summary, err := s.moderationWarningSummaryQ(ctx, tx, authSub)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx,
		`SELECT `+moderationWarningColumns+` FROM moderation_warnings
		 WHERE auth_sub = ? ORDER BY created_at DESC, id DESC LIMIT ?`,
		authSub, MaxAdminWarningList,
	)
	if err != nil {
		return nil, err
	}
	warnings := []ModerationWarning{}
	for rows.Next() {
		warning, err := scanModerationWarning(rows)
		if err != nil {
			_ = rows.Close()
			return nil, err
		}
		warnings = append(warnings, *warning)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &ModerationUserDetail{
		AuthSub: authSub, ActiveBan: ban, Warnings: warnings, WarningSummary: summary,
	}, nil
}

func scanModerationEvent(row interface{ Scan(dest ...any) error }) (*ModerationEvent, error) {
	var (
		event   ModerationEvent
		authSub sql.NullString
		detail  sql.NullString
	)
	if err := row.Scan(&event.Seq, &event.Kind, &authSub, &event.Actor,
		&detail, &event.CreatedAt); err != nil {
		return nil, err
	}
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
			 FROM moderation_events WHERE seq < ? ORDER BY seq DESC LIMIT ?`,
			cursor.Seq, limit+1,
		)
	} else {
		rows, err = s.db.QueryContext(ctx,
			`SELECT seq, kind, auth_sub, actor, detail, created_at
			 FROM moderation_events ORDER BY seq DESC LIMIT ?`, limit+1,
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

func validDirectoryBanStatus(value string) bool {
	return value == "any" || value == "active" || value == "none"
}

func validDirectoryWarningStatus(value string) bool {
	return value == "any" || value == "active" || value == "none"
}

func validDirectorySort(value string) bool {
	switch value {
	case "last_warning", "total_warnings", "unacknowledged_warnings", "last_ban", "ban_expiry":
		return true
	default:
		return false
	}
}

func validDirectoryDirection(value string) bool {
	return value == "asc" || value == "desc"
}

// ModerationDirectory returns a bounded, filtered, sorted page of moderated
// users (users with at least one non-revoked warning or an active ban). The
// count and page queries share one read transaction and one captured now.
func (s *Store) ModerationDirectory(ctx context.Context, query ModerationDirectoryQuery, now int64) (*ModerationDirectoryPage, error) {
	if query.BanStatus == "" {
		query.BanStatus = "any"
	}
	if query.WarningStatus == "" {
		query.WarningStatus = "any"
	}
	if query.Sort == "" {
		query.Sort = "last_warning"
	}
	if query.Direction == "" {
		query.Direction = "desc"
	}
	if query.Limit < 1 || query.Limit > MaxDirectoryPageSize ||
		query.Offset < 0 || query.Offset > MaxDirectoryOffset ||
		!validDirectoryBanStatus(query.BanStatus) ||
		!validDirectoryWarningStatus(query.WarningStatus) ||
		query.MinWarnings < 0 || query.MinWarnings > MaxDirectoryMinWarnings ||
		!validDirectorySort(query.Sort) ||
		!validDirectoryDirection(query.Direction) {
		return nil, ErrInvalidRequest
	}
	if len(query.AuthSubs) > MaxAdminWarningList {
		return nil, ErrInvalidRequest
	}
	seenSubs := make(map[string]bool, len(query.AuthSubs))
	for _, authSub := range query.AuthSubs {
		if !validModerationAuthSub(authSub) || seenSubs[authSub] {
			return nil, ErrInvalidRequest
		}
		seenSubs[authSub] = true
	}
	if now == 0 {
		now = nowUnix()
	}
	page := &ModerationDirectoryPage{
		Users: []ModerationDirectoryUser{}, Total: 0, Limit: query.Limit, Offset: query.Offset,
	}
	if query.AuthSubs != nil && len(query.AuthSubs) == 0 {
		return page, nil
	}

	const directoryCTE = `WITH warning_stats AS (
  SELECT auth_sub,
         COUNT(*) AS total_warnings,
         COALESCE(SUM(CASE WHEN acknowledged_at IS NULL AND revoked_at IS NULL THEN 1 ELSE 0 END), 0) AS unack_warnings,
         MAX(created_at) AS last_warning_at,
         COALESCE(SUM(CASE WHEN revoked_at IS NULL THEN 1 ELSE 0 END), 0) AS non_revoked_warnings
  FROM moderation_warnings
  GROUP BY auth_sub
),
ban_rows AS (
  SELECT auth_sub, banned_until, reason, issued_by, issued_at, updated_at,
         CASE WHEN banned_until > ? THEN 1 ELSE 0 END AS is_active
  FROM moderation_bans
),
ban_events AS (
  SELECT auth_sub, MAX(created_at) AS last_ban_event_at
  FROM moderation_events
  WHERE kind = 'ban_issued' AND auth_sub IS NOT NULL
  GROUP BY auth_sub
),
base AS (
  SELECT auth_sub FROM warning_stats WHERE non_revoked_warnings > 0
  UNION
  SELECT auth_sub FROM ban_rows WHERE is_active = 1
),
combined AS (
  SELECT b.auth_sub AS auth_sub,
         COALESCE(w.total_warnings, 0) AS total_warnings,
         COALESCE(w.unack_warnings, 0) AS unack_warnings,
         w.last_warning_at AS last_warning_at,
         COALESCE(br.is_active, 0) AS ban_active,
         CASE WHEN COALESCE(br.is_active, 0) = 1 THEN br.banned_until ELSE NULL END AS active_ban_until,
         br.banned_until AS banned_until,
         br.reason AS reason,
         br.issued_by AS issued_by,
         br.issued_at AS issued_at,
         br.updated_at AS updated_at,
         CASE
           WHEN br.issued_at IS NULL THEN be.last_ban_event_at
           WHEN be.last_ban_event_at IS NULL THEN br.issued_at
           WHEN br.issued_at >= be.last_ban_event_at THEN br.issued_at
           ELSE be.last_ban_event_at
         END AS last_banned_at
  FROM base b
  LEFT JOIN warning_stats w ON w.auth_sub = b.auth_sub
  LEFT JOIN ban_rows br ON br.auth_sub = b.auth_sub
  LEFT JOIN ban_events be ON be.auth_sub = b.auth_sub
)`

	where := " WHERE 1 = 1"
	args := []any{now}
	switch query.BanStatus {
	case "active":
		where += " AND ban_active = 1"
	case "none":
		where += " AND ban_active = 0"
	}
	switch query.WarningStatus {
	case "active":
		where += " AND unack_warnings > 0"
	case "none":
		where += " AND unack_warnings = 0"
	}
	if query.MinWarnings > 0 {
		where += " AND total_warnings >= ?"
		args = append(args, query.MinWarnings)
	}
	if query.AuthSubs != nil {
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(query.AuthSubs)), ",")
		where += " AND auth_sub IN (" + placeholders + ")"
		for _, authSub := range query.AuthSubs {
			args = append(args, authSub)
		}
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	if err := tx.QueryRowContext(ctx,
		directoryCTE+" SELECT COUNT(*) FROM combined"+where, args...,
	).Scan(&page.Total); err != nil {
		return nil, err
	}
	if page.Total == 0 {
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return page, nil
	}

	sortColumn := map[string]string{
		"last_warning":            "last_warning_at",
		"total_warnings":          "total_warnings",
		"unacknowledged_warnings": "unack_warnings",
		"last_ban":                "last_banned_at",
		"ban_expiry":              "active_ban_until",
	}[query.Sort]
	direction := "ASC"
	if query.Direction == "desc" {
		direction = "DESC"
	}
	dataSQL := directoryCTE + ` SELECT auth_sub, ban_active, banned_until, reason, issued_by, issued_at, updated_at,
       unack_warnings, total_warnings, last_warning_at, last_banned_at
  FROM combined` + where +
		` ORDER BY (` + sortColumn + ` IS NULL) ASC, ` + sortColumn + ` ` + direction + `, auth_sub ASC
  LIMIT ? OFFSET ?`
	dataArgs := append(append([]any{}, args...), query.Limit, query.Offset)
	rows, err := tx.QueryContext(ctx, dataSQL, dataArgs...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var (
			user          ModerationDirectoryUser
			banActive     int
			bannedUntil   sql.NullInt64
			reason        sql.NullString
			issuedBy      sql.NullString
			issuedAt      sql.NullInt64
			updatedAt     sql.NullInt64
			lastWarningAt sql.NullInt64
			lastBannedAt  sql.NullInt64
		)
		if err := rows.Scan(
			&user.AuthSub, &banActive, &bannedUntil, &reason, &issuedBy, &issuedAt, &updatedAt,
			&user.UnacknowledgedWarnings, &user.TotalWarnings,
			&lastWarningAt, &lastBannedAt,
		); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if banActive == 1 && bannedUntil.Valid {
			ban := &ModerationBan{
				AuthSub:     user.AuthSub,
				BannedUntil: bannedUntil.Int64,
				IssuedBy:    issuedBy.String,
				IssuedAt:    issuedAt.Int64,
				UpdatedAt:   updatedAt.Int64,
			}
			if reason.Valid {
				value := reason.String
				ban.Reason = &value
			}
			user.ActiveBan = ban
		}
		if lastWarningAt.Valid {
			value := lastWarningAt.Int64
			user.LastWarningAt = &value
		}
		if lastBannedAt.Valid {
			value := lastBannedAt.Int64
			user.LastBannedAt = &value
		}
		page.Users = append(page.Users, user)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return page, nil
}
