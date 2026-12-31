package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"time"
)

// UploadState is one durable state of an upload session.
type UploadState string

const (
	UploadActive    UploadState = "active"
	UploadFinishing UploadState = "finishing"
	UploadCompleted UploadState = "completed"
	UploadFailed    UploadState = "failed"
	UploadAborted   UploadState = "aborted"
	UploadExpired   UploadState = "expired"
)

func (s UploadState) Valid() bool {
	switch s {
	case UploadActive, UploadFinishing, UploadCompleted, UploadFailed, UploadAborted, UploadExpired:
		return true
	default:
		return false
	}
}

func (s UploadState) Terminal() bool {
	return s.Valid() && s != UploadActive && s != UploadFinishing
}

var (
	// ErrUploadClaimMismatch reports an idempotency-key conflict with a
	// different binding tuple.
	ErrUploadClaimMismatch = errors.New("upload claim mismatch")
	// ErrUploadSessionNotActive reports a mutation that needs an active session.
	ErrUploadSessionNotActive = errors.New("upload session is not active")
	// ErrUploadLeaseLost reports a chunk/finish write whose lease token no
	// longer matches, has the wrong operation, or has expired.
	ErrUploadLeaseLost = errors.New("upload lease lost")
	// ErrUploadFinishing reports a durable finishing state already set.
	ErrUploadFinishing = errors.New("upload finishing")
	// ErrUploadDiverged reports committed chunk/file divergence.
	ErrUploadDiverged = errors.New("upload state diverged")
	// ErrUploadExpired reports a lapsed active session.
	ErrUploadExpired = errors.New("upload expired")
	// ErrCapabilityTTLTooShort reports a capability that cannot cover the
	// create-time invariant.
	ErrCapabilityTTLTooShort = errors.New("capability ttl too short")
	// ErrUploadChunkAlreadyCommitted reports a primary-key race on a chunk.
	ErrUploadChunkAlreadyCommitted = errors.New("upload chunk already committed")
)

// UploadTerminalError reports a terminal session state.
type UploadTerminalError struct {
	State UploadState
}

func (e *UploadTerminalError) Error() string {
	return "upload terminal: " + string(e.State)
}

// UploadIncompleteError reports a completion request before all declared bytes
// were committed.
type UploadIncompleteError struct {
	Offset int64
}

func (e *UploadIncompleteError) Error() string {
	return fmt.Sprintf("upload incomplete at offset %d", e.Offset)
}

// ActiveUploadLimitError reports a per-principal or global active-session cap.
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
	UploadID            string      `json:"uploadId"`
	IdempotencyKey      string      `json:"-"`
	GrantJTI            *string     `json:"grantJti,omitempty"`
	Principal           string      `json:"principal"`
	CapabilityIssuer    string      `json:"-"`
	CapabilitySubject   string      `json:"-"`
	DeclaredBytes       int64       `json:"declaredBytes"`
	BytesReceived       int64       `json:"bytesReceived"`
	State               UploadState `json:"state"`
	Filename            string      `json:"filename"`
	Visibility          Visibility  `json:"visibility"`
	Kind                MediaKind   `json:"-"`
	ChunkSize           int64       `json:"chunkSize"`
	FinishingAt         *string     `json:"-"`
	ResumeAttempts      int         `json:"-"`
	FailureReason       *string     `json:"-"`
	CompletedAssetID    *string     `json:"-"`
	ExpiresAt           string      `json:"expiresAt"`
	CapabilityExpiresAt string      `json:"-"`
	CreatedAt           string      `json:"createdAt"`
	UpdatedAt           string      `json:"updatedAt"`
	Lapsed              bool        `json:"-"`
}

// UploadChunk is one durable committed chunk record.
type UploadChunk struct {
	UploadID   string
	Offset     int64
	Length     int64
	SHA256     string
	FileName   string
	ClaimToken string
	CreatedAt  string
}

var uploadSessionColumns = `upload_id, idempotency_key, grant_jti, principal,
	capability_issuer, capability_subject, declared_bytes, bytes_received, state,
	filename, visibility, kind, chunk_size, ` + tsNullCol("finishing_at") + `,
	resume_attempts, failure_reason, completed_asset_id, ` + tsCol("expires_at") + `,
	` + tsCol("capability_expires_at") + `, ` + tsCol("created_at") + `, ` + tsCol("updated_at") +
	`, (state = 'active' AND expires_at <= clock_timestamp())`

const uploadTimestampLayout = "2006-01-02T15:04:05.000Z"

