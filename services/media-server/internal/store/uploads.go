package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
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
	// ErrUploadLeaseLost reports a chunk/finish write whose lease token no
	// longer matches or whose lease has expired.
	ErrUploadLeaseLost = errors.New("upload lease lost")
	// ErrUploadFinishing reports a durable finishing state already set.
	ErrUploadFinishing = errors.New("upload finishing")
	// ErrUploadDiverged reports committed chunk/file divergence.
	ErrUploadDiverged = errors.New("upload state diverged")
)

// ActiveUploadLimitError reports a per-principal or global active-session cap.
// RetryAfterSeconds is computed from DB time (never pod clocks).
type ActiveUploadLimitError struct {
	Scope             string
	EarliestExpiry    time.Time
	RetryAfterSeconds int
}

func (e *ActiveUploadLimitError) Error() string {
	return "active upload limit reached: " + e.Scope
}

// UploadSession is one durable upload ledger row.
type UploadSession struct {
	UploadID       string          `json:"uploadId"`
	GrantJTI       *string         `json:"grantJti,omitempty"`
	Principal      string          `json:"principal"`
	DeclaredBytes  int64           `json:"declaredBytes"`
	BytesReceived  int64           `json:"bytesReceived"`
	State          UploadState     `json:"state"`
	Metadata       json.RawMessage `json:"-"`
	FinishingAt    *string         `json:"-"`
	ResumeAttempts int             `json:"-"`
	FailureReason  *string         `json:"-"`
	CreatedAt      string          `json:"createdAt"`
	UpdatedAt      string          `json:"updatedAt"`
}

// UploadChunk is one durable committed chunk record. The file lives under
// MEDIA_TUS_DIR with a claim-token-unique name.
type UploadChunk struct {
	UploadID  string
	Offset    int64
	Length    int64
	SHA256    string
	FileName  string
	CreatedAt string
}

var uploadSessionColumns = `upload_id, grant_jti, principal, declared_bytes,
	bytes_received, state, metadata::text,
	` + tsNullCol("finishing_at") + `, resume_attempts, failure_reason,
	` + tsCol("created_at") + `, ` + tsCol("updated_at")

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

func (session *UploadSession) CreatedTime() (time.Time, error) {
	return ParseUploadTimestamp(session.CreatedAt)
}

func (session *UploadSession) ExpiresAt(expiration time.Duration) (time.Time, error) {
	created, err := session.CreatedTime()
	if err != nil {
		return time.Time{}, err
	}
	return created.Add(expiration), nil
}

