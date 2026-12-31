package worker

import (
	"context"
	"encoding/base64"
	"errors"
	"log/slog"
	"net/textproto"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/email"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/store"

	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/testdb"
)

const testSourceApp = "app-client"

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
		"fanout_max_attempts":                  3,
		"fanout_batch_size":                    10,
		"fanout_retry_base_seconds":            10,
		"fanout_retry_max_seconds":             60,
	}
}

func openStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(context.Background(), store.Options{DatabaseURL: testdb.DSN(t)})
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
	return newTestWorkerOrigin(db, policy, sender, clock, "https://app.example")
}

func newTestWorkerOrigin(db *store.Store, policy mapPolicy, sender email.Sender, clock *int64, origin string) (*Worker, *strings.Builder) {
	var logs strings.Builder
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	w := New(Deps{
		DB:           db,
		Settings:     policy,
		Sender:       sender,
		Logger:       logger,
		Now:          func() time.Time { return time.Unix(*clock, 0).UTC() },
		Jitter:       func(int64) int64 { return 0 },
		PublicOrigin: origin,
	})
	return w, &logs
}

func ptr(value string) *string { return &value }

func envelope(raw string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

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
	// Clear the pending verification job (it is skipped as address_changed).
	if job, _, err := db.ClaimNextEmailJob(ctx, now+1, store.EmailLimits{LeaseSeconds: 60}, true); err != nil || job != nil {
		t.Fatalf("clear verification job %s = %+v, %v", authSub, job, err)
	}
}

func conversationLimits(now int64, emailEnabled bool) store.ConversationLimits {
	return store.ConversationLimits{
		GrantMaxRecipients:               100,
		RuntimeMaxGroupRecipients:        100,
		RuntimeMaxSyncRecipients:         100,
		MaxGroupBatchRecipients:          100,
		FanoutMaxPendingDeliveries:       0,
		FanoutMaxPendingJobsPerPrincipal: 0,
		MaxOpenAudiencesPerPrincipal:     0,
		MaxGroupMembers:                  100,
		EmailEnabled:                     emailEnabled,
		Now:                              now,
	}
}

