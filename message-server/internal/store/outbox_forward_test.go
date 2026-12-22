package store

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

func verifyForwardAddress(t *testing.T, s *Store, authSub, address string, now int64) {
	t.Helper()
	ctx := context.Background()
	_, _, err := s.UpsertAddressAndEnqueueVerification(ctx, AddressUpsertInput{
		AuthSub: authSub, Address: address, VerificationHash: "verify-" + authSub,
		VerificationURL: "https://app.example/confirm?token=" + authSub,
		Now:             now, ExpiresAt: now + 3600,
	})
	if err != nil {
		t.Fatalf("upsert address %s: %v", authSub, err)
	}
	ok, err := s.ConfirmAddress(ctx, authSub, "verify-"+authSub, now+1)
	if err != nil || !ok {
		t.Fatalf("confirm address %s = %v, %v", authSub, ok, err)
	}
	if err := s.SetPreference(ctx, authSub, true, now+2); err != nil {
		t.Fatalf("preference %s: %v", authSub, err)
	}
}

func directForwardInput(t *testing.T, sender, key string, recipients []string, forward bool, now int64) SendInput {
	t.Helper()
	payload := CanonicalSendPayload{
		Recipients: recipients, Kind: "qa_reply", Subject: "Direct subject",
		Body: "Direct body", ForwardToEmail: forward,
	}
	hash, err := RequestHash(payload)
	if err != nil {
		t.Fatal(err)
	}
	return SendInput{
		SourceApp: testSourceApp, SenderPrincipal: "user:" + sender,
		SenderKind: SenderKindUser, SenderAuthSub: ptrString(sender),
		Kind: "qa_reply", Subject: "Direct subject", Body: "Direct body",
		RequestHash: hash, IdempotencyKey: key, Recipients: recipients,
		ForwardToEmail: forward, EmailEnabled: true, Now: now,
	}
}