func scanUploadSession(row rowScanner) (*UploadSession, error) {
	var (
		session       UploadSession
		grantJTI      sql.NullString
		state         string
		metadata      string
		finishingAt   sql.NullString
		failureReason sql.NullString
	)
	if err := row.Scan(
		&session.UploadID, &grantJTI, &session.Principal, &session.DeclaredBytes,
		&session.BytesReceived, &state, &metadata, &finishingAt,
		&session.ResumeAttempts, &failureReason, &session.CreatedAt, &session.UpdatedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	session.GrantJTI = stringPtrFromNull(grantJTI)
	session.State = UploadState(state)
	session.Metadata = json.RawMessage(metadata)
	if len(session.Metadata) == 0 {
		session.Metadata = json.RawMessage(`{}`)
	}
	session.FinishingAt = stringPtrFromNull(finishingAt)
	session.FailureReason = stringPtrFromNull(failureReason)
	return &session, nil
}

// UploadAdmissionRequest is an atomic create-time session admission. Now is
// retained for source compatibility only; admission uses PostgreSQL time.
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

func retryAfterFromDBSeconds(seconds float64) int {
	if math.IsNaN(seconds) || math.IsInf(seconds, 0) {
		return 1
	}
	value := int(math.Ceil(seconds))
	if value < 1 {
		value = 1
	}
	if value > 300 {
		value = 300
	}
	return value
}

func activeLimitError(
	scope string,
	count int,
	limit int,
	earliestExpirySeconds float64,
) error {
	if limit <= 0 || count < limit {
		return nil
	}
	retry := retryAfterFromDBSeconds(earliestExpirySeconds)
	return &ActiveUploadLimitError{
		Scope:             scope,
		EarliestExpiry:    time.Now().UTC().Add(time.Duration(retry) * time.Second),
		RetryAfterSeconds: retry,
	}
}

// AdmitUploadSession atomically checks duplicate jti, profile/global active
// caps, and optional quota reservation before inserting an active session.
// Admission ordering uses global -> subject advisory xact locks so concurrent
// replicas cannot oversubscribe caps or quota.
func (s *Store) AdmitUploadSession(ctx context.Context, request UploadAdmissionRequest) (*UploadSession, error) {
	if request.Expiration <= 0 {
		return nil, errors.New("upload admission expiration must be positive")
	}
	expirationSeconds := request.Expiration.Seconds()
	var admitted *UploadSession
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`,
			UploadAdmissionLockKey("global")); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`,
			UploadAdmissionLockKey("subject:"+request.Principal)); err != nil {
			return err
		}
		if request.GrantJTI != nil {
			var exists int
			err := tx.QueryRowContext(ctx,
				"SELECT 1 FROM upload_sessions WHERE grant_jti = $1", *request.GrantJTI,
			).Scan(&exists)
			if err == nil {
				return ErrUploadGrantReused
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}

		var principalCount int
		var principalRemaining float64
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*),
			        COALESCE(EXTRACT(EPOCH FROM (
			          MIN(created_at) + make_interval(secs => $2) - now()
			        )), 0)
			 FROM upload_sessions
			 WHERE state = 'active' AND principal = $1
			   AND created_at > now() - make_interval(secs => $2)`,
			request.Principal, expirationSeconds,
		).Scan(&principalCount, &principalRemaining); err != nil {
			return err
		}
		if err := activeLimitError("principal", principalCount,
			request.MaxPrincipalSessions, principalRemaining); err != nil {
			return err
		}

		var totalCount int
		var totalRemaining float64
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*),
			        COALESCE(EXTRACT(EPOCH FROM (
			          MIN(created_at) + make_interval(secs => $1) - now()
			        )), 0)
			 FROM upload_sessions
			 WHERE state = 'active'
			   AND created_at > now() - make_interval(secs => $1)`,
			expirationSeconds,
		).Scan(&totalCount, &totalRemaining); err != nil {
			return err
		}
		if err := activeLimitError("global", totalCount,
			request.MaxTotalSessions, totalRemaining); err != nil {
			return err
		}

		if request.CheckQuota && request.MaxTotalBytes > 0 {
			usage, err := usageBytesTx(ctx, tx)
			if err != nil {
				return err
			}
			var reserved int64
			if err := tx.QueryRowContext(ctx,
				`SELECT COALESCE(SUM(declared_bytes), 0)
				 FROM upload_sessions
				 WHERE state = 'active'
				   AND created_at > now() - make_interval(secs => $1)`,
				expirationSeconds,
			).Scan(&reserved); err != nil {
				return err
			}
			if usage+reserved+request.DeclaredBytes > request.MaxTotalBytes {
				return ErrStorageQuotaExceeded
			}
		}

		row, err := scanUploadSession(tx.QueryRowContext(ctx,
			`INSERT INTO upload_sessions
			   (upload_id, grant_jti, principal, declared_bytes, bytes_received, state)
			 VALUES ($1, $2, $3, $4, 0, 'active')
			 RETURNING `+uploadSessionColumns,
			request.UploadID, nullableStringArg(request.GrantJTI), request.Principal,
			request.DeclaredBytes,
		))
		if err != nil {
			var activeErr *ActiveUploadLimitError
			if !errors.As(err, &activeErr) &&
				(stringsContainsUnique(err)) {
				return ErrUploadGrantReused
			}
			return err
		}
		admitted = row
		return nil
	})
	return admitted, err
}

func stringsContainsUnique(err error) bool {
	if err == nil {
		return false
	}
	text := err.Error()
	for _, token := range []string{"duplicate key", "unique constraint"} {
		if containsFold(text, token) {
			return true
		}
	}
	return false
}

