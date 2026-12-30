package store

import "context"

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
		query += ` AND state = ?`
		args = append(args, state)
	}
	if filter.Cursor != nil {
		if filter.Cursor.UpdatedAt < 0 || filter.Cursor.ID == "" || len(filter.Cursor.ID) > 128 {
			return nil, nil, ErrInvalidCursor
		}
		query += ` AND (updated_at < ? OR (updated_at = ? AND id < ?))`
		args = append(args, filter.Cursor.UpdatedAt, filter.Cursor.UpdatedAt, filter.Cursor.ID)
	}
	query += ` ORDER BY updated_at DESC, id DESC LIMIT ?`
	args = append(args, limit+1)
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