func TestOutboxDetailCreatedPaginationAndSummaries(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	verifyForwardAddress(t, s, "bob", "bob@example.com", 100)
	verifyForwardAddress(t, s, "carol", "carol@example.com", 100)
	sent, err := s.SendMessage(ctx, directForwardInput(t, "alice", "outbox-detail-key",
		[]string{"bob", "carol", "dave"}, true, 200))
	if err != nil {
		t.Fatal(err)
	}
	if len(sent.Deliveries) != 3 || len(sent.EmailJobs) != 2 {
		t.Fatalf("sent deliveries=%d jobs=%d", len(sent.Deliveries), len(sent.EmailJobs))
	}
	// Soft delete one delivery: summary separates deleted from state counts.
	bobDelivery := sent.Deliveries[0]
	for _, delivery := range sent.Deliveries {
		if delivery.RecipientAuthSub == "bob" {
			bobDelivery = delivery
		}
	}
	if err := s.SoftDeleteDelivery(ctx, "bob", bobDelivery.ID, 210); err != nil {
		t.Fatal(err)
	}

	detail, err := s.GetOutboxDetail(ctx, "user:alice", OutboxDetailQuery{
		MessageID: sent.Message.ID, DeliveriesLimit: 100, EmailJobsLimit: 100,
	})
	if err != nil {
		t.Fatal(err)
	}
	if detail.Group != nil || detail.Thread != nil || detail.Fanout != nil {
		t.Fatalf("direct detail metadata = %+v", detail)
	}
	if detail.DeliveriesHasMore || detail.EmailJobsHasMore ||
		detail.NextDeliveriesCursor != nil || detail.NextEmailJobsCursor != nil {
		t.Fatalf("direct complete detail has more: %+v", detail)
	}
	if len(detail.Deliveries) != 3 || len(detail.EmailJobs) != 2 {
		t.Fatalf("direct detail rows deliveries=%d jobs=%d", len(detail.Deliveries), len(detail.EmailJobs))
	}
	if detail.DeliverySummary == nil || detail.DeliverySummary.Unread != 2 ||
		detail.DeliverySummary.Deleted != 1 || detail.DeliverySummary.Total != 3 ||
		detail.EmailJobSummary == nil || detail.EmailJobSummary.Pending != 2 ||
		detail.EmailJobSummary.Total != 2 {
		t.Fatalf("direct summaries = %+v %+v", detail.DeliverySummary, detail.EmailJobSummary)
	}

	// Delivery pagination in delivery seq order.
	seenDeliveries := map[string]bool{}
	cursor := (*OutboxCursorPosition)(nil)
	for page := 0; page < 5; page++ {
		got, err := s.GetOutboxDetail(ctx, "user:alice", OutboxDetailQuery{
			MessageID: sent.Message.ID, DeliveriesLimit: 1,
			DeliveriesCursor: cursor, EmailJobsLimit: 100,
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(got.Deliveries) != 1 {
			t.Fatalf("delivery page %d rows = %d", page, len(got.Deliveries))
		}
		id := got.Deliveries[0].ID
		if seenDeliveries[id] {
			t.Fatalf("duplicate delivery %s", id)
		}
		seenDeliveries[id] = true
		if got.DeliveriesHasMore {
			if got.NextDeliveriesCursor == nil || got.NextDeliveriesCursor.Seq <= 0 {
				t.Fatalf("delivery page cursor = %+v", got.NextDeliveriesCursor)
			}
			cursor = got.NextDeliveriesCursor
		} else {
			if got.NextDeliveriesCursor != nil {
				t.Fatalf("final delivery cursor = %+v", got.NextDeliveriesCursor)
			}
			break
		}
	}
	if len(seenDeliveries) != 3 {
		t.Fatalf("paged deliveries = %d", len(seenDeliveries))
	}

	// Email-job pagination in joined delivery seq order.
	seenJobs := map[string]bool{}
	jobCursor := (*OutboxCursorPosition)(nil)
	for page := 0; page < 5; page++ {
		got, err := s.GetOutboxDetail(ctx, "user:alice", OutboxDetailQuery{
			MessageID: sent.Message.ID, DeliveriesLimit: 100,
			EmailJobsLimit: 1, EmailJobsCursor: jobCursor,
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(got.EmailJobs) != 1 {
			t.Fatalf("job page %d rows = %d", page, len(got.EmailJobs))
		}
		if seenJobs[got.EmailJobs[0].ID] {
			t.Fatalf("duplicate email job %s", got.EmailJobs[0].ID)
		}
		seenJobs[got.EmailJobs[0].ID] = true
		if got.EmailJobsHasMore {
			if got.NextEmailJobsCursor == nil || got.NextEmailJobsCursor.Seq <= 0 {
				t.Fatalf("job page cursor = %+v", got.NextEmailJobsCursor)
			}
			jobCursor = got.NextEmailJobsCursor
		} else {
			if got.NextEmailJobsCursor != nil {
				t.Fatalf("final job cursor = %+v", got.NextEmailJobsCursor)
			}
			break
		}
	}
	if len(seenJobs) != 2 {
		t.Fatalf("paged email jobs = %d", len(seenJobs))
	}

	// Invalid seq cursor, limits, ownership, and missing IDs.
	for _, query := range []OutboxDetailQuery{
		{MessageID: sent.Message.ID, DeliveriesLimit: 0, EmailJobsLimit: 1},
		{MessageID: sent.Message.ID, DeliveriesLimit: 1, EmailJobsLimit: 101},
	} {
		if _, err := s.GetOutboxDetail(ctx, "user:alice", query); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("invalid limit query %+v = %v", query, err)
		}
	}
	if _, err := s.GetOutboxDetail(ctx, "user:alice", OutboxDetailQuery{
		MessageID: sent.Message.ID, DeliveriesLimit: 1, EmailJobsLimit: 1,
		DeliveriesCursor: &OutboxCursorPosition{Seq: 0},
	}); !errors.Is(err, ErrInvalidCursor) {
		t.Fatalf("zero-seq delivery cursor = %v", err)
	}
	if _, err := s.GetOutboxDetail(ctx, "user:alice", OutboxDetailQuery{
		MessageID: sent.Message.ID, DeliveriesLimit: 1, EmailJobsLimit: 1,
		EmailJobsCursor: &OutboxCursorPosition{Seq: -1},
	}); !errors.Is(err, ErrInvalidCursor) {
		t.Fatalf("negative-seq email jobs cursor = %v", err)
	}
	if _, err := s.GetOutboxDetail(ctx, "user:bob", OutboxDetailQuery{
		MessageID: sent.Message.ID, DeliveriesLimit: 1, EmailJobsLimit: 1,
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign outbox detail = %v", err)
	}
}

func processFanoutAllEnabled(t *testing.T, s *Store, messageID string, now int64) {
	t.Helper()
	ctx := context.Background()
	job, err := s.ClaimNextFanoutJob(ctx, now, 5)
	if err != nil || job == nil || job.MessageID != messageID {
		t.Fatalf("claim fanout = %+v, %v", job, err)
	}
	for {
		res, err := s.ProcessFanoutBatch(ctx, messageID, *job.ClaimToken, now, 100, true)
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

func TestOutboxFanoutPagingSummariesAndCaps(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	verifyForwardAddress(t, s, "bob", "bob@example.com", 500)
	verifyForwardAddress(t, s, "carol", "carol@example.com", 500)
	group := newTestGroup(t, s, "outbox-room", GroupKindRoom, GroupPostPolicyMembers,
		GroupVisibilityMembers, 20, "alice", "bob", "carol", "dave")
	limits := convLimits(1000)
	limits.EmailEnabled = true
	content := conversationContent("Fanout subject", "Fanout body")
	content.ForwardToEmail = true
	sent, err := s.SendGroupMessage(ctx, groupMessageInput(t, group.ID, "outbox-fanout-key",
		content, nil, limits))
	if err != nil {
		t.Fatal(err)
	}
	if sent.Fanout == nil || sent.Fanout.TargetCount != 3 {
		t.Fatalf("fanout send = %+v", sent)
	}
	processFanoutAllEnabled(t, s, sent.Message.ID, 1001)

	detail, err := s.GetOutboxDetail(ctx, "user:alice", OutboxDetailQuery{
		MessageID: sent.Message.ID, DeliveriesLimit: 100, EmailJobsLimit: 100,
	})
	if err != nil {
		t.Fatal(err)
	}
	if detail.Group == nil || detail.Group.ID != group.ID || detail.Group.Label != "outbox-room" ||
		detail.Group.Kind != GroupKindRoom || detail.Group.PostPolicy != GroupPostPolicyMembers ||
		detail.Group.MemberVisibility != GroupVisibilityMembers {
		t.Fatalf("fanout group ref = %+v", detail.Group)
	}
	if detail.Thread != nil {
		t.Fatalf("top-level group message thread ref = %+v", detail.Thread)
	}
	if detail.Fanout == nil || detail.Fanout.State != FanoutStateComplete ||
		detail.Fanout.AudienceKind != AudienceKindGroup ||
		detail.Fanout.MembershipVersion == nil || *detail.Fanout.MembershipVersion != 2 ||
		detail.Fanout.TargetCount != 3 ||
		detail.Fanout.DeliveredCount != 3 || detail.Fanout.RecipientLimit != 10 ||
		detail.Fanout.Attempts != 1 {
		t.Fatalf("fanout summary = %+v", detail.Fanout)
	}
	if len(detail.Deliveries) != 3 || detail.DeliverySummary == nil ||
		detail.DeliverySummary.Unread != 3 || detail.DeliverySummary.Total != 3 ||
		detail.EmailJobSummary == nil || detail.EmailJobSummary.Pending != 2 ||
		detail.EmailJobSummary.Total != 2 {
		t.Fatalf("fanout detail summaries = %+v jobs=%d", detail.DeliverySummary, len(detail.EmailJobs))
	}
	// Delivery sequence ordering and append-safe cursor shape for fanout messages.
	if detail.Deliveries[0].RecipientAuthSub != "bob" ||
		detail.Deliveries[1].RecipientAuthSub != "carol" ||
		detail.Deliveries[2].RecipientAuthSub != "dave" ||
		!(detail.Deliveries[0].Seq < detail.Deliveries[1].Seq &&
			detail.Deliveries[1].Seq < detail.Deliveries[2].Seq) {
		t.Fatalf("fanout delivery order = %+v", detail.Deliveries)
	}
	seen := map[string]bool{}
	cursor := (*OutboxCursorPosition)(nil)
	for page := 0; page < 5; page++ {
		got, err := s.GetOutboxDetail(ctx, "user:alice", OutboxDetailQuery{
			MessageID: sent.Message.ID, DeliveriesLimit: 1,
			DeliveriesCursor: cursor, EmailJobsLimit: 100,
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(got.Deliveries) != 1 {
			t.Fatalf("fanout delivery page %d rows = %d", page, len(got.Deliveries))
		}
		recipient := got.Deliveries[0].RecipientAuthSub
		seen[recipient] = true
		if got.DeliveriesHasMore {
			if got.NextDeliveriesCursor == nil ||
				got.NextDeliveriesCursor.Seq != got.Deliveries[0].Seq {
				t.Fatalf("fanout delivery cursor = %+v", got.NextDeliveriesCursor)
			}
			cursor = got.NextDeliveriesCursor
		} else {
			if recipient != "dave" || got.NextDeliveriesCursor != nil {
				t.Fatalf("fanout final delivery = %s cursor=%+v", recipient, got.NextDeliveriesCursor)
			}
			break
		}
	}
	if len(seen) != 3 {
		t.Fatalf("fanout paged deliveries = %d", len(seen))
	}
	jobCursor := (*OutboxCursorPosition)(nil)
	seenJobs := map[string]bool{}
	for page := 0; page < 5; page++ {
		got, err := s.GetOutboxDetail(ctx, "user:alice", OutboxDetailQuery{
			MessageID: sent.Message.ID, DeliveriesLimit: 100,
			EmailJobsLimit: 1, EmailJobsCursor: jobCursor,
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(got.EmailJobs) != 1 {
			t.Fatalf("fanout job page %d rows = %d", page, len(got.EmailJobs))
		}
		seenJobs[got.EmailJobs[0].ID] = true
		if got.EmailJobsHasMore {
			if got.NextEmailJobsCursor == nil || got.NextEmailJobsCursor.Seq <= 0 {
				t.Fatalf("fanout job cursor = %+v", got.NextEmailJobsCursor)
			}
			jobCursor = got.NextEmailJobsCursor
		} else {
			break
		}
	}
	if len(seenJobs) != 2 {
		t.Fatalf("fanout paged jobs = %d", len(seenJobs))
	}
	if _, err := s.GetOutboxDetail(ctx, "user:alice", OutboxDetailQuery{
		MessageID: sent.Message.ID, DeliveriesLimit: 1, EmailJobsLimit: 1,
		DeliveriesCursor: &OutboxCursorPosition{Seq: 0},
	}); !errors.Is(err, ErrInvalidCursor) {
		t.Fatalf("fanout zero-seq cursor = %v", err)
	}

	// Summary cap: 10,000 uses summaries; 10,001 omits all summary objects
	// while fanout counters and pages stay available.
	if OutboxSummaryMaxRows != 10000 {
		t.Fatalf("OutboxSummaryMaxRows = %d", OutboxSummaryMaxRows)
	}
	if _, err := s.db.ExecContext(ctx,
		`UPDATE audiences SET target_count = 10001 WHERE id = (
			SELECT audience_id FROM fanout_jobs WHERE message_id = ?)`, sent.Message.ID); err != nil {
		t.Fatal(err)
	}
	large, err := s.GetOutboxDetail(ctx, "user:alice", OutboxDetailQuery{
		MessageID: sent.Message.ID, DeliveriesLimit: 1, EmailJobsLimit: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if large.DeliverySummary != nil || large.EmailJobSummary != nil || large.Fanout == nil ||
		large.Fanout.TargetCount != 10001 || len(large.Deliveries) != 1 || !large.DeliveriesHasMore {
		t.Fatalf("large fanout detail = %+v", large)
	}
	if _, err := s.db.ExecContext(ctx,
		`UPDATE audiences SET target_count = 10000 WHERE id = (
			SELECT audience_id FROM fanout_jobs WHERE message_id = ?)`, sent.Message.ID); err != nil {
		t.Fatal(err)
	}
	atCap, err := s.GetOutboxDetail(ctx, "user:alice", OutboxDetailQuery{
		MessageID: sent.Message.ID, DeliveriesLimit: 100, EmailJobsLimit: 100,
	})
	if err != nil || atCap.DeliverySummary == nil || atCap.EmailJobSummary == nil {
		t.Fatalf("at-cap fanout detail = %+v, %v", atCap, err)
	}
}

func TestOutboxNonFanoutSummaryCapBoundary(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	const messageID = "bulk-message-id"
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO messages
		 (id, source_app, sender_principal, sender_auth_sub, sender_kind, kind,
		  subject, body, data, action_url, source_ref, request_hash, idempotency_key,
		  created_at, group_id, thread_id, reply_to_message_id, forward_to_email, recipient_limit)
		 VALUES (?, 'app-client', 'user:bulk', 'bulk', 'user', 'qa_reply',
		  'Bulk', 'Body', NULL, NULL, NULL, 'hash-bulk', 'bulk-key-1',
		  1, NULL, NULL, NULL, 0, 100)`,
		messageID,
	); err != nil {
		t.Fatal(err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < OutboxSummaryMaxRows+1; i++ {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO deliveries
			 (id, message_id, recipient_auth_sub, state, read_at, archived_at,
			  deleted_at, created_at, updated_at)
			 VALUES (?, ?, ?, 'unread', NULL, NULL, NULL, 1, 1)`,
			fmt.Sprintf("bulk-delivery-%06d", i), messageID, fmt.Sprintf("user-%06d", i),
		); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	detail, err := s.GetOutboxDetail(ctx, "user:bulk", OutboxDetailQuery{
		MessageID: messageID, DeliveriesLimit: 100, EmailJobsLimit: 100,
	})
	if err != nil {
		t.Fatal(err)
	}
	if detail.DeliverySummary != nil || detail.EmailJobSummary != nil ||
		len(detail.Deliveries) != 100 || !detail.DeliveriesHasMore {
		t.Fatalf("over-cap nonfanout detail = %+v", detail)
	}
	if _, err := s.db.ExecContext(ctx,
		`DELETE FROM deliveries WHERE id = 'bulk-delivery-000000'`); err != nil {
		t.Fatal(err)
	}
	detail, err = s.GetOutboxDetail(ctx, "user:bulk", OutboxDetailQuery{
		MessageID: messageID, DeliveriesLimit: 100, EmailJobsLimit: 100,
	})
	if err != nil {
		t.Fatal(err)
	}
	if detail.DeliverySummary == nil || detail.DeliverySummary.Total != OutboxSummaryMaxRows ||
		detail.EmailJobSummary == nil || detail.EmailJobSummary.Total != 0 {
		t.Fatalf("at-cap nonfanout detail = %+v", detail)
	}
}

func TestForwardContentThreadHeadersChainCycleAndPurgedRoot(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	limits := convLimits(6000)
	content := conversationContent("Forward thread", "Thread body")

	bobList := []string{"bob"}
	rootRes, err := s.CreateThread(ctx, createThreadInput(t, "alice", "forward-root-key",
		nil, nil, &bobList, content, limits))
	if err != nil {
		t.Fatal(err)
	}
	rootDeliveries, err := s.GetDeliveriesForMessage(ctx, rootRes.Message.ID)
	if err != nil || len(rootDeliveries) != 1 {
		t.Fatalf("root deliveries = %+v, %v", rootDeliveries, err)
	}
	rootContent, err := s.GetForwardContent(ctx, rootDeliveries[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if rootContent.MessageID != rootRes.Message.ID || !rootContent.Threaded ||
		rootContent.InReplyTo != nil || len(rootContent.References) != 0 {
		t.Fatalf("root forward content = %+v", rootContent)
	}

	chain := []Message{*rootRes.Message}
	lastMessage := rootRes.Message
	actor := "bob"
	for i := 1; i <= 24; i++ {
		replyLimits := limits
		replyLimits.Now = int64(6000 + i)
		res, err := s.SendThreadMessage(ctx, threadReplyInput(t, actor,
			fmt.Sprintf("forward-chain-%02d", i), rootRes.Thread.ID,
			&lastMessage.ID, nil, content, replyLimits))
		if err != nil {
			t.Fatalf("chain reply %d: %v", i, err)
		}
		chain = append(chain, *res.Message)
		lastMessage = res.Message
		if actor == "bob" {
			actor = "alice"
		} else {
			actor = "bob"
		}
	}
	firstReplyDeliveries, err := s.GetDeliveriesForMessage(ctx, chain[1].ID)
	if err != nil || len(firstReplyDeliveries) != 1 {
		t.Fatalf("first reply deliveries = %+v, %v", firstReplyDeliveries, err)
	}
	firstContent, err := s.GetForwardContent(ctx, firstReplyDeliveries[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if firstContent.MessageID != chain[1].ID || !firstContent.Threaded ||
		firstContent.InReplyTo == nil || *firstContent.InReplyTo != chain[0].ID ||
		len(firstContent.References) != 1 || firstContent.References[0] != chain[0].ID {
		t.Fatalf("first reply forward content = %+v", firstContent)
	}
	lastDeliveries, err := s.GetDeliveriesForMessage(ctx, chain[24].ID)
	if err != nil || len(lastDeliveries) != 1 {
		t.Fatalf("last deliveries = %+v, %v", lastDeliveries, err)
	}
	lastContent, err := s.GetForwardContent(ctx, lastDeliveries[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if lastContent.InReplyTo == nil || *lastContent.InReplyTo != chain[23].ID {
		t.Fatalf("last InReplyTo = %+v", lastContent.InReplyTo)
	}
	if len(lastContent.References) != 20 ||
		lastContent.References[0] != chain[0].ID ||
		lastContent.References[1] != chain[5].ID ||
		lastContent.References[19] != chain[23].ID {
		t.Fatalf("bounded references = %v", lastContent.References)
	}

	// Malformed cycle terminates, deduplicates, and stays bounded.
	cycleRoot, err := s.CreateThread(ctx, createThreadInput(t, "alice", "forward-cycle-root",
		nil, nil, &bobList, content, convLimits(7000)))
	if err != nil {
		t.Fatal(err)
	}
	cycleA, err := s.SendThreadMessage(ctx, threadReplyInput(t, "bob", "forward-cycle-a",
		cycleRoot.Thread.ID, &cycleRoot.Message.ID, nil, content, convLimits(7001)))
	if err != nil {
		t.Fatal(err)
	}
	cycleB, err := s.SendThreadMessage(ctx, threadReplyInput(t, "alice", "forward-cycle-b",
		cycleRoot.Thread.ID, &cycleA.Message.ID, nil, content, convLimits(7002)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx,
		`UPDATE messages SET reply_to_message_id = ? WHERE id = ?`, cycleB.Message.ID, cycleA.Message.ID); err != nil {
		t.Fatal(err)
	}
	cycleDeliveries, err := s.GetDeliveriesForMessage(ctx, cycleB.Message.ID)
	if err != nil || len(cycleDeliveries) != 1 {
		t.Fatalf("cycle deliveries = %+v, %v", cycleDeliveries, err)
	}
	cycleContent, err := s.GetForwardContent(ctx, cycleDeliveries[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	wantCycle := []string{cycleRoot.Message.ID, cycleB.Message.ID, cycleA.Message.ID}
	if cycleContent.InReplyTo == nil || *cycleContent.InReplyTo != cycleA.Message.ID ||
		len(cycleContent.References) != len(wantCycle) {
		t.Fatalf("cycle forward content = %+v", cycleContent)
	}
	for i, token := range wantCycle {
		if cycleContent.References[i] != token {
			t.Fatalf("cycle references = %v, want %v", cycleContent.References, wantCycle)
		}
	}

	// Purged root: FK nulls root_message_id and child reply_to; surviving
	// descendants keep a bounded ancestor chain without the missing root.
	purgeRoot, err := s.CreateThread(ctx, createThreadInput(t, "alice", "forward-purge-root",
		nil, nil, &bobList, content, convLimits(8000)))
	if err != nil {
		t.Fatal(err)
	}
	purgeMid, err := s.SendThreadMessage(ctx, threadReplyInput(t, "bob", "forward-purge-mid",
		purgeRoot.Thread.ID, &purgeRoot.Message.ID, nil, content, convLimits(8001)))
	if err != nil {
		t.Fatal(err)
	}
	purgeLeaf, err := s.SendThreadMessage(ctx, threadReplyInput(t, "alice", "forward-purge-leaf",
		purgeRoot.Thread.ID, &purgeMid.Message.ID, nil, content, convLimits(8002)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM messages WHERE id = ?`, purgeRoot.Message.ID); err != nil {
		t.Fatal(err)
	}
	leafDeliveries, err := s.GetDeliveriesForMessage(ctx, purgeLeaf.Message.ID)
	if err != nil || len(leafDeliveries) != 1 {
		t.Fatalf("leaf deliveries = %+v, %v", leafDeliveries, err)
	}
	leafContent, err := s.GetForwardContent(ctx, leafDeliveries[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if leafContent.InReplyTo == nil || *leafContent.InReplyTo != purgeMid.Message.ID ||
		len(leafContent.References) != 1 || leafContent.References[0] != purgeMid.Message.ID {
		t.Fatalf("purged-root forward content = %+v", leafContent)
	}
	midDeliveries, err := s.GetDeliveriesForMessage(ctx, purgeMid.Message.ID)
	if err != nil || len(midDeliveries) != 1 {
		t.Fatalf("mid deliveries = %+v, %v", midDeliveries, err)
	}
	midContent, err := s.GetForwardContent(ctx, midDeliveries[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if !midContent.Threaded || midContent.InReplyTo != nil || len(midContent.References) != 0 {
		t.Fatalf("middle after root purge = %+v", midContent)
	}

	// Non-threaded message content keeps the simple forwarded shape.
	direct, err := s.SendMessage(ctx, directForwardInput(t, "alice", "forward-direct-key",
		[]string{"bob"}, false, 9000))
	if err != nil {
		t.Fatal(err)
	}
	directDeliveries, err := s.GetDeliveriesForMessage(ctx, direct.Message.ID)
	if err != nil || len(directDeliveries) != 1 {
		t.Fatalf("direct deliveries = %+v, %v", directDeliveries, err)
	}
	directContent, err := s.GetForwardContent(ctx, directDeliveries[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if directContent.Threaded || directContent.InReplyTo != nil ||
		len(directContent.References) != 0 || directContent.Subject != "Direct subject" ||
		directContent.Body != "Direct body" {
		t.Fatalf("direct forward content = %+v", directContent)
	}
	if missing, err := s.GetForwardContent(ctx, "missing-delivery"); err != nil || missing != nil {
		t.Fatalf("missing forward content = %+v, %v", missing, err)
	}
}