func containsFold(value, substr string) bool {
	if len(substr) == 0 {
		return true
	}
	for i := 0; i+len(substr) <= len(value); i++ {
		match := true
		for j := 0; j < len(substr); j++ {
			a := value[i+j]
			b := substr[j]
			if a >= 'A' && a <= 'Z' {
				a += 'a' - 'A'
			}
			if b >= 'A' && b <= 'Z' {
				b += 'a' - 'A'
			}
			if a != b {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

func nullableStringArg(value *string) any {
	if value == nil {
		return nil
	}
	return *value
}

// GetUploadSessionByJTI returns the session bound to a capability jti or nil.
func (s *Store) GetUploadSessionByJTI(ctx context.Context, jti string) (*UploadSession, error) {
	return scanUploadSession(s.db.QueryRowContext(ctx,
		"SELECT "+uploadSessionColumns+" FROM upload_sessions WHERE grant_jti = $1", jti,
	))
}

// GetUploadSession returns one session by upload id or nil.
func (s *Store) GetUploadSession(ctx context.Context, uploadID string) (*UploadSession, error) {
	return scanUploadSession(s.db.QueryRowContext(ctx,
		"SELECT "+uploadSessionColumns+" FROM upload_sessions WHERE upload_id = $1", uploadID,
	))
}

// UpdateUploadMetadata stores tus metadata JSON on the session row.
func (s *Store) UpdateUploadMetadata(ctx context.Context, uploadID string, metadata []byte) error {
	if len(metadata) == 0 {
		metadata = []byte(`{}`)
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE upload_sessions SET metadata = $2::jsonb, updated_at = now()
		 WHERE upload_id = $1`, uploadID, string(metadata),
	)
	return err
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

// TransitionActiveUploadSession is the single CAS transition for an active
// session. Terminal rows are never overwritten. Expiry/update time is DB time.
func (s *Store) TransitionActiveUploadSession(
	ctx context.Context,
	uploadID string,
	to UploadState,
	_ time.Time,
) (bool, error) {
	if !to.Terminal() {
		return false, fmt.Errorf("invalid terminal upload state %q", to)
	}
	result, err := s.db.ExecContext(ctx,
		`UPDATE upload_sessions
		 SET state = $1, updated_at = now()
		 WHERE upload_id = $2 AND state = 'active'`,
		string(to), uploadID,
	)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	return changed > 0, err
}

// TransitionActiveUploadSessionWithLease CASes a terminal transition only
// while the supplied upload lease token is still current and unexpired.
func (s *Store) TransitionActiveUploadSessionWithLease(
	ctx context.Context,
	uploadID, claimToken string,
	to UploadState,
	reason string,
) (bool, error) {
	if !to.Terminal() {
		return false, fmt.Errorf("invalid terminal upload state %q", to)
	}
	var changed bool
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var token string
		var expired bool
		err := tx.QueryRowContext(ctx,
			`SELECT claim_token, lease_expires_at <= now()
			 FROM upload_leases WHERE upload_id = $1 FOR UPDATE`, uploadID,
		).Scan(&token, &expired)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrUploadLeaseLost
		}
		if err != nil {
			return err
		}
		if token != claimToken || expired {
			return ErrUploadLeaseLost
		}
		result, err := tx.ExecContext(ctx,
			`UPDATE upload_sessions
			 SET state = $1, failure_reason = NULLIF($2, ''), finishing_at = NULL, updated_at = now()
			 WHERE upload_id = $3 AND state = 'active'`,
			string(to), reason, uploadID,
		)
		if err != nil {
			return err
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return err
		}
		changed = affected > 0
		return nil
	})
	return changed, err
}

// AddUploadBytesReceived adds a delivered-byte increment. Accounting updates
// are allowed on terminal rows for crash/response timing; state is untouched.
func (s *Store) AddUploadBytesReceived(ctx context.Context, uploadID string, delta int64, _ time.Time) error {
	if delta <= 0 {
		return nil
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE upload_sessions
		 SET bytes_received = bytes_received + $1, updated_at = now()
		 WHERE upload_id = $2`,
		delta, uploadID,
	)
	return err
}

// ReconcileActiveServiceSessions fails leftover active internal sessions at
// startup because no internal request survives a restart.
func (s *Store) ReconcileActiveServiceSessions(ctx context.Context, principal string, _ time.Time) (int64, error) {
	result, err := s.db.ExecContext(ctx,
		`UPDATE upload_sessions
		 SET state = 'failed', updated_at = now()
		 WHERE state = 'active' AND principal = $1`,
		principal,
	)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// CleanupTerminalUploadSessions deletes terminal rows only when DB time is
// strictly past updated_at + requiredRetention. Active rows are never touched.
func (s *Store) CleanupTerminalUploadSessions(
	ctx context.Context,
	requiredRetention time.Duration,
	_ time.Time,
) (int64, error) {
	result, err := s.db.ExecContext(ctx,
		`DELETE FROM upload_sessions
		 WHERE state != 'active' AND updated_at < now() - make_interval(secs => $1)`,
		requiredRetention.Seconds(),
	)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// BackdateUploadSessionCreated moves a session's creation timestamp for
// expiry tests. Request handlers never call it.
func (s *Store) BackdateUploadSessionCreated(ctx context.Context, uploadID string, at time.Time) error {
	_, err := s.db.ExecContext(ctx,
		"UPDATE upload_sessions SET created_at = $1 WHERE upload_id = $2",
		at.UTC(), uploadID,
	)
	return err
}

// UploadSessionExpired evaluates creation-based expiry with DB time.
func (s *Store) UploadSessionExpired(ctx context.Context, uploadID string, expiration time.Duration) (bool, error) {
	var expired bool
	err := s.db.QueryRowContext(ctx,
		`SELECT created_at + make_interval(secs => $2) <= now()
		 FROM upload_sessions WHERE upload_id = $1`,
		uploadID, expiration.Seconds(),
	).Scan(&expired)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return expired, err
}

// ClaimExpiredUploadLease CAS-rotates an expired or absent lease to the new
// token and returns the previous holder's backend PID for eviction. It returns
// evicted=false when the existing lease is still unexpired (another live
// owner) and ok=false when no expired row existed.
func (s *Store) ClaimExpiredUploadLease(
	ctx context.Context,
	uploadID, owner, newToken string,
	ttl time.Duration,
	newBackendPID int32,
) (previousPID int32, claimed bool, err error) {
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		var oldPID int32
		var expired bool
		var token string
		err := tx.QueryRowContext(ctx,
			`SELECT holder_backend_pid, lease_expires_at <= now(), claim_token
			 FROM upload_leases WHERE upload_id = $1 FOR UPDATE`,
			uploadID,
		).Scan(&oldPID, &expired, &token)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if !expired {
			return nil
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE upload_leases
			 SET lock_owner = $2, claim_token = $3,
			     lease_expires_at = now() + make_interval(secs => $4),
			     holder_backend_pid = $5, updated_at = now()
			 WHERE upload_id = $1`,
			uploadID, owner, newToken, ttl.Seconds(), newBackendPID,
		); err != nil {
			return err
		}
		previousPID = oldPID
		claimed = true
		return nil
	})
	return previousPID, claimed, err
}

// ActivateUploadLease installs a fresh lease after the caller holds the
// per-upload session advisory lock.
func (s *Store) ActivateUploadLease(
	ctx context.Context,
	uploadID, owner, token string,
	ttl time.Duration,
	backendPID int32,
) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO upload_leases
		   (upload_id, lock_owner, claim_token, lease_expires_at, holder_backend_pid, updated_at)
		 VALUES ($1, $2, $3, now() + make_interval(secs => $4), $5, now())
		 ON CONFLICT (upload_id) DO UPDATE SET
		   lock_owner = excluded.lock_owner,
		   claim_token = excluded.claim_token,
		   lease_expires_at = excluded.lease_expires_at,
		   holder_backend_pid = excluded.holder_backend_pid,
		   updated_at = now()`,
		uploadID, owner, token, ttl.Seconds(), backendPID,
	)
	return err
}

// RenewUploadLease CAS-extends a live lease. Expired or rotated tokens fail.
func (s *Store) RenewUploadLease(
	ctx context.Context,
	uploadID, token string,
	ttl time.Duration,
) (bool, error) {
	result, err := s.db.ExecContext(ctx,
		`UPDATE upload_leases
		 SET lease_expires_at = now() + make_interval(secs => $3), updated_at = now()
		 WHERE upload_id = $1 AND claim_token = $2 AND lease_expires_at > now()`,
		uploadID, token, ttl.Seconds(),
	)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	return affected > 0, err
}

func (s *Store) ReleaseUploadLease(ctx context.Context, uploadID, token string) error {
	_, err := s.db.ExecContext(ctx,
		`DELETE FROM upload_leases WHERE upload_id = $1 AND claim_token = $2`,
		uploadID, token,
	)
	return err
}

// UploadLeaseToken returns the current lease token for diagnostics/tests.
func (s *Store) UploadLeaseToken(ctx context.Context, uploadID string) (string, bool, error) {
	var token string
	var expired bool
	err := s.db.QueryRowContext(ctx,
		`SELECT claim_token, lease_expires_at <= now() FROM upload_leases WHERE upload_id = $1`,
		uploadID,
	).Scan(&token, &expired)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return token, expired, nil
}

// RecordUploadChunk records a verified, fsynced chunk file and advances the
// session offset in one lease-checked transaction.
func (s *Store) RecordUploadChunk(
	ctx context.Context,
	uploadID, claimToken string,
	offset, length int64,
	sha256Hex, fileName string,
) (int64, error) {
	if length < 0 || sha256Hex == "" || fileName == "" {
		return 0, errors.New("invalid chunk record")
	}
	var newOffset int64
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var token string
		var expired bool
		err := tx.QueryRowContext(ctx,
			`SELECT claim_token, lease_expires_at <= now()
			 FROM upload_leases WHERE upload_id = $1 FOR UPDATE`, uploadID,
		).Scan(&token, &expired)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrUploadLeaseLost
		}
		if err != nil {
			return err
		}
		if token != claimToken || expired {
			return ErrUploadLeaseLost
		}
		var state string
		var currentOffset int64
		var finishing bool
		if err := tx.QueryRowContext(ctx,
			`SELECT state, bytes_received, finishing_at IS NOT NULL
			 FROM upload_sessions WHERE upload_id = $1 FOR UPDATE`, uploadID,
		).Scan(&state, &currentOffset, &finishing); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrUploadSessionNotActive
			}
			return err
		}
		if state != string(UploadActive) || finishing {
			return ErrUploadSessionNotActive
		}
		if currentOffset != offset {
			return fmt.Errorf("offset mismatch: committed %d requested %d", currentOffset, offset)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO upload_chunks (upload_id, offset, length, sha256, file_name)
			 VALUES ($1, $2, $3, $4, $5)`,
			uploadID, offset, length, sha256Hex, fileName,
		); err != nil {
			return err
		}
		newOffset = offset + length
		_, err = tx.ExecContext(ctx,
			`UPDATE upload_sessions
			 SET bytes_received = $2, updated_at = now()
			 WHERE upload_id = $1`, uploadID, newOffset,
		)
		return err
	})
	return newOffset, err
}

// ListUploadChunks returns committed chunks in offset order.
func (s *Store) ListUploadChunks(ctx context.Context, uploadID string) ([]UploadChunk, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT upload_id, offset, length, sha256, file_name, `+tsCol("created_at")+`
		 FROM upload_chunks WHERE upload_id = $1 ORDER BY offset ASC`, uploadID,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	items := []UploadChunk{}
	for rows.Next() {
		var item UploadChunk
		if err := rows.Scan(&item.UploadID, &item.Offset, &item.Length,
			&item.SHA256, &item.FileName, &item.CreatedAt); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// BeginUploadFinishing durably suppresses a second concurrent finish under the
// session row lock and validates the upload lease token.
func (s *Store) BeginUploadFinishing(ctx context.Context, uploadID, claimToken string) (bool, error) {
	var started bool
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var token string
		var expired bool
		err := tx.QueryRowContext(ctx,
			`SELECT claim_token, lease_expires_at <= now()
			 FROM upload_leases WHERE upload_id = $1 FOR UPDATE`, uploadID,
		).Scan(&token, &expired)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrUploadLeaseLost
		}
		if err != nil {
			return err
		}
		if token != claimToken || expired {
			return ErrUploadLeaseLost
		}
		var state string
		var finishing sql.NullString
		if err := tx.QueryRowContext(ctx,
			`SELECT state, finishing_at::text FROM upload_sessions
			 WHERE upload_id = $1 FOR UPDATE`, uploadID,
		).Scan(&state, &finishing); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrUploadSessionNotActive
			}
			return err
		}
		if state != string(UploadActive) {
			return ErrUploadSessionNotActive
		}
		if finishing.Valid {
			return ErrUploadFinishing
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE upload_sessions SET finishing_at = now(), updated_at = now()
			 WHERE upload_id = $1`, uploadID); err != nil {
			return err
		}
		started = true
		return nil
	})
	return started, err
}

// RecordUploadDivergence increments resume attempts and durably fails the
// upload once attempts reach maxAttempts or age reaches ttl (24 h). Decisions
// use PostgreSQL time.
func (s *Store) RecordUploadDivergence(
	ctx context.Context,
	uploadID, reason string,
	maxAttempts int,
	ttl time.Duration,
) (terminal bool, attempts int, err error) {
	if maxAttempts < 1 {
		maxAttempts = 3
	}
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`UPDATE upload_sessions
			 SET resume_attempts = resume_attempts + 1,
			     failure_reason = $2,
			     updated_at = now()
			 WHERE upload_id = $1 AND state = 'active'`,
			uploadID, reason,
		); err != nil {
			return err
		}
		var currentAttempts int
		var tooOld bool
		var state string
		if err := tx.QueryRowContext(ctx,
			`SELECT state, resume_attempts,
			        created_at + make_interval(secs => $2) <= now()
			 FROM upload_sessions WHERE upload_id = $1 FOR UPDATE`,
			uploadID, ttl.Seconds(),
		).Scan(&state, &currentAttempts, &tooOld); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrUploadSessionNotActive
			}
			return err
		}
		attempts = currentAttempts
		if state != string(UploadActive) {
			return nil
		}
		if currentAttempts >= maxAttempts || tooOld {
			terminal = true
			_, err := tx.ExecContext(ctx,
				`UPDATE upload_sessions
				 SET state = 'failed', failure_reason = $2, finishing_at = NULL, updated_at = now()
				 WHERE upload_id = $1`, uploadID, reason,
			)
			return err
		}
		return nil
	})
	return terminal, attempts, err
}

// FailUploadSessionWithReason marks an active upload failed with a stored reason.
func (s *Store) FailUploadSessionWithReason(ctx context.Context, uploadID, reason string) (bool, error) {
	result, err := s.db.ExecContext(ctx,
		`UPDATE upload_sessions
		 SET state = 'failed', failure_reason = NULLIF($2, ''), finishing_at = NULL, updated_at = now()
		 WHERE upload_id = $1 AND state = 'active'`, uploadID, reason,
	)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	return affected > 0, err
}

// ExpireActiveUploadSession CASes an active session to expired only when DB
// time is at or past its creation-based expiry.
func (s *Store) ExpireActiveUploadSession(
	ctx context.Context,
	uploadID string,
	expiration time.Duration,
) (bool, error) {
	result, err := s.db.ExecContext(ctx,
		`UPDATE upload_sessions
		 SET state = 'expired', updated_at = now()
		 WHERE upload_id = $1 AND state = 'active'
		   AND created_at + make_interval(secs => $2) <= now()`,
		uploadID, expiration.Seconds(),
	)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	return affected > 0, err
}
