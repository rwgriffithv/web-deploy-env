package store

import (
	"context"
	"errors"
	"testing"
)

func conversationContent(subject, body string) ConversationContent {
	return ConversationContent{Kind: "demo_note", Subject: subject, Body: body}
}

func groupMessageInput(t *testing.T, groupID, key string, content ConversationContent, label *string, limits ConversationLimits) GroupMessageInput {
	t.Helper()
	hash, err := ConversationRequestHash(ConversationHashPayload{
		Op: "group_message", GroupID: groupID, Label: label,
		Kind: content.Kind, Subject: content.Subject, Body: content.Body,
		Data: content.Data, ActionURL: ptrStringValue(content.ActionURL),
		SourceRef: ptrStringValue(content.SourceRef), ForwardToEmail: content.ForwardToEmail,
	})
	if err != nil {
		t.Fatal(err)
	}
	return GroupMessageInput{
		SourceApp: testSourceApp, SenderPrincipal: "user:alice", SenderAuthSub: "alice",
		IdempotencyKey: key, RequestHash: hash, GroupID: groupID, ThreadLabel: label,
		Content: content, Limits: limits,
	}
}

func ptrStringValue(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func createThreadInput(t *testing.T, actor, key string, root *string, label *string, recipients *[]string, content ConversationContent, limits ConversationLimits) CreateThreadInput {
	t.Helper()
	payload := ConversationHashPayload{
		Label: label, Kind: content.Kind, Subject: content.Subject, Body: content.Body,
		Data: content.Data, ActionURL: ptrStringValue(content.ActionURL),
		SourceRef: ptrStringValue(content.SourceRef), ForwardToEmail: content.ForwardToEmail,
	}
	if root != nil {
		payload.Op = "thread_create_root"
		payload.RootMessageID = *root
	} else {
		payload.Op = "thread_create_standalone"
	}
	if recipients != nil {
		payload.Recipients = append([]string(nil), (*recipients)...)
	}
	hash, err := ConversationRequestHash(payload)
	if err != nil {
		t.Fatal(err)
	}
	return CreateThreadInput{
		SourceApp: testSourceApp, SenderPrincipal: "user:" + actor, SenderAuthSub: actor,
		IdempotencyKey: key, RequestHash: hash, RootMessageID: root, Label: label,
		Recipients: recipients, Content: content, Limits: limits,
	}
}

func threadReplyInput(t *testing.T, actor, key, threadID string, replyTo *string, recipients *[]string, content ConversationContent, limits ConversationLimits) ThreadMessageInput {
	t.Helper()
	payload := ConversationHashPayload{
		Op: "thread_reply", ThreadID: threadID, ReplyToMessageID: replyTo,
		Kind: content.Kind, Subject: content.Subject, Body: content.Body,
		Data: content.Data, ActionURL: ptrStringValue(content.ActionURL),
		SourceRef: ptrStringValue(content.SourceRef), ForwardToEmail: content.ForwardToEmail,
	}
	if recipients != nil {
		payload.Recipients = append([]string(nil), (*recipients)...)
	}
	hash, err := ConversationRequestHash(payload)
	if err != nil {
		t.Fatal(err)
	}
	return ThreadMessageInput{
		SourceApp: testSourceApp, SenderPrincipal: "user:" + actor, SenderAuthSub: actor,
		IdempotencyKey: key, RequestHash: hash, ThreadID: threadID,
		ReplyToMessageID: replyTo, Recipients: recipients, Content: content, Limits: limits,
	}
}

func convLimits(now int64) ConversationLimits {
	return ConversationLimits{
		GrantMaxRecipients: 10, RuntimeMaxGroupRecipients: 100, RuntimeMaxSyncRecipients: 100,
		MaxGroupBatchRecipients: 100, Now: now,
	}
}

func processFanoutAll(t *testing.T, s *Store, messageID string, now int64) {
	t.Helper()
	ctx := context.Background()
	job, err := s.ClaimNextFanoutJob(ctx, now, 5)
	if err != nil || job == nil || job.MessageID != messageID {
		t.Fatalf("claim fanout = %+v, %v (want %s)", job, err, messageID)
	}
	for {
		res, err := s.ProcessFanoutBatch(ctx, messageID, *job.ClaimToken, now, 100, false)
		if err != nil {
			t.Fatalf("process batch: %v", err)
		}
		if res.Selected < 100 {
			done, err := s.FinishFanoutIfExhausted(ctx, messageID, *job.ClaimToken, now)
			if err != nil || !done {
				t.Fatalf("finish fanout = %v, %v", done, err)
			}
			return
		}
	}
}

func TestConversationIdempotencyBudgetsAndAdmission(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	group := newTestGroup(t, s, "team", GroupKindRoom, GroupPostPolicyMembers,
		GroupVisibilityMembers, 20, "alice", "bob", "carol")
	limits := convLimits(2000)
	content := conversationContent("Update", "Group update body")
	input := groupMessageInput(t, group.ID, "conversation-key-1", content, nil, limits)

	first, err := s.SendGroupMessage(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	if first.Replay || first.Thread != nil || first.Fanout == nil ||
		first.Fanout.State != FanoutStatePending || first.Fanout.TargetCount != 2 ||
		first.Fanout.MembershipVersion != 2 || first.Message.RecipientLimit != 10 ||
		first.Message.GroupID == nil || *first.Message.GroupID != group.ID ||
		first.Message.SenderAuthSub == nil || *first.Message.SenderAuthSub != "alice" {
		t.Fatalf("first group send = %+v", first)
	}
	if deliveries, err := s.GetDeliveriesForMessage(ctx, first.Message.ID); err != nil || len(deliveries) != 0 {
		t.Fatalf("async send created deliveries immediately: %+v, %v", deliveries, err)
	}
	replay, err := s.SendGroupMessage(ctx, input)
	if err != nil || !replay.Replay || replay.Message.ID != first.Message.ID ||
		replay.Fanout == nil || replay.Fanout.TargetCount != 2 {
		t.Fatalf("replay = %+v, %v", replay, err)
	}
	if messages, _ := countRows(ctx, s, "messages"); messages != 1 {
		t.Fatalf("messages after replay = %d", messages)
	}
	if jobs, _ := countRows(ctx, s, "fanout_jobs"); jobs != 1 {
		t.Fatalf("fanout jobs after replay = %d", jobs)
	}

	changed := content
	changed.Body = "Other body"
	conflictInput := groupMessageInput(t, group.ID, "conversation-key-1", changed, nil, limits)
	if _, err := s.SendGroupMessage(ctx, conflictInput); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("conflict = %v, want ErrIdempotencyConflict", err)
	}
	// Cross-route key reuse conflicts before any resource lookup.
	if _, err := s.CreateThread(ctx, createThreadInput(t, "alice", "conversation-key-1",
		ptrString("missing-root"), nil, nil, content, limits)); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("cross-route conflict = %v, want ErrIdempotencyConflict", err)
	}

	// Idempotent replay works after membership change and group delete.
	if _, err := s.BatchMembers(ctx, MembershipBatchInput{
		SourceApp: testSourceApp, GroupID: group.ID, ActorAuthSub: "alice",
		Scope: GroupManageScopeOwned, Remove: []string{"bob"},
		GrantMaxMembers: 20, RuntimeMaxGroupSize: 100, MaxBatchEntries: 10, Now: 2100,
	}); err != nil {
		t.Fatal(err)
	}
	afterRemoval, err := s.SendGroupMessage(ctx, input)
	if err != nil || !afterRemoval.Replay || afterRemoval.Message.ID != first.Message.ID ||
		afterRemoval.Fanout == nil || afterRemoval.Fanout.MembershipVersion != 2 {
		t.Fatalf("replay after removal = %+v, %v", afterRemoval, err)
	}
	if _, err := s.DeleteGroup(ctx, DeleteGroupInput{
		SourceApp: testSourceApp, GroupID: group.ID, ActorAuthSub: "alice",
		Scope: GroupManageScopeOwned, Now: 2200,
	}); err != nil {
		t.Fatal(err)
	}
	afterDelete, err := s.SendGroupMessage(ctx, input)
	if err != nil || !afterDelete.Replay || afterDelete.Message.ID != first.Message.ID {
		t.Fatalf("replay after delete = %+v, %v", afterDelete, err)
	}
	newContent := conversationContent("Another", "New group update")
	if _, err := s.SendGroupMessage(ctx, groupMessageInput(t, group.ID, "conversation-key-2",
		newContent, nil, limits)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("new send to deleted group = %v, want ErrNotFound", err)
	}
	if messages, _ := countRows(ctx, s, "messages"); messages != 1 {
		t.Fatalf("failed sends created messages: %d", messages)
	}

	t.Run("no recipients beats budget", func(t *testing.T) {
		local := openTestStore(t)
		only := newTestGroup(t, local, "only", GroupKindRoom, GroupPostPolicyMembers,
			GroupVisibilityMembers, 10, "alice")
		badLimits := convLimits(3000)
		badLimits.GrantMaxRecipients = 0
		if _, err := local.SendGroupMessage(ctx, groupMessageInput(t, only.ID,
			"empty-group-key", content, nil, badLimits)); !errors.Is(err, ErrNoRecipients) {
			t.Fatalf("empty group send = %v, want ErrNoRecipients", err)
		}
	})

	t.Run("grant then runtime precedence", func(t *testing.T) {
		local := openTestStore(t)
		g := newTestGroup(t, local, "budget", GroupKindRoom, GroupPostPolicyMembers,
			GroupVisibilityMembers, 10, "alice", "bob", "carol")
		grantBound := convLimits(3000)
		grantBound.GrantMaxRecipients = 1
		grantBound.RuntimeMaxGroupRecipients = 1
		if _, err := local.SendGroupMessage(ctx, groupMessageInput(t, g.ID,
			"budget-grant-key", content, nil, grantBound)); !errors.Is(err, ErrCapabilityScope) {
			t.Fatalf("grant bound send = %v, want ErrCapabilityScope", err)
		}
		runtimeBound := convLimits(3000)
		runtimeBound.GrantMaxRecipients = 5
		runtimeBound.RuntimeMaxGroupRecipients = 1
		if _, err := local.SendGroupMessage(ctx, groupMessageInput(t, g.ID,
			"budget-runtime-key", content, nil, runtimeBound)); !errors.Is(err, ErrRecipientLimit) {
			t.Fatalf("runtime bound send = %v, want ErrRecipientLimit", err)
		}
		if messages, _ := countRows(ctx, local, "messages"); messages != 0 {
			t.Fatalf("rejected budget send inserted messages: %d", messages)
		}
		// Effective stored recipient_limit uses min(grant, runtime), not target.
		okLimits := convLimits(3000)
		okLimits.GrantMaxRecipients = 5
		okLimits.RuntimeMaxGroupRecipients = 4
		res, err := local.SendGroupMessage(ctx, groupMessageInput(t, g.ID,
			"budget-effective-key", content, nil, okLimits))
		if err != nil || res.Message.RecipientLimit != 4 {
			t.Fatalf("effective recipient limit = %+v, %v", res, err)
		}
	})

	t.Run("per principal admission", func(t *testing.T) {
		local := openTestStore(t)
		g := newTestGroup(t, local, "admit", GroupKindRoom, GroupPostPolicyMembers,
			GroupVisibilityMembers, 10, "alice", "bob")
		admit := convLimits(3000)
		admit.FanoutMaxPendingJobsPerPrincipal = 1
		if _, err := local.SendGroupMessage(ctx, groupMessageInput(t, g.ID,
			"admit-first-key", content, nil, admit)); err != nil {
			t.Fatal(err)
		}
		if _, err := local.SendGroupMessage(ctx, groupMessageInput(t, g.ID,
			"admit-second-key", content, nil, admit)); !errors.Is(err, ErrFanoutBacklogFull) {
			t.Fatalf("per-principal admission = %v, want ErrFanoutBacklogFull", err)
		}
		if messages, _ := countRows(ctx, local, "messages"); messages != 1 {
			t.Fatalf("admission failure inserted message: %d", messages)
		}
	})

	t.Run("global admission", func(t *testing.T) {
		local := openTestStore(t)
		g := newTestGroup(t, local, "global", GroupKindRoom, GroupPostPolicyMembers,
			GroupVisibilityMembers, 10, "alice", "bob", "carol")
		admit := convLimits(3000)
		admit.FanoutMaxPendingDeliveries = 1
		if _, err := local.SendGroupMessage(ctx, groupMessageInput(t, g.ID,
			"global-admit-key", content, nil, admit)); !errors.Is(err, ErrFanoutBacklogFull) {
			t.Fatalf("global admission = %v, want ErrFanoutBacklogFull", err)
		}
	})

	t.Run("group thread explicit subset sync cap", func(t *testing.T) {
		local := openTestStore(t)
		g := newTestGroup(t, local, "sync", GroupKindRoom, GroupPostPolicyMembers,
			GroupVisibilityMembers, 10, "alice", "bob", "carol", "dave")
		rootInput := groupMessageInput(t, g.ID, "sync-root-key", content, nil, convLimits(3000))
		rootRes, err := local.SendGroupMessage(ctx, rootInput)
		if err != nil {
			t.Fatal(err)
		}
		if rootRes.Message.GroupID == nil || *rootRes.Message.GroupID != g.ID {
			t.Fatal("root not group-bound")
		}
		processFanoutAll(t, local, rootRes.Message.ID, 3001)
		recipients := []string{"carol", "dave"}
		grantFirst := convLimits(3100)
		grantFirst.GrantMaxRecipients = 1
		grantFirst.RuntimeMaxSyncRecipients = 1
		if _, err := local.CreateThread(ctx, createThreadInput(t, "bob", "sync-grant-key",
			&rootRes.Message.ID, nil, &recipients, content, grantFirst)); !errors.Is(err, ErrCapabilityScope) {
			t.Fatalf("explicit subset grant check = %v, want ErrCapabilityScope", err)
		}
		syncBound := convLimits(3100)
		syncBound.GrantMaxRecipients = 10
		syncBound.RuntimeMaxSyncRecipients = 1
		if _, err := local.CreateThread(ctx, createThreadInput(t, "bob", "sync-cap-key",
			&rootRes.Message.ID, nil, &recipients, content, syncBound)); !errors.Is(err, ErrRecipientLimit) {
			t.Fatalf("explicit subset sync cap = %v, want ErrRecipientLimit", err)
		}
		root, _ := local.GetMessage(ctx, rootRes.Message.ID)
		if root.ThreadID != nil {
			t.Fatalf("failed thread create attached root: %+v", root)
		}
	})

	t.Run("standalone participant and budget bounds", func(t *testing.T) {
		local := openTestStore(t)
		ten := []string{"u1", "u2", "u3", "u4", "u5", "u6", "u7", "u8", "u9"}
		limits := convLimits(3000)
		limits.GrantMaxRecipients = 10
		limits.RuntimeMaxSyncRecipients = 10
		limits.MaxGroupBatchRecipients = 10
		res, err := local.CreateThread(ctx, createThreadInput(t, "alice", "standalone-9-key",
			nil, nil, &ten, content, limits))
		if err != nil || res.Replay || res.Fanout != nil || res.Thread == nil ||
			res.Message.ThreadID == nil || *res.Message.ThreadID != res.Thread.ID ||
			res.Message.ReplyToMessageID != nil || res.Thread.RootMessageID == nil ||
			*res.Thread.RootMessageID != res.Message.ID {
			t.Fatalf("standalone 9 recipients = %+v, %v", res, err)
		}
		deliveries, err := local.GetDeliveriesForMessage(ctx, res.Message.ID)
		if err != nil || len(deliveries) != 9 {
			t.Fatalf("standalone deliveries = %d, %v", len(deliveries), err)
		}
		participants, err := loadThreadParticipants(ctx, local.db, res.Thread.ID)
		if err != nil || len(participants) != 10 || participants[0] != "alice" || participants[9] != "u9" {
			t.Fatalf("participants = %v, %v", participants, err)
		}
		eleven := append(append([]string(nil), ten...), "u10")
		threadCount, _ := countRows(ctx, local, "threads")
		if _, err := local.CreateThread(ctx, createThreadInput(t, "alice", "standalone-10-key",
			nil, nil, &eleven, content, limits)); !errors.Is(err, ErrThreadParticipantLimit) {
			t.Fatalf("11 participants = %v, want ErrThreadParticipantLimit", err)
		}
		if after, _ := countRows(ctx, local, "threads"); after != threadCount {
			t.Fatalf("failed standalone create inserted thread: %d -> %d", threadCount, after)
		}
		// Zero target from root self-send seed: no_recipients.
		selfSend, err := local.SendMessage(ctx, baseSendInput(t, 3000, "alice"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := local.CreateThread(ctx, createThreadInput(t, "alice", "root-zero-key",
			&selfSend.Message.ID, nil, nil, content, limits)); !errors.Is(err, ErrNoRecipients) {
			t.Fatalf("root zero target = %v, want ErrNoRecipients", err)
		}
	})
}

func countRows(ctx context.Context, s *Store, table string) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&count)
	return count, err
}

