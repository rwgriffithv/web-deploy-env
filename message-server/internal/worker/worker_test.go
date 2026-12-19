package worker

import (
	"context"
	"errors"
	"log/slog"
	"net/textproto"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rwgriffithv/web-deploy-env/message-server/internal/email"
	"github.com/rwgriffithv/web-deploy-env/message-server/internal/store"
)

type mapPolicy map[string]int

func (m mapPolicy) Get(key string) int { return m[key] }

type fakeSender struct {
	send  func(ctx context.Context, message email.Email) (string, error)
	calls []email.Email
}

func (f *fakeSender) Send(ctx context.Context, message email.Email) (string, error) {
	f.calls = append(f.calls, message)
	if f.send != nil {
		return f.send(ctx, message)
	}
	return "ok", nil
}

func testPolicy() mapPolicy {
	return mapPolicy{
		"email_max_attempts":                   5,
		"email_backoff_base_seconds":           10,
		"email_backoff_max_seconds":            25,
		"email_global_per_minute":              1000,
		"email_per_recipient_per_hour":         1000,
		"verification_resend_cooldown_seconds": 0,
	}
}

func openStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "message.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func createVerificationJob(t *testing.T, db *store.Store, now int64) *store.EmailJob {
	t.Helper()
	_, job, err := db.UpsertAddressAndEnqueueVerification(context.Background(), store.AddressUpsertInput{
		AuthSub:          "alice",
		Address:          "alice@example.com",
		VerificationHash: "hash-verification-secret",
		VerificationURL:  "https://app.example/confirm?token=secret-token-value",
		Now:              now,
		ExpiresAt:        now + 3600,
		CooldownSeconds:  0,
	})
	if err != nil {
		t.Fatal(err)
	}
	return job
}

func newTestWorker(db *store.Store, policy mapPolicy, sender email.Sender, clock *int64) (*Worker, *strings.Builder) {
	var logs strings.Builder
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	w := New(Deps{
		DB:       db,
		Settings: policy,
		Sender:   sender,
		Logger:   logger,
		Now:      func() time.Time { return time.Unix(*clock, 0).UTC() },
		Jitter:   func(int64) int64 { return 0 },
	})
	return w, &logs
}

