package store

import (
	"context"
	"fmt"
)

// EmailJobCursor is the deterministic (updated_at DESC, id DESC) keyset
// position for the admin email job list.
type EmailJobCursor struct {
	UpdatedAt int64
	ID        string
}

// EmailJobListFilter selects one bounded admin email job page.
type EmailJobListFilter struct {
	State  string
	Limit  int
	Cursor *EmailJobCursor
}

func validEmailJobListState(state string) bool {
	switch state {
	case "", "all", EmailStateFailed, EmailStateSkipped, EmailStatePending,
		EmailStateSending, EmailStateSent:
		return true
	default:
		return false
	}
}

// ListEmailJobs returns one page of admin email job rows ordered by
// (updated_at DESC, id DESC). The default state filter is failed.
func (s *Store) ListEmailJobs(ctx context.Context, filter EmailJobListFilter) ([]EmailJob, *EmailJobCursor, error) {
	state := filter.State
	if state == "" {
		state = EmailStateFailed
	}
	if !validEmailJobListState(state) {
		return nil, nil, ErrInvalidRequest
	}
	limit := filter.Limit
	if limit == 0 {
		limit = 20
	}
	if limit < 1 || limit > 100 {
		return nil, nil, ErrInvalidRequest
	}
	query := `SELECT ` + emailJobColumns + ` FROM email_jobs WHERE 1 = 1`
	args := []any{}
	if state != "all" {
		args = append(args, state)
		query += fmt.Sprintf(` AND state = $%d`, len(args))
	}
	if filter.Cursor != nil {
		if filter.Cursor.UpdatedAt < 0 || filter.Cursor.ID == "" || len(filter.Cursor.ID) > 128 {
			return nil, nil, ErrInvalidCursor
		}
		updatedAt := unixTimestamp(filter.Cursor.UpdatedAt)
		args = append(args, updatedAt, updatedAt, filter.Cursor.ID)
		query += fmt.Sprintf(` AND (updated_at < $%d OR (updated_at = $%d AND id < $%d))`,
			len(args)-2, len(args)-1, len(args))
	}
	args = append(args, limit+1)
	query += fmt.Sprintf(` ORDER BY updated_at DESC, id DESC LIMIT $%d`, len(args))
	jobs, err := queryEmailJobs(ctx, s.db, query, args...)
	if err != nil {
		return nil, nil, err
	}
	var next *EmailJobCursor
	if len(jobs) > limit {
		jobs = jobs[:limit]
		last := jobs[len(jobs)-1]
		next = &EmailJobCursor{UpdatedAt: last.UpdatedAt, ID: last.ID}
	}
	return jobs, next, nil
}
