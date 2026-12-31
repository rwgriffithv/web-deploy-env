package store

import "context"

// EmailJobStats is the queue-depth snapshot exposed by admin stats.
type EmailJobStats struct {
	Pending int64 `json:"pending"`
	Sending int64 `json:"sending"`
	Sent    int64 `json:"sent"`
	Failed  int64 `json:"failed"`
	Skipped int64 `json:"skipped"`
}

// StatsSnapshot is the stored-data summary exposed by admin stats.
type StatsSnapshot struct {
	Messages     int64         `json:"messages"`
	Deliveries   int64         `json:"deliveries"`
	Unread       int64         `json:"unread"`
	Read         int64         `json:"read"`
	Archived     int64         `json:"archived"`
	SoftDeleted  int64         `json:"softDeleted"`
	EmailJobs    EmailJobStats `json:"emailJobs"`
	Addresses    int64         `json:"addresses"`
	Tombstones   int64         `json:"tombstones"`
	Preferences  int64         `json:"preferences"`
	SettingsRows int64         `json:"settingsRows"`
}

func (s *Store) Stats(ctx context.Context) (StatsSnapshot, error) {
	var snapshot StatsSnapshot
	single := func(query string, dest *int64, args ...any) error {
		return s.db.QueryRowContext(ctx, query, args...).Scan(dest)
	}
	if err := single(`SELECT COUNT(*) FROM messages`, &snapshot.Messages); err != nil {
		return snapshot, err
	}
	if err := single(`SELECT COUNT(*) FROM deliveries`, &snapshot.Deliveries); err != nil {
		return snapshot, err
	}
	for _, state := range []struct {
		name string
		dest *int64
	}{
		{DeliveryStateUnread, &snapshot.Unread},
		{DeliveryStateRead, &snapshot.Read},
		{DeliveryStateArchived, &snapshot.Archived},
	} {
		if err := single(
			`SELECT COUNT(*) FROM deliveries WHERE state = $1 AND deleted_at IS NULL`,
			state.dest, state.name,
		); err != nil {
			return snapshot, err
		}
	}
	if err := single(`SELECT COUNT(*) FROM deliveries WHERE deleted_at IS NOT NULL`, &snapshot.SoftDeleted); err != nil {
		return snapshot, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT state, COUNT(*) FROM email_jobs GROUP BY state`)
	if err != nil {
		return snapshot, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var state string
		var count int64
		if err := rows.Scan(&state, &count); err != nil {
			return snapshot, err
		}
		switch state {
		case EmailStatePending:
			snapshot.EmailJobs.Pending = count
		case EmailStateSending:
			snapshot.EmailJobs.Sending = count
		case EmailStateSent:
			snapshot.EmailJobs.Sent = count
		case EmailStateFailed:
			snapshot.EmailJobs.Failed = count
		case EmailStateSkipped:
			snapshot.EmailJobs.Skipped = count
		}
	}
	if err := rows.Err(); err != nil {
		return snapshot, err
	}
	if err := single(`SELECT COUNT(*) FROM email_addresses`, &snapshot.Addresses); err != nil {
		return snapshot, err
	}
	if err := single(`SELECT COUNT(*) FROM email_preferences`, &snapshot.Preferences); err != nil {
		return snapshot, err
	}
	if err := single(`SELECT COUNT(*) FROM idempotency_tombstones`, &snapshot.Tombstones); err != nil {
		return snapshot, err
	}
	if err := single(`SELECT COUNT(*) FROM settings`, &snapshot.SettingsRows); err != nil {
		return snapshot, err
	}
	return snapshot, nil
}
