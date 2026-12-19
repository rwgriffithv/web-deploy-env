package store

import (
	"context"
	"errors"
	"testing"
)

func newFanoutMessage(t *testing.T, s *Store, groupID, key string, now int64) *ConversationResult {
	t.Helper()
	res, err := s.SendGroupMessage(context.Background(),
		groupMessageInput(t, groupID, key, conversationContent("Fanout", "Fanout body"), nil, convLimits(now)))
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestFanoutLeaseCASRetryReclaimAndAdminRetry(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	group := newTestGroup(t, s, "fanout", GroupKindRoom, GroupPostPolicyMembers,
		GroupVisibilityMembers, 20, "alice", "bob", "carol")
	sent := newFanoutMessage(t, s, group.ID, "fanout-lease-key", 6000)
	job, err := s.ClaimNextFanoutJob(ctx, 6000, 3)
	if err != nil || job == nil || job.MessageID != sent.Message.ID || job.State != FanoutStateSending ||
		job.Attempts != 1 || job.ClaimToken == nil || job.LeasedUntil == nil || *job.LeasedUntil != 6120 {
		t.Fatalf("claim = %+v, %v", job, err)
	}
	firstToken := *job.ClaimToken
	if again, err := s.ClaimNextFanoutJob(ctx, 6000, 3); err != nil || again != nil {
		t.Fatalf("second claim = %+v, %v", again, err)
	}
	if _, err := s.ProcessFanoutBatch(ctx, sent.Message.ID, "wrong-token", 6001, 1, false); !errors.Is(err, ErrClaimLost) {
		t.Fatalf("wrong token process = %v", err)
	}
	if _, err := s.FinishFanoutIfExhausted(ctx, sent.Message.ID, "wrong-token", 6001); !errors.Is(err, ErrClaimLost) {
		t.Fatalf("wrong token finish = %v", err)
	}
	if _, err := s.RetryOrFailFanoutJob(ctx, sent.Message.ID, "wrong-token", "db_error", 1, 3, 6010, 6001); !errors.Is(err, ErrClaimLost) {
		t.Fatalf("wrong token retry = %v", err)
	}
	if err := s.ReleaseFanoutJob(ctx, sent.Message.ID, "wrong-token", 6010, 6001); !errors.Is(err, ErrClaimLost) {
		t.Fatalf("wrong token release = %v", err)
	}
	if n, err := s.ReclaimExpiredFanoutJobs(ctx, 6119, 3); err != nil || n != 0 {
		t.Fatalf("early reclaim = %d, %v", n, err)
	}
	stillSending, _ := s.GetFanoutJob(ctx, sent.Message.ID)
	if stillSending.State != FanoutStateSending || stillSending.ClaimToken == nil || stillSending.LeasedUntil == nil {
		t.Fatalf("early reclaim changed state: %+v", stillSending)
	}
	if n, err := s.ReclaimExpiredFanoutJobs(ctx, 6120, 3); err != nil || n != 1 {
		t.Fatalf("reclaim = %d, %v", n, err)
	}
	pending, _ := s.GetFanoutJob(ctx, sent.Message.ID)
	if pending.State != FanoutStatePending || pending.Attempts != 1 || pending.NextAttemptAt == nil || *pending.NextAttemptAt != 6120 {
		t.Fatalf("reclaimed job = %+v", pending)
	}
	if _, err := s.ProcessFanoutBatch(ctx, sent.Message.ID, firstToken, 6120, 1, false); !errors.Is(err, ErrClaimLost) {
		t.Fatalf("stale token process = %v", err)
	}
	claimed2, err := s.ClaimNextFanoutJob(ctx, 6120, 3)
	if err != nil || claimed2 == nil || claimed2.Attempts != 2 {
		t.Fatalf("second claim = %+v, %v", claimed2, err)
	}
	token2 := *claimed2.ClaimToken
	res, err := s.ProcessFanoutBatch(ctx, sent.Message.ID, token2, 6121, 1, false)
	if err != nil || res.Selected != 1 || res.Inserted != 1 || res.Delivered != 1 || res.Target != 2 {
		t.Fatalf("first batch = %+v, %v", res, err)
	}
	afterBatch, _ := s.GetFanoutJob(ctx, sent.Message.ID)
	if afterBatch.CursorAuthSub == nil || *afterBatch.CursorAuthSub != "bob" || afterBatch.DeliveredCount != 1 {
		t.Fatalf("job after first batch = %+v", afterBatch)
	}
	deliveries, _ := s.GetDeliveriesForMessage(ctx, sent.Message.ID)
	if len(deliveries) != 1 || deliveries[0].RecipientAuthSub != "bob" {
		t.Fatalf("deliveries after first batch = %+v", deliveries)
	}
	// Release returns to pending without consuming attempts.
	if err := s.ReleaseFanoutJob(ctx, sent.Message.ID, token2, 6200, 6122); err != nil {
		t.Fatal(err)
	}
	released, _ := s.GetFanoutJob(ctx, sent.Message.ID)
	if released.State != FanoutStatePending || released.Attempts != 1 || released.ClaimToken != nil {
		t.Fatalf("released job = %+v", released)
	}
	claimed3, err := s.ClaimNextFanoutJob(ctx, 6200, 3)
	if err != nil || claimed3 == nil || claimed3.Attempts != 2 {
		t.Fatalf("third claim = %+v, %v", claimed3, err)
	}
	token3 := *claimed3.ClaimToken
	state, err := s.RetryOrFailFanoutJob(ctx, sent.Message.ID, token3, "db_error", claimed3.Attempts, 3, 6300, 6200)
	if err != nil || state != FanoutStatePending {
		t.Fatalf("transient retry state = %q, %v", state, err)
	}
	if early, _ := s.ClaimNextFanoutJob(ctx, 6299, 3); early != nil {
		t.Fatalf("early claim = %+v", early)
	}
	claimed4, err := s.ClaimNextFanoutJob(ctx, 6300, 3)
	if err != nil || claimed4 == nil || claimed4.Attempts != 3 || claimed4.LastError == nil || *claimed4.LastError != "db_error" {
		t.Fatalf("fourth claim = %+v, %v", claimed4, err)
	}
	state, err = s.RetryOrFailFanoutJob(ctx, sent.Message.ID, *claimed4.ClaimToken, "db_error", claimed4.Attempts, 3, 0, 6301)
	if err != nil || state != FanoutStateFailed {
		t.Fatalf("exhausted state = %q, %v", state, err)
	}
	failed, _ := s.GetFanoutJob(ctx, sent.Message.ID)
	if failed.FailedAt == nil || *failed.FailedAt != 6301 || failed.LastError == nil || failed.NextAttemptAt != nil {
		t.Fatalf("failed job = %+v", failed)
	}
	if next, _ := s.ClaimNextFanoutJob(ctx, 9999, 3); next != nil {
		t.Fatalf("failed job claimed: %+v", next)
	}
	// Admin retry inside retention resets attempts/error and preserves cursor.
	retried, err := s.RetryFailedFanoutJob(ctx, sent.Message.ID, 1, 6301+86400)
	if err != nil || retried.State != FanoutStatePending || retried.Attempts != 0 ||
		retried.LastError != nil || retried.FailedAt != nil || retried.CursorAuthSub == nil ||
		*retried.CursorAuthSub != "bob" || retried.DeliveredCount != 1 {
		t.Fatalf("admin retry = %+v, %v", retried, err)
	}
	if _, err := s.RetryFailedFanoutJob(ctx, sent.Message.ID, 1, 6301+86400); !errors.Is(err, ErrFanoutNotRetryable) {
		t.Fatalf("retry pending = %v, want ErrFanoutNotRetryable", err)
	}
	claimed5, err := s.ClaimNextFanoutJob(ctx, 6301+86400, 3)
	if err != nil || claimed5 == nil || claimed5.Attempts != 1 {
		t.Fatalf("post-retry claim = %+v, %v", claimed5, err)
	}
	res, err = s.ProcessFanoutBatch(ctx, sent.Message.ID, *claimed5.ClaimToken, 6301+86401, 10, false)
	if err != nil || res.Selected != 1 || res.Inserted != 1 || res.Delivered != 2 {
		t.Fatalf("final batch = %+v, %v", res, err)
	}
	done, err := s.FinishFanoutIfExhausted(ctx, sent.Message.ID, *claimed5.ClaimToken, 6301+86402)
	if err != nil || !done {
		t.Fatalf("finish = %v, %v", done, err)
	}
	complete, _ := s.GetFanoutJob(ctx, sent.Message.ID)
	if complete.State != FanoutStateComplete || complete.CompletedAt == nil || complete.DeliveredCount != 2 ||
		complete.TargetCount != 2 {
		t.Fatalf("complete job = %+v", complete)
	}
	deliveries, _ = s.GetDeliveriesForMessage(ctx, sent.Message.ID)
	if len(deliveries) != 2 {
		t.Fatalf("final deliveries = %+v", deliveries)
	}

	// Expired lease on the final allowed attempt becomes failed(lease_expired).
	t.Run("exhausted lease reclaim", func(t *testing.T) {
		local := openTestStore(t)
		g := newTestGroup(t, local, "lease", GroupKindRoom, GroupPostPolicyMembers,
			GroupVisibilityMembers, 10, "alice", "bob")
		msg := newFanoutMessage(t, local, g.ID, "lease-exhaust-key", 7000)
		claimed, err := local.ClaimNextFanoutJob(ctx, 7000, 1)
		if err != nil || claimed == nil || claimed.MessageID != msg.Message.ID {
			t.Fatalf("claim = %+v, %v", claimed, err)
		}
		if n, err := local.ReclaimExpiredFanoutJobs(ctx, 7000+120, 1); err != nil || n != 1 {
			t.Fatalf("reclaim = %d, %v", n, err)
		}
		job, _ := local.GetFanoutJob(ctx, msg.Message.ID)
		if job.State != FanoutStateFailed || job.LastError == nil || *job.LastError != "lease_expired" ||
			job.FailedAt == nil || *job.FailedAt != 7120 {
			t.Fatalf("lease failed job = %+v", job)
		}
	})
}

func TestFanoutSnapshotChangesCompletionReconcileAndGC(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	group := newTestGroup(t, s, "snapshot", GroupKindRoom, GroupPostPolicyMembers,
		GroupVisibilityMembers, 20, "alice", "bob", "carol")
	sent := newFanoutMessage(t, s, group.ID, "snapshot-key", 8000)
	// Membership changes after send must not change the V2 snapshot.
	if _, err := s.BatchMembers(ctx, MembershipBatchInput{
		SourceApp: testSourceApp, GroupID: group.ID, ActorAuthSub: "alice",
		Scope: GroupManageScopeOwned, Remove: []string{"bob"},
		GrantMaxMembers: 20, RuntimeMaxGroupSize: 100, MaxBatchEntries: 10, Now: 8001,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BatchMembers(ctx, MembershipBatchInput{
		SourceApp: testSourceApp, GroupID: group.ID, ActorAuthSub: "alice",
		Scope: GroupManageScopeOwned, Add: []string{"dave"},
		GrantMaxMembers: 20, RuntimeMaxGroupSize: 100, MaxBatchEntries: 10, Now: 8002,
	}); err != nil {
		t.Fatal(err)
	}
	claimed, err := s.ClaimNextFanoutJob(ctx, 8003, 5)
	if err != nil || claimed == nil || claimed.MessageID != sent.Message.ID || claimed.MembershipVersion != 2 {
		t.Fatalf("claim = %+v, %v", claimed, err)
	}
	res, err := s.ProcessFanoutBatch(ctx, sent.Message.ID, *claimed.ClaimToken, 8004, 10, false)
	if err != nil || res.Selected != 2 || res.Inserted != 2 || res.Delivered != 2 {
		t.Fatalf("snapshot batch = %+v, %v", res, err)
	}
	deliveries, _ := s.GetDeliveriesForMessage(ctx, sent.Message.ID)
	snapshotRecipients := map[string]bool{}
	for _, delivery := range deliveries {
		snapshotRecipients[delivery.RecipientAuthSub] = true
	}
	if len(deliveries) != 2 || !snapshotRecipients["bob"] || !snapshotRecipients["carol"] {
		t.Fatalf("snapshot deliveries = %+v", deliveries)
	}
	done, err := s.FinishFanoutIfExhausted(ctx, sent.Message.ID, *claimed.ClaimToken, 8005)
	if err != nil || !done {
		t.Fatalf("finish snapshot = %v, %v", done, err)
	}

	// Snapshot mismatch marks the job failed with a sanitized error.
	t.Run("snapshot mismatch", func(t *testing.T) {
		local := openTestStore(t)
		g := newTestGroup(t, local, "mismatch", GroupKindRoom, GroupPostPolicyMembers,
			GroupVisibilityMembers, 10, "alice", "bob", "carol")
		msg := newFanoutMessage(t, local, g.ID, "mismatch-key", 8100)
		claimed, err := local.ClaimNextFanoutJob(ctx, 8100, 5)
		if err != nil || claimed == nil {
			t.Fatalf("claim = %+v, %v", claimed, err)
		}
		res, err := local.ProcessFanoutBatch(ctx, msg.Message.ID, *claimed.ClaimToken, 8101, 1, false)
		if err != nil || res.Inserted != 1 {
			t.Fatalf("batch = %+v, %v", res, err)
		}
		if _, err := local.db.ExecContext(ctx,
			`DELETE FROM group_memberships WHERE group_id = ? AND auth_sub = 'carol' AND removed_version IS NULL`,
			g.ID); err != nil {
			t.Fatal(err)
		}
		done, err := local.FinishFanoutIfExhausted(ctx, msg.Message.ID, *claimed.ClaimToken, 8102)
		if err != nil || !done {
			t.Fatalf("finish mismatch = %v, %v", done, err)
		}
		job, _ := local.GetFanoutJob(ctx, msg.Message.ID)
		if job.State != FanoutStateFailed || job.LastError == nil || *job.LastError != "snapshot_mismatch" ||
			job.FailedAt == nil {
			t.Fatalf("mismatch job = %+v", job)
		}
	})

	// Failed zero-delivery purge, tombstone, membership interval retention,
	// admin retry window, and hard purge after expiry.
	t.Run("failed retention and membership retention", func(t *testing.T) {
		local := openTestStore(t)
		g := newTestGroup(t, local, "failed", GroupKindRoom, GroupPostPolicyMembers,
			GroupVisibilityMembers, 10, "alice", "bob", "carol")
		msg := newFanoutMessage(t, local, g.ID, "failed-retention-key", 9000)
		if _, err := local.BatchMembers(ctx, MembershipBatchInput{
			SourceApp: testSourceApp, GroupID: g.ID, ActorAuthSub: "alice",
			Scope: GroupManageScopeOwned, Remove: []string{"bob"},
			GrantMaxMembers: 10, RuntimeMaxGroupSize: 100, MaxBatchEntries: 10, Now: 9001,
		}); err != nil {
			t.Fatal(err)
		}
		claimed, err := local.ClaimNextFanoutJob(ctx, 9002, 1)
		if err != nil || claimed == nil {
			t.Fatalf("claim = %+v, %v", claimed, err)
		}
		state, err := local.RetryOrFailFanoutJob(ctx, msg.Message.ID, *claimed.ClaimToken,
			"parse_error", claimed.Attempts, 1, 0, 9002)
		if err != nil || state != FanoutStateFailed {
			t.Fatalf("fail job = %q, %v", state, err)
		}
		const day = int64(86400)
		policy := GcPolicy{
			SoftDeleteRetentionDays: 90, TombstoneDays: 30, EmailJobRetentionDays: 30,
			GroupMembershipRetentionDays: 1, FanoutFailedRetentionDays: 7,
		}
		within := int64(9002) + 2*day
		gc, err := local.RunGC(ctx, policy, within)
		if err != nil {
			t.Fatal(err)
		}
		if gc.MessagesPurged != 0 || gc.TombstonesCreated != 0 {
			t.Fatalf("failed job purged within retention: %+v", gc)
		}
		if message, err := local.GetMessage(ctx, msg.Message.ID); err != nil || message == nil {
			t.Fatalf("message purged within failed retention = %+v, %v", message, err)
		}
		var bobIntervals int
		if err := local.db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM group_memberships WHERE group_id = ? AND auth_sub = 'bob' AND removed_version IS NOT NULL`,
			g.ID).Scan(&bobIntervals); err != nil || bobIntervals != 1 {
			t.Fatalf("membership interval retained for retryable job = %d, %v", bobIntervals, err)
		}
		// Retry within the window is allowed and preserves state.
		retried, err := local.RetryFailedFanoutJob(ctx, msg.Message.ID, 7, within)
		if err != nil || retried.State != FanoutStatePending || retried.Attempts != 0 {
			t.Fatalf("retry inside window = %+v, %v", retried, err)
		}
		claimed, err = local.ClaimNextFanoutJob(ctx, within, 1)
		if err != nil || claimed == nil {
			t.Fatalf("reclaim = %+v, %v", claimed, err)
		}
		if _, err := local.RetryOrFailFanoutJob(ctx, msg.Message.ID, *claimed.ClaimToken,
			"parse_error", claimed.Attempts, 1, 0, within); err != nil {
			t.Fatal(err)
		}
		if _, err := local.RetryFailedFanoutJob(ctx, msg.Message.ID, 7, within+7*day+1); !errors.Is(err, ErrFanoutNotRetryable) {
			t.Fatalf("expired retry = %v, want ErrFanoutNotRetryable", err)
		}
		afterExpiry := within + 7*day + 1
		gc, err = local.RunGC(ctx, policy, afterExpiry)
		if err != nil {
			t.Fatal(err)
		}
		if gc.MessagesPurged != 1 || gc.TombstonesCreated != 1 {
			t.Fatalf("failed retention purge = %+v", gc)
		}
		if message, _ := local.GetMessage(ctx, msg.Message.ID); message != nil {
			t.Fatalf("failed message survived purge: %+v", message)
		}
		if job, _ := local.GetFanoutJob(ctx, msg.Message.ID); job != nil {
			t.Fatalf("failed fanout job survived message purge: %+v", job)
		}
		if err := local.db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM group_memberships WHERE group_id = ? AND auth_sub = 'bob' AND removed_version IS NOT NULL`,
			g.ID).Scan(&bobIntervals); err != nil || bobIntervals != 0 {
			t.Fatalf("membership interval survived after retry window = %d, %v", bobIntervals, err)
		}
		if _, err := local.RetryFailedFanoutJob(ctx, msg.Message.ID, 7, afterExpiry); !errors.Is(err, ErrNotFound) {
			t.Fatalf("retry after purge = %v, want ErrNotFound", err)
		}
		// Live tombstone: same hash 410, changed hash 409.
		replayInput := groupMessageInput(t, g.ID, "failed-retention-key",
			conversationContent("Fanout", "Fanout body"), nil, convLimits(afterExpiry))
		if _, err := local.SendGroupMessage(ctx, replayInput); !errors.Is(err, ErrIdempotencyExpired) {
			t.Fatalf("conversation tombstone replay = %v, want ErrIdempotencyExpired", err)
		}
		conflictInput := groupMessageInput(t, g.ID, "failed-retention-key",
			conversationContent("Fanout", "Different body"), nil, convLimits(afterExpiry))
		if _, err := local.SendGroupMessage(ctx, conflictInput); !errors.Is(err, ErrIdempotencyConflict) {
			t.Fatalf("conversation tombstone conflict = %v, want ErrIdempotencyConflict", err)
		}
	})

	// Pending jobs exempt deliveries/interval; complete purge; empty threads
	// cleanup; soft-deleted group hard purge frees label; active group stays.
	t.Run("pending complete purge and hard group purge", func(t *testing.T) {
		local := openTestStore(t)
		g := newTestGroup(t, local, "slow", GroupKindRoom, GroupPostPolicyMembers,
			GroupVisibilityMembers, 10, "alice", "bob")
		msg := newFanoutMessage(t, local, g.ID, "slow-key", 10000)
		if _, err := local.BatchMembers(ctx, MembershipBatchInput{
			SourceApp: testSourceApp, GroupID: g.ID, ActorAuthSub: "alice",
			Scope: GroupManageScopeOwned, Remove: []string{"bob"},
			GrantMaxMembers: 10, RuntimeMaxGroupSize: 100, MaxBatchEntries: 10, Now: 10001,
		}); err != nil {
			t.Fatal(err)
		}
		policy := GcPolicy{
			SoftDeleteRetentionDays: 0, TombstoneDays: 30, EmailJobRetentionDays: 30,
			GroupMembershipRetentionDays: 1, FanoutFailedRetentionDays: 7,
		}
		later := int64(10000 + 2*86400)
		if _, err := local.RunGC(ctx, policy, later); err != nil {
			t.Fatal(err)
		}
		var intervals int
		_ = local.db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM group_memberships WHERE group_id = ? AND auth_sub = 'bob' AND removed_version IS NOT NULL`,
			g.ID).Scan(&intervals)
		if intervals != 1 {
			t.Fatalf("pending job membership interval purged = %d", intervals)
		}
		if message, _ := local.GetMessage(ctx, msg.Message.ID); message == nil {
			t.Fatal("pending job message purged")
		}
		processFanoutAll(t, local, msg.Message.ID, later)
		// Soft delete the delivery and purge after complete.
		if err := local.SoftDeleteDelivery(ctx, "bob", firstDeliveryID(t, local, msg.Message.ID), later); err != nil {
			t.Fatal(err)
		}
		gc, err := local.RunGC(ctx, policy, later)
		if err != nil {
			t.Fatal(err)
		}
		if gc.DeliveriesPurged != 1 || gc.MessagesPurged != 1 || gc.TombstonesCreated != 1 {
			t.Fatalf("complete purge = %+v", gc)
		}
		if job, _ := local.GetFanoutJob(ctx, msg.Message.ID); job != nil {
			t.Fatalf("complete job not cascaded: %+v", job)
		}
		_ = local.db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM group_memberships WHERE group_id = ? AND auth_sub = 'bob' AND removed_version IS NOT NULL`,
			g.ID).Scan(&intervals)
		if intervals != 0 {
			t.Fatalf("completed job membership interval not purged: %d", intervals)
		}

		// Empty thread cleanup after its only message is purged.
		threadRes, err := local.CreateThread(ctx, createThreadInput(t, "alice", "gc-thread-key",
			nil, nil, &[]string{"bob"}, conversationContent("GC", "Thread body"), convLimits(11000)))
		if err != nil {
			t.Fatal(err)
		}
		if err := local.SoftDeleteDelivery(ctx, "bob", firstDeliveryID(t, local, threadRes.Message.ID), 11001); err != nil {
			t.Fatal(err)
		}
		if _, err := local.RunGC(ctx, policy, 11001); err != nil {
			t.Fatal(err)
		}
		if thread, err := local.GetThread(ctx, testSourceApp, threadRes.Thread.ID, "alice", GroupScopeAll); !errors.Is(err, ErrNotFound) || thread != nil {
			t.Fatalf("empty thread survived GC = %+v, %v", thread, err)
		}
		var members int
		_ = local.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM thread_members WHERE thread_id = ?`, threadRes.Thread.ID).Scan(&members)
		if members != 0 {
			t.Fatalf("thread members survived thread purge: %d", members)
		}

		// Soft-deleted empty group purges after retention and frees the label.
		reuse := newTestGroup(t, local, "reuse", GroupKindRoom, GroupPostPolicyMembers,
			GroupVisibilityMembers, 10, "alice")
		if _, err := local.DeleteGroup(ctx, DeleteGroupInput{
			SourceApp: testSourceApp, GroupID: reuse.ID, ActorAuthSub: "alice",
			Scope: GroupManageScopeOwned, Now: 12000,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := local.RunGC(ctx, policy, 12000+86399); err != nil {
			t.Fatal(err)
		}
		if still, err := local.GetGroup(ctx, testSourceApp, reuse.ID, "alice", GroupScopeAll); err != nil || still == nil {
			t.Fatalf("group purged before retention: %+v, %v", still, err)
		}
		if _, err := local.RunGC(ctx, policy, 12000+86400); err != nil {
			t.Fatal(err)
		}
		if gone, err := local.GetGroup(ctx, testSourceApp, reuse.ID, "alice", GroupScopeAll); !errors.Is(err, ErrNotFound) || gone != nil {
			t.Fatalf("soft-deleted empty group not purged = %+v, %v", gone, err)
		}
		var reuseRows int
		_ = local.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM groups WHERE id = ?`, reuse.ID).Scan(&reuseRows)
		if reuseRows != 0 {
			t.Fatal("group row survived hard purge")
		}
		var reuseMemberships int
		_ = local.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM group_memberships WHERE group_id = ?`, reuse.ID).Scan(&reuseMemberships)
		if reuseMemberships != 0 {
			t.Fatalf("group memberships survived hard purge: %d", reuseMemberships)
		}
		recreated, err := local.CreateOrGetGroup(ctx, CreateGroupInput{
			SourceApp: testSourceApp, ActorAuthSub: "alice", Label: "reuse", Kind: GroupKindRoom,
			PostPolicy: GroupPostPolicyMembers, MemberVisibility: GroupVisibilityMembers,
			MemberLimit: 10, Scope: GroupManageScopeOwned, GrantMaxMembers: 10,
			RuntimeMaxGroupSize: 100, Now: 13000,
		})
		if err != nil || !recreated.Created || recreated.Group.ID == reuse.ID {
			t.Fatalf("recreate purged label = %+v, %v", recreated, err)
		}
		// Active groups and soft-deleted groups with history are not purged.
		active := newTestGroup(t, local, "active", GroupKindRoom, GroupPostPolicyMembers,
			GroupVisibilityMembers, 10, "alice")
		if _, err := local.RunGC(ctx, policy, 13000+100*86400); err != nil {
			t.Fatal(err)
		}
		if still, err := local.GetGroup(ctx, testSourceApp, active.ID, "alice", GroupScopeAll); err != nil || still == nil {
			t.Fatalf("active group purged = %+v, %v", still, err)
		}
	})
}

func firstDeliveryID(t *testing.T, s *Store, messageID string) string {
	t.Helper()
	deliveries, err := s.GetDeliveriesForMessage(context.Background(), messageID)
	if err != nil || len(deliveries) == 0 {
		t.Fatalf("deliveries for %s = %+v, %v", messageID, deliveries, err)
	}
	return deliveries[0].ID
}
