package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

func (s *Store) moderationWarningSummaryQ(ctx context.Context, q queryer, authSub string) (ModerationWarningSummary, error) {
	var summary ModerationWarningSummary
	err := q.QueryRowContext(ctx,
		`SELECT COUNT(*),
		        COALESCE(SUM(CASE WHEN acknowledged_at IS NULL AND revoked_at IS NULL THEN 1 ELSE 0 END), 0),
		        COALESCE(SUM(CASE WHEN acknowledged_at IS NOT NULL THEN 1 ELSE 0 END), 0),
		        COALESCE(SUM(CASE WHEN revoked_at IS NOT NULL THEN 1 ELSE 0 END), 0)
		 FROM moderation_warnings WHERE auth_sub = $1`, authSub,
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
		 FROM moderation_warnings WHERE auth_sub = $1`, authSub,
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
		 WHERE auth_sub = $1 AND banned_until > $2`, authSub, unixTimestamp(now)))
	if err != nil {
		return nil, err
	}
	summary, err := s.moderationWarningSummaryQ(ctx, tx, authSub)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx,
		`SELECT `+moderationWarningColumns+` FROM moderation_warnings
		 WHERE auth_sub = $1 ORDER BY created_at DESC, id DESC LIMIT $2`,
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
         CASE WHEN banned_until > $1 THEN 1 ELSE 0 END AS is_active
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
	args := []any{unixTimestamp(now)}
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
		where += fmt.Sprintf(" AND total_warnings >= $%d", len(args)+1)
		args = append(args, query.MinWarnings)
	}
	if query.AuthSubs != nil {
		placeholders := make([]string, 0, len(query.AuthSubs))
		for _, authSub := range query.AuthSubs {
			placeholders = append(placeholders, fmt.Sprintf("$%d", len(args)+1))
			args = append(args, authSub)
		}
		where += " AND auth_sub IN (" + strings.Join(placeholders, ",") + ")"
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
	limitIdx := len(args) + 1
	offsetIdx := len(args) + 2
	dataSQL := directoryCTE + ` SELECT auth_sub, ban_active, banned_until, reason, issued_by, issued_at, updated_at,
       unack_warnings, total_warnings, last_warning_at, last_banned_at
  FROM combined` + where +
		fmt.Sprintf(` ORDER BY (%s IS NULL) ASC, %s %s, auth_sub ASC
  LIMIT $%d OFFSET $%d`, sortColumn, sortColumn, direction, limitIdx, offsetIdx)
	dataArgs := append(append([]any{}, args...), query.Limit, query.Offset)
	rows, err := tx.QueryContext(ctx, dataSQL, dataArgs...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var (
			user          ModerationDirectoryUser
			banActive     int
			bannedUntil   sql.NullTime
			reason        sql.NullString
			issuedBy      sql.NullString
			issuedAt      sql.NullTime
			updatedAt     sql.NullTime
			lastWarningAt sql.NullTime
			lastBannedAt  sql.NullTime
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
				BannedUntil: bannedUntil.Time.Unix(),
				IssuedBy:    issuedBy.String,
			}
			if issuedAt.Valid {
				ban.IssuedAt = issuedAt.Time.Unix()
			}
			if updatedAt.Valid {
				ban.UpdatedAt = updatedAt.Time.Unix()
			}
			if reason.Valid {
				value := reason.String
				ban.Reason = &value
			}
			user.ActiveBan = ban
		}
		user.LastWarningAt = nullableTimeUnix(lastWarningAt)
		user.LastBannedAt = nullableTimeUnix(lastBannedAt)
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
