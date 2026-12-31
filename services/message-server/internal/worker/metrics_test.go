package worker

import (
	"context"
	"database/sql"
	"net/textproto"
	"testing"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/email"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/metrics"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/store"

	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/testdb"
)

func TestWorkerMetricIncrementsAfterCommittedTransitions(t *testing.T) {
	t.Run("sent", func(t *testing.T) {
		ctx := context.Background()
		db := openStore(t)
		clock := int64(30_000)
		createVerificationJob(t, db, clock)
		counters := &metrics.Counters{}
		w := New(Deps{
			DB: db, Settings: testPolicy(), Sender: &fakeSender{},
			Now:    func() time.Time { return time.Unix(clock, 0).UTC() },
			Jitter: func(int64) int64 { return 0 }, PublicOrigin: "https://app.example",
			Counters: counters,
		})
		if claimed, err := w.ProcessNext(ctx); err != nil || !claimed {
			t.Fatalf("ProcessNext = %v, %v", claimed, err)
		}
		snapshot := counters.Snapshot()
		if snapshot.EmailSent != 1 || snapshot.EmailRetried != 0 || snapshot.EmailFailed != 0 {
			t.Fatalf("sent counters = %+v", snapshot)
		}
	})

	t.Run("retried", func(t *testing.T) {
		ctx := context.Background()
		db := openStore(t)
		clock := int64(31_000)
		createVerificationJob(t, db, clock)
		sender := &fakeSender{send: func(context.Context, email.Email) (string, error) {
			return "", &textproto.Error{Code: 450, Msg: "temporary"}
		}}
		counters := &metrics.Counters{}
		w := New(Deps{
			DB: db, Settings: testPolicy(), Sender: sender,
			Now:    func() time.Time { return time.Unix(clock, 0).UTC() },
			Jitter: func(int64) int64 { return 0 }, PublicOrigin: "https://app.example",
			Counters: counters,
		})
		if claimed, err := w.ProcessNext(ctx); err != nil || !claimed {
			t.Fatalf("ProcessNext = %v, %v", claimed, err)
		}
		snapshot := counters.Snapshot()
		if snapshot.EmailSent != 0 || snapshot.EmailRetried != 1 || snapshot.EmailFailed != 0 {
			t.Fatalf("retried counters = %+v", snapshot)
		}
	})

	t.Run("failed", func(t *testing.T) {
		ctx := context.Background()
		db := openStore(t)
		clock := int64(32_000)
		createVerificationJob(t, db, clock)
		sender := &fakeSender{send: func(context.Context, email.Email) (string, error) {
			return "", &textproto.Error{Code: 550, Msg: "bad recipient"}
		}}
		counters := &metrics.Counters{}
		w := New(Deps{
			DB: db, Settings: testPolicy(), Sender: sender,
			Now:    func() time.Time { return time.Unix(clock, 0).UTC() },
			Jitter: func(int64) int64 { return 0 }, PublicOrigin: "https://app.example",
			Counters: counters,
		})
		if claimed, err := w.ProcessNext(ctx); err != nil || !claimed {
			t.Fatalf("ProcessNext = %v, %v", claimed, err)
		}
		snapshot := counters.Snapshot()
		if snapshot.EmailSent != 0 || snapshot.EmailRetried != 0 || snapshot.EmailFailed != 1 {
			t.Fatalf("failed counters = %+v", snapshot)
		}
	})

	t.Run("stale claim completion increments nothing", func(t *testing.T) {
		ctx := context.Background()
		db := openStore(t)
		clock := int64(33_000)
		job := createVerificationJob(t, db, clock)
		counters := &metrics.Counters{}
		sender := &fakeSender{}
		sender.send = func(ctx context.Context, _ email.Email) (string, error) {
			if _, err := db.ReclaimExpiredEmailJobs(ctx, clock+store.EmailLeaseSeconds+1); err != nil {
				return "", err
			}
			second, _, err := db.ClaimNextEmailJob(ctx, clock+store.EmailLeaseSeconds+1,
				store.EmailLimits{LeaseSeconds: store.EmailLeaseSeconds}, true)
			if err != nil {
				return "", err
			}
			if second == nil || second.ID != job.ID || second.Attempts != 2 {
				return "", context.Canceled
			}
			return "ok", nil
		}
		w := New(Deps{
			DB: db, Settings: testPolicy(), Sender: sender,
			Now:    func() time.Time { return time.Unix(clock, 0).UTC() },
			Jitter: func(int64) int64 { return 0 }, PublicOrigin: "https://app.example",
			Counters: counters,
		})
		if claimed, err := w.ProcessNext(ctx); err != nil || !claimed {
			t.Fatalf("ProcessNext = %v, %v", claimed, err)
		}
		snapshot := counters.Snapshot()
		if snapshot.EmailSent != 0 || snapshot.EmailRetried != 0 || snapshot.EmailFailed != 0 ||
			snapshot.EmailSkipped != 0 || snapshot.EmailReclaimed != 0 {
			t.Fatalf("stale completion counters = %+v", snapshot)
		}
	})

	t.Run("skipped adds claim skip count", func(t *testing.T) {
		ctx := context.Background()
		db := openStore(t)
		clock := int64(34_000)
		createVerificationJob(t, db, clock)
		createVerificationJob(t, db, clock)
		counters := &metrics.Counters{}
		w := New(Deps{
			DB: db, Settings: testPolicy(), Sender: nil,
			Now:    func() time.Time { return time.Unix(clock, 0).UTC() },
			Jitter: func(int64) int64 { return 0 }, PublicOrigin: "https://app.example",
			Counters: counters,
		})
		if claimed, err := w.ProcessNext(ctx); err != nil || claimed {
			t.Fatalf("ProcessNext with nil sender = %v, %v", claimed, err)
		}
		if snapshot := counters.Snapshot(); snapshot.EmailSkipped == 0 {
			t.Fatalf("skipped counters = %+v", snapshot)
		}
	})

	t.Run("reclaimed counts only actually reclaimed rows", func(t *testing.T) {
		ctx := context.Background()
		db := openStore(t)
		clock := int64(35_000)
		if _, _, err := db.UpsertAddressAndEnqueueVerification(ctx, store.AddressUpsertInput{
			AuthSub: "alice", Address: "alice@example.com", VerificationHash: "h",
			VerificationURL: "https://app.example/confirm?token=t",
			Now:             clock, ExpiresAt: clock + 3600, CooldownSeconds: 0,
		}); err != nil {
			t.Fatal(err)
		}
		claimed, _, err := db.ClaimNextEmailJob(ctx, clock, store.EmailLimits{LeaseSeconds: 60}, true)
		if err != nil || claimed == nil {
			t.Fatalf("claim = %+v, %v", claimed, err)
		}
		nowClock := clock + 61
		counters := &metrics.Counters{}
		w := New(Deps{
			DB: db, Settings: testPolicy(), Sender: &fakeSender{},
			Now:    func() time.Time { return time.Unix(nowClock, 0).UTC() },
			Jitter: func(int64) int64 { return 0 }, PublicOrigin: "https://app.example",
			Counters: counters,
		})
		w.reclaim(ctx)
		if snapshot := counters.Snapshot(); snapshot.EmailReclaimed != 1 {
			t.Fatalf("first reclaim counters = %+v", snapshot)
		}
		w.reclaim(ctx)
		if snapshot := counters.Snapshot(); snapshot.EmailReclaimed != 1 {
			t.Fatalf("second reclaim counters = %+v", snapshot)
		}
	})
}