// ParseUploadTimestamp parses the media store's UTC millisecond timestamp.
func ParseUploadTimestamp(value string) (time.Time, error) {
	parsed, err := time.Parse(uploadTimestampLayout, value)
	if err != nil {
		return time.Time{}, fmt.Errorf("parse upload timestamp %q: %w", value, err)
	}
	return parsed.UTC(), nil
}

func scanUploadSession(row rowScanner) (*UploadSession, error) {
	var (
		session          UploadSession
		grantJTI         sql.NullString
		state            string
		kind             string
		finishingAt      sql.NullString
		failureReason    sql.NullString
		completedAssetID sql.NullString
	)
	if err := row.Scan(
		&session.UploadID, &session.IdempotencyKey, &grantJTI, &session.Principal,
		&session.CapabilityIssuer, &session.CapabilitySubject, &session.DeclaredBytes,
		&session.BytesReceived, &state, &session.Filename, &session.Visibility, &kind,
		&session.ChunkSize, &finishingAt, &session.ResumeAttempts, &failureReason,
		&completedAssetID, &session.ExpiresAt, &session.CapabilityExpiresAt,
		&session.CreatedAt, &session.UpdatedAt, &session.Lapsed,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	session.GrantJTI = stringPtrFromNull(grantJTI)
	session.State = UploadState(state)
	session.Kind = MediaKind(kind)
	session.FinishingAt = stringPtrFromNull(finishingAt)
	session.FailureReason = stringPtrFromNull(failureReason)
	session.CompletedAssetID = stringPtrFromNull(completedAssetID)
	return &session, nil
}

// UploadAdmissionRequest is one atomic create-time session admission. The
// binding tuple is compared on idempotency-key conflicts; admission uses
// PostgreSQL time only.
type UploadAdmissionRequest struct {
	UploadID             string
	IdempotencyKey       string
	GrantJTI             *string
	Principal            string
	CapabilityIssuer     string
	CapabilitySubject    string
	DeclaredBytes        int64
	Filename             string
	Visibility           Visibility
	Kind                 MediaKind
	ChunkSize            int64
	SessionTTL           time.Duration
	FinishMaxDuration    time.Duration
	CapabilityExpiresAt  time.Time
	MaxPrincipalSessions int
	MaxTotalSessions     int
	MaxTotalBytes        int64
	CheckQuota           bool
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

func uploadBindingEqual(existing *UploadSession, request UploadAdmissionRequest) bool {
	return existing.Principal == request.Principal &&
		existing.CapabilityIssuer == request.CapabilityIssuer &&
		existing.CapabilitySubject == request.CapabilitySubject &&
		existing.IdempotencyKey == request.IdempotencyKey &&
		existing.DeclaredBytes == request.DeclaredBytes &&
		existing.Visibility == request.Visibility &&
		existing.Kind == request.Kind &&
		existing.Filename == request.Filename
}

// AdmitUploadSession atomically creates or returns an idempotently bound
// session. Admission caps count only live active/finishing sessions and are
// evaluated under the global -> subject admission advisory locks.
func (s *Store) AdmitUploadSession(
	ctx context.Context,
	request UploadAdmissionRequest,
) (*UploadSession, bool, error) {
	if request.SessionTTL <= 0 {
		return nil, false, errors.New("upload session ttl must be positive")
	}
	if request.FinishMaxDuration <= 0 {
		return nil, false, errors.New("upload finish max duration must be positive")
	}
	if request.DeclaredBytes <= 0 || request.ChunkSize <= 0 {
		return nil, false, errors.New("upload declared bytes and chunk size must be positive")
	}
	if request.IdempotencyKey == "" || request.Principal == "" ||
		request.CapabilityIssuer == "" || request.CapabilitySubject == "" ||
		request.Filename == "" {
		return nil, false, errors.New("upload binding fields are required")
	}
	var session *UploadSession
	created := false
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`,
			UploadAdmissionLockKey("global")); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`,
			UploadAdmissionLockKey("subject:"+request.Principal)); err != nil {
			return err
		}
		existing, err := scanUploadSession(tx.QueryRowContext(ctx,
			`SELECT `+uploadSessionColumns+` FROM upload_sessions
			 WHERE idempotency_key = $1 FOR UPDATE`, request.IdempotencyKey,
		))
		if err != nil {
			return err
		}
		if existing != nil {
			if !uploadBindingEqual(existing, request) {
				return ErrUploadClaimMismatch
			}
			session = existing
			return nil
		}
		var tooShort bool
		if err := tx.QueryRowContext(ctx,
			`SELECT $1::timestamptz < clock_timestamp()
			   + make_interval(secs => $2)
			   + make_interval(secs => $3)
			   + interval '5 minutes'`,
			request.CapabilityExpiresAt, request.SessionTTL.Seconds(),
			request.FinishMaxDuration.Seconds(),
		).Scan(&tooShort); err != nil {
			return err
		}
		if tooShort {
			return ErrCapabilityTTLTooShort
		}

		liveWhere := `(state = 'finishing' OR (state = 'active' AND expires_at > clock_timestamp()))`
		var principalCount int
		var principalRemaining float64
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*),
			        COALESCE(EXTRACT(EPOCH FROM (MIN(expires_at) - clock_timestamp())), 0)
			 FROM upload_sessions
			 WHERE `+liveWhere+` AND principal = $1`,
			request.Principal,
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
			        COALESCE(EXTRACT(EPOCH FROM (MIN(expires_at) - clock_timestamp())), 0)
			 FROM upload_sessions WHERE `+liveWhere,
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
				 FROM upload_sessions WHERE `+liveWhere,
			).Scan(&reserved); err != nil {
				return err
			}
			if usage+reserved+request.DeclaredBytes > request.MaxTotalBytes {
				return ErrStorageQuotaExceeded
			}
		}

		kind := string(request.Kind)
		row, err := scanUploadSession(tx.QueryRowContext(ctx,
			`INSERT INTO upload_sessions
			   (upload_id, idempotency_key, grant_jti, principal,
			    capability_issuer, capability_subject, declared_bytes,
			    bytes_received, state, filename, visibility, kind, chunk_size,
			    expires_at, capability_expires_at)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, 0, 'active', $8, $9, $10, $11,
			         LEAST(clock_timestamp() + make_interval(secs => $12), $13), $13)
			 RETURNING `+uploadSessionColumns,
			request.UploadID, request.IdempotencyKey, nullableStringArg(request.GrantJTI),
			request.Principal, request.CapabilityIssuer, request.CapabilitySubject,
			request.DeclaredBytes, request.Filename, request.Visibility, kind,
			request.ChunkSize, request.SessionTTL.Seconds(), request.CapabilityExpiresAt,
		))
		if err != nil {
			if stringsContainsUnique(err) {
				return ErrUploadClaimMismatch
			}
			return err
		}
		session = row
		created = true
		return nil
	})
	return session, created, err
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

// GetUploadSession returns one session by upload id or nil.
func (s *Store) GetUploadSession(ctx context.Context, uploadID string) (*UploadSession, error) {
	return scanUploadSession(s.db.QueryRowContext(ctx,
		"SELECT "+uploadSessionColumns+" FROM upload_sessions WHERE upload_id = $1", uploadID,
	))
}

// GetUploadSessionWithDBTime returns the session plus PostgreSQL clock_timestamp
// so binding/TTL prechecks do not depend on pod clocks.
func (s *Store) GetUploadSessionWithDBTime(ctx context.Context, uploadID string) (*UploadSession, time.Time, error) {
	session, err := s.GetUploadSession(ctx, uploadID)
	if err != nil {
		return nil, time.Time{}, err
	}
	now, err := s.Now(ctx)
	if err != nil {
		return nil, time.Time{}, err
	}
	return session, now, nil
}

// ListLiveUploadSessions returns active/finishing rows ordered by creation.
func (s *Store) ListLiveUploadSessions(ctx context.Context) ([]UploadSession, error) {
	rows, err := s.db.QueryContext(ctx,
		"SELECT "+uploadSessionColumns+` FROM upload_sessions
		 WHERE state IN ('active','finishing') ORDER BY created_at ASC, upload_id ASC`,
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

// ExpireLapsedUploadSessions transitions active rows whose immutable expires_at
// has passed and that have no live append lease. The query is fenced by DB
// time; callers may repeat it.
func (s *Store) ExpireLapsedUploadSessions(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx,
		`UPDATE upload_sessions s
		 SET state = 'expired', updated_at = clock_timestamp()
		 WHERE s.state = 'active' AND s.expires_at <= clock_timestamp()
		   AND NOT EXISTS (
		     SELECT 1 FROM upload_leases l
		     WHERE l.upload_id = s.upload_id AND l.operation = 'append'
		       AND l.lease_expires_at > clock_timestamp()
		   )
		 RETURNING s.upload_id`,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// CleanupTerminalUploadSessions deletes terminal rows only after both the
// terminal retention and capability expiry + 1 h have elapsed.
func (s *Store) CleanupTerminalUploadSessions(
	ctx context.Context,
	requiredRetention time.Duration,
) (int64, error) {
	if requiredRetention <= 0 {
		requiredRetention = 24 * time.Hour
	}
	result, err := s.db.ExecContext(ctx,
		`DELETE FROM upload_sessions
		 WHERE state IN ('completed','failed','aborted','expired')
		   AND updated_at <= clock_timestamp() - make_interval(secs => $1)
		   AND capability_expires_at <= clock_timestamp() - interval '1 hour'
		   AND NOT EXISTS (
		     SELECT 1 FROM upload_chunks c WHERE c.upload_id = upload_sessions.upload_id
		   )`,
		requiredRetention.Seconds(),
	)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// ListTerminalUploadSessionsForCleanup returns terminal sessions whose chunk
// files may be deleted after grace and that hold no lease.
func (s *Store) ListTerminalUploadSessionsForCleanup(
	ctx context.Context,
	grace time.Duration,
) ([]UploadSession, error) {
	if grace <= 0 {
		grace = 10 * time.Minute
	}
	rows, err := s.db.QueryContext(ctx,
		"SELECT "+uploadSessionColumns+` FROM upload_sessions s
		 WHERE s.state IN ('completed','failed','aborted','expired')
		   AND s.updated_at <= clock_timestamp() - make_interval(secs => $1)
		   AND NOT EXISTS (SELECT 1 FROM upload_leases l WHERE l.upload_id = s.upload_id)
		 ORDER BY s.updated_at ASC, s.upload_id ASC`,
		grace.Seconds(),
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

// ListUploadChunks returns committed chunks in offset order.
func (s *Store) ListUploadChunks(ctx context.Context, uploadID string) ([]UploadChunk, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT upload_id, chunk_offset, length, sha256, file_name, claim_token, `+tsCol("created_at")+`
		 FROM upload_chunks WHERE upload_id = $1 ORDER BY chunk_offset ASC`, uploadID,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	items := []UploadChunk{}
	for rows.Next() {
		var item UploadChunk
		if err := rows.Scan(&item.UploadID, &item.Offset, &item.Length,
			&item.SHA256, &item.FileName, &item.ClaimToken, &item.CreatedAt); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// GetUploadChunk returns the committed chunk at an exact offset or nil.
func (s *Store) GetUploadChunk(ctx context.Context, uploadID string, offset int64) (*UploadChunk, error) {
	var item UploadChunk
	err := s.db.QueryRowContext(ctx,
		`SELECT upload_id, chunk_offset, length, sha256, file_name, claim_token, `+tsCol("created_at")+`
		 FROM upload_chunks WHERE upload_id = $1 AND chunk_offset = $2`, uploadID, offset,
	).Scan(&item.UploadID, &item.Offset, &item.Length, &item.SHA256,
		&item.FileName, &item.ClaimToken, &item.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &item, nil
}

// ListUploadChunkFileNames returns every committed chunk path for GC
// protection and terminal cleanup.
func (s *Store) ListUploadChunkFileNames(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT file_name FROM upload_chunks ORDER BY file_name`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []string{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

// ClearUploadChunksUnderLease deletes committed chunk rows for a terminal
// session while holding no live finishing lease. It is used only for confirmed
// abort cleanup or leader cleanup after grace.
func (s *Store) ClearUploadChunksUnderLease(ctx context.Context, uploadID string) ([]UploadChunk, error) {
	var removed []UploadChunk
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var state string
		err := tx.QueryRowContext(ctx,
			`SELECT state FROM upload_sessions WHERE upload_id = $1 FOR UPDATE`, uploadID,
		).Scan(&state)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if UploadState(state) == UploadFinishing || UploadState(state) == UploadActive {
			return ErrUploadSessionNotActive
		}
		var leaseCount int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM upload_leases WHERE upload_id = $1`, uploadID,
		).Scan(&leaseCount); err != nil {
			return err
		}
		if leaseCount > 0 {
			return ErrUploadLeaseLost
		}
		rows, err := tx.QueryContext(ctx,
			`SELECT upload_id, chunk_offset, length, sha256, file_name, claim_token, `+tsCol("created_at")+`
			 FROM upload_chunks WHERE upload_id = $1 ORDER BY chunk_offset`, uploadID,
		)
		if err != nil {
			return err
		}
		for rows.Next() {
			var item UploadChunk
			if err := rows.Scan(&item.UploadID, &item.Offset, &item.Length,
				&item.SHA256, &item.FileName, &item.ClaimToken, &item.CreatedAt); err != nil {
				_ = rows.Close()
				return err
			}
			removed = append(removed, item)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()
		_, err = tx.ExecContext(ctx, `DELETE FROM upload_chunks WHERE upload_id = $1`, uploadID)
		return err
	})
	return removed, err
}