func TestWorkerSendsVerificationAndDoesNotLogPayloads(t *testing.T) {
	ctx := context.Background()
	db := openStore(t)
	clock := int64(1000)
	job := createVerificationJob(t, db, clock)
	sender := &fakeSender{}
	w, logs := newTestWorker(db, testPolicy(), sender, &clock)
	claimed, err := w.ProcessNext(ctx)
	if err != nil || !claimed {
		t.Fatalf("ProcessNext = %v, %v", claimed, err)
	}
	if len(sender.calls) != 1 {
		t.Fatalf("sender calls = %d", len(sender.calls))
	}
	message := sender.calls[0]
	if message.To != "alice@example.com" || message.MessageID != job.ID ||
		message.Subject == "" || !strings.Contains(message.Text, "https://app.example/confirm?token=secret-token-value") {
		t.Fatalf("verification email = %+v", message)
	}
	stored, err := db.GetEmailJob(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.State != store.EmailStateSent || stored.Attempts != 1 || stored.SentAt == nil ||
		*stored.SentAt != clock || stored.ClaimToken != nil {
		t.Fatalf("stored job = %+v", stored)
	}
	// Logs contain identifiers and state only, never address, URL, token, subject, or body.
	for _, secret := range []string{"alice@example.com", "secret-token-value", "app.example", "Confirm your forwarding address"} {
		if strings.Contains(logs.String(), secret) {
			t.Fatalf("log leaked %q:\n%s", secret, logs.String())
		}
	}
	if !strings.Contains(logs.String(), job.ID) {
		t.Fatalf("log missing job id:\n%s", logs.String())
	}
}

func TestWorkerForwardsMessageAndSkipsStaleVerification(t *testing.T) {
	ctx := context.Background()
	db := openStore(t)
	clock := int64(2000)
	// Upsert creates a pending verification job; confirming the address makes
	// that job stale so the worker skips it while claiming the forward job.
	_, verificationJob, err := db.UpsertAddressAndEnqueueVerification(ctx, store.AddressUpsertInput{
		AuthSub: "alice", Address: "alice@example.com", VerificationHash: "verification-hash",
		VerificationURL: "https://app.example/confirm?token=t", Now: clock, ExpiresAt: clock + 3600,
	})
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := db.ConfirmAddress(ctx, "alice", "verification-hash", clock+1); err != nil || !ok {
		t.Fatalf("confirm = %v, %v", ok, err)
	}
	if err := db.SetPreference(ctx, "alice", true, clock+1); err != nil {
		t.Fatal(err)
	}
	hash, err := store.RequestHash(store.CanonicalSendPayload{
		Recipients: []string{"alice"}, Kind: "qa_reply", Subject: "Your question was answered",
		Body: "An admin replied in the app.", ActionURL: "https://app.example/threads/42",
		ForwardToEmail: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := db.SendMessage(ctx, store.SendInput{
		SourceApp: "app-client", SenderPrincipal: "user:admin", SenderKind: store.SenderKindUser,
		SenderAuthSub: ptr("admin"), Kind: "qa_reply", Subject: "Your question was answered",
		Body: "An admin replied in the app.", ActionURL: ptr("https://app.example/threads/42"),
		RequestHash: hash, IdempotencyKey: "forward-test-key", Recipients: []string{"alice"},
		ForwardToEmail: true, EmailEnabled: true, Now: clock + 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.EmailJobs) != 1 {
		t.Fatalf("forward jobs = %+v", result.EmailJobs)
	}
	forwardJob := result.EmailJobs[0]
	clock = clock + 1
	sender := &fakeSender{}
	w, _ := newTestWorker(db, testPolicy(), sender, &clock)
	claimed, err := w.ProcessNext(ctx)
	if err != nil || !claimed {
		t.Fatalf("ProcessNext = %v, %v", claimed, err)
	}
	if len(sender.calls) != 1 {
		t.Fatalf("sender calls = %d, want 1 forward", len(sender.calls))
	}
	message := sender.calls[0]
	if message.To != "alice@example.com" || message.MessageID != forwardJob.ID ||
		message.Subject != "Your question was answered" ||
		!strings.Contains(message.Text, "An admin replied in the app.") ||
		!strings.Contains(message.Text, "Open: https://app.example/threads/42") {
		t.Fatalf("forward email = %+v", message)
	}
	stale, err := db.GetEmailJob(ctx, verificationJob.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stale.State != store.EmailStateSkipped || stale.SkipReason == nil || *stale.SkipReason != "address_changed" {
		t.Fatalf("stale verification job = %+v", stale)
	}
}

func TestWorkerTransientBackoffPermanentAndRetry(t *testing.T) {
	ctx := context.Background()
	db := openStore(t)
	clock := int64(3000)
	job := createVerificationJob(t, db, clock)
	sender := &fakeSender{send: func(context.Context, email.Email) (string, error) {
		return "", &textproto.Error{Code: 450, Msg: "temporary"}
	}}
	w, logs := newTestWorker(db, testPolicy(), sender, &clock)

	// Attempt 1: transient -> pending with base backoff 10s.
	if claimed, err := w.ProcessNext(ctx); err != nil || !claimed {
		t.Fatalf("attempt 1 = %v, %v", claimed, err)
	}
	stored, _ := db.GetEmailJob(ctx, job.ID)
	if stored.State != store.EmailStatePending || stored.Attempts != 1 ||
		stored.LastError == nil || *stored.LastError != "smtp_450" ||
		stored.NextAttemptAt == nil || *stored.NextAttemptAt != clock+10 {
		t.Fatalf("after attempt 1 = %+v", stored)
	}
	if stderr := logs.String(); strings.Contains(stderr, "alice@example.com") {
		t.Fatalf("failure log leaked address: %s", stderr)
	}
	// Not due yet.
	if claimed, err := w.ProcessNext(ctx); err != nil || claimed {
		t.Fatalf("early retry = %v, %v", claimed, err)
	}
	// Attempt 2 at next_attempt: delay doubles to 20s.
	clock = clock + 10
	if claimed, err := w.ProcessNext(ctx); err != nil || !claimed {
		t.Fatalf("attempt 2 = %v, %v", claimed, err)
	}
	stored, _ = db.GetEmailJob(ctx, job.ID)
	if stored.Attempts != 2 || stored.NextAttemptAt == nil || *stored.NextAttemptAt != clock+20 {
		t.Fatalf("after attempt 2 = %+v", stored)
	}
	// Attempt 3: capped at max 25s.
	clock = *stored.NextAttemptAt
	if claimed, err := w.ProcessNext(ctx); err != nil || !claimed {
		t.Fatalf("attempt 3 = %v, %v", claimed, err)
	}
	stored, _ = db.GetEmailJob(ctx, job.ID)
	if stored.Attempts != 3 || stored.NextAttemptAt == nil || *stored.NextAttemptAt != clock+25 {
		t.Fatalf("after attempt 3 = %+v", stored)
	}
	// Permanent 5xx stops immediately even below max attempts.
	clock = *stored.NextAttemptAt
	sender.send = func(context.Context, email.Email) (string, error) {
		return "", &textproto.Error{Code: 550, Msg: "user unknown"}
	}
	if claimed, err := w.ProcessNext(ctx); err != nil || !claimed {
		t.Fatalf("attempt 4 = %v, %v", claimed, err)
	}
	stored, _ = db.GetEmailJob(ctx, job.ID)
	if stored.State != store.EmailStateFailed || stored.Attempts != 4 ||
		stored.LastError == nil || *stored.LastError != "smtp_550" || stored.ClaimToken != nil {
		t.Fatalf("after permanent failure = %+v", stored)
	}
	// Admin retry resets attempts and error; next send succeeds.
	if _, err := db.RetryFailedEmailJob(ctx, job.ID, clock); err != nil {
		t.Fatal(err)
	}
	sender.send = nil
	if claimed, err := w.ProcessNext(ctx); err != nil || !claimed {
		t.Fatalf("retry send = %v, %v", claimed, err)
	}
	stored, _ = db.GetEmailJob(ctx, job.ID)
	if stored.State != store.EmailStateSent || stored.Attempts != 1 || stored.LastError != nil {
		t.Fatalf("after admin retry = %+v", stored)
	}
}

func TestWorkerExhaustsMaxAttempts(t *testing.T) {
	ctx := context.Background()
	db := openStore(t)
	clock := int64(4000)
	job := createVerificationJob(t, db, clock)
	policy := testPolicy()
	policy["email_max_attempts"] = 2
	sender := &fakeSender{send: func(context.Context, email.Email) (string, error) {
		return "", errors.New("dial failed")
	}}
	w, _ := newTestWorker(db, policy, sender, &clock)
	for i := 0; i < 2; i++ {
		if claimed, err := w.ProcessNext(ctx); err != nil || !claimed {
			t.Fatalf("attempt %d = %v, %v", i+1, claimed, err)
		}
		stored, _ := db.GetEmailJob(ctx, job.ID)
		if i == 0 {
			if stored.State != store.EmailStatePending || stored.NextAttemptAt == nil {
				t.Fatalf("attempt 1 state = %+v", stored)
			}
			clock = *stored.NextAttemptAt
		} else if stored.State != store.EmailStateFailed || stored.Attempts != 2 {
			t.Fatalf("attempt 2 state = %+v", stored)
		}
	}
}

func TestWorkerDiscardsStaleResultAndReclaimsLease(t *testing.T) {
	ctx := context.Background()
	db := openStore(t)
	clock := int64(5000)
	job := createVerificationJob(t, db, clock)
	var logs strings.Builder
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	sender := &fakeSender{}
	var reclaimed bool
	sender.send = func(ctx context.Context, message email.Email) (string, error) {
		// Simulate a slow send whose lease expires and is reclaimed by another
		// worker before the first worker records its result.
		if _, err := db.ReclaimExpiredEmailJobs(ctx, clock+store.EmailLeaseSeconds+1); err != nil {
			return "", err
		}
		second, err := db.ClaimNextEmailJob(ctx, clock+store.EmailLeaseSeconds+1, store.EmailLimits{}, true)
		if err != nil {
			return "", err
		}
		if second != nil && second.ID == job.ID && second.Attempts == 2 {
			reclaimed = true
		}
		return "ok", nil
	}
	w := New(Deps{
		DB: db, Settings: testPolicy(), Sender: sender, Logger: logger,
		Now: func() time.Time { return time.Unix(clock, 0).UTC() }, Jitter: func(int64) int64 { return 0 },
	})
	if claimed, err := w.ProcessNext(ctx); err != nil || !claimed {
		t.Fatalf("ProcessNext = %v, %v", claimed, err)
	}
	if !reclaimed {
		t.Fatal("test did not simulate lease reclaim")
	}
	if !strings.Contains(logs.String(), "stale email result discarded") {
		t.Fatalf("stale discard was not logged: %s", logs.String())
	}
	stored, _ := db.GetEmailJob(ctx, job.ID)
	// The stale completion was discarded; the job is still owned by the second claim.
	if stored.State != store.EmailStateSending || stored.Attempts != 2 || stored.ClaimToken == nil {
		t.Fatalf("stored after stale discard = %+v", stored)
	}
}

func TestWorkerShutdownWaitsForInflightSend(t *testing.T) {
	db := openStore(t)
	clock := int64(6000)
	createVerificationJob(t, db, clock)
	started := make(chan struct{})
	release := make(chan struct{})
	sender := &fakeSender{send: func(ctx context.Context, message email.Email) (string, error) {
		close(started)
		<-release
		return "ok", nil
	}}
	w := New(Deps{
		DB: db, Settings: testPolicy(), Sender: sender,
		Now: func() time.Time { return time.Unix(clock, 0).UTC() }, Interval: time.Millisecond,
		Jitter: func(int64) int64 { return 0 },
	})
	w.Start(context.Background())
	<-started
	timeoutCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := w.Shutdown(timeoutCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("shutdown while blocked = %v, want deadline exceeded", err)
	}
	close(release)
	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelShutdown()
	if err := w.Shutdown(shutdownCtx); err != nil {
		t.Fatalf("shutdown after release = %v", err)
	}
	jobs, err := db.ListEmailJobs(context.Background())
	if err != nil || len(jobs) != 1 {
		t.Fatalf("jobs after shutdown = %+v, %v", jobs, err)
	}
	if jobs[0].State != store.EmailStateSent {
		t.Fatalf("in-flight job state after shutdown = %+v, want sent", jobs[0])
	}
}

func TestWorkerRateCapDefersJob(t *testing.T) {
	ctx := context.Background()
	db := openStore(t)
	clock := int64(7000)
	createVerificationJob(t, db, clock)
	sender := &fakeSender{}
	policy := testPolicy()
	policy["email_global_per_minute"] = 0 // disabled; per-recipient test
	policy["email_per_recipient_per_hour"] = 1
	w, _ := newTestWorker(db, policy, sender, &clock)
	// Seed one sent job for alice in the last hour by directly completing a
	// claim from another subject; then alice's job should be deferred.
	if claimed, err := w.ProcessNext(ctx); err != nil || !claimed {
		t.Fatalf("first send = %v, %v", claimed, err)
	}
	if _, _, err := db.UpsertAddressAndEnqueueVerification(ctx, store.AddressUpsertInput{
		AuthSub: "alice", Address: "same@example.com", VerificationHash: "h2",
		VerificationURL: "https://app.example/confirm?token=2", Now: clock + 1,
		ExpiresAt: clock + 3600, CooldownSeconds: 0,
	}); err != nil {
		t.Fatal(err)
	}
	clock = clock + 10
	claimed, err := w.ProcessNext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if claimed {
		t.Fatal("per-recipient cap did not defer second alice job")
	}
	if len(sender.calls) != 1 {
		t.Fatalf("sender calls = %d, want 1", len(sender.calls))
	}
}

func TestWorkerReclaimsExpiredLeaseOnTick(t *testing.T) {
	db := openStore(t)
	var clock atomic.Int64
	clock.Store(8000)
	job := createVerificationJob(t, db, clock.Load())
	// Simulate a worker that claimed the job, sent nothing, and crashed.
	claimed, err := db.ClaimNextEmailJob(context.Background(), clock.Load(),
		store.EmailLimits{LeaseSeconds: 1}, true)
	if err != nil || claimed == nil || claimed.ID != job.ID ||
		claimed.State != store.EmailStateSending {
		t.Fatalf("initial claim = %+v, %v", claimed, err)
	}
	sent := make(chan email.Email, 1)
	sender := &fakeSender{send: func(_ context.Context, message email.Email) (string, error) {
		sent <- message
		return "ok", nil
	}}
	w := New(Deps{
		DB: db, Settings: testPolicy(), Sender: sender,
		Now:      func() time.Time { return time.Unix(clock.Load(), 0).UTC() },
		Interval: 10 * time.Millisecond,
		Jitter:   func(int64) int64 { return 0 },
	})
	w.Start(context.Background())
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := w.Shutdown(ctx); err != nil {
			t.Fatalf("shutdown = %v", err)
		}
	}
	defer stop()

	// Startup and early ticks run while the lease is still valid.
	select {
	case message := <-sent:
		t.Fatalf("sent while lease valid: %+v", message)
	case <-time.After(60 * time.Millisecond):
	}
	clock.Store(clock.Load() + 2)
	select {
	case message := <-sent:
		if message.MessageID != job.ID {
			t.Fatalf("sent message id = %q, want %q", message.MessageID, job.ID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("tick did not reclaim expired lease")
	}
	stop()
	stored, err := db.GetEmailJob(context.Background(), job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.State != store.EmailStateSent || stored.Attempts != 2 {
		t.Fatalf("job after tick reclaim = %+v", stored)
	}
}

func TestWorkerBuildEmailErrorClassification(t *testing.T) {
	ctx := context.Background()
	db := openStore(t)
	clock := int64(9000)
	w, _ := newTestWorker(db, testPolicy(), &fakeSender{}, &clock)

	invalid := []*store.EmailJob{
		{Purpose: store.EmailPurposeVerification},
		{Purpose: store.EmailPurposeForward},
		{Purpose: store.EmailPurposeForward, DeliveryID: ptr("missing-delivery")},
		{Purpose: "unknown"},
	}
	for _, job := range invalid {
		if _, err := w.buildEmail(ctx, job); !errors.Is(err, errInvalidJob) {
			t.Fatalf("buildEmail(%+v) = %v, want errInvalidJob", job, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	// A store failure is operational, not permanently invalid; the worker
	// leaves the job sending so lease reclaim can retry it.
	_, err := w.buildEmail(ctx, &store.EmailJob{
		Purpose: store.EmailPurposeForward, DeliveryID: ptr("some-delivery"),
	})
	if err == nil || errors.Is(err, errInvalidJob) {
		t.Fatalf("closed-db buildEmail = %v, want operational error", err)
	}
}

func ptr(value string) *string { return &value }

func verifyWorkerAddress(t *testing.T, db *store.Store, authSub, address string, now int64) {
	t.Helper()
	ctx := context.Background()
	_, _, err := db.UpsertAddressAndEnqueueVerification(ctx, store.AddressUpsertInput{
		AuthSub: authSub, Address: address, VerificationHash: "verify-" + authSub,
		VerificationURL: "https://app.example/confirm?token=" + authSub,
		Now:             now, ExpiresAt: now + 3600,
	})
	if err != nil {
		t.Fatalf("upsert address %s: %v", authSub, err)
	}
	if ok, err := db.ConfirmAddress(ctx, authSub, "verify-"+authSub, now+1); err != nil || !ok {
		t.Fatalf("confirm %s = %v, %v", authSub, ok, err)
	}
	if err := db.SetPreference(ctx, authSub, true, now+2); err != nil {
		t.Fatalf("preference %s: %v", authSub, err)
	}
}

func TestWorkerForwardThreadHeadersLogicalMessageIDs(t *testing.T) {
	ctx := context.Background()
	db := openStore(t)
	clock := int64(20_000)
	verifyWorkerAddress(t, db, "alice", "alice@example.com", clock)
	verifyWorkerAddress(t, db, "bob", "bob@example.com", clock)
	limits := store.ConversationLimits{
		GrantMaxRecipients: 10, RuntimeMaxGroupRecipients: 100,
		RuntimeMaxSyncRecipients: 100, MaxGroupBatchRecipients: 100,
		EmailEnabled: true, Now: clock,
	}
	content := store.ConversationContent{
		Kind: "demo_note", Subject: "Thread subject", Body: "Root body",
		ForwardToEmail: true,
	}
	bobList := []string{"bob"}
	rootHash, err := store.ConversationRequestHash(store.ConversationHashPayload{
		Op: "thread_create_standalone", Kind: content.Kind, Subject: content.Subject,
		Body: content.Body, ForwardToEmail: content.ForwardToEmail, Recipients: bobList,
	})
	if err != nil {
		t.Fatal(err)
	}
	root, err := db.CreateThread(ctx, store.CreateThreadInput{
		SourceApp: "app-client", SenderPrincipal: "user:alice", SenderAuthSub: "alice",
		IdempotencyKey: "worker-thread-root", RequestHash: rootHash, Recipients: &bobList,
		Content: content, Limits: limits,
	})
	if err != nil {
		t.Fatal(err)
	}
	replyLimits := limits
	replyLimits.Now = clock + 10
	replyContent := content
	replyContent.Subject = "Re: Thread subject"
	replyContent.Body = "Reply body"
	rootMessageID := root.Message.ID
	replyHash, err := store.ConversationRequestHash(store.ConversationHashPayload{
		Op: "thread_reply", ThreadID: root.Thread.ID,
		ReplyToMessageID: &rootMessageID, Kind: replyContent.Kind,
		Subject: replyContent.Subject, Body: replyContent.Body,
		ForwardToEmail: replyContent.ForwardToEmail,
	})
	if err != nil {
		t.Fatal(err)
	}
	reply, err := db.SendThreadMessage(ctx, store.ThreadMessageInput{
		SourceApp: "app-client", SenderPrincipal: "user:bob", SenderAuthSub: "bob",
		IdempotencyKey: "worker-thread-reply", RequestHash: replyHash,
		ThreadID: root.Thread.ID, ReplyToMessageID: &rootMessageID,
		Content: replyContent, Limits: replyLimits,
	})
	if err != nil {
		t.Fatal(err)
	}

	clock = clock + 10
	sender := &fakeSender{}
	w, logs := newTestWorker(db, testPolicy(), sender, &clock)
	for i := 0; i < 10; i++ {
		claimed, err := w.ProcessNext(ctx)
		if err != nil {
			t.Fatalf("ProcessNext %d: %v", i, err)
		}
		if !claimed {
			break
		}
	}
	if len(sender.calls) != 2 {
		t.Fatalf("sender calls = %d, want 2: %+v", len(sender.calls), sender.calls)
	}
	byTo := map[string]email.Email{}
	for _, call := range sender.calls {
		byTo[call.To] = call
	}
	rootEmail, ok := byTo["bob@example.com"]
	if !ok {
		t.Fatalf("missing root forward email: %+v", sender.calls)
	}
	replyEmail, ok := byTo["alice@example.com"]
	if !ok {
		t.Fatalf("missing reply forward email: %+v", sender.calls)
	}
	if rootEmail.MessageID != root.Message.ID || rootEmail.InReplyTo != "" ||
		len(rootEmail.References) != 0 || rootEmail.Subject != "Thread subject" ||
		!strings.Contains(rootEmail.Text, "Root body") {
		t.Fatalf("root forward email = %+v", rootEmail)
	}
	if replyEmail.MessageID != reply.Message.ID || replyEmail.InReplyTo != root.Message.ID ||
		len(replyEmail.References) != 1 || replyEmail.References[0] != root.Message.ID ||
		replyEmail.Subject != "Re: Thread subject" ||
		!strings.Contains(replyEmail.Text, "Reply body") {
		t.Fatalf("reply forward email = %+v", replyEmail)
	}
	for _, secret := range []string{"Root body", "Reply body", "alice@example.com", "bob@example.com"} {
		if strings.Contains(logs.String(), secret) {
			t.Fatalf("worker log leaked %q: %s", secret, logs.String())
		}
	}
}

func TestFanoutWorkerBoundedBatchesReleasesAndForwards(t *testing.T) {
	ctx := context.Background()
	db := openStore(t)
	clock := int64(30_000)
	verifyWorkerAddress(t, db, "m01", "m01@example.com", clock)
	now := clock
	created, err := db.CreateOrGetGroup(ctx, store.CreateGroupInput{
		SourceApp: "app-client", ActorAuthSub: "alice", Label: "fanout-worker",
		Kind: store.GroupKindRoom, PostPolicy: store.GroupPostPolicyMembers,
		MemberVisibility: store.GroupVisibilityMembers, MemberLimit: 100,
		Scope: store.GroupManageScopeOwned, GrantMaxMembers: 100,
		RuntimeMaxGroupSize: 100, Now: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	members := []string{"m01", "m02", "m03", "m04", "m05", "m06",
		"m07", "m08", "m09", "m10", "m11"}
	if _, err := db.BatchMembers(ctx, store.MembershipBatchInput{
		SourceApp: "app-client", GroupID: created.Group.ID, ActorAuthSub: "alice",
		Scope: store.GroupManageScopeOwned, Add: members,
		GrantMaxMembers: 100, RuntimeMaxGroupSize: 100, MaxBatchEntries: 100, Now: now + 1,
	}); err != nil {
		t.Fatal(err)
	}
	content := store.ConversationContent{
		Kind: "announcement", Subject: "Bounded fanout", Body: "Body",
		ForwardToEmail: true,
	}
	hash, err := store.ConversationRequestHash(store.ConversationHashPayload{
		Op: "group_message", GroupID: created.Group.ID, Kind: content.Kind,
		Subject: content.Subject, Body: content.Body, ForwardToEmail: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	sent, err := db.SendGroupMessage(ctx, store.GroupMessageInput{
		SourceApp: "app-client", SenderPrincipal: "user:alice", SenderAuthSub: "alice",
		IdempotencyKey: "worker-fanout-key", RequestHash: hash, GroupID: created.Group.ID,
		Content: content,
		Limits: store.ConversationLimits{
			GrantMaxRecipients: 100, RuntimeMaxGroupRecipients: 100,
			RuntimeMaxSyncRecipients: 100, MaxGroupBatchRecipients: 100,
			EmailEnabled: true, Now: now + 2,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	policy := testPolicy()
	policy["fanout_max_attempts"] = 3
	policy["fanout_batch_size"] = 1
	policy["fanout_retry_base_seconds"] = 10
	policy["fanout_retry_max_seconds"] = 60
	clock = now + 3
	f := NewFanout(FanoutDeps{
		DB: db, Settings: policy, Now: func() time.Time { return time.Unix(clock, 0).UTC() },
		Interval: 2 * time.Second, Jitter: func(int64) int64 { return 0 },
		EmailEnabled: true,
	})

	// One claim processes at most 10 batches (10 deliveries) and releases the
	// job to pending without consuming a retry attempt.
	processed, err := f.ProcessNext(ctx)
	if err != nil || !processed {
		t.Fatalf("first ProcessNext = %v, %v", processed, err)
	}
	job, err := db.GetFanoutJob(ctx, sent.Message.ID)
	if err != nil {
		t.Fatal(err)
	}
	if job.State != store.FanoutStatePending || job.Attempts != 0 || job.DeliveredCount != 10 ||
		job.TargetCount != 11 || job.CursorAuthSub == nil || *job.CursorAuthSub != "m10" ||
		job.NextAttemptAt == nil || *job.NextAttemptAt != clock+2 {
		t.Fatalf("released fanout job = %+v", job)
	}
	deliveries, err := db.GetDeliveriesForMessage(ctx, sent.Message.ID)
	if err != nil || len(deliveries) != 10 {
		t.Fatalf("after first claim deliveries = %d, %v", len(deliveries), err)
	}
	forwardJobs, err := db.GetEmailJobsForMessage(ctx, sent.Message.ID)
	if err != nil || len(forwardJobs) != 1 || forwardJobs[0].AuthSub != "m01" ||
		forwardJobs[0].Purpose != store.EmailPurposeForward {
		t.Fatalf("forward jobs after first claim = %+v, %v", forwardJobs, err)
	}
	// Not due yet at the same clock.
	if processed, err := f.ProcessNext(ctx); err != nil || processed {
		t.Fatalf("early ProcessNext = %v, %v", processed, err)
	}

	// Next tick completes the final recipient, reconciles, and finishes.
	clock = *job.NextAttemptAt
	if err := f.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	job, err = db.GetFanoutJob(ctx, sent.Message.ID)
	if err != nil {
		t.Fatal(err)
	}
	if job.State != store.FanoutStateComplete || job.DeliveredCount != 11 ||
		job.CompletedAt == nil || job.ClaimToken != nil || job.LeasedUntil != nil {
		t.Fatalf("completed fanout job = %+v", job)
	}
	deliveries, err = db.GetDeliveriesForMessage(ctx, sent.Message.ID)
	if err != nil || len(deliveries) != 11 {
		t.Fatalf("completed deliveries = %d, %v", len(deliveries), err)
	}
	forwardJobs, err = db.GetEmailJobsForMessage(ctx, sent.Message.ID)
	if err != nil || len(forwardJobs) != 1 {
		t.Fatalf("completed forward jobs = %+v, %v", forwardJobs, err)
	}
	if err := f.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
}
