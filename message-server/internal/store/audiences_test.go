package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func explicitLimits(now int64) ConversationLimits {
	limits := convLimits(now)
	limits.MaxOpenAudiencesPerPrincipal = 4
	return limits
}

func openConcurrentStores(t *testing.T) []*Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "concurrent.db")
	first, err := Open(path)
	if err != nil {
		t.Fatalf("open first store: %v", err)
	}
	t.Cleanup(func() { _ = first.Close() })
	second, err := Open(path)
	if err != nil {
		t.Fatalf("open second store: %v", err)
	}
	t.Cleanup(func() { _ = second.Close() })
	return []*Store{first, second}
}

func sealedExplicitAudience(t *testing.T, s *Store, limits ConversationLimits, entries ...string) *Audience {
	t.Helper()
	ctx := context.Background()
	audience, created, err := s.CreateOrGetAudience(ctx, CreateAudienceInput{
		SourceApp: testSourceApp, CreatedByAuthSub: "alice", Limits: limits, Now: limits.Now,
	})
	if err != nil || !created {
		t.Fatalf("create explicit audience = %+v created=%v err=%v", audience, created, err)
	}
	if len(entries) > 0 {
		if _, err := s.AddAudienceEntries(ctx, AudienceEntriesInput{
			SourceApp: testSourceApp, CreatedByAuthSub: "alice", AudienceID: audience.ID,
			Add: entries, Limits: limits, Now: limits.Now + 1,
		}); err != nil {
			t.Fatalf("add explicit entries: %v", err)
		}
	}
	sealed, err := s.SealAudience(ctx, AudienceSealInput{
		SourceApp: testSourceApp, CreatedByAuthSub: "alice", AudienceID: audience.ID,
		Limits: limits, Now: limits.Now + 2,
	})
	if err != nil || sealed.State != AudienceStateSealed {
		t.Fatalf("seal explicit audience = %+v err=%v", sealed, err)
	}
	return sealed
}

func audienceHash(t *testing.T, audienceID string, content ConversationContent) string {
	t.Helper()
	hash, err := ConversationRequestHash(ConversationHashPayload{
		Op: "audience_message", AudienceID: audienceID,
		Kind: content.Kind, Subject: content.Subject, Body: content.Body,
		Data: content.Data, ActionURL: ptrStringValue(content.ActionURL),
		SourceRef: ptrStringValue(content.SourceRef), ForwardToEmail: content.ForwardToEmail,
	})
	if err != nil {
		t.Fatal(err)
	}
	return hash
}

