package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// ErrAddressChanged marks a verification update displaced by a newer address.
var ErrAddressChanged = errors.New("address changed")

// CooldownError reports that the verification resend cooldown is still active.
type CooldownError struct {
	RetryAfter int
}

func (e *CooldownError) Error() string { return "verification cooldown active" }

type AddressUpsertInput struct {
	AuthSub          string
	Address          string
	VerificationHash string
	VerificationURL  string
	Now              int64
	ExpiresAt        int64
	CooldownSeconds  int
	JobID            string
}

func scanEmailAddress(row interface{ Scan(dest ...any) error }) (*EmailAddress, error) {
	var (
		address        EmailAddress
		verifiedAt     sql.NullTime
		hash           sql.NullString
		expiresAt      sql.NullTime
		lastVerifiedAt sql.NullTime
		createdAt      time.Time
		updatedAt      time.Time
	)
	if err := row.Scan(
		&address.AuthSub, &address.Address, &verifiedAt, &hash, &expiresAt,
		&lastVerifiedAt, &createdAt, &updatedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	address.VerifiedAt = nullableTimeUnix(verifiedAt)
	if hash.Valid {
		value := hash.String
		address.VerificationHash = &value
	}
	address.VerificationExpiresAt = nullableTimeUnix(expiresAt)
	address.LastVerificationAt = nullableTimeUnix(lastVerifiedAt)
	address.CreatedAt = createdAt.Unix()
	address.UpdatedAt = updatedAt.Unix()
	return &address, nil
}

const addressColumns = `auth_sub, address, verified_at, verification_hash,
	verification_expires_at, last_verification_at, created_at, updated_at`

func (s *Store) GetAddress(ctx context.Context, authSub string) (*EmailAddress, error) {
	return scanEmailAddress(s.db.QueryRowContext(ctx,
		`SELECT `+addressColumns+` FROM email_addresses WHERE auth_sub = $1`, authSub))
}

// UpsertAddressAndEnqueueVerification replaces the subject's address with an
// unverified snapshot and enqueues a durable verification job in the same
// transaction. A resend inside the cooldown returns *CooldownError without
// changing the existing row. Replacing an address marks older pending
// verification jobs skipped (address_changed).
func (s *Store) UpsertAddressAndEnqueueVerification(ctx context.Context, input AddressUpsertInput) (*EmailAddress, *EmailJob, error) {
	if input.JobID == "" {
		input.JobID = NewID()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = tx.Rollback() }()

	existing, err := scanEmailAddress(tx.QueryRowContext(ctx,
		`SELECT `+addressColumns+` FROM email_addresses WHERE auth_sub = $1`, input.AuthSub))
	if err != nil {
		return nil, nil, err
	}
	if existing != nil && existing.LastVerificationAt != nil && input.CooldownSeconds > 0 {
		elapsed := input.Now - *existing.LastVerificationAt
		if elapsed < int64(input.CooldownSeconds) {
			retry := int(int64(input.CooldownSeconds) - elapsed)
			if retry < 1 {
				retry = 1
			}
			return nil, nil, &CooldownError{RetryAfter: retry}
		}
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE email_jobs
		 SET state = 'skipped', skip_reason = 'address_changed', to_address = NULL,
		     verification_url = NULL, updated_at = $1
		 WHERE auth_sub = $2 AND purpose = 'verification' AND state = 'pending'`,
		unixTimestamp(input.Now), input.AuthSub,
	); err != nil {
		return nil, nil, err
	}

	createdAt := input.Now
	if existing != nil {
		createdAt = existing.CreatedAt
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO email_addresses
		 (auth_sub, address, verified_at, verification_hash, verification_expires_at,
		  last_verification_at, created_at, updated_at)
		 VALUES ($1, $2, NULL, $3, $4, $5, $6, $7)
		 ON CONFLICT(auth_sub) DO UPDATE SET
		   address = excluded.address,
		   verified_at = NULL,
		   verification_hash = excluded.verification_hash,
		   verification_expires_at = excluded.verification_expires_at,
		   last_verification_at = excluded.last_verification_at,
		   updated_at = excluded.updated_at`,
		input.AuthSub, input.Address, input.VerificationHash, unixTimestamp(input.ExpiresAt),
		unixTimestamp(input.Now), unixTimestamp(createdAt), unixTimestamp(input.Now),
	); err != nil {
		return nil, nil, err
	}

	next := input.Now
	job := &EmailJob{
		ID:              input.JobID,
		Purpose:         EmailPurposeVerification,
		AuthSub:         input.AuthSub,
		ToAddress:       &input.Address,
		VerificationURL: &input.VerificationURL,
		State:           EmailStatePending,
		NextAttemptAt:   &next,
		CreatedAt:       input.Now,
		UpdatedAt:       input.Now,
	}
	if err := insertEmailJob(ctx, tx, *job); err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	address, err := scanEmailAddress(s.db.QueryRowContext(ctx,
		`SELECT `+addressColumns+` FROM email_addresses WHERE auth_sub = $1`, input.AuthSub))
	if err != nil {
		return nil, nil, err
	}
	return address, job, nil
}

// ConfirmAddress performs the single-use conditional update binding the token
// hash to the caller's subject and the unexpired window.
func (s *Store) ConfirmAddress(ctx context.Context, authSub, tokenHash string, now int64) (bool, error) {
	result, err := s.db.ExecContext(ctx,
		`UPDATE email_addresses
		 SET verified_at = $1, verification_hash = NULL, verification_expires_at = NULL,
		     updated_at = $2
		 WHERE auth_sub = $3 AND verification_hash = $4 AND verified_at IS NULL
		   AND verification_expires_at IS NOT NULL AND verification_expires_at > $5`,
		unixTimestamp(now), unixTimestamp(now), authSub, tokenHash, unixTimestamp(now),
	)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return changed == 1, nil
}

// RemoveAddress deletes the subject's address if present. Recipient
// notification preference rows are preserved; pending notification jobs are
// skipped by the worker when revalidated.
func (s *Store) RemoveAddress(ctx context.Context, authSub string) (bool, error) {
	result, err := s.db.ExecContext(ctx,
		`DELETE FROM email_addresses WHERE auth_sub = $1`, authSub)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return changed > 0, nil
}