func TestGroupThreadsCreateReplyAccessAndPolicy(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	group := newTestGroup(t, s, "room", GroupKindRoom, GroupPostPolicyMembers,
		GroupVisibilityMembers, 20, "alice", "bob", "carol", "dave")
	limits := convLimits(4000)
	content := conversationContent("Root topic", "Root body")
	rootRes, err := s.SendGroupMessage(ctx, groupMessageInput(t, group.ID, "group-root-key", content, nil, limits))
	if err != nil {
		t.Fatal(err)
	}
	processFanoutAll(t, s, rootRes.Message.ID, 4001)
	createLimits := limits
	createLimits.Now = 4002
	bobJoin := createThreadInput(t, "bob", "thread-from-root-key", &rootRes.Message.ID, ptrString("general"), nil, content, createLimits)
	threadRes, err := s.CreateThread(ctx, bobJoin)
	if err != nil {
		t.Fatal(err)
	}
	if threadRes.Replay || threadRes.Fanout == nil || threadRes.Fanout.TargetCount != 3 ||
		threadRes.Fanout.MembershipVersion != 2 || threadRes.Thread == nil ||
		threadRes.Thread.GroupID == nil || *threadRes.Thread.GroupID != group.ID ||
		threadRes.Thread.RootMessageID == nil || *threadRes.Thread.RootMessageID != rootRes.Message.ID ||
		threadRes.Message.ReplyToMessageID == nil || *threadRes.Message.ReplyToMessageID != rootRes.Message.ID ||
		threadRes.Message.ThreadID == nil || *threadRes.Message.ThreadID != threadRes.Thread.ID {
		t.Fatalf("group thread create = %+v", threadRes)
	}
	replay, err := s.CreateThread(ctx, bobJoin)
	if err != nil || !replay.Replay || replay.Message.ID != threadRes.Message.ID ||
		replay.Thread == nil || replay.Thread.ID != threadRes.Thread.ID {
		t.Fatalf("thread replay = %+v, %v", replay, err)
	}
	otherCreate := createThreadInput(t, "bob", "thread-from-root-other-key", &rootRes.Message.ID, nil, nil, content, createLimits)
	if _, err := s.CreateThread(ctx, otherCreate); !errors.Is(err, ErrThreadExists) {
		t.Fatalf("second thread on root = %v, want ErrThreadExists", err)
	}
	root, _ := s.GetMessage(ctx, rootRes.Message.ID)
	if root.ThreadID == nil || *root.ThreadID != threadRes.Thread.ID {
		t.Fatalf("root thread_id not attached: %+v", root)
	}
	// Bob sees root (delivery) and his own reply; Alice sees root and not yet
	// the reply until fanout completes.
	bobRows, _, err := s.ListThreadMessages(ctx, testSourceApp, threadRes.Thread.ID, "bob", GroupScopeMember, 50, nil)
	if err != nil || len(bobRows) != 2 || bobRows[0].Message.ID != rootRes.Message.ID ||
		bobRows[1].Message.ID != threadRes.Message.ID || bobRows[0].Delivery == nil || bobRows[1].Delivery != nil {
		t.Fatalf("bob thread messages = %+v, %v", bobRows, err)
	}
	aliceRows, _, err := s.ListThreadMessages(ctx, testSourceApp, threadRes.Thread.ID, "alice", GroupScopeMember, 50, nil)
	if err != nil || len(aliceRows) != 1 || aliceRows[0].Message.ID != rootRes.Message.ID {
		t.Fatalf("alice thread messages before fanout = %+v, %v", aliceRows, err)
	}
	processFanoutAll(t, s, threadRes.Message.ID, 4003)
	replyLimits := limits
	replyLimits.Now = 4004
	aliceRows, _, err = s.ListThreadMessages(ctx, testSourceApp, threadRes.Thread.ID, "alice", GroupScopeMember, 50, nil)
	if err != nil || len(aliceRows) != 2 {
		t.Fatalf("alice thread messages after fanout = %+v, %v", aliceRows, err)
	}

	// Explicit group-thread subset: only Carol receives the reply.
	carolOnly := []string{"carol"}
	subset, err := s.SendThreadMessage(ctx, threadReplyInput(t, "bob", "thread-subset-key",
		threadRes.Thread.ID, &rootRes.Message.ID, &carolOnly, content, replyLimits))
	if err != nil || subset.Fanout != nil || subset.Message.RecipientLimit != 10 {
		t.Fatalf("thread subset = %+v, %v", subset, err)
	}
	deliveries, _ := s.GetDeliveriesForMessage(ctx, subset.Message.ID)
	if len(deliveries) != 1 || deliveries[0].RecipientAuthSub != "carol" {
		t.Fatalf("subset deliveries = %+v", deliveries)
	}
	if job, err := s.GetFanoutJob(ctx, subset.Message.ID); err != nil || job != nil {
		t.Fatalf("sync subset fanout job = %+v, %v", job, err)
	}
	for actor, want := range map[string]bool{"alice": false, "bob": true, "carol": true, "dave": false} {
		rows, _, err := s.ListThreadMessages(ctx, testSourceApp, threadRes.Thread.ID, actor, GroupScopeMember, 50, nil)
		if err != nil {
			t.Fatalf("list %s: %v", actor, err)
		}
		found := false
		for _, row := range rows {
			if row.Message.ID == subset.Message.ID {
				found = true
			}
		}
		if found != want {
			t.Fatalf("actor %s sees subset reply = %v, want %v", actor, found, want)
		}
	}
	// Hidden/cross-thread reply target is uniform invalid_request.
	direct, err := s.SendMessage(ctx, baseSendInput(t, 4003, "carol"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SendThreadMessage(ctx, threadReplyInput(t, "bob", "hidden-reply-key",
		threadRes.Thread.ID, &direct.Message.ID, &carolOnly, content, limits)); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("hidden reply target = %v, want ErrInvalidRequest", err)
	}
	if _, err := s.SendThreadMessage(ctx, threadReplyInput(t, "bob", "missing-reply-target-key",
		threadRes.Thread.ID, ptrString("missing-message"), &carolOnly, content, limits)); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("missing reply target = %v, want ErrInvalidRequest", err)
	}
	// Non-member explicit recipient -> recipient_not_member; sender -> invalid.
	erin := []string{"erin"}
	if _, err := s.SendThreadMessage(ctx, threadReplyInput(t, "bob", "nonmember-key",
		threadRes.Thread.ID, nil, &erin, content, limits)); !errors.Is(err, ErrRecipientNotMember) {
		t.Fatalf("non-member recipient = %v, want ErrRecipientNotMember", err)
	}
	self := []string{"bob"}
	if _, err := s.SendThreadMessage(ctx, threadReplyInput(t, "bob", "self-recipient-key",
		threadRes.Thread.ID, nil, &self, content, limits)); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("self recipient = %v, want ErrInvalidRequest", err)
	}

	// Post owners policy: active member 403, outsider 404.
	if _, err := s.PatchGroup(ctx, PatchGroupInput{
		SourceApp: testSourceApp, GroupID: group.ID, ActorAuthSub: "alice",
		Scope: GroupManageScopeOwned, PostPolicy: ptrString(GroupPostPolicyOwners),
		GrantMaxMembers: 20, RuntimeMaxGroupSize: 100, Now: 4100,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SendThreadMessage(ctx, threadReplyInput(t, "bob", "policy-reply-key",
		threadRes.Thread.ID, nil, nil, content, limits)); !errors.Is(err, ErrGroupPostForbidden) {
		t.Fatalf("member reply under owners policy = %v, want ErrGroupPostForbidden", err)
	}
	if _, err := s.SendGroupMessage(ctx, groupMessageInputForActor(t, "bob", group.ID,
		"policy-group-key", content, limits)); !errors.Is(err, ErrGroupPostForbidden) {
		t.Fatalf("member group send under owners policy = %v, want ErrGroupPostForbidden", err)
	}
	if _, err := s.SendGroupMessage(ctx, groupMessageInputForActor(t, "erin", group.ID,
		"outsider-group-key", content, limits)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("outsider group send = %v, want ErrNotFound", err)
	}
	if _, err := s.PatchGroup(ctx, PatchGroupInput{
		SourceApp: testSourceApp, GroupID: group.ID, ActorAuthSub: "alice",
		Scope: GroupManageScopeOwned, PostPolicy: ptrString(GroupPostPolicyMembers),
		GrantMaxMembers: 20, RuntimeMaxGroupSize: 100, Now: 4101,
	}); err != nil {
		t.Fatal(err)
	}
	// Async group-thread reply remains allowed after group soft delete and
	// its snapshot continues fan-out.
	pendingReply, err := s.SendThreadMessage(ctx, threadReplyInput(t, "bob", "pending-delete-key",
		threadRes.Thread.ID, nil, nil, content, limits))
	if err != nil || pendingReply.Fanout == nil || pendingReply.Fanout.TargetCount != 3 {
		t.Fatalf("pending reply before delete = %+v, %v", pendingReply, err)
	}
	if _, err := s.DeleteGroup(ctx, DeleteGroupInput{
		SourceApp: testSourceApp, GroupID: group.ID, ActorAuthSub: "alice",
		Scope: GroupManageScopeOwned, Now: 4200,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SendThreadMessage(ctx, threadReplyInput(t, "bob", "deleted-group-reply-key",
		threadRes.Thread.ID, nil, nil, content, limits)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("reply after group delete = %v, want ErrNotFound", err)
	}
	processFanoutAll(t, s, pendingReply.Message.ID, 4201)
	if job, err := s.GetFanoutJob(ctx, pendingReply.Message.ID); err != nil || job == nil || job.State != FanoutStateComplete {
		t.Fatalf("deleted-group pending fanout = %+v, %v", job, err)
	}
	rows, _, err := s.ListThreadMessages(ctx, testSourceApp, threadRes.Thread.ID, "alice", GroupScopeMember, 50, nil)
	if err != nil {
		t.Fatalf("read thread after group delete: %v", err)
	}
	found := false
	for _, row := range rows {
		if row.Message.ID == pendingReply.Message.ID {
			found = true
		}
	}
	if !found {
		t.Fatal("deleted-group fanout reply not visible to recipient")
	}
	// Group-bound participant directory returns invalid_request for members;
	// outsiders are hidden as not_found under member scope, while all scope
	// returns invalid_request.
	if _, _, err := s.ListThreadParticipants(ctx, testSourceApp, threadRes.Thread.ID, "bob", GroupScopeMember, 50, nil); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("group thread participants member = %v", err)
	}
	if _, _, err := s.ListThreadParticipants(ctx, testSourceApp, threadRes.Thread.ID, "erin", GroupScopeMember, 50, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("group thread participants outsider = %v", err)
	}
	if _, _, err := s.ListThreadParticipants(ctx, testSourceApp, threadRes.Thread.ID, "erin", GroupScopeAll, 50, nil); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("group thread participants all = %v", err)
	}

	// Group-bound thread explicit subset creation from root.
	group2 := newTestGroup(t, s, "room2", GroupKindRoom, GroupPostPolicyMembers,
		GroupVisibilityMembers, 20, "alice", "bob", "carol")
	root2Res, err := s.SendGroupMessage(ctx, groupMessageInput(t, group2.ID, "group-root-2",
		content, nil, limits))
	if err != nil {
		t.Fatal(err)
	}
	processFanoutAll(t, s, root2Res.Message.ID, 4300)
	carolSubset := []string{"carol"}
	syncThread, err := s.CreateThread(ctx, createThreadInput(t, "bob", "group-thread-sync-key",
		&root2Res.Message.ID, nil, &carolSubset, content, limits))
	if err != nil || syncThread.Fanout != nil || syncThread.Message.ReplyToMessageID == nil ||
		*syncThread.Message.ReplyToMessageID != root2Res.Message.ID {
		t.Fatalf("sync group thread = %+v, %v", syncThread, err)
	}
	deliveries, _ = s.GetDeliveriesForMessage(ctx, syncThread.Message.ID)
	if len(deliveries) != 1 || deliveries[0].RecipientAuthSub != "carol" {
		t.Fatalf("sync group thread deliveries = %+v", deliveries)
	}
}

func groupMessageInputForActor(t *testing.T, actor, groupID, key string, content ConversationContent, limits ConversationLimits) GroupMessageInput {
	t.Helper()
	input := groupMessageInput(t, groupID, key, content, nil, limits)
	input.SenderAuthSub = actor
	input.SenderPrincipal = "user:" + actor
	return input
}

func TestStandaloneThreadsRootAttachAndParticipants(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	limits := convLimits(5000)
	content := conversationContent("Topic", "Message body")
	bobList := []string{"bob"}
	created, err := s.CreateThread(ctx, createThreadInput(t, "alice", "standalone-key-1",
		nil, nil, &bobList, content, limits))
	if err != nil {
		t.Fatal(err)
	}
	if created.Thread == nil || created.Thread.GroupID != nil || created.Fanout != nil ||
		created.Message.ThreadID == nil || *created.Message.ThreadID != created.Thread.ID ||
		created.Message.ReplyToMessageID != nil || created.Thread.RootMessageID == nil ||
		*created.Thread.RootMessageID != created.Message.ID {
		t.Fatalf("standalone create = %+v", created)
	}
	participants, err := loadThreadParticipants(ctx, s.db, created.Thread.ID)
	if err != nil || len(participants) != 2 || participants[0] != "alice" || participants[1] != "bob" {
		t.Fatalf("initial participants = %v, %v", participants, err)
	}
	replay, err := s.CreateThread(ctx, createThreadInput(t, "alice", "standalone-key-1",
		nil, nil, &bobList, content, limits))
	if err != nil || !replay.Replay || replay.Thread == nil || replay.Thread.ID != created.Thread.ID {
		t.Fatalf("standalone replay = %+v, %v", replay, err)
	}

	// Bob replies to all participants (omitted recipients -> Alice).
	bobReply, err := s.SendThreadMessage(ctx, threadReplyInput(t, "bob", "standalone-bob-reply",
		created.Thread.ID, &created.Message.ID, nil, content, limits))
	if err != nil || bobReply.Fanout != nil || bobReply.Message.ReplyToMessageID == nil {
		t.Fatalf("bob reply = %+v, %v", bobReply, err)
	}
	deliveries, _ := s.GetDeliveriesForMessage(ctx, bobReply.Message.ID)
	if len(deliveries) != 1 || deliveries[0].RecipientAuthSub != "alice" {
		t.Fatalf("bob reply deliveries = %+v", deliveries)
	}
	// Alice replies only to Carol: exact audience, Carol joins participants.
	carol := []string{"carol"}
	aliceReply, err := s.SendThreadMessage(ctx, threadReplyInput(t, "alice", "standalone-alice-carol",
		created.Thread.ID, &bobReply.Message.ID, &carol, content, limits))
	if err != nil || aliceReply.Fanout != nil {
		t.Fatalf("alice subset reply = %+v, %v", aliceReply, err)
	}
	deliveries, _ = s.GetDeliveriesForMessage(ctx, aliceReply.Message.ID)
	if len(deliveries) != 1 || deliveries[0].RecipientAuthSub != "carol" {
		t.Fatalf("alice subset deliveries = %+v", deliveries)
	}
	participants, _ = loadThreadParticipants(ctx, s.db, created.Thread.ID)
	if len(participants) != 3 || participants[2] != "carol" {
		t.Fatalf("grown participants = %v", participants)
	}
	// Carol sees only the reply delivered to her; Bob sees root + his reply
	// but not Alice's subset reply.
	carolRows, _, err := s.ListThreadMessages(ctx, testSourceApp, created.Thread.ID, "carol", GroupScopeMember, 50, nil)
	if err != nil || len(carolRows) != 1 || carolRows[0].Message.ID != aliceReply.Message.ID {
		t.Fatalf("carol messages = %+v, %v", carolRows, err)
	}
	bobRows, _, err := s.ListThreadMessages(ctx, testSourceApp, created.Thread.ID, "bob", GroupScopeMember, 50, nil)
	if err != nil || len(bobRows) != 2 {
		t.Fatalf("bob messages = %+v, %v", bobRows, err)
	}
	for _, row := range bobRows {
		if row.Message.ID == aliceReply.Message.ID {
			t.Fatal("bob saw subset reply without delivery")
		}
	}
	if _, _, err := s.ListThreadMessages(ctx, testSourceApp, created.Thread.ID, "erin", GroupScopeMember, 50, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("outsider thread messages = %v, want ErrNotFound", err)
	}
	if thread, err := s.GetThread(ctx, testSourceApp, created.Thread.ID, "erin", GroupScopeAll); err != nil || thread == nil {
		t.Fatalf("all-scope thread metadata = %+v, %v", thread, err)
	} else if _, _, err := s.ListThreadMessages(ctx, testSourceApp, created.Thread.ID, "erin", GroupScopeAll, 50, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("all-scope thread messages outsider = %v, want ErrNotFound", err)
	}
	allParticipants, next, err := s.ListThreadParticipants(ctx, testSourceApp, created.Thread.ID, "erin", GroupScopeAll, 2, nil)
	if err != nil || next == nil || len(allParticipants) != 2 || allParticipants[0].AuthSub != "alice" || allParticipants[1].AuthSub != "bob" {
		t.Fatalf("participants page 1 = %+v next=%v %v", allParticipants, next, err)
	}
	page2, next2, err := s.ListThreadParticipants(ctx, testSourceApp, created.Thread.ID, "erin", GroupScopeAll, 2, next)
	if err != nil || next2 != nil || len(page2) != 1 || page2[0].AuthSub != "carol" {
		t.Fatalf("participants page 2 = %+v next=%v %v", page2, next2, err)
	}
	if _, _, err := s.ListThreadParticipants(ctx, testSourceApp, created.Thread.ID, "erin", GroupScopeMember, 50, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("outsider participants member = %v, want ErrNotFound", err)
	}
	// Participant growth bound: effective min(batch, sync)=2, existing 3.
	tight := limits
	tight.MaxGroupBatchRecipients = 2
	tight.RuntimeMaxSyncRecipients = 2
	dave := []string{"dave"}
	if _, err := s.SendThreadMessage(ctx, threadReplyInput(t, "alice", "standalone-tight-key",
		created.Thread.ID, nil, &dave, content, tight)); !errors.Is(err, ErrThreadParticipantLimit) {
		t.Fatalf("participant growth = %v, want ErrThreadParticipantLimit", err)
	}
	participants, _ = loadThreadParticipants(ctx, s.db, created.Thread.ID)
	if len(participants) != 3 {
		t.Fatalf("failed participant growth changed participants: %v", participants)
	}
	// Sync recipient cap on omitted-recipient reply after lowering sync cap.
	aliceReplyToBob, err := s.SendThreadMessage(ctx, threadReplyInput(t, "alice", "standalone-second-reply",
		created.Thread.ID, nil, nil, content, limits))
	if err != nil {
		t.Fatal(err)
	}
	_ = aliceReplyToBob
	smallSync := limits
	smallSync.RuntimeMaxSyncRecipients = 1
	smallSync.MaxGroupBatchRecipients = 1
	if _, err := s.SendThreadMessage(ctx, threadReplyInput(t, "alice", "standalone-sync-cap-key",
		created.Thread.ID, nil, nil, content, smallSync)); !errors.Is(err, ErrRecipientLimit) {
		t.Fatalf("standalone omitted reply sync cap = %v, want ErrRecipientLimit", err)
	}

	// Attach standalone thread to an existing direct root message.
	direct, err := s.SendMessage(ctx, baseSendInput(t, 5100, "bob", "carol"))
	if err != nil {
		t.Fatal(err)
	}
	attach, err := s.CreateThread(ctx, createThreadInput(t, "bob", "attach-root-key",
		&direct.Message.ID, nil, nil, content, limits))
	if err != nil {
		t.Fatal(err)
	}
	if attach.Thread == nil || attach.Thread.RootMessageID == nil ||
		*attach.Thread.RootMessageID != direct.Message.ID ||
		attach.Message.ReplyToMessageID == nil || *attach.Message.ReplyToMessageID != direct.Message.ID ||
		attach.Fanout != nil {
		t.Fatalf("attach root = %+v", attach)
	}
	attachDeliveries, _ := s.GetDeliveriesForMessage(ctx, attach.Message.ID)
	attachRecipients := map[string]bool{}
	for _, delivery := range attachDeliveries {
		attachRecipients[delivery.RecipientAuthSub] = true
	}
	if len(attachDeliveries) != 2 || !attachRecipients["alice"] || !attachRecipients["carol"] {
		t.Fatalf("attach deliveries = %+v", attachDeliveries)
	}
	root, _ := s.GetMessage(ctx, direct.Message.ID)
	if root.ThreadID == nil || *root.ThreadID != attach.Thread.ID {
		t.Fatalf("direct root not attached: %+v", root)
	}
	if _, err := s.CreateThread(ctx, createThreadInput(t, "bob", "attach-root-second",
		&direct.Message.ID, nil, nil, content, limits)); !errors.Is(err, ErrThreadExists) {
		t.Fatalf("attach already threaded root = %v, want ErrThreadExists", err)
	}
	// Root hidden from actor -> not_found.
	if _, err := s.CreateThread(ctx, createThreadInput(t, "erin", "attach-hidden-root",
		&direct.Message.ID, nil, nil, content, limits)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("hidden root create = %v, want ErrNotFound", err)
	}
	// Explicit recipients create exact audience and add new participant.
	direct2Input := baseSendInput(t, 5200, "bob", "carol")
	direct2Input.IdempotencyKey = "direct-root-2-key"
	direct2, err := s.SendMessage(ctx, direct2Input)
	if err != nil {
		t.Fatal(err)
	}
	daveOnly := []string{"dave"}
	attachedSubset, err := s.CreateThread(ctx, createThreadInput(t, "bob", "attach-subset-key",
		&direct2.Message.ID, nil, &daveOnly, content, limits))
	if err != nil {
		t.Fatal(err)
	}
	deliveries, _ = s.GetDeliveriesForMessage(ctx, attachedSubset.Message.ID)
	if len(deliveries) != 1 || deliveries[0].RecipientAuthSub != "dave" {
		t.Fatalf("attached subset deliveries = %+v", deliveries)
	}
	participants, _ = loadThreadParticipants(ctx, s.db, attachedSubset.Thread.ID)
	if len(participants) != 4 {
		t.Fatalf("attached subset participants = %v", participants)
	}

	// Service sender root contributes no sender participant; omitted
	// recipients resolve to zero deliverable recipients.
	serviceHash, _ := RequestHash(CanonicalSendPayload{
		Recipients: []string{"bob"}, Kind: "demo_note", Subject: "Service root", Body: "Root",
	})
	serviceRoot, err := s.SendMessage(ctx, SendInput{
		SourceApp: testSourceApp, SenderPrincipal: "service:app-client", SenderKind: SenderKindService,
		Kind: "demo_note", Subject: "Service root", Body: "Root", RequestHash: serviceHash,
		IdempotencyKey: "service-root-key", Recipients: []string{"bob"}, Now: 5300,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateThread(ctx, createThreadInput(t, "bob", "service-root-empty-key",
		&serviceRoot.Message.ID, nil, nil, content, limits)); !errors.Is(err, ErrNoRecipients) {
		t.Fatalf("service root omitted recipients = %v, want ErrNoRecipients", err)
	}
	aliceOnly := []string{"alice"}
	serviceThread, err := s.CreateThread(ctx, createThreadInput(t, "bob", "service-root-explicit-key",
		&serviceRoot.Message.ID, nil, &aliceOnly, content, limits))
	if err != nil || serviceThread.Thread == nil {
		t.Fatalf("service root explicit = %+v, %v", serviceThread, err)
	}
	participants, _ = loadThreadParticipants(ctx, s.db, serviceThread.Thread.ID)
	if len(participants) != 2 || participants[0] != "alice" || participants[1] != "bob" {
		t.Fatalf("service root participants = %v", participants)
	}
	// Cross-source-app IDs behave as missing.
	if _, err := s.GetThread(ctx, "other-app", created.Thread.ID, "alice", GroupScopeMember); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-app get thread = %v, want ErrNotFound", err)
	}
	if _, _, err := s.ListThreadMessages(ctx, "other-app", created.Thread.ID, "alice", GroupScopeMember, 50, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-app thread messages = %v, want ErrNotFound", err)
	}
}