func TestAudienceLifecycleCapsAndIdempotency(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	limits := explicitLimits(10000)
	key := "broadcast:11111111-1111-4111-8111-111111111111"

	first, created, err := s.CreateOrGetAudience(ctx, CreateAudienceInput{
		SourceApp: testSourceApp, ClientKey: &key, CreatedByAuthSub: "alice", Limits: limits, Now: 10000,
	})
	if err != nil || !created || first.Kind != AudienceKindExplicit || first.State != AudienceStateCollecting ||
		first.EntryCount != 0 || first.TargetCount != nil || first.MessageID != nil {
		t.Fatalf("create audience = %+v created=%v err=%v", first, created, err)
	}
	// Create-or-get returns the same audience without consuming a second slot.
	again, created, err := s.CreateOrGetAudience(ctx, CreateAudienceInput{
		SourceApp: testSourceApp, ClientKey: &key, CreatedByAuthSub: "alice", Limits: limits, Now: 10001,
	})
	if err != nil || created || again.ID != first.ID {
		t.Fatalf("create-or-get = %+v created=%v err=%v", again, created, err)
	}
	// Entry add dedupes repeats and existing entries, reporting counts.
	added, err := s.AddAudienceEntries(ctx, AudienceEntriesInput{
		SourceApp: testSourceApp, CreatedByAuthSub: "alice", AudienceID: first.ID,
		Add:    []string{"bob", "bob", "carol"},
		Limits: limits, Now: 10002,
	})
	if err != nil || added.Added != 2 || added.Unchanged != 1 || added.EntryCount != 2 {
		t.Fatalf("add entries = %+v err=%v", added, err)
	}
	added, err = s.AddAudienceEntries(ctx, AudienceEntriesInput{
		SourceApp: testSourceApp, CreatedByAuthSub: "alice", AudienceID: first.ID,
		Add:    []string{"bob", "dave"},
		Limits: limits, Now: 10003,
	})
	if err != nil || added.Added != 1 || added.Unchanged != 1 || added.EntryCount != 3 {
		t.Fatalf("add entries second = %+v err=%v", added, err)
	}
	// Grant cap is checked after dedupe and does not partially write.
	tight := limits
	tight.GrantMaxRecipients = 3
	over, err := s.AddAudienceEntries(ctx, AudienceEntriesInput{
		SourceApp: testSourceApp, CreatedByAuthSub: "alice", AudienceID: first.ID,
		Add:    []string{"erin", "frank"},
		Limits: tight, Now: 10004,
	})
	if !errors.Is(err, ErrCapabilityScope) || over != nil {
		t.Fatalf("grant cap add = %+v err=%v", over, err)
	}
	tight.GrantMaxRecipients = 10
	tight.RuntimeMaxGroupRecipients = 3
	over, err = s.AddAudienceEntries(ctx, AudienceEntriesInput{
		SourceApp: testSourceApp, CreatedByAuthSub: "alice", AudienceID: first.ID,
		Add:    []string{"erin"},
		Limits: tight, Now: 10004,
	})
	if !errors.Is(err, ErrRecipientLimit) || over != nil {
		t.Fatalf("runtime cap add = %+v err=%v", over, err)
	}
	if audience, _ := s.GetAudience(ctx, testSourceApp, "alice", first.ID); audience.EntryCount != 3 {
		t.Fatalf("failed add mutated entries: %+v", audience)
	}

	// Seal rejects a collecting audience over current grant/runtime caps
	// without transitioning; sealed/sent replay remains idempotent.
	sealGrantTight := limits
	sealGrantTight.GrantMaxRecipients = 2
	if _, err := s.SealAudience(ctx, AudienceSealInput{
		SourceApp: testSourceApp, CreatedByAuthSub: "alice", AudienceID: first.ID,
		Limits: sealGrantTight, Now: 10004,
	}); !errors.Is(err, ErrCapabilityScope) {
		t.Fatalf("grant cap seal = %v, want capability_scope", err)
	}
	sealRuntimeTight := limits
	sealRuntimeTight.RuntimeMaxGroupRecipients = 2
	if _, err := s.SealAudience(ctx, AudienceSealInput{
		SourceApp: testSourceApp, CreatedByAuthSub: "alice", AudienceID: first.ID,
		Limits: sealRuntimeTight, Now: 10004,
	}); !errors.Is(err, ErrRecipientLimit) {
		t.Fatalf("runtime cap seal = %v, want recipient_limit", err)
	}
	if collecting, _ := s.GetAudience(ctx, testSourceApp, "alice", first.ID); collecting.State != AudienceStateCollecting ||
		collecting.TargetCount != nil || collecting.SealedAt != nil {
		t.Fatalf("failed seal mutated audience: %+v", collecting)
	}

	// Seal is idempotent and freezes the service-counted target.
	sealed, err := s.SealAudience(ctx, AudienceSealInput{
		SourceApp: testSourceApp, CreatedByAuthSub: "alice", AudienceID: first.ID,
		Limits: limits, Now: 10005,
	})
	if err != nil || sealed.State != AudienceStateSealed || sealed.TargetCount == nil || *sealed.TargetCount != 3 ||
		sealed.SealedAt == nil || *sealed.SealedAt != 10005 {
		t.Fatalf("seal = %+v err=%v", sealed, err)
	}
	sealedAgain, err := s.SealAudience(ctx, AudienceSealInput{
		SourceApp: testSourceApp, CreatedByAuthSub: "alice", AudienceID: first.ID,
		Limits: limits, Now: 10006,
	})
	if err != nil || sealedAgain.State != AudienceStateSealed || *sealedAgain.TargetCount != 3 || *sealedAgain.SealedAt != 10005 {
		t.Fatalf("seal replay = %+v err=%v", sealedAgain, err)
	}
	sealedReplayTight, err := s.SealAudience(ctx, AudienceSealInput{
		SourceApp: testSourceApp, CreatedByAuthSub: "alice", AudienceID: first.ID,
		Limits: sealGrantTight, Now: 10006,
	})
	if err != nil || sealedReplayTight.State != AudienceStateSealed || *sealedReplayTight.TargetCount != 3 ||
		*sealedReplayTight.SealedAt != 10005 {
		t.Fatalf("seal tight replay = %+v err=%v", sealedReplayTight, err)
	}
	if _, err := s.AddAudienceEntries(ctx, AudienceEntriesInput{
		SourceApp: testSourceApp, CreatedByAuthSub: "alice", AudienceID: first.ID,
		Add: []string{"erin"}, Limits: limits, Now: 10006,
	}); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("add after seal = %v, want invalid state", err)
	}

	// A different creator in the same source app gets the same 404 for every
	// owner-scoped operation, including sent audiences, with no side effects.
	if _, err := s.GetAudience(ctx, testSourceApp, "bob", first.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("non-owner get = %v, want not found", err)
	}
	if _, err := s.AddAudienceEntries(ctx, AudienceEntriesInput{
		SourceApp: testSourceApp, CreatedByAuthSub: "bob", AudienceID: first.ID,
		Add: []string{"erin"}, Limits: limits, Now: 10006,
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("non-owner add = %v, want not found", err)
	}
	if _, err := s.SealAudience(ctx, AudienceSealInput{
		SourceApp: testSourceApp, CreatedByAuthSub: "bob", AudienceID: first.ID,
		Limits: limits, Now: 10006,
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("non-owner seal = %v, want not found", err)
	}
	nonOwnerContent := conversationContent("Intrusion", "Body")
	nonOwnerInput := AudienceMessageInput{
		SourceApp: testSourceApp, SenderPrincipal: "user:bob", SenderAuthSub: "bob",
		IdempotencyKey: "non-owner-audience-send", RequestHash: audienceHash(t, first.ID, nonOwnerContent),
		AudienceID: first.ID, Content: nonOwnerContent, Limits: limits,
	}
	nonOwnerInput.Limits.Now = 10006
	if _, err := s.SendAudienceMessage(ctx, nonOwnerInput); !errors.Is(err, ErrNotFound) {
		t.Fatalf("non-owner send = %v, want not found", err)
	}
	if err := s.DeleteAudience(ctx, testSourceApp, "bob", first.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("non-owner delete = %v, want not found", err)
	}

	// Send binds message/job once, returns joined messageId, and replays by key.
	content := conversationContent("Audience broadcast", "Body")
	input := AudienceMessageInput{
		SourceApp: testSourceApp, SenderPrincipal: "user:alice", SenderAuthSub: "alice",
		IdempotencyKey: "audience-send-key-1", RequestHash: audienceHash(t, first.ID, content),
		AudienceID: first.ID, Content: content, Limits: limits,
	}
	input.Limits.Now = 10007
	sent, err := s.SendAudienceMessage(ctx, input)
	if err != nil || sent.Replay || sent.Fanout == nil || sent.Fanout.AudienceKind != AudienceKindExplicit ||
		sent.Fanout.TargetCount != 3 || sent.Message.RecipientLimit != 10 {
		t.Fatalf("send = %+v err=%v", sent, err)
	}
	got, err := s.GetAudience(ctx, testSourceApp, "alice", first.ID)
	if err != nil || got.State != AudienceStateSent || got.MessageID == nil || *got.MessageID != sent.Message.ID ||
		got.TargetCount == nil || *got.TargetCount != 3 || got.EntryCount != 3 {
		t.Fatalf("sent audience = %+v err=%v", got, err)
	}
	if d, _ := s.GetDeliveriesForMessage(ctx, sent.Message.ID); len(d) != 0 {
		t.Fatalf("explicit send created deliveries synchronously: %+v", d)
	}
	replay, err := s.SendAudienceMessage(ctx, input)
	if err != nil || !replay.Replay || replay.Message.ID != sent.Message.ID || replay.Fanout == nil {
		t.Fatalf("send replay = %+v err=%v", replay, err)
	}
	if n, _ := countRows(ctx, s, "fanout_jobs"); n != 1 {
		t.Fatalf("fanout jobs after replay = %d", n)
	}
	// New key against sent is invalid_state; same key changed hash conflicts.
	input.IdempotencyKey = "audience-send-key-2"
	if _, err := s.SendAudienceMessage(ctx, input); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("new key sent = %v, want invalid state", err)
	}
	conflict := input
	conflict.IdempotencyKey = "audience-send-key-1"
	conflict.Content.Body = "Different"
	conflict.RequestHash = audienceHash(t, first.ID, conflict.Content)
	if _, err := s.SendAudienceMessage(ctx, conflict); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("send conflict = %v, want idempotency conflict", err)
	}
	if err := s.DeleteAudience(ctx, testSourceApp, "alice", first.ID); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("delete sent = %v, want invalid state", err)
	}
	if err := s.DeleteAudience(ctx, "other-app", "alice", first.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete other app = %v, want not found", err)
	}
	if err := s.DeleteAudience(ctx, testSourceApp, "bob", first.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete sent as non-owner = %v, want not found", err)
	}

	// Worker resolves explicit entries including the sender if present.
	processFanoutAll(t, s, sent.Message.ID, 10008)
	deliveries, _ := s.GetDeliveriesForMessage(ctx, sent.Message.ID)
	recipients := map[string]bool{}
	for _, delivery := range deliveries {
		recipients[delivery.RecipientAuthSub] = true
	}
	if len(deliveries) != 3 || !recipients["bob"] || !recipients["carol"] || !recipients["dave"] {
		t.Fatalf("explicit deliveries = %+v", deliveries)
	}

	// After message GC the retained sent audience loses its joined messageId.
	policy := GcPolicy{SoftDeleteRetentionDays: 0, TombstoneDays: 30, EmailJobRetentionDays: 30,
		AudienceRetentionDays: 90}
	for _, delivery := range deliveries {
		if err := s.SoftDeleteDelivery(ctx, delivery.RecipientAuthSub, delivery.ID, 20000); err != nil {
			t.Fatal(err)
		}
	}
	gc, err := s.RunGC(ctx, policy, 20000)
	if err != nil || gc.MessagesPurged != 1 {
		t.Fatalf("message gc = %+v err=%v", gc, err)
	}
	got, err = s.GetAudience(ctx, testSourceApp, "alice", first.ID)
	if err != nil || got.State != AudienceStateSent || got.MessageID != nil {
		t.Fatalf("post-gc audience = %+v err=%v", got, err)
	}
	// The same-key replay after message GC resolves through the tombstone
	// (410 expired, 409 changed hash) instead of resending the sent audience.
	tombstoned := input
	tombstoned.IdempotencyKey = "audience-send-key-1"
	tombstoned.Limits.Now = 20001
	if _, err := s.SendAudienceMessage(ctx, tombstoned); !errors.Is(err, ErrIdempotencyExpired) {
		t.Fatalf("post-gc same-key replay = %v, want idempotency expired", err)
	}
	changedPostGC := tombstoned
	changedPostGC.RequestHash = audienceHash(t, first.ID, conversationContent("Audience broadcast", "Different"))
	if _, err := s.SendAudienceMessage(ctx, changedPostGC); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("post-gc changed-key replay = %v, want idempotency conflict", err)
	}
	// Retained audience purges only after audience_retention_days.
	early, err := s.RunGC(ctx, policy, 10007+89*86400)
	if err != nil || early.AudiencesPurged != 0 {
		t.Fatalf("early audience gc = %+v err=%v", early, err)
	}
	late, err := s.RunGC(ctx, policy, 10007+90*86400+1)
	if err != nil || late.AudiencesPurged != 1 {
		t.Fatalf("late audience gc = %+v err=%v", late, err)
	}
	if _, err := s.GetAudience(ctx, testSourceApp, "alice", first.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("purged audience = %v", err)
	}
}

