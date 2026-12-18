package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// UploadState is one durable state of an upload session.
type UploadState string

const (
	UploadActive    UploadState = "active"
	UploadCompleted UploadState = "completed"
	UploadFailed    UploadState = "failed"
	UploadAborted   UploadState = "aborted"
	UploadExpired   UploadState = "expired"
)

func (s UploadState) Valid() bool {
	return s == UploadActive || s == UploadCompleted || s == UploadFailed ||
		s == UploadAborted || s == UploadExpired
}

func (s UploadState) Terminal() bool {
	return s.Valid() && s != UploadActive
}

var (
	// ErrUploadGrantReused reports a duplicate capability jti binding, even if
	// the original upload is already terminal.
	ErrUploadGrantReused = errors.New("upload grant reused")
	// ErrUploadSessionNotActive reports that a completion did not find an
	// active session to transition.
	ErrUploadSessionNotActive = errors.New("upload session is not active")
)

// ActiveUploadLimitError reports a per-principal or global active-session cap.
// EarliestExpiry is the earliest expiry among the qualifying active rows.
type ActiveUploadLimitError struct {
	Scope          string
	EarliestExpiry time.Time
}

func (e *ActiveUploadLimitError) Error() string {
	return "active upload limit reached: " + e.Scope
}

// UploadSession is one durable upload ledger row.
type UploadSession struct {
	UploadID      string      `json:"uploadId"`
	GrantJTI      *string     `json:"grantJti,omitempty"`
	Principal     string      `json:"principal"`
	DeclaredBytes int64       `json:"declaredBytes"`
	BytesReceived int64       `json:"bytesReceived"`
	State         UploadState `json:"state"`
	CreatedAt     string      `json:"createdAt"`
	UpdatedAt     string      `json:"updatedAt"`
}

const uploadSessionColumns = `upload_id, grant_jti, principal, declared_bytes,
	bytes_received, state, created_at, updated_at`

const uploadTimestampLayout = "2006-01-02T15:04:05.000Z"

func formatUploadTimestamp(value time.Time) string {
	return value.UTC().Format(uploadTimestampLayout)
}

// ParseUploadTimestamp parses the media store's UTC millisecond timestamp.
func ParseUploadTimestamp(value string) (time.Time, error) {
	parsed, err := time.Parse(uploadTimestampLayout, value)
	if err != nil {
		return time.Time{}, fmt.Errorf("parse upload timestamp %q: %w", value, err)
	}
	return parsed.UTC(), nil
}

// CreatedTime returns the session creation timestamp.
func (session *UploadSession) CreatedTime() (time.Time, error) {
	return ParseUploadTimestamp(session.CreatedAt)
}

// ExpiresAt returns the creation-based expiration time for a session.
func (session *UploadSession) ExpiresAt(expiration time.Duration) (time.Time, error) {
	created, err := session.CreatedTime()
	if err != nil {
		return time.Time{}, err
	}
	return created.Add(expiration), nil
}

