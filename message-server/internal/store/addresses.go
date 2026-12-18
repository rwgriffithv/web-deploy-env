package store

import (
	"context"
	"database/sql"
	"errors"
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
		verifiedAt     sql.NullInt64
		hash           sql.NullString
		expiresAt      sql.NullInt64
		lastVerifiedAt sql.NullInt64
	)
	if err := row.Scan(
		&address.AuthSub, &address.Address, &verifiedAt, &hash, &expiresAt,
		&lastVerifiedAt, &address.CreatedAt, &address.UpdatedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	if verifiedAt.Valid {
		address.VerifiedAt = ptrInt(verifiedAt.Int64)
	}
	if hash.Valid {
		value := hash.String
		address.VerificationHash = &value
	}
	if expiresAt.Valid {
		address.VerificationExpiresAt = ptrInt(expiresAt.Int64)
	}
	if lastVerifiedAt.Valid {
		address.LastVerificationAt = ptrInt(lastVerifiedAt.Int64)
	}
	return &address, nil
}

const addressColumns = `auth_sub, address, verified_at, verification_hash,
	verification_expires_at, last_verification_at, created_at, updated_at`

func (s *Store) GetAddress(ctx context.Context, authSub string) (*EmailAddress, error) {
	return scanEmailAddress(s.db.QueryRowContext(ctx,
		`SELECT `+addressColumns+` FROM email_addresses WHERE auth_sub = ?`, authSub))
}

func (s *Store) GetPreference(ctx context.Context, authSub string) (bool, error) {
	var forward int
	err := s.db.QueryRowContext(ctx,
		`SELECT forward_to_email FROM email_preferences WHERE auth_sub = ?`, authSub,
	).Scan(&forward)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return forward == 1, nil
}

func (s *Store) SetPreference(ctx context.Context, authSub string, forward bool, now int64) error {
	value := 0
	if forward {
		value = 1
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO email_preferences (auth_sub, forward_to_email, updated_at)
		 VALUES (?, ?, ?)
		 ON CONFLICT(auth_sub) DO UPDATE SET
		   forward_to_email = excluded.forward_to_email,
		   updated_at = excluded.updated_at`,
		authSub, value, now,
	)
	return err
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
		`SELECT `+addressColumns+` FROM email_addresses WHERE auth_sub = ?`, input.AuthSub))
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
		 SET state = 'skipped', skip_reason = 'address_changed', updated_at = ?
		 WHERE auth_sub = ? AND purpose = 'verification' AND state = 'pending'`,
		input.Now, input.AuthSub,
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
		 VALUES (?, ?, NULL, ?, ?, ?, ?, ?)
		 ON CONFLICT(auth_sub) DO UPDATE SET
		   address = excluded.address,
		   verified_at = NULL,
		   verification_hash = excluded.verification_hash,
		   verification_expires_at = excluded.verification_expires_at,
		   last_verification_at = excluded.last_verification_at,
		   updated_at = excluded.updated_at`,
		input.AuthSub, input.Address, input.VerificationHash, input.ExpiresAt,
		input.Now, createdAt, input.Now,
	); err != nil {
		return nil, nil, err
	}

	next := input.Now
	job := &EmailJob{
		ID:              input.JobID,
		Purpose:         EmailPurposeVerification,
		AuthSub:         input.AuthSub,
		ToAddress:       input.Address,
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
		`SELECT `+addressColumns+` FROM email_addresses WHERE auth_sub = ?`, input.AuthSub))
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
		 SET verified_at = ?, verification_hash = NULL, verification_expires_at = NULL,
		     updated_at = ?
		 WHERE auth_sub = ? AND verification_hash = ? AND verified_at IS NULL
		   AND verification_expires_at IS NOT NULL AND verification_expires_at > ?`,
		now, now, authSub, tokenHash, now,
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

// RemoveAddress deletes the subject's address if present. Forwarding
// preference rows are left untouched; pending forward jobs are skipped by the
// worker when they are next validated.
func (s *Store) RemoveAddress(ctx context.Context, authSub string) (bool, error) {
	result, err := s.db.ExecContext(ctx,
		`DELETE FROM email_addresses WHERE auth_sub = ?`, authSub)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return changed > 0, nil
}
