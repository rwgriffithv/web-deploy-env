package store

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

func seedEmailAddress(t *testing.T, s *Store, authSub, address string) {
	t.Helper()
	_, err := s.db.Exec(
		`INSERT INTO email_addresses
		 (auth_sub, address, verified_at, verification_hash, verification_expires_at,
		  last_verification_at, created_at, updated_at)
		 VALUES ($1, $2, NULL, $3, to_timestamp(9999999999), NULL, to_timestamp(0), to_timestamp(0))
		 ON CONFLICT(auth_sub) DO UPDATE SET
		   address = excluded.address,
		   verified_at = NULL,
		   verification_hash = excluded.verification_hash,
		   verification_expires_at = excluded.verification_expires_at,
		   updated_at = excluded.updated_at`,
		authSub, address, "hash-"+authSub,
	)
	if err != nil {
		t.Fatal(err)
	}
}

func insertTestEmailJob(t *testing.T, s *Store, job EmailJob) {
	t.Helper()
	tx, err := s.db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := insertEmailJob(context.Background(), tx, job); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func addPendingVerificationJob(t *testing.T, s *Store, id, authSub, address string, due, created int64) {
	t.Helper()
	url := "https://app.example/confirm?token=" + id
	insertTestEmailJob(t, s, EmailJob{
		ID: id, Purpose: EmailPurposeVerification, AuthSub: authSub,
		ToAddress: &address, VerificationURL: &url, State: EmailStatePending,
		NextAttemptAt: &due, CreatedAt: created, UpdatedAt: created,
	})
}

func addSentEmailJob(t *testing.T, s *Store, id, authSub string, sentAt int64) {
	t.Helper()
	insertTestEmailJob(t, s, EmailJob{
		ID: id, Purpose: EmailPurposeVerification, AuthSub: authSub,
		State: EmailStateSent, SentAt: &sentAt, CreatedAt: sentAt - 1, UpdatedAt: sentAt,
	})
}

func TestClaimEmailRecipientCapSkipsCappedRecipientAndProceeds(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	now := int64(10000)
	seedEmailAddress(t, s, "alice", "alice@example.com")
	seedEmailAddress(t, s, "bob", "bob@example.com")
	addSentEmailJob(t, s, "alice-sent", "alice", now-10)
	addPendingVerificationJob(t, s, "alice-pending-1", "alice", "alice@example.com", now-5, now-5)
	addPendingVerificationJob(t, s, "alice-pending-2", "alice", "alice@example.com", now-4, now-4)
	addPendingVerificationJob(t, s, "bob-pending", "bob", "bob@example.com", now-3, now-3)

	claimed, skipped, err := s.ClaimNextEmailJob(ctx, now,
		EmailLimits{PerRecipientPerHour: 1, LeaseSeconds: 30}, true)
	if err != nil || claimed == nil || claimed.ID != "bob-pending" || skipped != 0 {
		t.Fatalf("capped-first claim = %+v, skipped=%d, err=%v", claimed, skipped, err)
	}
	for _, id := range []string{"alice-pending-1", "alice-pending-2"} {
		stored, err := s.GetEmailJob(ctx, id)
		if err != nil || stored == nil || stored.State != EmailStatePending {
			t.Fatalf("%s after claim = %+v, %v", id, stored, err)
		}
	}

	// All remaining jobs are capped: no job is returned and nothing is skipped.
	claimed, skipped, err = s.ClaimNextEmailJob(ctx, now,
		EmailLimits{PerRecipientPerHour: 1, LeaseSeconds: 30}, true)
	if err != nil || claimed != nil || skipped != 0 {
		t.Fatalf("all capped claim = %+v, skipped=%d, err=%v", claimed, skipped, err)
	}
}

func TestClaimEmailRecipientCapSkipsMoreThanOneHundredCappedJobs(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	now := int64(100000)
	seedEmailAddress(t, s, "alice", "alice@example.com")
	seedEmailAddress(t, s, "bob", "bob@example.com")
	addSentEmailJob(t, s, "alice-sent", "alice", now-10)
	for i := 0; i < 105; i++ {
		id := fmt.Sprintf("alice-%03d", i)
		addPendingVerificationJob(t, s, id, "alice", "alice@example.com", now-500+int64(i), now-500+int64(i))
	}
	addPendingVerificationJob(t, s, "bob-pending", "bob", "bob@example.com", now-100, now-100)

	claimed, skipped, err := s.ClaimNextEmailJob(ctx, now,
		EmailLimits{PerRecipientPerHour: 1, LeaseSeconds: 30}, true)
	if err != nil || claimed == nil || claimed.ID != "bob-pending" || skipped != 0 {
		t.Fatalf("claim = %+v, skipped=%d, err=%v", claimed, skipped, err)
	}
}

func TestClaimEmailSkipSweepBeforeEligibleAndBeyondSweep(t *testing.T) {
	for _, skippable := range []int{100, 101} {
		t.Run(fmt.Sprintf("%d-skippable", skippable), func(t *testing.T) {
			ctx := context.Background()
			s := openTestStore(t)
			now := int64(50000)
			seedEmailAddress(t, s, "alice", "new@example.com")
			seedEmailAddress(t, s, "bob", "bob@example.com")
			for i := 0; i < skippable; i++ {
				id := fmt.Sprintf("skip-%03d", i)
				addPendingVerificationJob(t, s, id, "alice", "old@example.com", now-1000+int64(i), now-1000+int64(i))
			}
			addPendingVerificationJob(t, s, "bob-pending", "bob", "bob@example.com", now, now)

			claimed, skipped, err := s.ClaimNextEmailJob(ctx, now,
				EmailLimits{LeaseSeconds: 30}, true)
			if err != nil || claimed == nil || claimed.ID != "bob-pending" {
				t.Fatalf("claim = %+v, skipped=%d, err=%v", claimed, skipped, err)
			}
			if skipped != skippable {
				t.Fatalf("skipped = %d, want %d", skipped, skippable)
			}
			for i := 0; i < skippable; i++ {
				id := fmt.Sprintf("skip-%03d", i)
				stored, err := s.GetEmailJob(ctx, id)
				if err != nil || stored == nil || stored.State != EmailStateSkipped ||
					stored.SkipReason == nil || *stored.SkipReason != "address_changed" {
					t.Fatalf("%s = %+v, %v", id, stored, err)
				}
				wantNoEmailPayload(t, stored)
			}
		})
	}
}

func TestClaimEmailSkippableThenCappedThenEligible(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	now := int64(70000)
	seedEmailAddress(t, s, "alice", "alice@example.com")
	seedEmailAddress(t, s, "bob", "bob@example.com")
	seedEmailAddress(t, s, "carol", "carol@example.com")
	addSentEmailJob(t, s, "alice-sent", "alice", now-10)
	// Skippable job for carol mismatches its stored address.
	addPendingVerificationJob(t, s, "carol-old", "carol", "old@example.com", now-4, now-4)
	addPendingVerificationJob(t, s, "alice-capped", "alice", "alice@example.com", now-3, now-3)
	addPendingVerificationJob(t, s, "bob-pending", "bob", "bob@example.com", now-2, now-2)

	claimed, skipped, err := s.ClaimNextEmailJob(ctx, now,
		EmailLimits{PerRecipientPerHour: 1, LeaseSeconds: 30}, true)
	if err != nil || claimed == nil || claimed.ID != "bob-pending" || skipped != 1 {
		t.Fatalf("claim = %+v, skipped=%d, err=%v", claimed, skipped, err)
	}
}

func TestClaimEmailDisabledAndGlobalCapSkipSweep(t *testing.T) {
	t.Run("email disabled", func(t *testing.T) {
		ctx := context.Background()
		s := openTestStore(t)
		now := int64(80000)
		seedEmailAddress(t, s, "alice", "alice@example.com")
		addPendingVerificationJob(t, s, "alice-1", "alice", "alice@example.com", now-2, now-2)
		addPendingVerificationJob(t, s, "alice-2", "alice", "alice@example.com", now-1, now-1)
		claimed, skipped, err := s.ClaimNextEmailJob(ctx, now, EmailLimits{LeaseSeconds: 30}, false)
		if err != nil || claimed != nil || skipped != 2 {
			t.Fatalf("disabled claim = %+v, skipped=%d, err=%v", claimed, skipped, err)
		}
		for _, id := range []string{"alice-1", "alice-2"} {
			stored, err := s.GetEmailJob(ctx, id)
			if err != nil || stored == nil || stored.State != EmailStateSkipped ||
				stored.SkipReason == nil || *stored.SkipReason != "email_disabled" {
				t.Fatalf("%s = %+v, %v", id, stored, err)
			}
			wantNoEmailPayload(t, stored)
		}
	})
	t.Run("global cap after skip sweep", func(t *testing.T) {
		ctx := context.Background()
		s := openTestStore(t)
		now := int64(81000)
		seedEmailAddress(t, s, "alice", "new@example.com")
		addSentEmailJob(t, s, "global-sent", "alice", now-10)
		addPendingVerificationJob(t, s, "skip-1", "alice", "old@example.com", now-3, now-3)
		addPendingVerificationJob(t, s, "skip-2", "alice", "old@example.com", now-2, now-2)
		claimed, skipped, err := s.ClaimNextEmailJob(ctx, now,
			EmailLimits{GlobalPerMinute: 1, LeaseSeconds: 30}, true)
		if err != nil || claimed != nil || skipped != 2 {
			t.Fatalf("global capped claim = %+v, skipped=%d, err=%v", claimed, skipped, err)
		}
		for _, id := range []string{"skip-1", "skip-2"} {
			stored, err := s.GetEmailJob(ctx, id)
			if err != nil || stored == nil || stored.State != EmailStateSkipped {
				t.Fatalf("%s = %+v, %v", id, stored, err)
			}
		}
	})
	t.Run("zero caps are unlimited", func(t *testing.T) {
		ctx := context.Background()
		s := openTestStore(t)
		now := int64(82000)
		seedEmailAddress(t, s, "alice", "alice@example.com")
		for i := 0; i < 5; i++ {
			addSentEmailJob(t, s, fmt.Sprintf("sent-%d", i), "alice", now-10+int64(i))
		}
		addPendingVerificationJob(t, s, "pending", "alice", "alice@example.com", now, now)
		claimed, skipped, err := s.ClaimNextEmailJob(ctx, now, EmailLimits{LeaseSeconds: 30}, true)
		if err != nil || claimed == nil || claimed.ID != "pending" || skipped != 0 {
			t.Fatalf("unlimited claim = %+v, skipped=%d, err=%v", claimed, skipped, err)
		}
	})
}

func TestClaimEmailCapExactBoundariesAndLeaseExpiry(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	now := int64(90000)
	seedEmailAddress(t, s, "alice", "alice@example.com")
	// A send exactly 3600 seconds ago is outside the trailing hour window.
	addSentEmailJob(t, s, "boundary-sent", "alice", now-3600)
	addPendingVerificationJob(t, s, "alice-1", "alice", "alice@example.com", now-2, now-2)
	addPendingVerificationJob(t, s, "alice-2", "alice", "alice@example.com", now-1, now-1)
	claimed, _, err := s.ClaimNextEmailJob(ctx, now,
		EmailLimits{PerRecipientPerHour: 1, LeaseSeconds: 10}, true)
	if err != nil || claimed == nil || claimed.ID != "alice-1" {
		t.Fatalf("boundary claim = %+v, %v", claimed, err)
	}
	if claimed.NextAttemptAt == nil || claimed.LeasedUntil == nil || *claimed.LeasedUntil != now+10 {
		t.Fatalf("claim lease = %+v", claimed)
	}
	if updated, err := s.CompleteEmailJobSent(ctx, claimed.ID, *claimed.ClaimToken, now); err != nil || !updated {
		t.Fatalf("complete = %v, %v", updated, err)
	}
	// Now alice sent at `now`, so a request at now+1 is capped.
	claimed, skipped, err := s.ClaimNextEmailJob(ctx, now+1,
		EmailLimits{PerRecipientPerHour: 1, LeaseSeconds: 10}, true)
	if err != nil || claimed != nil || skipped != 0 {
		t.Fatalf("post-send capped claim = %+v, skipped=%d, err=%v", claimed, skipped, err)
	}
	// A send exactly 60 seconds ago is outside the global minute window.
	t.Run("global boundary", func(t *testing.T) {
		s := openTestStore(t)
		seedEmailAddress(t, s, "bob", "bob@example.com")
		addSentEmailJob(t, s, "boundary-global", "bob", now-60)
		addPendingVerificationJob(t, s, "bob-pending", "bob", "bob@example.com", now, now)
		claimed, _, err := s.ClaimNextEmailJob(ctx, now,
			EmailLimits{GlobalPerMinute: 1, LeaseSeconds: 30}, true)
		if err != nil || claimed == nil || claimed.ID != "bob-pending" {
			t.Fatalf("global boundary claim = %+v, %v", claimed, err)
		}
	})
	t.Run("lease expiry", func(t *testing.T) {
		s := openTestStore(t)
		seedEmailAddress(t, s, "carol", "carol@example.com")
		addPendingVerificationJob(t, s, "carol-pending", "carol", "carol@example.com", now, now)
		claimed, _, err := s.ClaimNextEmailJob(ctx, now, EmailLimits{LeaseSeconds: 10}, true)
		if err != nil || claimed == nil {
			t.Fatalf("claim = %+v, %v", claimed, err)
		}
		if reclaimed, err := s.ReclaimExpiredEmailJobs(ctx, now+9); err != nil || reclaimed != 0 {
			t.Fatalf("early reclaim = %d, %v", reclaimed, err)
		}
		if reclaimed, err := s.ReclaimExpiredEmailJobs(ctx, now+10); err != nil || reclaimed != 1 {
			t.Fatalf("boundary reclaim = %d, %v", reclaimed, err)
		}
		stored, err := s.GetEmailJob(ctx, "carol-pending")
		if err != nil || stored == nil || stored.State != EmailStatePending ||
			stored.NextAttemptAt == nil || *stored.NextAttemptAt != now+10 {
			t.Fatalf("reclaimed job = %+v, %v", stored, err)
		}
	})
}

func TestListEmailJobsOrderingFilteringCursorAndRetryStates(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	seedEmailAddress(t, s, "alice", "alice@example.com")
	addSentEmailJob(t, s, "job-a", "alice", 100)
	addSentEmailJob(t, s, "job-b", "alice", 200)
	addPendingVerificationJob(t, s, "job-c", "alice", "alice@example.com", 300, 300)

	// Default filter is failed; no failed rows exist.
	jobs, next, err := s.ListEmailJobs(ctx, EmailJobListFilter{})
	if err != nil || len(jobs) != 0 || next != nil {
		t.Fatalf("default list = %+v, next=%v, err=%v", jobs, next, err)
	}
	// All rows ordered updated_at DESC, id DESC.
	jobs, next, err = s.ListEmailJobs(ctx, EmailJobListFilter{State: "all", Limit: 2})
	if err != nil || len(jobs) != 2 || next == nil {
		t.Fatalf("first page = %+v, next=%v, err=%v", jobs, next, err)
	}
	if jobs[0].ID != "job-c" || jobs[1].ID != "job-b" {
		t.Fatalf("first page order = %s, %s", jobs[0].ID, jobs[1].ID)
	}
	jobs, next, err = s.ListEmailJobs(ctx, EmailJobListFilter{
		State: "all", Limit: 2, Cursor: &EmailJobCursor{UpdatedAt: next.UpdatedAt, ID: next.ID},
	})
	if err != nil || len(jobs) != 1 || jobs[0].ID != "job-a" || next != nil {
		t.Fatalf("second page = %+v, next=%v, err=%v", jobs, next, err)
	}
	if _, _, err := s.ListEmailJobs(ctx, EmailJobListFilter{State: "bogus"}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("bogus state error = %v", err)
	}
	if _, _, err := s.ListEmailJobs(ctx, EmailJobListFilter{State: "all", Limit: 101}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("over-limit error = %v", err)
	}
	for _, badCursor := range []*EmailJobCursor{
		{},
		{UpdatedAt: -1, ID: "job-a"},
		{UpdatedAt: 1, ID: string(make([]byte, 129))},
	} {
		if _, _, err := s.ListEmailJobs(ctx, EmailJobListFilter{State: "all", Cursor: badCursor}); !errors.Is(err, ErrInvalidCursor) {
			t.Fatalf("bad cursor %+v error = %v", badCursor, err)
		}
	}

	// Retry only accepts failed jobs and covers every state.
	states := []string{EmailStatePending, EmailStateSending, EmailStateSent, EmailStateSkipped, EmailStateFailed}
	for i, state := range states {
		id := fmt.Sprintf("retry-%d", i)
		now := int64(1000 + i)
		if state == EmailStateSent || state == EmailStateSkipped {
			insertTestEmailJob(t, s, EmailJob{ID: id, Purpose: EmailPurposeVerification, AuthSub: "alice", State: state, SentAt: &now, CreatedAt: now, UpdatedAt: now})
		} else {
			insertTestEmailJob(t, s, EmailJob{ID: id, Purpose: EmailPurposeVerification, AuthSub: "alice", State: state, CreatedAt: now, UpdatedAt: now})
		}
		job, err := s.RetryFailedEmailJob(ctx, id, now+10)
		if state == EmailStateFailed {
			if err != nil || job == nil || job.State != EmailStatePending || job.Attempts != 0 {
				t.Fatalf("failed retry = %+v, %v", job, err)
			}
		} else if !errors.Is(err, ErrInvalidEmailState) {
			t.Fatalf("retry state %s error = %v, want ErrInvalidEmailState", state, err)
		}
	}
	if _, err := s.RetryFailedEmailJob(ctx, "missing", 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing retry error = %v", err)
	}
}