func scanUploadSession(row rowScanner) (*UploadSession, error) {
	var (
		session  UploadSession
		grantJTI sql.NullString
		state    string
	)
	if err := row.Scan(
		&session.UploadID, &grantJTI, &session.Principal, &session.DeclaredBytes,
		&session.BytesReceived, &state, &session.CreatedAt, &session.UpdatedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	session.GrantJTI = stringPtrFromNull(grantJTI)
	session.State = UploadState(state)
	return &session, nil
}

// UploadAdmissionRequest is an atomic create-time session admission.
type UploadAdmissionRequest struct {
	UploadID             string
	GrantJTI             *string
	Principal            string
	DeclaredBytes        int64
	MaxPrincipalSessions int
	MaxTotalSessions     int
	MaxTotalBytes        int64
	CheckQuota           bool
	Expiration           time.Duration
	Now                  time.Time
}

// AdmitUploadSession atomically checks duplicate jti, profile/global active
// caps, and optional quota reservation before inserting an active session.
func (s *Store) AdmitUploadSession(ctx context.Context, request UploadAdmissionRequest) (*UploadSession, error) {
	if request.Expiration <= 0 {
		return nil, errors.New("upload admission expiration must be positive")
	}
	if request.Now.IsZero() {
		request.Now = time.Now()
	}
	now := request.Now.UTC()
	nowText := formatUploadTimestamp(now)
	cutoff := formatUploadTimestamp(now.Add(-request.Expiration))

	var admitted *UploadSession
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		if request.GrantJTI != nil {
			var exists int
			err := tx.QueryRowContext(ctx,
				"SELECT 1 FROM upload_sessions WHERE grant_jti = ?", *request.GrantJTI,
			).Scan(&exists)
			if err == nil {
				return ErrUploadGrantReused
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}

		var principalCount int
		var earliestPrincipal sql.NullString
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*), MIN(created_at)
			 FROM upload_sessions
			 WHERE state = 'active' AND principal = ? AND created_at > ?`,
			request.Principal, cutoff,
		).Scan(&principalCount, &earliestPrincipal); err != nil {
			return err
		}
		if request.MaxPrincipalSessions > 0 && principalCount >= request.MaxPrincipalSessions {
			expiry, err := earliestExpiry(earliestPrincipal, request.Expiration)
			if err != nil {
				return err
			}
			return &ActiveUploadLimitError{Scope: "principal", EarliestExpiry: expiry}
		}

		var totalCount int
		var earliestTotal sql.NullString
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*), MIN(created_at)
			 FROM upload_sessions
			 WHERE state = 'active' AND created_at > ?`,
			cutoff,
		).Scan(&totalCount, &earliestTotal); err != nil {
			return err
		}
		if request.MaxTotalSessions > 0 && totalCount >= request.MaxTotalSessions {
			expiry, err := earliestExpiry(earliestTotal, request.Expiration)
			if err != nil {
				return err
			}
			return &ActiveUploadLimitError{Scope: "global", EarliestExpiry: expiry}
		}

		if request.CheckQuota && request.MaxTotalBytes > 0 {
			usage, err := usageBytesTx(ctx, tx)
			if err != nil {
				return err
			}
			reserved, err := reservedUploadBytesTx(ctx, tx, cutoff)
			if err != nil {
				return err
			}
			if usage+reserved+request.DeclaredBytes > request.MaxTotalBytes {
				return ErrStorageQuotaExceeded
			}
		}

		if _, err := tx.ExecContext(ctx,
			`INSERT INTO upload_sessions
			   (upload_id, grant_jti, principal, declared_bytes, bytes_received, state, created_at, updated_at)
			 VALUES (?, ?, ?, ?, 0, 'active', ?, ?)`,
			request.UploadID, nullableStringArg(request.GrantJTI), request.Principal,
			request.DeclaredBytes, nowText, nowText,
		); err != nil {
			if strings.Contains(strings.ToLower(err.Error()), "unique") {
				return ErrUploadGrantReused
			}
			return err
		}
		admitted = &UploadSession{
			UploadID:      request.UploadID,
			GrantJTI:      request.GrantJTI,
			Principal:     request.Principal,
			DeclaredBytes: request.DeclaredBytes,
			BytesReceived: 0,
			State:         UploadActive,
			CreatedAt:     nowText,
			UpdatedAt:     nowText,
		}
		return nil
	})
	return admitted, err
}

func nullableStringArg(value *string) any {
	if value == nil {
		return nil
	}
	return *value
}

func earliestExpiry(earliest sql.NullString, expiration time.Duration) (time.Time, error) {
	if !earliest.Valid {
		return time.Time{}, errors.New("active upload limit has no earliest timestamp")
	}
	created, err := ParseUploadTimestamp(earliest.String)
	if err != nil {
		return time.Time{}, err
	}
	return created.Add(expiration), nil
}