func TestAudienceOpenCapAccountingAndZeroTarget(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	limits := explicitLimits(20000)
	limits.MaxOpenAudiencesPerPrincipal = 1
	sharedKey := "shared-key"
	created, ok, err := s.CreateOrGetAudience(ctx, CreateAudienceInput{
		SourceApp: testSourceApp, ClientKey: &sharedKey, CreatedByAuthSub: "alice", Limits: limits, Now: 20000,
	})
	if err != nil || !ok {
		t.Fatalf("alice create = %+v %v %v", created, ok, err)
	}
	// A different creator using the same client key gets a separate row and
	// charges their own open-audience cap.
	bobExisting, ok, err := s.CreateOrGetAudience(ctx, CreateAudienceInput{
		SourceApp: testSourceApp, ClientKey: &sharedKey, CreatedByAuthSub: "bob", Limits: limits, Now: 20001,
	})
	if err != nil || !ok || bobExisting.ID == created.ID || bobExisting.CreatedByAuthSub != "bob" {
		t.Fatalf("bob shared key = %+v %v %v", bobExisting, ok, err)
	}
	// Each creator's same key is idempotent within their own cap.
	aliceAgain, ok, err := s.CreateOrGetAudience(ctx, CreateAudienceInput{
		SourceApp: testSourceApp, ClientKey: &sharedKey, CreatedByAuthSub: "alice", Limits: limits, Now: 20001,
	})
	if err != nil || ok || aliceAgain.ID != created.ID {
		t.Fatalf("alice shared key replay = %+v %v %v", aliceAgain, ok, err)
	}
	bobAgain, ok, err := s.CreateOrGetAudience(ctx, CreateAudienceInput{
		SourceApp: testSourceApp, ClientKey: &sharedKey, CreatedByAuthSub: "bob", Limits: limits, Now: 20001,
	})
	if err != nil || ok || bobAgain.ID != bobExisting.ID {
		t.Fatalf("bob shared key replay = %+v %v %v", bobAgain, ok, err)
	}
	// Alice cannot open another audience; Bob already used his cap slot.
	if _, _, err := s.CreateOrGetAudience(ctx, CreateAudienceInput{
		SourceApp: testSourceApp, CreatedByAuthSub: "alice", Limits: limits, Now: 20002,
	}); !errors.Is(err, ErrAudienceLimit) {
		t.Fatalf("alice over cap = %v, want audience_limit", err)
	}
	if _, _, err := s.CreateOrGetAudience(ctx, CreateAudienceInput{
		SourceApp: testSourceApp, CreatedByAuthSub: "bob", Limits: limits, Now: 20003,
	}); !errors.Is(err, ErrAudienceLimit) {
		t.Fatalf("bob over cap = %v, want audience_limit", err)
	}
	// 0 disables the cap.
	limits.MaxOpenAudiencesPerPrincipal = 0
	for i := 0; i < 2; i++ {
		if _, _, err := s.CreateOrGetAudience(ctx, CreateAudienceInput{
			SourceApp: testSourceApp, CreatedByAuthSub: "alice", Limits: limits, Now: int64(20004 + i),
		}); err != nil {
			t.Fatalf("disabled cap create %d: %v", i, err)
		}
	}

	// Zero-entry explicit audience can seal and is rejected on send without writes.
	zero, _, err := s.CreateOrGetAudience(ctx, CreateAudienceInput{
		SourceApp: testSourceApp, CreatedByAuthSub: "carol", Limits: limits, Now: 20010,
	})
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := s.SealAudience(ctx, AudienceSealInput{
		SourceApp: testSourceApp, CreatedByAuthSub: "carol", AudienceID: zero.ID,
		Limits: limits, Now: 20011,
	})
	if err != nil || sealed.TargetCount == nil || *sealed.TargetCount != 0 {
		t.Fatalf("zero seal = %+v err=%v", sealed, err)
	}
	content := conversationContent("Zero", "Body")
	beforeMessages, _ := countRows(ctx, s, "messages")
	beforeJobs, _ := countRows(ctx, s, "fanout_jobs")
	_, err = s.SendAudienceMessage(ctx, AudienceMessageInput{
		SourceApp: testSourceApp, SenderPrincipal: "user:carol", SenderAuthSub: "carol",
		IdempotencyKey: "zero-send-key", RequestHash: audienceHash(t, zero.ID, content),
		AudienceID: zero.ID, Content: content, Limits: limits,
	})
	if !errors.Is(err, ErrNoRecipients) {
		t.Fatalf("zero send = %v, want no_recipients", err)
	}
	afterMessages, _ := countRows(ctx, s, "messages")
	afterJobs, _ := countRows(ctx, s, "fanout_jobs")
	if afterMessages != beforeMessages || afterJobs != beforeJobs {
		t.Fatalf("zero send wrote rows: messages %d->%d jobs %d->%d", beforeMessages, afterMessages, beforeJobs, afterJobs)
	}
	// Delete releases the key and removes entries.
	if _, err := s.AddAudienceEntries(ctx, AudienceEntriesInput{
		SourceApp: testSourceApp, CreatedByAuthSub: "carol", AudienceID: zero.ID,
		Add: []string{"dave"}, Limits: limits, Now: 20012,
	}); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("add sealed = %v", err)
	}
	if err := s.DeleteAudience(ctx, testSourceApp, "carol", zero.ID); err != nil {
		t.Fatalf("delete sealed = %v", err)
	}
	if err := s.DeleteAudience(ctx, testSourceApp, "carol", zero.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete twice = %v, want not found", err)
	}
}