func TestFanoutWorkerMetricIncrementsAfterCommittedTransitions(t *testing.T) {
	ctx := context.Background()

	t.Run("batches and completion", func(t *testing.T) {
		db := openStore(t)
		clock := int64(40_000)
		group := createTestGroup(t, db, "alice", store.ContentProtectionPlaintext,
			"Metric Fanout", []string{"m01", "m02"}, clock)
		content := store.ConversationContent{
			ContentProtection: store.ContentProtectionPlaintext,
			ContentEnvelope:   envelope(`{"body":"metrics"}`),
		}
		sent := sendGroupMessage(t, db, group.ID, "alice", content, "metrics-fanout", clock+1, true)
		policy := testPolicy()
		policy["fanout_batch_size"] = 10
		counters := &metrics.Counters{}
		f := NewFanout(FanoutDeps{
			DB: db, Settings: policy, EmailEnabled: true,
			Now:      func() time.Time { return time.Unix(clock+2, 0).UTC() },
			Interval: 2 * time.Second, Jitter: func(int64) int64 { return 0 },
			Counters: counters,
		})
		processed, err := f.ProcessNext(ctx)
		if err != nil || !processed {
			t.Fatalf("ProcessNext = %v, %v", processed, err)
		}
		job, err := db.GetFanoutJob(ctx, sent.Message.ID)
		if err != nil || job.State != store.FanoutStateComplete {
			t.Fatalf("fanout job = %+v, %v", job, err)
		}
		snapshot := counters.Snapshot()
		if snapshot.FanoutBatches != 1 || snapshot.FanoutCompleted != 1 || snapshot.FanoutFailed != 0 {
			t.Fatalf("fanout complete counters = %+v", snapshot)
		}
		// Calling again with nothing due must not increment batch/completion.
		if processed, err := f.ProcessNext(ctx); err != nil || processed {
			t.Fatalf("empty ProcessNext = %v, %v", processed, err)
		}
		if snapshot = counters.Snapshot(); snapshot.FanoutBatches != 1 || snapshot.FanoutCompleted != 1 {
			t.Fatalf("fanout after empty drain counters = %+v", snapshot)
		}
	})

	t.Run("failed terminal transition", func(t *testing.T) {
		dsn := testdb.DSN(t)
		db, err := store.Open(context.Background(), store.Options{DatabaseURL: dsn})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		clock := int64(41_000)
		group := createTestGroup(t, db, "alice", store.ContentProtectionPlaintext,
			"Metric Fanout Fail", []string{"m01"}, clock)
		content := store.ConversationContent{
			ContentProtection: store.ContentProtectionPlaintext,
			ContentEnvelope:   envelope(`{"body":"metrics-fail"}`),
		}
		sent := sendGroupMessage(t, db, group.ID, "alice", content, "metrics-fanout-fail", clock+1, true)
		raw, err := sql.Open("pgx", dsn)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := raw.Exec(`DELETE FROM group_memberships WHERE group_id = $1`, group.ID); err != nil {
			_ = raw.Close()
			t.Fatal(err)
		}
		if err := raw.Close(); err != nil {
			t.Fatal(err)
		}
		counters := &metrics.Counters{}
		f := NewFanout(FanoutDeps{
			DB: db, Settings: testPolicy(), EmailEnabled: true,
			Now:      func() time.Time { return time.Unix(clock+3, 0).UTC() },
			Interval: 2 * time.Second, Jitter: func(int64) int64 { return 0 },
			Counters: counters,
		})
		processed, err := f.ProcessNext(ctx)
		if err != nil || !processed {
			t.Fatalf("ProcessNext = %v, %v", processed, err)
		}
		job, err := db.GetFanoutJob(ctx, sent.Message.ID)
		if err != nil || job.State != store.FanoutStateFailed {
			t.Fatalf("failed fanout job = %+v, %v", job, err)
		}
		snapshot := counters.Snapshot()
		if snapshot.FanoutBatches != 1 || snapshot.FanoutCompleted != 0 || snapshot.FanoutFailed != 1 {
			t.Fatalf("fanout failed counters = %+v", snapshot)
		}
	})
}