func reservedUploadBytesTx(ctx context.Context, tx *sql.Tx, cutoff string) (int64, error) {
	var reserved int64
	if err := tx.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(declared_bytes), 0)
		 FROM upload_sessions
		 WHERE state = 'active' AND created_at > ?`,
		cutoff,
	).Scan(&reserved); err != nil {
		return 0, err
	}
	return reserved, nil
}

// GetUploadSessionByJTI returns the session bound to a capability jti or nil.
func (s *Store) GetUploadSessionByJTI(ctx context.Context, jti string) (*UploadSession, error) {
	return scanUploadSession(s.db.QueryRowContext(ctx,
		"SELECT "+uploadSessionColumns+" FROM upload_sessions WHERE grant_jti = ?", jti,
	))
}

// GetUploadSession returns one session by upload id or nil.
func (s *Store) GetUploadSession(ctx context.Context, uploadID string) (*UploadSession, error) {
	return scanUploadSession(s.db.QueryRowContext(ctx,
		"SELECT "+uploadSessionColumns+" FROM upload_sessions WHERE upload_id = ?", uploadID,
	))
}

// ListActiveUploadSessions returns every active row ordered by creation time.
func (s *Store) ListActiveUploadSessions(ctx context.Context) ([]UploadSession, error) {
	rows, err := s.db.QueryContext(ctx,
		"SELECT "+uploadSessionColumns+` FROM upload_sessions
		 WHERE state = 'active' ORDER BY created_at ASC, upload_id ASC`,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	items := []UploadSession{}
	for rows.Next() {
		item, err := scanUploadSession(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, *item)
	}
	return items, rows.Err()
}

// ListTerminalUploadSessions returns every terminal row ordered by update time.
func (s *Store) ListTerminalUploadSessions(ctx context.Context) ([]UploadSession, error) {
	rows, err := s.db.QueryContext(ctx,
		"SELECT "+uploadSessionColumns+` FROM upload_sessions
		 WHERE state != 'active' ORDER BY updated_at ASC, upload_id ASC`,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	items := []UploadSession{}
	for rows.Next() {
		item, err := scanUploadSession(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, *item)
	}
	return items, rows.Err()
}

// TransitionActiveUploadSession is the single CAS transition for an active
// session. Terminal rows are never overwritten.
func (s *Store) TransitionActiveUploadSession(
	ctx context.Context,
	uploadID string,
	to UploadState,
	now time.Time,
) (bool, error) {
	if !to.Terminal() {
		return false, fmt.Errorf("invalid terminal upload state %q", to)
	}
	result, err := s.db.ExecContext(ctx,
		`UPDATE upload_sessions
		 SET state = ?, updated_at = ?
		 WHERE upload_id = ? AND state = 'active'`,
		string(to), formatUploadTimestamp(now), uploadID,
	)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	return changed > 0, err
}

// AddUploadBytesReceived adds a delivered-byte increment. Accounting updates
// are allowed on terminal rows for crash/response timing; state is untouched.
func (s *Store) AddUploadBytesReceived(ctx context.Context, uploadID string, delta int64, now time.Time) error {
	if delta <= 0 {
		return nil
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE upload_sessions
		 SET bytes_received = bytes_received + ?, updated_at = ?
		 WHERE upload_id = ?`,
		delta, formatUploadTimestamp(now), uploadID,
	)
	return err
}

// ReconcileActiveServiceSessions fails leftover active internal sessions at
// startup because no internal request survives a restart.
func (s *Store) ReconcileActiveServiceSessions(ctx context.Context, principal string, now time.Time) (int64, error) {
	result, err := s.db.ExecContext(ctx,
		`UPDATE upload_sessions
		 SET state = 'failed', updated_at = ?
		 WHERE state = 'active' AND principal = ?`,
		formatUploadTimestamp(now), principal,
	)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// CleanupTerminalUploadSessions deletes terminal rows only when
// now > updated_at + requiredRetention (strict). Active rows are never touched.
func (s *Store) CleanupTerminalUploadSessions(
	ctx context.Context,
	requiredRetention time.Duration,
	now time.Time,
) (int64, error) {
	now = now.UTC()
	var removed int64
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx,
			`SELECT `+uploadSessionColumns+` FROM upload_sessions WHERE state != 'active'`,
		)
		if err != nil {
			return err
		}
		deletable := []string{}
		for rows.Next() {
			session, err := scanUploadSession(rows)
			if err != nil {
				_ = rows.Close()
				return err
			}
			updated, err := ParseUploadTimestamp(session.UpdatedAt)
			if err != nil {
				_ = rows.Close()
				return err
			}
			if now.After(updated.Add(requiredRetention)) {
				deletable = append(deletable, session.UploadID)
			}
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for _, uploadID := range deletable {
			result, err := tx.ExecContext(ctx,
				`DELETE FROM upload_sessions WHERE upload_id = ? AND state != 'active'`,
				uploadID,
			)
			if err != nil {
				return err
			}
			changed, err := result.RowsAffected()
			if err != nil {
				return err
			}
			removed += changed
		}
		return nil
	})
	return removed, err
}

// BackdateUploadSessionCreated moves a session's creation timestamp for
// expiry tests. Request handlers never call it.
func (s *Store) BackdateUploadSessionCreated(ctx context.Context, uploadID string, at time.Time) error {
	_, err := s.db.ExecContext(ctx,
		"UPDATE upload_sessions SET created_at = ? WHERE upload_id = ?",
		formatUploadTimestamp(at), uploadID,
	)
	return err
}