func createTestGroup(t *testing.T, db *store.Store, actor, protection, displayName string, initial []string, now int64) *store.Group {
	t.Helper()
	res, err := db.CreateGroup(context.Background(), store.CreateGroupInput{
		SourceApp: testSourceApp, ActorAuthSub: actor,
		Label: "ops", DisplayName: displayName,
		ContentProtection: protection,
		PostPolicy:        store.GroupPostPolicyMembers, MemberVisibility: store.GroupVisibilityMembers,
		MemberLimit: 100, InitialMembers: initial,
		Scope: store.GroupManageScopeOwned, GrantMaxMembers: 100,
		RuntimeMaxGroupSize: 100, MaxBatchEntries: 100, Now: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	return &res.Group
}

func sendGroupMessage(t *testing.T, db *store.Store, groupID, sender string, content store.ConversationContent, key string, now int64, emailEnabled bool) *store.ConversationResult {
	t.Helper()
	hash, err := store.MessageSendRequestHash(store.MessageSendHashPayload{
		SourceApp: testSourceApp, GroupID: groupID,
		ContentProtection: content.ContentProtection, ContentEnvelope: content.ContentEnvelope,
		NotificationPath: content.NotificationPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := db.SendGroupMessage(context.Background(), store.GroupMessageInput{
		SourceApp: testSourceApp, SenderPrincipal: "user:" + sender, SenderAuthSub: sender,
		IdempotencyKey: key, RequestHash: hash, GroupID: groupID, Content: content,
		Limits: conversationLimits(now, emailEnabled),
	})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func runFanout(t *testing.T, db *store.Store, now int64, emailEnabled bool) {
	t.Helper()
	f := NewFanout(FanoutDeps{
		DB: db, Settings: testPolicy(), EmailEnabled: emailEnabled,
		Now:    func() time.Time { return time.Unix(now, 0).UTC() },
		Jitter: func(int64) int64 { return 0 }, Interval: 2 * time.Second,
	})
	for i := 0; i < 20; i++ {
		processed, err := f.ProcessNext(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if !processed {
			return
		}
	}
	t.Fatal("fanout worker did not drain")
}

func notificationJobs(t *testing.T, db *store.Store, authSub string) []store.EmailJob {
	t.Helper()
	jobs, _, err := db.ListEmailJobs(context.Background(), store.EmailJobListFilter{State: "all", Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	out := []store.EmailJob{}
	for _, job := range jobs {
		if job.Purpose == store.EmailPurposeNotification && job.AuthSub == authSub {
			out = append(out, job)
		}
	}
	return out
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
		!strings.Contains(message.Text, "Confirm your email address") ||
		!strings.Contains(message.Text, "https://app.example/confirm?token=secret-token-value") {
		t.Fatalf("verification email = %+v", message)
	}
	stored, err := db.GetEmailJob(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.State != store.EmailStateSent || stored.Attempts != 1 || stored.SentAt == nil ||
		*stored.SentAt != clock || stored.ClaimToken != nil ||
		stored.ToAddress != nil || stored.VerificationURL != nil {
		t.Fatalf("stored job = %+v", stored)
	}
	for _, secret := range []string{"alice@example.com", "secret-token-value", "app.example", "Confirm your forwarding address"} {
		if strings.Contains(logs.String(), secret) {
			t.Fatalf("log leaked %q:\n%s", secret, logs.String())
		}
	}
	if !strings.Contains(logs.String(), job.ID) {
		t.Fatalf("log missing job id:\n%s", logs.String())
	}
}

func TestWorkerNotificationUsesOnlyMetadataAndSkipsSelf(t *testing.T) {
	ctx := context.Background()
	db := openStore(t)
	clock := int64(2000)
	verifyWorkerAddress(t, db, "alice", "alice@example.com", clock)
	group := createTestGroup(t, db, "bob", store.ContentProtectionManaged, "Ops Team", []string{"alice"}, clock)
	secretJSON := `{"subject":"SECRET_ROOT_SUBJECT","body":"SECRET_ROOT_BODY"}`
	content := store.ConversationContent{
		ContentProtection: store.ContentProtectionManaged,
		ContentEnvelope:   envelope(secretJSON),
		NotificationPath:  ptr("/messages/conversations/ops-1"),
		SenderDisplayName: ptr("Bob Support"),
	}
	sent := sendGroupMessage(t, db, group.ID, "bob", content, "notify-group-key", clock+1, true)
	runFanout(t, db, clock+2, true)

	jobs := notificationJobs(t, db, "alice")
	if len(jobs) != 1 {
		t.Fatalf("alice notification jobs = %+v", jobs)
	}
	if jobs[0].ToAddress == nil || *jobs[0].ToAddress != "alice@example.com" ||
		jobs[0].VerificationURL != nil {
		t.Fatalf("pending notification payload = %+v", jobs[0])
	}
	if bobJobs := notificationJobs(t, db, "bob"); len(bobJobs) != 0 {
		t.Fatalf("self notification job created: %+v", bobJobs)
	}
	if jobs[0].DeliveryID == nil {
		t.Fatalf("notification job missing delivery: %+v", jobs[0])
	}
	deliveries, err := db.GetDeliveriesForMessage(ctx, sent.Message.ID)
	if err != nil || len(deliveries) != 1 {
		t.Fatalf("deliveries = %+v, %v", deliveries, err)
	}

	clock = clock + 3
	sender := &fakeSender{}
	w, logs := newTestWorkerOrigin(db, testPolicy(), sender, &clock, "https://claim.example")
	if claimed, err := w.ProcessNext(ctx); err != nil || !claimed {
		t.Fatalf("ProcessNext = %v, %v", claimed, err)
	}
	if len(sender.calls) != 1 {
		t.Fatalf("sender calls = %d, want 1", len(sender.calls))
	}
	mail := sender.calls[0]
	if mail.To != "alice@example.com" || mail.MessageID != jobs[0].ID ||
		mail.Subject != "New message notification" {
		t.Fatalf("notification email = %+v", mail)
	}
	for _, want := range []string{
		"You have a new message from Bob Support.",
		"Conversation: Ops Team",
		"Open: https://claim.example/messages/conversations/ops-1",
	} {
		if !strings.Contains(mail.Text, want) {
			t.Fatalf("notification text missing %q:\n%s", want, mail.Text)
		}
	}
	for _, forbidden := range []string{
		secretJSON, "SECRET_ROOT_SUBJECT", "SECRET_ROOT_BODY", content.ContentEnvelope,
		"actionUrl", "alice@example.com", "bob@example.com",
	} {
		if strings.Contains(mail.Text, forbidden) || strings.Contains(logs.String(), forbidden) {
			t.Fatalf("notification leaked %q:\ntext=%s\nlogs=%s", forbidden, mail.Text, logs.String())
		}
	}
	sentJob, err := db.GetEmailJob(ctx, jobs[0].ID)
	if err != nil || sentJob.State != store.EmailStateSent ||
		sentJob.ToAddress != nil || sentJob.VerificationURL != nil {
		t.Fatalf("sent notification job = %+v, %v", sentJob, err)
	}
}

func TestWorkerThreadNotificationUsesThreadLabelOnly(t *testing.T) {
	ctx := context.Background()
	db := openStore(t)
	clock := int64(3000)
	verifyWorkerAddress(t, db, "alice", "alice@example.com", clock)
	group := createTestGroup(t, db, "bob", store.ContentProtectionE2EE, "Encrypted Ops", []string{"alice"}, clock)
	rootContent := store.ConversationContent{
		ContentProtection: store.ContentProtectionE2EE,
		ContentEnvelope:   envelope(`{"subject":"ROOT_TITLE_SECRET","body":"ROOT_BODY_SECRET"}`),
		SenderDisplayName: ptr("Bob Root"),
	}
	root := sendGroupMessage(t, db, group.ID, "bob", rootContent, "root-thread-key", clock+1, false)
	runFanout(t, db, clock+2, false)

	replyContent := store.ConversationContent{
		ContentProtection: store.ContentProtectionE2EE,
		ContentEnvelope:   envelope(`{"subject":"REPLY_TITLE_SECRET","body":"REPLY_BODY_SECRET"}`),
		NotificationPath:  ptr("/messages/threads/ops-1"),
		SenderDisplayName: ptr("Bob Reply"),
	}
	hash, err := store.MessageSendRequestHash(store.MessageSendHashPayload{
		SourceApp: testSourceApp, GroupID: group.ID, RootMessageID: root.Message.ID,
		ContentProtection: replyContent.ContentProtection, ContentEnvelope: replyContent.ContentEnvelope,
		NotificationPath: replyContent.NotificationPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	reply, err := db.CreateThread(ctx, store.CreateThreadInput{
		SourceApp: testSourceApp, SenderPrincipal: "user:bob", SenderAuthSub: "bob",
		IdempotencyKey: "reply-thread-key", RequestHash: hash, RootMessageID: root.Message.ID,
		Label: ptr("support-topic"), Content: replyContent,
		Limits: conversationLimits(clock+3, true),
	})
	if err != nil {
		t.Fatal(err)
	}
	runFanout(t, db, clock+4, true)
	if reply.Thread == nil || reply.Thread.Label == nil || *reply.Thread.Label != "support-topic" {
		t.Fatalf("thread create = %+v", reply)
	}
	jobs := notificationJobs(t, db, "alice")
	pending := []store.EmailJob{}
	for _, job := range jobs {
		if job.State == store.EmailStatePending && job.DeliveryID != nil {
			if delivery, _ := db.GetInboxDelivery(ctx, "alice", *job.DeliveryID); delivery != nil && delivery.Message.ID == reply.Message.ID {
				pending = append(pending, job)
			}
		}
	}
	if len(pending) != 1 {
		t.Fatalf("pending thread notification jobs = %+v (all=%+v)", pending, jobs)
	}
	clock = clock + 5
	sender := &fakeSender{}
	w, logs := newTestWorker(db, testPolicy(), sender, &clock)
	if claimed, err := w.ProcessNext(ctx); err != nil || !claimed {
		t.Fatalf("ProcessNext = %v, %v", claimed, err)
	}
	if len(sender.calls) != 1 {
		t.Fatalf("sender calls = %d, want 1", len(sender.calls))
	}
	mail := sender.calls[0]
	for _, want := range []string{
		"You have a new message from Bob Reply.",
		"Conversation: Encrypted Ops",
		"Thread: support-topic",
		"Open: https://app.example/messages/threads/ops-1",
	} {
		if !strings.Contains(mail.Text, want) {
			t.Fatalf("thread notification missing %q:\n%s", want, mail.Text)
		}
	}
	for _, forbidden := range []string{
		"ROOT_TITLE_SECRET", "ROOT_BODY_SECRET", "REPLY_TITLE_SECRET", "REPLY_BODY_SECRET",
		rootContent.ContentEnvelope, replyContent.ContentEnvelope, "bob@example.com",
	} {
		if strings.Contains(mail.Text, forbidden) || strings.Contains(logs.String(), forbidden) {
			t.Fatalf("thread notification leaked %q:\ntext=%s\nlogs=%s", forbidden, mail.Text, logs.String())
		}
	}
}

func TestWorkerNotificationServiceSenderUsesCategoryOnly(t *testing.T) {
	ctx := context.Background()
	db := openStore(t)
	clock := int64(3500)
	verifyWorkerAddress(t, db, "alice", "alice@example.com", clock)
	hash, err := store.MessageSendRequestHash(store.MessageSendHashPayload{
		SourceApp: testSourceApp, Recipients: []string{"alice"},
		ContentProtection: store.ContentProtectionPlaintext,
		ContentEnvelope:   envelope(`{"body":"SERVICE_SECRET"}`),
		NotificationPath:  ptr("/messages/inbox/1"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.SendMessage(ctx, store.SendInput{
		SourceApp: testSourceApp, SenderPrincipal: "service:api", SenderKind: store.SenderKindService,
		ContentProtection: store.ContentProtectionPlaintext,
		ContentEnvelope:   envelope(`{"body":"SERVICE_SECRET"}`),
		NotificationPath:  ptr("/messages/inbox/1"), RequestHash: hash,
		IdempotencyKey: "service-notify-key", Recipients: []string{"alice"},
		EmailEnabled: true, Now: clock + 1,
	}); err != nil {
		t.Fatal(err)
	}
	clock = clock + 2
	sender := &fakeSender{}
	w, logs := newTestWorker(db, testPolicy(), sender, &clock)
	if claimed, err := w.ProcessNext(ctx); err != nil || !claimed {
		t.Fatalf("ProcessNext = %v, %v", claimed, err)
	}
	if len(sender.calls) != 1 {
		t.Fatalf("sender calls = %d, want 1", len(sender.calls))
	}
	mail := sender.calls[0]
	if !strings.Contains(mail.Text, "Automated service") ||
		!strings.Contains(mail.Text, "Conversation: Direct message") ||
		!strings.Contains(mail.Text, "Open: https://app.example/messages/inbox/1") ||
		strings.Contains(mail.Text, "SERVICE_SECRET") {
		t.Fatalf("service notification = %+v", mail)
	}
	if strings.Contains(logs.String(), "SERVICE_SECRET") {
		t.Fatalf("log leaked content: %s", logs.String())
	}
}

func TestWorkerNotificationPreferenceAndSourceRechecks(t *testing.T) {
	cases := []struct {
		name       string
		setup      func(t *testing.T, db *store.Store, clock int64, messageID string)
		wantReason string
	}{
		{
			name: "category disabled at claim",
			setup: func(t *testing.T, db *store.Store, clock int64, messageID string) {
				prefs, err := db.GetNotificationPreferences(context.Background(), "alice")
				if err != nil {
					t.Fatal(err)
				}
				prefs.Direct = false
				if _, err := db.PutNotificationPreferences(context.Background(), "alice", prefs, clock+2); err != nil {
					t.Fatal(err)
				}
			},
			wantReason: "notifications_disabled",
		},
		{
			name: "sender muted at claim",
			setup: func(t *testing.T, db *store.Store, clock int64, messageID string) {
				prefs, err := db.GetNotificationPreferences(context.Background(), "alice")
				if err != nil {
					t.Fatal(err)
				}
				prefs.MutedDirect = []string{"bob"}
				if _, err := db.PutNotificationPreferences(context.Background(), "alice", prefs, clock+2); err != nil {
					t.Fatal(err)
				}
			},
			wantReason: "sender_muted",
		},
		{
			name: "source delivery deleted at claim",
			setup: func(t *testing.T, db *store.Store, clock int64, messageID string) {
				deliveries, err := db.GetDeliveriesForMessage(context.Background(), messageID)
				if err != nil || len(deliveries) != 1 {
					t.Fatalf("deliveries = %+v, %v", deliveries, err)
				}
				if err := db.SoftDeleteDelivery(context.Background(), "alice", deliveries[0].ID, clock+2); err != nil {
					t.Fatal(err)
				}
			},
			wantReason: "source_unavailable",
		},
		{
			name: "address removed at claim",
			setup: func(t *testing.T, db *store.Store, clock int64, messageID string) {
				if ok, err := db.RemoveAddress(context.Background(), "alice"); err != nil || !ok {
					t.Fatalf("remove address = %v, %v", ok, err)
				}
			},
			wantReason: "no_verified_address",
		},
		{
			name: "address changed at claim",
			setup: func(t *testing.T, db *store.Store, clock int64, messageID string) {
				if _, _, err := db.UpsertAddressAndEnqueueVerification(context.Background(), store.AddressUpsertInput{
					AuthSub: "alice", Address: "new@example.com", VerificationHash: "verify-new",
					VerificationURL: "https://app.example/confirm?token=new", Now: clock + 2,
					ExpiresAt: clock + 3600,
				}); err != nil {
					t.Fatal(err)
				}
				if ok, err := db.ConfirmAddress(context.Background(), "alice", "verify-new", clock+3); err != nil || !ok {
					t.Fatalf("confirm new address = %v, %v", ok, err)
				}
			},
			wantReason: "address_changed",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			db := openStore(t)
			clock := int64(4000)
			verifyWorkerAddress(t, db, "alice", "alice@example.com", clock)
			direct, err := db.CreateDirectGroup(ctx, store.DirectGroupInput{
				SourceApp: testSourceApp, ActorAuthSub: "bob", Recipients: []string{"alice"},
				DisplayName: "Direct Chat", ContentProtection: store.ContentProtectionManaged,
				Scope: store.GroupManageScopeOwned, GrantMaxRecipients: 100,
				RuntimeMaxGroupSize: 100, MaxBatchEntries: 100, Now: clock,
			})
			if err != nil {
				t.Fatal(err)
			}
			content := store.ConversationContent{
				ContentProtection: store.ContentProtectionManaged,
				ContentEnvelope:   envelope(`{"body":"SECRET"}`),
				SenderDisplayName: ptr("Bob"),
			}
			sent := sendGroupMessage(t, db, direct.Group.ID, "bob", content, "pref-recheck-key", clock+1, true)
			runFanout(t, db, clock+2, true)
			jobs := notificationJobs(t, db, "alice")
			if len(jobs) != 1 || jobs[0].State != store.EmailStatePending {
				t.Fatalf("alice notification jobs = %+v", jobs)
			}
			tc.setup(t, db, clock, sent.Message.ID)
			clock = clock + 5
			sender := &fakeSender{}
			w, logs := newTestWorker(db, testPolicy(), sender, &clock)
			if claimed, err := w.ProcessNext(ctx); err != nil || claimed {
				t.Fatalf("ProcessNext = %v, %v (want skipped before claim)", claimed, err)
			}
			if len(sender.calls) != 0 {
				t.Fatalf("sender calls = %d, want 0", len(sender.calls))
			}
			stored, err := db.GetEmailJob(ctx, jobs[0].ID)
			if err != nil {
				t.Fatal(err)
			}
			if stored.State != store.EmailStateSkipped || stored.SkipReason == nil || *stored.SkipReason != tc.wantReason {
				t.Fatalf("stored job = %+v, want skipped %s", stored, tc.wantReason)
			}
			if stored.ToAddress != nil || stored.VerificationURL != nil {
				t.Fatalf("skipped job retained payload: %+v", stored)
			}
			for _, secret := range []string{"alice@example.com", "new@example.com", "confirm?token="} {
				if strings.Contains(logs.String(), secret) {
					t.Fatalf("skip log leaked %q: %s", secret, logs.String())
				}
			}
		})
	}
}

func TestWorkerNotificationSourceUnavailableWhenGroupDeleted(t *testing.T) {
	ctx := context.Background()
	db := openStore(t)
	clock := int64(4500)
	verifyWorkerAddress(t, db, "alice", "alice@example.com", clock)
	group := createTestGroup(t, db, "bob", store.ContentProtectionPlaintext, "Soon Deleted", []string{"alice"}, clock)
	content := store.ConversationContent{
		ContentProtection: store.ContentProtectionPlaintext,
		ContentEnvelope:   envelope(`{"body":"hello"}`),
		SenderDisplayName: ptr("Bob"),
	}
	sendGroupMessage(t, db, group.ID, "bob", content, "deleted-group-key", clock+1, true)
	runFanout(t, db, clock+2, true)
	if _, err := db.DeleteGroup(ctx, store.DeleteGroupInput{
		SourceApp: testSourceApp, GroupID: group.ID, ActorAuthSub: "bob",
		Scope: store.GroupManageScopeOwned, Now: clock + 3,
	}); err != nil {
		t.Fatal(err)
	}
	clock = clock + 4
	sender := &fakeSender{}
	w, _ := newTestWorker(db, testPolicy(), sender, &clock)
	if claimed, err := w.ProcessNext(ctx); err != nil || claimed {
		t.Fatalf("ProcessNext = %v, %v", claimed, err)
	}
	jobs := notificationJobs(t, db, "alice")
	if len(jobs) != 1 || jobs[0].State != store.EmailStateSkipped ||
		jobs[0].SkipReason == nil || *jobs[0].SkipReason != "source_unavailable" ||
		jobs[0].ToAddress != nil || jobs[0].VerificationURL != nil {
		t.Fatalf("deleted group notification = %+v", jobs)
	}
}

func TestWorkerOriginChangesApplyToQueuedNotification(t *testing.T) {
	ctx := context.Background()
	db := openStore(t)
	clock := int64(4600)
	verifyWorkerAddress(t, db, "alice", "alice@example.com", clock)
	hash, _ := store.MessageSendRequestHash(store.MessageSendHashPayload{
		SourceApp: testSourceApp, Recipients: []string{"alice"},
		ContentProtection: store.ContentProtectionPlaintext,
		ContentEnvelope:   envelope(`{"body":"hello"}`),
	})
	if _, err := db.SendMessage(ctx, store.SendInput{
		SourceApp: testSourceApp, SenderPrincipal: "service:api", SenderKind: store.SenderKindService,
		ContentProtection: store.ContentProtectionPlaintext,
		ContentEnvelope:   envelope(`{"body":"hello"}`), RequestHash: hash,
		IdempotencyKey: "origin-queue-key", Recipients: []string{"alice"},
		EmailEnabled: true, Now: clock + 1,
	}); err != nil {
		t.Fatal(err)
	}
	clock += 2
	sender := &fakeSender{}
	w, _ := newTestWorkerOrigin(db, testPolicy(), sender, &clock, "https://new-origin.example")
	if claimed, err := w.ProcessNext(ctx); err != nil || !claimed {
		t.Fatalf("ProcessNext = %v, %v", claimed, err)
	}
	if len(sender.calls) != 1 {
		t.Fatalf("sender calls = %d", len(sender.calls))
	}
	if !strings.Contains(sender.calls[0].Text, "\nOpen: https://new-origin.example\n") ||
		strings.Contains(sender.calls[0].Text, "https://app.example") {
		t.Fatalf("notification link not rendered from claim-time origin: %q", sender.calls[0].Text)
	}
}

func TestWorkerTransientBackoffPermanentAndRetry(t *testing.T) {
	ctx := context.Background()
	db := openStore(t)
	clock := int64(5000)
	job := createVerificationJob(t, db, clock)
	sender := &fakeSender{send: func(context.Context, email.Email) (string, error) {
		return "", &textproto.Error{Code: 450, Msg: "temporary"}
	}}
	w, logs := newTestWorker(db, testPolicy(), sender, &clock)

	if claimed, err := w.ProcessNext(ctx); err != nil || !claimed {
		t.Fatalf("attempt 1 = %v, %v", claimed, err)
	}
	stored, _ := db.GetEmailJob(ctx, job.ID)
	if stored.State != store.EmailStatePending || stored.Attempts != 1 ||
		stored.LastError == nil || *stored.LastError != "smtp_450" ||
		stored.NextAttemptAt == nil || *stored.NextAttemptAt != clock+10 ||
		stored.ToAddress == nil || *stored.ToAddress != "alice@example.com" ||
		stored.VerificationURL == nil ||
		*stored.VerificationURL != "https://app.example/confirm?token=secret-token-value" {
		t.Fatalf("after attempt 1 = %+v", stored)
	}
	if stderr := logs.String(); strings.Contains(stderr, "alice@example.com") || strings.Contains(stderr, "secret-token-value") {
		t.Fatalf("failure log leaked payload: %s", stderr)
	}
	if claimed, err := w.ProcessNext(ctx); err != nil || claimed {
		t.Fatalf("early retry = %v, %v", claimed, err)
	}
	clock = clock + 10
	if claimed, err := w.ProcessNext(ctx); err != nil || !claimed {
		t.Fatalf("attempt 2 = %v, %v", claimed, err)
	}
	stored, _ = db.GetEmailJob(ctx, job.ID)
	if stored.Attempts != 2 || stored.NextAttemptAt == nil || *stored.NextAttemptAt != clock+20 {
		t.Fatalf("after attempt 2 = %+v", stored)
	}
	clock = *stored.NextAttemptAt
	if claimed, err := w.ProcessNext(ctx); err != nil || !claimed {
		t.Fatalf("attempt 3 = %v, %v", claimed, err)
	}
	stored, _ = db.GetEmailJob(ctx, job.ID)
	if stored.Attempts != 3 || stored.NextAttemptAt == nil || *stored.NextAttemptAt != clock+25 {
		t.Fatalf("after attempt 3 = %+v", stored)
	}
	clock = *stored.NextAttemptAt
	sender.send = func(context.Context, email.Email) (string, error) {
		return "", &textproto.Error{Code: 550, Msg: "user unknown"}
	}
	if claimed, err := w.ProcessNext(ctx); err != nil || !claimed {
		t.Fatalf("attempt 4 = %v, %v", claimed, err)
	}
	stored, _ = db.GetEmailJob(ctx, job.ID)
	if stored.State != store.EmailStateFailed || stored.Attempts != 4 ||
		stored.LastError == nil || *stored.LastError != "smtp_550" || stored.ClaimToken != nil ||
		stored.ToAddress == nil || *stored.ToAddress != "alice@example.com" ||
		stored.VerificationURL == nil ||
		*stored.VerificationURL != "https://app.example/confirm?token=secret-token-value" {
		t.Fatalf("after permanent failure = %+v", stored)
	}
	if _, err := db.RetryFailedEmailJob(ctx, job.ID, clock); err != nil {
		t.Fatal(err)
	}
	stored, _ = db.GetEmailJob(ctx, job.ID)
	if stored.State != store.EmailStatePending ||
		stored.ToAddress == nil || *stored.ToAddress != "alice@example.com" ||
		stored.VerificationURL == nil ||
		*stored.VerificationURL != "https://app.example/confirm?token=secret-token-value" {
		t.Fatalf("after admin retry = %+v", stored)
	}
	sender.send = nil
	if claimed, err := w.ProcessNext(ctx); err != nil || !claimed {
		t.Fatalf("retry send = %v, %v", claimed, err)
	}
	stored, _ = db.GetEmailJob(ctx, job.ID)
	if stored.State != store.EmailStateSent || stored.Attempts != 1 || stored.LastError != nil ||
		stored.ToAddress != nil || stored.VerificationURL != nil {
		t.Fatalf("after retry = %+v", stored)
	}
}

func TestWorkerExhaustsMaxAttempts(t *testing.T) {
	ctx := context.Background()
	db := openStore(t)
	clock := int64(6000)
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
	clock := int64(7000)
	job := createVerificationJob(t, db, clock)
	var logs strings.Builder
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	sender := &fakeSender{}
	var reclaimed bool
	sender.send = func(ctx context.Context, message email.Email) (string, error) {
		if _, err := db.ReclaimExpiredEmailJobs(ctx, clock+store.EmailLeaseSeconds+1); err != nil {
			return "", err
		}
		second, _, err := db.ClaimNextEmailJob(ctx, clock+store.EmailLeaseSeconds+1, store.EmailLimits{}, true)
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
		PublicOrigin: "https://app.example",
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
	if stored.State != store.EmailStateSending || stored.Attempts != 2 || stored.ClaimToken == nil {
		t.Fatalf("stored after stale discard = %+v", stored)
	}
}

func TestWorkerShutdownWaitsForInflightSend(t *testing.T) {
	db := openStore(t)
	clock := int64(8000)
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
		Now:      func() time.Time { return time.Unix(clock, 0).UTC() },
		Interval: time.Millisecond, Jitter: func(int64) int64 { return 0 },
		PublicOrigin: "https://app.example",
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
	jobs, _, err := db.ListEmailJobs(context.Background(), store.EmailJobListFilter{State: "all", Limit: 100})
	if err != nil || len(jobs) != 1 || jobs[0].State != store.EmailStateSent {
		t.Fatalf("jobs after shutdown = %+v, %v", jobs, err)
	}
}

func TestWorkerRateCapDefersJob(t *testing.T) {
	ctx := context.Background()
	db := openStore(t)
	clock := int64(9000)
	createVerificationJob(t, db, clock)
	sender := &fakeSender{}
	policy := testPolicy()
	policy["email_global_per_minute"] = 0
	policy["email_per_recipient_per_hour"] = 1
	w, _ := newTestWorker(db, policy, sender, &clock)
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
	clock.Store(10000)
	job := createVerificationJob(t, db, clock.Load())
	claimed, _, err := db.ClaimNextEmailJob(context.Background(), clock.Load(),
		store.EmailLimits{LeaseSeconds: 1}, true)
	if err != nil || claimed == nil || claimed.ID != job.ID || claimed.State != store.EmailStateSending {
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
		Interval: 10 * time.Millisecond, Jitter: func(int64) int64 { return 0 },
		PublicOrigin: "https://app.example",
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
	clock := int64(11000)
	w, _ := newTestWorker(db, testPolicy(), &fakeSender{}, &clock)

	invalid := []*store.EmailJob{
		{Purpose: store.EmailPurposeVerification},
		{Purpose: store.EmailPurposeVerification, ToAddress: ptr("alice@example.com")},
		{Purpose: store.EmailPurposeNotification},
		{Purpose: store.EmailPurposeNotification, ToAddress: ptr("alice@example.com")},
		{Purpose: store.EmailPurposeNotification, ToAddress: ptr("alice@example.com"), DeliveryID: ptr("missing-delivery")},
		{Purpose: "unknown", ToAddress: ptr("alice@example.com")},
	}
	for _, job := range invalid {
		if _, err := w.buildEmail(ctx, job); !errors.Is(err, errInvalidJob) {
			t.Fatalf("buildEmail(%+v) = %v, want errInvalidJob", job, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	_, err := w.buildEmail(ctx, &store.EmailJob{
		Purpose: store.EmailPurposeNotification, ToAddress: ptr("alice@example.com"),
		DeliveryID: ptr("some-delivery"),
	})
	if err == nil || errors.Is(err, errInvalidJob) {
		t.Fatalf("closed-db buildEmail = %v, want operational error", err)
	}
}

func TestFanoutWorkerBoundedBatchesReleasesAndCreatesNotifications(t *testing.T) {
	ctx := context.Background()
	db := openStore(t)
	clock := int64(20_000)
	verifyWorkerAddress(t, db, "m01", "m01@example.com", clock)
	now := clock
	created, err := db.CreateGroup(ctx, store.CreateGroupInput{
		SourceApp: testSourceApp, ActorAuthSub: "alice",
		Label: "fanout-worker", DisplayName: "Fanout Group",
		ContentProtection: store.ContentProtectionPlaintext,
		PostPolicy:        store.GroupPostPolicyMembers,
		MemberVisibility:  store.GroupVisibilityMembers,
		MemberLimit:       100, Scope: store.GroupManageScopeOwned,
		GrantMaxMembers: 100, RuntimeMaxGroupSize: 100, MaxBatchEntries: 100, Now: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	members := []string{"m01", "m02", "m03", "m04", "m05", "m06",
		"m07", "m08", "m09", "m10", "m11"}
	if _, err := db.BatchMembers(ctx, store.MembershipBatchInput{
		SourceApp: testSourceApp, GroupID: created.Group.ID, ActorAuthSub: "alice",
		Scope: store.GroupManageScopeOwned, Add: members,
		GrantMaxMembers: 100, RuntimeMaxGroupSize: 100, MaxBatchEntries: 100, Now: now + 1,
	}); err != nil {
		t.Fatal(err)
	}
	content := store.ConversationContent{
		ContentProtection: store.ContentProtectionPlaintext,
		ContentEnvelope:   envelope(`{"body":"bounded"}`),
		SenderDisplayName: ptr("Alice Owner"),
	}
	hash, err := store.MessageSendRequestHash(store.MessageSendHashPayload{
		SourceApp: testSourceApp, GroupID: created.Group.ID,
		ContentProtection: content.ContentProtection, ContentEnvelope: content.ContentEnvelope,
	})
	if err != nil {
		t.Fatal(err)
	}
	sent, err := db.SendGroupMessage(ctx, store.GroupMessageInput{
		SourceApp: testSourceApp, SenderPrincipal: "user:alice", SenderAuthSub: "alice",
		IdempotencyKey: "worker-fanout-key", RequestHash: hash, GroupID: created.Group.ID,
		Content: content, Limits: conversationLimits(now+2, true),
	})
	if err != nil {
		t.Fatal(err)
	}
	policy := testPolicy()
	policy["fanout_max_attempts"] = 3
	policy["fanout_batch_size"] = 1
	clock = now + 3
	f := NewFanout(FanoutDeps{
		DB: db, Settings: policy, Now: func() time.Time { return time.Unix(clock, 0).UTC() },
		Interval: 2 * time.Second, Jitter: func(int64) int64 { return 0 }, EmailEnabled: true,
	})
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
	jobs, _, err := db.ListEmailJobs(ctx, store.EmailJobListFilter{State: "all", Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	createdJobs := []store.EmailJob{}
	for _, candidate := range jobs {
		if candidate.Purpose == store.EmailPurposeNotification && candidate.AuthSub == "m01" {
			createdJobs = append(createdJobs, candidate)
		}
	}
	if len(createdJobs) != 1 || createdJobs[0].State != store.EmailStatePending {
		t.Fatalf("notification jobs after first claim = %+v", createdJobs)
	}
	if processed, err := f.ProcessNext(ctx); err != nil || processed {
		t.Fatalf("early ProcessNext = %v, %v", processed, err)
	}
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
	if err := f.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
}