func TestAudienceTargetMismatch(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	limits := explicitLimits(30000)
	audience, _, err := s.CreateOrGetAudience(ctx, CreateAudienceInput{
		SourceApp: testSourceApp, CreatedByAuthSub: "alice", Limits: limits, Now: 30000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddAudienceEntries(ctx, AudienceEntriesInput{
		SourceApp: testSourceApp, CreatedByAuthSub: "alice", AudienceID: audience.ID,
		Add:    []string{"bob", "carol"},
		Limits: limits, Now: 30001,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SealAudience(ctx, AudienceSealInput{
		SourceApp: testSourceApp, CreatedByAuthSub: "alice", AudienceID: audience.ID,
		Limits: limits, Now: 30002,
	}); err != nil {
		t.Fatal(err)
	}
	content := conversationContent("Mismatch", "Body")
	input := AudienceMessageInput{
		SourceApp: testSourceApp, SenderPrincipal: "user:alice", SenderAuthSub: "alice",
		IdempotencyKey: "mismatch-audience-send", RequestHash: audienceHash(t, audience.ID, content),
		AudienceID: audience.ID, Content: content, Limits: limits,
	}
	input.Limits.Now = 30003
	sent, err := s.SendAudienceMessage(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := s.ClaimNextFanoutJob(ctx, 30004, 5)
	if err != nil || claimed == nil || claimed.AudienceKind != AudienceKindExplicit || claimed.MembershipVersion != 0 {
		t.Fatalf("claim explicit = %+v %v", claimed, err)
	}
	// Mark the job as having delivered its target while entries remain.
	if _, err := s.db.ExecContext(ctx,
		`UPDATE fanout_jobs SET delivered_count = 2 WHERE message_id = ?`, sent.Message.ID); err != nil {
		t.Fatalf("update delivered_count: %v", err)
	}
	done, err := s.FinishFanoutIfExhausted(ctx, sent.Message.ID, *claimed.ClaimToken, 30005)
	if err != nil || !done {
		t.Fatalf("finish mismatch = %v %v", done, err)
	}
	job, err := s.GetFanoutJob(ctx, sent.Message.ID)
	if err != nil || job.State != FanoutStateFailed || job.LastError == nil || *job.LastError != "target_mismatch" {
		t.Fatalf("target mismatch job = %+v err=%v", job, err)
	}
}

func TestGCUnreferencedAudienceOrderAndGroupPurge(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	group := newTestGroup(t, s, "keep", GroupKindRoom, GroupPostPolicyMembers,
		GroupVisibilityMembers, 10, "alice", "bob")
	// Group audience referencing a soft-deleted group blocks group purge until
	// audience retention removes the unreferenced audience first.
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO audiences
		 (id, source_app, client_key, kind, group_id, membership_version, state,
		  target_count, created_by_auth_sub, created_at, sealed_at, sent_at, updated_at)
		 VALUES ('group-aud-1', ?, NULL, 'group', ?, 1, 'sent', 1, 'alice', 40000, 40000, 40000, 40000)`,
		testSourceApp, group.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DeleteGroup(ctx, DeleteGroupInput{
		SourceApp: testSourceApp, GroupID: group.ID, ActorAuthSub: "alice",
		Scope: GroupManageScopeOwned, Now: 40001,
	}); err != nil {
		t.Fatal(err)
	}
	policy := GcPolicy{GroupMembershipRetentionDays: 1, AudienceRetentionDays: 90, FanoutFailedRetentionDays: 7}
	// After group deletion retention but before audience retention: group stays
	// and the pass completes without FK abort.
	gc, err := s.RunGC(ctx, policy, 40001+2*86400)
	if err != nil || gc.AudiencesPurged != 0 {
		t.Fatalf("early gc = %+v err=%v", gc, err)
	}
	var groups int
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM groups WHERE id = ?`, group.ID).Scan(&groups)
	if groups != 1 {
		t.Fatalf("group purged while audience retained: %d", groups)
	}
	// After audience retention the unreferenced audience purges, then a later
	// stage/pass can hard-purge the group.
	policy.GroupMembershipRetentionDays = 1
	gc, err = s.RunGC(ctx, policy, 40000+90*86400+1)
	if err != nil || gc.AudiencesPurged != 1 {
		t.Fatalf("audience retention gc = %+v err=%v", gc, err)
	}
	if _, err := s.RunGC(ctx, policy, 40000+90*86400+2); err != nil {
		t.Fatalf("group purge pass: %v", err)
	}
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM groups WHERE id = ?`, group.ID).Scan(&groups)
	if groups != 0 {
		t.Fatalf("group survived after audience purge: %d", groups)
	}
}

func TestAudienceSchemaRejectsMissingOrAlteredShape(t *testing.T) {
	path := createRawSchema(t, alteredSchema(func(s []string) []string {
		return removeSchemaPrefix(s, `CREATE INDEX idx_audiences_creator_state`)
	}))
	if _, err := Open(path); err == nil {
		t.Fatal("schema without audience creator-state index opened")
	}
	path = createRawSchema(t, alteredSchema(func(s []string) []string {
		return removeSchemaPrefix(s, `CREATE INDEX idx_deliveries_recipient_seq`)
	}))
	if _, err := Open(path); err == nil {
		t.Fatal("schema without deliveries recipient seq index opened")
	}
	path = createRawSchema(t, alteredSchema(func(s []string) []string {
		return replaceSchema(s, `audience_id TEXT NOT NULL UNIQUE REFERENCES audiences(id) ON DELETE RESTRICT`,
			`audience_id TEXT NOT NULL UNIQUE REFERENCES audiences(id) ON DELETE RESTRICT, target_count INTEGER`)
	}))
	if _, err := Open(path); err == nil {
		t.Fatal("fanout_jobs with duplicated target_count opened")
	}
	// A prior database carrying the old global-per-source-app client-key index
	// is rejected by exact-shape startup validation.
	path = createRawSchema(t, alteredSchema(func(s []string) []string {
		return replaceSchema(s,
			`CREATE UNIQUE INDEX uq_audiences_source_creator_client ON audiences(source_app, created_by_auth_sub, client_key) WHERE client_key IS NOT NULL`,
			`CREATE UNIQUE INDEX uq_audiences_source_client ON audiences(source_app, client_key) WHERE client_key IS NOT NULL`)
	}))
	if _, err := Open(path); err == nil {
		t.Fatal("schema with old global audience client-key index opened")
	} else if !strings.Contains(err.Error(), "back up and recreate") {
		t.Fatalf("old-index schema error = %v", err)
	}
	// A 12-table directory missing audiences and audience_entries is rejected.
	twelve := []string{}
	for _, statement := range schemaObjects {
		if strings.HasPrefix(statement, "CREATE TABLE audiences (") ||
			strings.HasPrefix(statement, "CREATE TABLE audience_entries (") ||
			strings.Contains(statement, " ON audiences") {
			continue
		}
		twelve = append(twelve, statement)
	}
	path = createRawSchema(t, twelve)
	if _, err := Open(path); err == nil {
		t.Fatal("legacy 12-table schema without audiences opened")
	} else if !strings.Contains(err.Error(), "tables") {
		t.Fatalf("legacy schema error = %v", err)
	}
}

func storeHasColumn(t *testing.T, s *Store, table, column string) bool {
	t.Helper()
	rows, err := s.db.QueryContext(context.Background(), "PRAGMA table_info("+table+")")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var (
			cid, notNull, primaryKey int
			name, columnType         string
			defaultValue             any
		)
		if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &primaryKey); err != nil {
			t.Fatal(err)
		}
		if name == column {
			return true
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return false
}

func TestAudienceSchemaConstraintsAndRelations(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	var tableCount int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'`,
	).Scan(&tableCount); err != nil {
		t.Fatal(err)
	}
	if tableCount != 14 || len(expectedTables) != 14 {
		t.Fatalf("tables = %d, expectedTables = %d, want 14", tableCount, len(expectedTables))
	}
	indexes := map[string]bool{}
	indexRows, err := s.db.QueryContext(ctx,
		`SELECT name FROM sqlite_master WHERE type = 'index' AND name NOT LIKE 'sqlite_%'`)
	if err != nil {
		t.Fatal(err)
	}
	for indexRows.Next() {
		var name string
		if err := indexRows.Scan(&name); err != nil {
			_ = indexRows.Close()
			t.Fatal(err)
		}
		indexes[name] = true
	}
	if err := indexRows.Err(); err != nil {
		_ = indexRows.Close()
		t.Fatal(err)
	}
	_ = indexRows.Close()
	for _, name := range []string{
		"uq_audiences_source_creator_client", "idx_audiences_group",
		"idx_audiences_state_updated", "idx_audiences_creator_state",
		"uq_deliveries_message_recipient", "idx_deliveries_recipient_seq",
		"idx_deliveries_message_seq", "idx_fanout_jobs_state_next",
		"idx_fanout_jobs_created",
	} {
		if !indexes[name] {
			t.Fatalf("missing schema index %s", name)
		}
	}
	for _, name := range []string{
		"uq_audiences_source_client", "idx_audiences_source_created",
		"idx_fanout_jobs_group_state_version",
	} {
		if indexes[name] {
			t.Fatalf("obsolete schema index %s present", name)
		}
	}
	if storeHasColumn(t, s, "audiences", "sent_message_id") || storeHasColumn(t, s, "audiences", "message_id") {
		t.Fatal("audiences still owns a message link column")
	}
	if storeHasColumn(t, s, "fanout_jobs", "target_count") {
		t.Fatal("fanout_jobs still copies target_count")
	}

	group := newTestGroup(t, s, "schema", GroupKindRoom, GroupPostPolicyMembers,
		GroupVisibilityMembers, 10, "alice", "bob")
	groupID := group.ID
	columns := `(id, source_app, client_key, kind, group_id, membership_version, state, target_count, created_by_auth_sub, created_at, sealed_at, sent_at, updated_at)`
	mustExec := func(name, query string, args ...any) {
		t.Helper()
		if _, err := s.db.ExecContext(ctx, query, args...); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	mustExec("valid group audience",
		`INSERT INTO audiences `+columns+`
		 VALUES ('schema-group-aud', ?, NULL, 'group', ?, 1, 'sent', 1, 'alice', 10, 10, 10, 10)`,
		testSourceApp, groupID)
	mustExec("valid explicit collecting",
		`INSERT INTO audiences `+columns+`
		 VALUES ('schema-exp-collecting', ?, NULL, 'explicit', NULL, NULL, 'collecting', NULL, 'alice', 10, NULL, NULL, 10)`,
		testSourceApp)
	mustExec("valid explicit sealed",
		`INSERT INTO audiences `+columns+`
		 VALUES ('schema-exp-sealed', ?, NULL, 'explicit', NULL, NULL, 'sealed', 0, 'alice', 10, 11, NULL, 11)`,
		testSourceApp)
	mustExec("valid explicit sent",
		`INSERT INTO audiences `+columns+`
		 VALUES ('schema-exp-sent', ?, NULL, 'explicit', NULL, NULL, 'sent', 2, 'alice', 10, 11, 12, 12)`,
		testSourceApp)
	// The unique client-key index is owner-scoped: two creators may use the
	// same key in one source app, while a duplicate within one creator fails.
	mustExec("cross-owner shared client key",
		`INSERT INTO audiences `+columns+`
		 VALUES ('schema-shared-alice', ?, 'shared-client', 'explicit', NULL, NULL, 'collecting', NULL, 'alice', 10, NULL, NULL, 10)`,
		testSourceApp)
	mustExec("cross-owner shared client key second creator",
		`INSERT INTO audiences `+columns+`
		 VALUES ('schema-shared-bob', ?, 'shared-client', 'explicit', NULL, NULL, 'collecting', NULL, 'bob', 10, NULL, NULL, 10)`,
		testSourceApp)
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO audiences `+columns+`
		 VALUES ('schema-shared-alice-2', ?, 'shared-client', 'explicit', NULL, NULL, 'collecting', NULL, 'alice', 10, NULL, NULL, 10)`,
		testSourceApp); err == nil {
		t.Fatal("same-owner duplicate client_key accepted")
	}

	long := strings.Repeat("x", 129)
	badAudiences := []struct {
		name  string
		query string
		args  []any
	}{
		{"group client_key set", `VALUES ('bad-01', ?, 'k', 'group', ?, 1, 'sent', 1, 'alice', 10, 10, 10, 10)`, []any{testSourceApp, groupID}},
		{"group missing group_id", `VALUES ('bad-02', ?, NULL, 'group', NULL, 1, 'sent', 1, 'alice', 10, 10, 10, 10)`, []any{testSourceApp}},
		{"group missing membership_version", `VALUES ('bad-03', ?, NULL, 'group', ?, NULL, 'sent', 1, 'alice', 10, 10, 10, 10)`, []any{testSourceApp, groupID}},
		{"group zero membership_version", `VALUES ('bad-04', ?, NULL, 'group', ?, 0, 'sent', 1, 'alice', 10, 10, 10, 10)`, []any{testSourceApp, groupID}},
		{"group missing foreign group", `VALUES ('bad-05', ?, NULL, 'group', 'missing-group', 1, 'sent', 1, 'alice', 10, 10, 10, 10)`, []any{testSourceApp}},
		{"group collecting state", `VALUES ('bad-06', ?, NULL, 'group', ?, 1, 'collecting', NULL, 'alice', 10, NULL, NULL, 10)`, []any{testSourceApp, groupID}},
		{"group zero target", `VALUES ('bad-07', ?, NULL, 'group', ?, 1, 'sent', 0, 'alice', 10, 10, 10, 10)`, []any{testSourceApp, groupID}},
		{"group null target", `VALUES ('bad-08', ?, NULL, 'group', ?, 1, 'sent', NULL, 'alice', 10, 10, 10, 10)`, []any{testSourceApp, groupID}},
		{"group null sealed_at", `VALUES ('bad-09', ?, NULL, 'group', ?, 1, 'sent', 1, 'alice', 10, NULL, 10, 10)`, []any{testSourceApp, groupID}},
		{"group sealed before created", `VALUES ('bad-10', ?, NULL, 'group', ?, 1, 'sent', 1, 'alice', 10, 9, 10, 10)`, []any{testSourceApp, groupID}},
		{"group sent before sealed", `VALUES ('bad-11', ?, NULL, 'group', ?, 1, 'sent', 1, 'alice', 10, 11, 10, 11)`, []any{testSourceApp, groupID}},
		{"group null sent_at", `VALUES ('bad-12', ?, NULL, 'group', ?, 1, 'sent', 1, 'alice', 10, 10, NULL, 10)`, []any{testSourceApp, groupID}},
		{"explicit with group_id", `VALUES ('bad-13', ?, NULL, 'explicit', ?, NULL, 'collecting', NULL, 'alice', 10, NULL, NULL, 10)`, []any{testSourceApp, groupID}},
		{"explicit with membership_version", `VALUES ('bad-14', ?, NULL, 'explicit', NULL, 1, 'collecting', NULL, 'alice', 10, NULL, NULL, 10)`, []any{testSourceApp}},
		{"explicit collecting with target", `VALUES ('bad-15', ?, NULL, 'explicit', NULL, NULL, 'collecting', 1, 'alice', 10, NULL, NULL, 10)`, []any{testSourceApp}},
		{"explicit collecting with sealed_at", `VALUES ('bad-16', ?, NULL, 'explicit', NULL, NULL, 'collecting', NULL, 'alice', 10, 10, NULL, 10)`, []any{testSourceApp}},
		{"explicit collecting with sent_at", `VALUES ('bad-17', ?, NULL, 'explicit', NULL, NULL, 'collecting', NULL, 'alice', 10, NULL, 10, 10)`, []any{testSourceApp}},
		{"explicit sealed null target", `VALUES ('bad-18', ?, NULL, 'explicit', NULL, NULL, 'sealed', NULL, 'alice', 10, 11, NULL, 11)`, []any{testSourceApp}},
		{"explicit sealed negative target", `VALUES ('bad-19', ?, NULL, 'explicit', NULL, NULL, 'sealed', -1, 'alice', 10, 11, NULL, 11)`, []any{testSourceApp}},
		{"explicit sealed huge target", `VALUES ('bad-20', ?, NULL, 'explicit', NULL, NULL, 'sealed', 1000001, 'alice', 10, 11, NULL, 11)`, []any{testSourceApp}},
		{"explicit sealed null sealed_at", `VALUES ('bad-21', ?, NULL, 'explicit', NULL, NULL, 'sealed', 0, 'alice', 10, NULL, NULL, 10)`, []any{testSourceApp}},
		{"explicit sealed with sent_at", `VALUES ('bad-22', ?, NULL, 'explicit', NULL, NULL, 'sealed', 0, 'alice', 10, 11, 11, 11)`, []any{testSourceApp}},
		{"explicit sealed before created", `VALUES ('bad-23', ?, NULL, 'explicit', NULL, NULL, 'sealed', 0, 'alice', 10, 9, NULL, 10)`, []any{testSourceApp}},
		{"explicit sent zero target", `VALUES ('bad-24', ?, NULL, 'explicit', NULL, NULL, 'sent', 0, 'alice', 10, 11, 12, 12)`, []any{testSourceApp}},
		{"explicit sent null target", `VALUES ('bad-25', ?, NULL, 'explicit', NULL, NULL, 'sent', NULL, 'alice', 10, 11, 12, 12)`, []any{testSourceApp}},
		{"explicit sent null sealed_at", `VALUES ('bad-26', ?, NULL, 'explicit', NULL, NULL, 'sent', 1, 'alice', 10, NULL, 12, 12)`, []any{testSourceApp}},
		{"explicit sent sealed before created", `VALUES ('bad-27', ?, NULL, 'explicit', NULL, NULL, 'sent', 1, 'alice', 10, 9, 12, 12)`, []any{testSourceApp}},
		{"explicit sent null sent_at", `VALUES ('bad-28', ?, NULL, 'explicit', NULL, NULL, 'sent', 1, 'alice', 10, 11, NULL, 11)`, []any{testSourceApp}},
		{"explicit sent before sealed", `VALUES ('bad-29', ?, NULL, 'explicit', NULL, NULL, 'sent', 1, 'alice', 10, 11, 10, 11)`, []any{testSourceApp}},
		{"invalid kind", `VALUES ('bad-30', ?, NULL, 'broadcast', NULL, NULL, 'collecting', NULL, 'alice', 10, NULL, NULL, 10)`, []any{testSourceApp}},
		{"invalid state", `VALUES ('bad-31', ?, NULL, 'explicit', NULL, NULL, 'paused', NULL, 'alice', 10, NULL, NULL, 10)`, []any{testSourceApp}},
		{"updated_at before created_at", `VALUES ('bad-32', ?, NULL, 'explicit', NULL, NULL, 'collecting', NULL, 'alice', 10, NULL, NULL, 9)`, []any{testSourceApp}},
		{"empty source_app", `VALUES ('bad-33', '', NULL, 'explicit', NULL, NULL, 'collecting', NULL, 'alice', 10, NULL, NULL, 10)`, nil},
		{"long source_app", `VALUES ('bad-34', ?, NULL, 'explicit', NULL, NULL, 'collecting', NULL, 'alice', 10, NULL, NULL, 10)`, []any{long}},
		{"empty client_key", `VALUES ('bad-35', ?, '', 'explicit', NULL, NULL, 'collecting', NULL, 'alice', 10, NULL, NULL, 10)`, []any{testSourceApp}},
		{"long client_key", `VALUES ('bad-36', ?, ?, 'explicit', NULL, NULL, 'collecting', NULL, 'alice', 10, NULL, NULL, 10)`, []any{testSourceApp, long}},
		{"empty created_by", `VALUES ('bad-37', ?, NULL, 'explicit', NULL, NULL, 'collecting', NULL, '', 10, NULL, NULL, 10)`, []any{testSourceApp}},
		{"long created_by", `VALUES ('bad-38', ?, NULL, 'explicit', NULL, NULL, 'collecting', NULL, ?, 10, NULL, NULL, 10)`, []any{testSourceApp, long}},
	}
	for _, tc := range badAudiences {
		if _, err := s.db.ExecContext(ctx,
			`INSERT INTO audiences `+columns+` `+tc.query, tc.args...); err == nil {
			t.Fatalf("audience CHECK accepted %s", tc.name)
		}
	}

	// Deleting a group referenced by an audience is restricted, and deleting
	// an audience cascades its entries.
	if _, err := s.db.ExecContext(ctx, `DELETE FROM groups WHERE id = ?`, groupID); err == nil {
		t.Fatal("group delete ignored audience RESTRICT")
	}
	mustExec("insert audience entries",
		`INSERT INTO audience_entries (audience_id, auth_sub, added_at)
		 VALUES ('schema-exp-collecting', 'bob', 1), ('schema-exp-collecting', 'carol', 1)`)
	mustExec("delete audience with entries", `DELETE FROM audiences WHERE id = 'schema-exp-collecting'`)
	var entryCount int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM audience_entries WHERE audience_id = 'schema-exp-collecting'`,
	).Scan(&entryCount); err != nil || entryCount != 0 {
		t.Fatalf("audience entries after cascade = %d, %v", entryCount, err)
	}

	// Fan-out jobs enforce one row per audience, restrict audience deletion,
	// cascade with message deletion, and have no target_count cross-row CHECK.
	limits := convLimits(1000)
	sent, err := s.SendGroupMessage(ctx, groupMessageInput(t, groupID, "schema-fanout-key",
		conversationContent("Schema", "Body"), nil, limits))
	if err != nil {
		t.Fatal(err)
	}
	job, err := s.GetFanoutJob(ctx, sent.Message.ID)
	if err != nil || job == nil {
		t.Fatalf("schema fanout job = %+v, %v", job, err)
	}
	audienceID := job.AudienceID
	mustExec("insert second message",
		`INSERT INTO messages
		 (id, source_app, sender_principal, sender_auth_sub, sender_kind, kind,
		  subject, body, request_hash, idempotency_key, created_at)
		 VALUES ('schema-m2', ?, 'user:alice', 'alice', 'user', 'demo_note',
		 'Subject', 'Body', 'hash', 'schema-message-key-2', 1)`, testSourceApp)
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO fanout_jobs (message_id, audience_id, delivered_count, state, attempts, created_at, updated_at)
		 VALUES ('schema-m2', ?, 0, 'pending', 0, 1, 1)`, audienceID); err == nil {
		t.Fatal("second fanout job for one audience accepted")
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM audiences WHERE id = ?`, audienceID); err == nil {
		t.Fatal("audience delete ignored fanout job RESTRICT")
	}
	if _, err := s.db.ExecContext(ctx,
		`UPDATE fanout_jobs SET delivered_count = -1 WHERE message_id = ?`, sent.Message.ID); err == nil {
		t.Fatal("negative delivered_count accepted")
	}
	if _, err := s.db.ExecContext(ctx,
		`UPDATE fanout_jobs SET delivered_count = 99 WHERE message_id = ?`, sent.Message.ID); err != nil {
		t.Fatalf("delivered_count above joined target rejected by cross-row CHECK: %v", err)
	}
	mustExec("delete message cascading fanout job", `DELETE FROM messages WHERE id = ?`, sent.Message.ID)
	var jobCount int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM fanout_jobs WHERE message_id = ?`, sent.Message.ID).Scan(&jobCount); err != nil || jobCount != 0 {
		t.Fatalf("fanout job after message cascade = %d, %v", jobCount, err)
	}
	if got, err := s.GetAudience(ctx, testSourceApp, "alice", audienceID); err != nil || got.State != AudienceStateSent {
		t.Fatalf("sent audience after message purge = %+v, %v", got, err)
	}

	// deliveries.id is unique so email_jobs.delivery_id can reference it.
	mustExec("insert delivery message",
		`INSERT INTO messages
		 (id, source_app, sender_principal, sender_auth_sub, sender_kind, kind,
		  subject, body, request_hash, idempotency_key, created_at)
		 VALUES ('schema-del-msg', ?, 'user:alice', 'alice', 'user', 'demo_note',
		 'Subject', 'Body', 'hash', 'schema-delivery-key', 1)`, testSourceApp)
	mustExec("insert delivery",
		`INSERT INTO deliveries (id, message_id, recipient_auth_sub, state, created_at, updated_at)
		 VALUES ('schema-del-1', 'schema-del-msg', 'bob', 'unread', 1, 1)`)
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO deliveries (id, message_id, recipient_auth_sub, state, created_at, updated_at)
		 VALUES ('schema-del-1', 'schema-del-msg', 'carol', 'unread', 1, 1)`); err == nil {
		t.Fatal("duplicate delivery id accepted")
	}
	mustExec("insert delivery email job",
		`INSERT INTO email_jobs
		 (id, purpose, auth_sub, delivery_id, to_address, state, created_at, updated_at)
		 VALUES ('schema-ej-1', 'forward', 'bob', 'schema-del-1', 'bob@example.com', 'pending', 1, 1)`)
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO email_jobs
		 (id, purpose, auth_sub, delivery_id, to_address, state, created_at, updated_at)
		 VALUES ('schema-ej-2', 'forward', 'bob', 'missing-delivery', 'bob@example.com', 'pending', 1, 1)`); err == nil {
		t.Fatal("email job with missing delivery accepted")
	}

	// sqlite_sequence appears after an AUTOINCREMENT insert and is excluded
	// from the table-set guard on reopen.
	path := filepath.Join(t.TempDir(), "sqlite-sequence.db")
	first, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := first.db.ExecContext(ctx,
		`INSERT INTO messages
		 (id, source_app, sender_principal, sender_auth_sub, sender_kind, kind,
		  subject, body, request_hash, idempotency_key, created_at)
		 VALUES ('seq-msg', ?, 'user:alice', 'alice', 'user', 'demo_note',
		 'Subject', 'Body', 'hash', 'sequence-key', 1)`, testSourceApp); err != nil {
		_ = first.Close()
		t.Fatal(err)
	}
	if _, err := first.db.ExecContext(ctx,
		`INSERT INTO deliveries (id, message_id, recipient_auth_sub, state, created_at, updated_at)
		 VALUES ('seq-del', 'seq-msg', 'bob', 'unread', 1, 1)`); err != nil {
		_ = first.Close()
		t.Fatal(err)
	}
	var sequenceRows int
	if err := first.db.QueryRow(
		`SELECT COUNT(*) FROM sqlite_master WHERE name = 'sqlite_sequence'`).Scan(&sequenceRows); err != nil {
		_ = first.Close()
		t.Fatal(err)
	}
	_ = first.Close()
	if sequenceRows != 1 {
		t.Fatalf("sqlite_sequence rows = %d, want 1", sequenceRows)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("reopen with sqlite_sequence failed: %v", err)
	}
	_ = reopened.Close()
}

func TestAudienceExplicitIncludesSenderDelivery(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	limits := explicitLimits(21000)
	audience := sealedExplicitAudience(t, s, limits, "alice", "bob")
	if audience.TargetCount == nil || *audience.TargetCount != 2 {
		t.Fatalf("sealed explicit audience = %+v", audience)
	}
	content := conversationContent("Sender included", "Body")
	input := AudienceMessageInput{
		SourceApp: testSourceApp, SenderPrincipal: "user:alice", SenderAuthSub: "alice",
		IdempotencyKey: "explicit-sender-key", RequestHash: audienceHash(t, audience.ID, content),
		AudienceID: audience.ID, Content: content, Limits: limits,
	}
	input.Limits.Now = 21010
	sent, err := s.SendAudienceMessage(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	processFanoutAll(t, s, sent.Message.ID, 21020)
	deliveries, err := s.GetDeliveriesForMessage(ctx, sent.Message.ID)
	if err != nil {
		t.Fatal(err)
	}
	recipients := map[string]bool{}
	for _, delivery := range deliveries {
		recipients[delivery.RecipientAuthSub] = true
	}
	if len(deliveries) != 2 || !recipients["alice"] || !recipients["bob"] {
		t.Fatalf("explicit deliveries = %+v", deliveries)
	}
	job, err := s.GetFanoutJob(ctx, sent.Message.ID)
	if err != nil || job.State != FanoutStateComplete || job.DeliveredCount != 2 ||
		job.TargetCount != 2 || job.AudienceKind != AudienceKindExplicit {
		t.Fatalf("explicit sender job = %+v, %v", job, err)
	}
}

func TestAudienceConcurrentOwnerScopedCreate(t *testing.T) {
	ctx := context.Background()
	const workers = 8
	limits := explicitLimits(21500)

	t.Run("different owners same client key create separate rows", func(t *testing.T) {
		stores := openConcurrentStores(t)
		key := "shared-owner-concurrent-key"
		type outcome struct {
			audience *Audience
			created  bool
			err      error
		}
		outcomes := make([]outcome, workers)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := 0; i < workers; i++ {
			owner := "alice"
			if i%2 == 1 {
				owner = "bob"
			}
			wg.Add(1)
			go func(index int, owner string) {
				defer wg.Done()
				<-start
				outcomes[index].audience, outcomes[index].created, outcomes[index].err =
					stores[index%len(stores)].CreateOrGetAudience(ctx, CreateAudienceInput{
						SourceApp: testSourceApp, ClientKey: &key, CreatedByAuthSub: owner,
						Limits: limits, Now: 21500,
					})
			}(i, owner)
		}
		close(start)
		wg.Wait()
		ids := map[string]string{}
		createdCounts := map[string]int{}
		for i, item := range outcomes {
			if item.err != nil || item.audience == nil {
				t.Fatalf("worker %d = %+v, %v", i, item.audience, item.err)
			}
			if item.audience.CreatedByAuthSub == "" {
				t.Fatalf("worker %d missing owner: %+v", i, item.audience)
			}
			owner := item.audience.CreatedByAuthSub
			if existing, ok := ids[owner]; ok && existing != item.audience.ID {
				t.Fatalf("owner %s got multiple ids: %s vs %s", owner, existing, item.audience.ID)
			}
			ids[owner] = item.audience.ID
			if item.created {
				createdCounts[owner]++
			}
		}
		if len(ids) != 2 || ids["alice"] == ids["bob"] {
			t.Fatalf("owner ids = %+v", ids)
		}
		if createdCounts["alice"] != 1 || createdCounts["bob"] != 1 {
			t.Fatalf("created counts = %+v", createdCounts)
		}
		var rows int
		if err := stores[0].db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audiences`).Scan(&rows); err != nil || rows != 2 {
			t.Fatalf("audiences rows = %d, %v", rows, err)
		}
	})

	t.Run("same owner same client key creates one row", func(t *testing.T) {
		stores := openConcurrentStores(t)
		key := "same-owner-concurrent-key"
		type outcome struct {
			audience *Audience
			created  bool
			err      error
		}
		outcomes := make([]outcome, workers)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(index int) {
				defer wg.Done()
				<-start
				outcomes[index].audience, outcomes[index].created, outcomes[index].err =
					stores[index%len(stores)].CreateOrGetAudience(ctx, CreateAudienceInput{
						SourceApp: testSourceApp, ClientKey: &key, CreatedByAuthSub: "alice",
						Limits: limits, Now: 21500,
					})
			}(i)
		}
		close(start)
		wg.Wait()
		audienceID := ""
		created := 0
		for i, item := range outcomes {
			if item.err != nil || item.audience == nil || item.audience.CreatedByAuthSub != "alice" {
				t.Fatalf("worker %d = %+v, %v", i, item.audience, item.err)
			}
			if audienceID == "" {
				audienceID = item.audience.ID
			} else if item.audience.ID != audienceID {
				t.Fatalf("worker %d got different id: %s vs %s", i, audienceID, item.audience.ID)
			}
			if item.created {
				created++
			}
		}
		if created != 1 {
			t.Fatalf("created = %d, want 1", created)
		}
		var rows int
		if err := stores[0].db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audiences`).Scan(&rows); err != nil || rows != 1 {
			t.Fatalf("audiences rows = %d, %v", rows, err)
		}
	})
}

func TestAudienceConcurrentSameAndDifferentKeySends(t *testing.T) {
	ctx := context.Background()
	const workers = 8

	t.Run("same key replays one winner", func(t *testing.T) {
		stores := openConcurrentStores(t)
		s := stores[0]
		limits := explicitLimits(22000)
		audience := sealedExplicitAudience(t, s, limits, "bob", "carol")
		content := conversationContent("Concurrent", "Body")
		input := AudienceMessageInput{
			SourceApp: testSourceApp, SenderPrincipal: "user:alice", SenderAuthSub: "alice",
			IdempotencyKey: "concurrent-aud-same-key", RequestHash: audienceHash(t, audience.ID, content),
			AudienceID: audience.ID, Content: content, Limits: limits,
		}
		input.Limits.Now = 22010
		type outcome struct {
			result *ConversationResult
			err    error
		}
		outcomes := make([]outcome, workers)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(index int) {
				defer wg.Done()
				<-start
				outcomes[index].result, outcomes[index].err =
					stores[index%len(stores)].SendAudienceMessage(ctx, input)
			}(i)
		}
		close(start)
		wg.Wait()
		messageID := ""
		replays := 0
		for i, item := range outcomes {
			if item.err != nil {
				t.Fatalf("worker %d: %v", i, item.err)
			}
			if item.result == nil || item.result.Message == nil || item.result.Fanout == nil ||
				item.result.Fanout.AudienceKind != AudienceKindExplicit {
				t.Fatalf("worker %d result = %+v", i, item.result)
			}
			if messageID == "" {
				messageID = item.result.Message.ID
			} else if item.result.Message.ID != messageID {
				t.Fatalf("workers got different message ids: %s vs %s", messageID, item.result.Message.ID)
			}
			if item.result.Replay {
				replays++
			}
		}
		if replays != workers-1 {
			t.Fatalf("replays = %d, want %d", replays, workers-1)
		}
		var messages, jobs int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages`).Scan(&messages); err != nil || messages != 1 {
			t.Fatalf("messages = %d, %v", messages, err)
		}
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM fanout_jobs`).Scan(&jobs); err != nil || jobs != 1 {
			t.Fatalf("fanout jobs = %d, %v", jobs, err)
		}
		got, err := s.GetAudience(ctx, testSourceApp, "alice", audience.ID)
		if err != nil || got.State != AudienceStateSent || got.MessageID == nil || *got.MessageID != messageID {
			t.Fatalf("sent audience = %+v, %v", got, err)
		}
	})

	t.Run("different keys have one winner", func(t *testing.T) {
		stores := openConcurrentStores(t)
		s := stores[0]
		limits := explicitLimits(22100)
		audience := sealedExplicitAudience(t, s, limits, "bob", "carol")
		content := conversationContent("Concurrent", "Body")
		hash := audienceHash(t, audience.ID, content)
		type outcome struct {
			result *ConversationResult
			err    error
		}
		outcomes := make([]outcome, workers)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := 0; i < workers; i++ {
			input := AudienceMessageInput{
				SourceApp: testSourceApp, SenderPrincipal: "user:alice", SenderAuthSub: "alice",
				IdempotencyKey: fmt.Sprintf("concurrent-aud-diff-key-%02d", i),
				RequestHash:    hash, AudienceID: audience.ID, Content: content, Limits: limits,
			}
			input.Limits.Now = 22110
			wg.Add(1)
			go func(index int, input AudienceMessageInput) {
				defer wg.Done()
				<-start
				outcomes[index].result, outcomes[index].err =
					stores[index%len(stores)].SendAudienceMessage(ctx, input)
			}(i, input)
		}
		close(start)
		wg.Wait()
		winners := 0
		for i, item := range outcomes {
			if item.err == nil {
				if item.result == nil || item.result.Replay || item.result.Message == nil || item.result.Fanout == nil {
					t.Fatalf("worker %d winner result = %+v", i, item.result)
				}
				winners++
				continue
			}
			if !errors.Is(item.err, ErrInvalidState) {
				t.Fatalf("worker %d error = %v, want invalid state", i, item.err)
			}
		}
		if winners != 1 {
			t.Fatalf("winners = %d, want 1", winners)
		}
		var messages, jobs int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages`).Scan(&messages); err != nil || messages != 1 {
			t.Fatalf("messages = %d, %v", messages, err)
		}
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM fanout_jobs`).Scan(&jobs); err != nil || jobs != 1 {
			t.Fatalf("fanout jobs = %d, %v", jobs, err)
		}
		got, err := s.GetAudience(ctx, testSourceApp, "alice", audience.ID)
		if err != nil || got.State != AudienceStateSent || got.MessageID == nil {
			t.Fatalf("sent audience = %+v, %v", got, err)
		}
	})
}

func TestAudienceAdmissionSumClampsPerRow(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	limits := explicitLimits(23000)
	first := sealedExplicitAudience(t, s, limits, "bob", "carol")
	content := conversationContent("Clamp", "Body")
	firstInput := AudienceMessageInput{
		SourceApp: testSourceApp, SenderPrincipal: "user:alice", SenderAuthSub: "alice",
		IdempotencyKey: "admission-clamp-first", RequestHash: audienceHash(t, first.ID, content),
		AudienceID: first.ID, Content: content, Limits: limits,
	}
	firstInput.Limits.Now = 23010
	sent, err := s.SendAudienceMessage(ctx, firstInput)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a legacy/tampered over-delivered row: the admission sum must
	// clamp target_count - delivered_count to 0 for this row instead of
	// letting the negative remainder offset the next send.
	if _, err := s.db.ExecContext(ctx,
		`UPDATE fanout_jobs SET delivered_count = 5 WHERE message_id = ?`, sent.Message.ID); err != nil {
		t.Fatal(err)
	}
	secondLimits := explicitLimits(23100)
	second := sealedExplicitAudience(t, s, secondLimits, "bob", "carol", "dave")
	secondInput := AudienceMessageInput{
		SourceApp: testSourceApp, SenderPrincipal: "user:alice", SenderAuthSub: "alice",
		IdempotencyKey: "admission-clamp-second", RequestHash: audienceHash(t, second.ID, content),
		AudienceID: second.ID, Content: content, Limits: secondLimits,
	}
	secondInput.Limits.Now = 23110
	secondInput.Limits.FanoutMaxPendingDeliveries = 2
	if _, err := s.SendAudienceMessage(ctx, secondInput); !errors.Is(err, ErrFanoutBacklogFull) {
		t.Fatalf("clamped admission send = %v, want fanout backlog full", err)
	}
	var messages, jobs int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages`).Scan(&messages); err != nil || messages != 1 {
		t.Fatalf("messages after rejected send = %d, %v", messages, err)
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM fanout_jobs`).Scan(&jobs); err != nil || jobs != 1 {
		t.Fatalf("fanout jobs after rejected send = %d, %v", jobs, err)
	}
	if got, err := s.GetAudience(ctx, testSourceApp, "alice", second.ID); err != nil || got.State != AudienceStateSealed {
		t.Fatalf("rejected audience = %+v, %v", got, err)
	}
}

func TestGCUnreferencedAudienceBatchingCascadeAndReferencedSurvival(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	const base = int64(50000)
	const day = int64(86400)
	const unreferenced = 205
	limits := explicitLimits(base)
	limits.MaxOpenAudiencesPerPrincipal = 0
	for i := 0; i < unreferenced; i++ {
		audience, created, err := s.CreateOrGetAudience(ctx, CreateAudienceInput{
			SourceApp: testSourceApp, CreatedByAuthSub: "alice", Limits: limits, Now: base,
		})
		if err != nil || !created {
			t.Fatalf("create audience %d = %+v created=%v err=%v", i, audience, created, err)
		}
		if i < 10 {
			if _, err := s.AddAudienceEntries(ctx, AudienceEntriesInput{
				SourceApp: testSourceApp, CreatedByAuthSub: "alice", AudienceID: audience.ID,
				Add: []string{"bob"}, Limits: limits, Now: base,
			}); err != nil {
				t.Fatalf("add entry to audience %d: %v", i, err)
			}
		}
	}
	referenced := sealedExplicitAudience(t, s, limits, "bob")
	content := conversationContent("Referenced", "Body")
	input := AudienceMessageInput{
		SourceApp: testSourceApp, SenderPrincipal: "user:alice", SenderAuthSub: "alice",
		IdempotencyKey: "gc-batch-referenced", RequestHash: audienceHash(t, referenced.ID, content),
		AudienceID: referenced.ID, Content: content, Limits: limits,
	}
	input.Limits.Now = base + 10
	if _, err := s.SendAudienceMessage(ctx, input); err != nil {
		t.Fatal(err)
	}
	var entriesBefore int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audience_entries`).Scan(&entriesBefore); err != nil || entriesBefore != 11 {
		t.Fatalf("entries before GC = %d, %v", entriesBefore, err)
	}
	policy := GcPolicy{
		SoftDeleteRetentionDays: 3650,
		TombstoneDays:           30,
		EmailJobRetentionDays:   30,
		AudienceRetentionDays:   90,
	}
	gc, err := s.RunGC(ctx, policy, base+91*day)
	if err != nil {
		t.Fatal(err)
	}
	if gc.AudiencesPurged != unreferenced {
		t.Fatalf("audiences purged = %d, want %d", gc.AudiencesPurged, unreferenced)
	}
	var audiences, entries int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audiences`).Scan(&audiences); err != nil || audiences != 1 {
		t.Fatalf("audiences after GC = %d, %v", audiences, err)
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audience_entries`).Scan(&entries); err != nil || entries != 1 {
		t.Fatalf("entries after GC = %d, %v", entries, err)
	}
	survivor, err := s.GetAudience(ctx, testSourceApp, "alice", referenced.ID)
	if err != nil || survivor.State != AudienceStateSent || survivor.MessageID == nil || survivor.EntryCount != 1 {
		t.Fatalf("referenced audience after GC = %+v, %v", survivor, err)
	}
	again, err := s.RunGC(ctx, policy, base+91*day)
	if err != nil || again.AudiencesPurged != 0 {
		t.Fatalf("second GC = %+v, %v", again, err)
	}
}
