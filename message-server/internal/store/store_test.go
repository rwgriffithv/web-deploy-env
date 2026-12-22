package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "db", "message.db")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func mustHash(t *testing.T, p CanonicalSendPayload) string {
	t.Helper()
	hash, err := RequestHash(p)
	if err != nil {
		t.Fatal(err)
	}
	return hash
}

func baseSendInput(t *testing.T, now int64, recipients ...string) SendInput {
	t.Helper()
	payload := CanonicalSendPayload{
		Recipients: recipients,
		Kind:       "qa_reply",
		Subject:    "Subject",
		Body:       "Body",
	}
	return SendInput{
		SourceApp:       "app-client",
		SenderPrincipal: "user:alice",
		SenderKind:      SenderKindUser,
		SenderAuthSub:   ptrString("alice"),
		Kind:            "qa_reply",
		Subject:         "Subject",
		Body:            "Body",
		RequestHash:     mustHash(t, payload),
		IdempotencyKey:  "idempotency-key-1",
		Recipients:      recipients,
		Now:             now,
	}
}

func ptrString(v string) *string { return &v }

func TestSchemaShapeAndFreshDataGuard(t *testing.T) {
	path := filepath.Join(t.TempDir(), "message.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	var version int
	if err := s.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != SchemaVersion {
		t.Fatalf("user_version = %d, want %d", version, SchemaVersion)
	}
	var journal string
	if err := s.db.QueryRow("PRAGMA journal_mode").Scan(&journal); err != nil {
		t.Fatal(err)
	}
	if journal != "wal" {
		t.Fatalf("journal_mode = %q, want wal", journal)
	}
	var foreignKeys int
	if err := s.db.QueryRow("PRAGMA foreign_keys").Scan(&foreignKeys); err != nil {
		t.Fatal(err)
	}
	if foreignKeys != 1 {
		t.Fatalf("foreign_keys = %d, want 1", foreignKeys)
	}
	rows, err := s.db.Query("SELECT name, sql FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	seen := map[string]string{}
	for rows.Next() {
		var name, ddl string
		if err := rows.Scan(&name, &ddl); err != nil {
			t.Fatal(err)
		}
		seen[name] = ddl
	}
	for _, table := range expectedTables {
		ddl, ok := seen[table]
		if !ok {
			t.Fatalf("missing table %s", table)
		}
		if !containsFold(ddl, "STRICT") {
			t.Fatalf("table %s is not STRICT: %s", table, ddl)
		}
	}
	if _, err := s.db.Exec(`INSERT INTO deliveries
		(id, message_id, recipient_auth_sub, state, created_at, updated_at)
		VALUES ('x', 'missing', 'u', 'bogus', 1, 1)`); err == nil {
		t.Fatal("CHECK/foreign key accepted invalid delivery")
	}
	if _, err := s.db.Exec(`INSERT INTO messages
		(id, source_app, sender_principal, sender_kind, kind, subject, body, request_hash, idempotency_key, created_at)
		VALUES ('m', 'a', 'user:a', 'user', 'kind', 's', 'b', 'h', 'idempotency-key', 1)`); err == nil {
		t.Fatal("sender_kind user without sender_auth_sub accepted")
	}
	_ = s.Close()

	// Wrong schema version is rejected even when no tables exist.
	badVersionPath := filepath.Join(t.TempDir(), "v2.db")
	raw, err := sql.Open("sqlite", badVersionPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec("PRAGMA user_version = 2"); err != nil {
		t.Fatal(err)
	}
	_ = raw.Close()
	if _, err := Open(badVersionPath); err == nil {
		t.Fatal("wrong user_version opened")
	}

	// Unknown table shape is rejected.
	if _, err := s.db.Exec(`CREATE TABLE stray (id TEXT)`); err == nil {
		t.Fatal("insert into closed store unexpectedly succeeded")
	}
	extraPath := filepath.Join(t.TempDir(), "extra.db")
	s2, err := Open(extraPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s2.db.Exec(`CREATE TABLE stray (id TEXT)`); err != nil {
		t.Fatal(err)
	}
	_ = s2.Close()
	if _, err := Open(extraPath); err == nil {
		t.Fatal("extra table shape opened")
	}

	legacyPath := filepath.Join(t.TempDir(), "legacy.db")
	legacy, err := sql.Open("sqlite", legacyPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := legacy.Exec(`CREATE TABLE messages (id TEXT PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	_ = legacy.Close()
	if _, err := Open(legacyPath); err == nil {
		t.Fatal("legacy table opened")
	}
}

func containsFold(value, needle string) bool {
	return len(value) >= len(needle) && (func() bool {
		for i := 0; i+len(needle) <= len(value); i++ {
			match := true
			for j := 0; j < len(needle); j++ {
				a := value[i+j]
				b := needle[j]
				if a >= 'a' && a <= 'z' {
					a -= 'a' - 'A'
				}
				if b >= 'a' && b <= 'z' {
					b -= 'a' - 'A'
				}
				if a != b {
					match = false
					break
				}
			}
			if match {
				return true
			}
		}
		return false
	})()
}

func TestSendReplayConflictAndScope(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	input := baseSendInput(t, 1000, "bob", "alice")
	first, err := s.SendMessage(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	if first.Replay || len(first.Deliveries) != 2 || first.Message.ID == "" {
		t.Fatalf("unexpected first send: %+v", first)
	}
	replay, err := s.SendMessage(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	if !replay.Replay || replay.Message.ID != first.Message.ID {
		t.Fatalf("replay mismatch: %+v", replay)
	}
	if len(replay.Deliveries) != 2 || replay.Deliveries[0].ID != first.Deliveries[0].ID {
		t.Fatalf("replay deliveries changed: %+v", replay.Deliveries)
	}

	changed := input
	changed.Body = "Different body"
	changed.RequestHash = mustHash(t, CanonicalSendPayload{
		Recipients: input.Recipients, Kind: input.Kind, Subject: input.Subject, Body: changed.Body,
	})
	if _, err := s.SendMessage(ctx, changed); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("changed hash error = %v, want conflict", err)
	}

	crossPrincipal := input
	crossPrincipal.SenderPrincipal = "user:bob"
	crossPrincipal.SenderAuthSub = ptrString("bob")
	crossPrincipal.SenderKind = SenderKindUser
	crossResult, err := s.SendMessage(ctx, crossPrincipal)
	if err != nil {
		t.Fatal(err)
	}
	if crossResult.Replay || crossResult.Message.ID == first.Message.ID {
		t.Fatal("different sender principal reused another sender's message")
	}

	otherApp := input
	otherApp.SourceApp = "other-client"
	otherResult, err := s.SendMessage(ctx, otherApp)
	if err != nil {
		t.Fatal(err)
	}
	if otherResult.Message.ID == first.Message.ID {
		t.Fatal("different source app reused message namespace")
	}

	serviceInput := input
	serviceInput.SourceApp = "system"
	serviceInput.SenderPrincipal = "service:system"
	serviceInput.SenderAuthSub = nil
	serviceInput.SenderKind = SenderKindService
	serviceInput.Recipients = []string{"alice"}
	serviceInput.RequestHash = mustHash(t, CanonicalSendPayload{
		Recipients: serviceInput.Recipients, Kind: serviceInput.Kind, Subject: serviceInput.Subject, Body: serviceInput.Body,
	})
	serviceResult, err := s.SendMessage(ctx, serviceInput)
	if err != nil {
		t.Fatal(err)
	}
	if serviceResult.Message.SenderKind != SenderKindService || serviceResult.Message.SenderAuthSub != nil {
		t.Fatalf("service sender fields wrong: %+v", serviceResult.Message)
	}
}

func TestConcurrentDuplicateIdempotentSend(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	base := baseSendInput(t, 2000, "alice", "bob")
	const workers = 8
	type outcome struct {
		result *SendResult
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
			input := base
			outcomes[index].result, outcomes[index].err = s.SendMessage(ctx, input)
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
		if item.result.Message.ID != messageID {
			if messageID == "" {
				messageID = item.result.Message.ID
			} else {
				t.Fatalf("workers got different message ids: %s vs %s", messageID, item.result.Message.ID)
			}
		}
		if item.result.Replay {
			replays++
		}
	}
	if replays != workers-1 {
		t.Fatalf("replays = %d, want %d", replays, workers-1)
	}
	var messages, deliveries int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM messages`).Scan(&messages); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM deliveries`).Scan(&deliveries); err != nil {
		t.Fatal(err)
	}
	if messages != 1 || deliveries != 2 {
		t.Fatalf("rows = messages %d deliveries %d, want 1 and 2", messages, deliveries)
	}
}

func TestInboxTransitionMatrixAndSoftDelete(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	// helper creates a fresh delivery for alice.
	newDelivery := func(t *testing.T, key string) string {
		t.Helper()
		input := baseSendInput(t, 3000, "alice")
		input.IdempotencyKey = key
		result, err := s.SendMessage(ctx, input)
		if err != nil {
			t.Fatal(err)
		}
		return result.Deliveries[0].ID
	}
	// read from unread
	id := newDelivery(t, "transition-key-1")
	delivery, err := s.UpdateInboxState(ctx, "alice", id, DeliveryStateRead, 3010)
	if err != nil {
		t.Fatal(err)
	}
	if delivery.State != DeliveryStateRead || delivery.ReadAt == nil || *delivery.ReadAt != 3010 || delivery.ArchivedAt != nil {
		t.Fatalf("read transition = %+v", delivery)
	}
	// read -> unread clears read_at
	delivery, err = s.UpdateInboxState(ctx, "alice", id, DeliveryStateUnread, 3020)
	if err != nil {
		t.Fatal(err)
	}
	if delivery.State != DeliveryStateUnread || delivery.ReadAt != nil || delivery.ArchivedAt != nil {
		t.Fatalf("unread transition = %+v", delivery)
	}
	// unread -> archived sets archived_at, keeps read_at nil
	delivery, err = s.UpdateInboxState(ctx, "alice", id, DeliveryStateArchived, 3030)
	if err != nil {
		t.Fatal(err)
	}
	if delivery.State != DeliveryStateArchived || delivery.ArchivedAt == nil || *delivery.ArchivedAt != 3030 || delivery.ReadAt != nil {
		t.Fatalf("archive transition = %+v", delivery)
	}
	// archived -> read clears archived_at and sets read_at
	delivery, err = s.UpdateInboxState(ctx, "alice", id, DeliveryStateRead, 3040)
	if err != nil {
		t.Fatal(err)
	}
	if delivery.State != DeliveryStateRead || delivery.ArchivedAt != nil || delivery.ReadAt == nil || *delivery.ReadAt != 3040 {
		t.Fatalf("archived -> read = %+v", delivery)
	}
	// read -> archived keeps read_at
	delivery, err = s.UpdateInboxState(ctx, "alice", id, DeliveryStateArchived, 3050)
	if err != nil {
		t.Fatal(err)
	}
	if delivery.ReadAt == nil || *delivery.ReadAt != 3040 || delivery.ArchivedAt == nil || *delivery.ArchivedAt != 3050 {
		t.Fatalf("read -> archived = %+v", delivery)
	}
	// archived -> unread clears both
	delivery, err = s.UpdateInboxState(ctx, "alice", id, DeliveryStateUnread, 3060)
	if err != nil {
		t.Fatal(err)
	}
	if delivery.ReadAt != nil || delivery.ArchivedAt != nil {
		t.Fatalf("archived -> unread = %+v", delivery)
	}
	// archived -> unread from archived with read_at set
	if _, err := s.UpdateInboxState(ctx, "alice", id, DeliveryStateRead, 3061); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateInboxState(ctx, "alice", id, DeliveryStateArchived, 3062); err != nil {
		t.Fatal(err)
	}
	delivery, err = s.UpdateInboxState(ctx, "alice", id, DeliveryStateUnread, 3063)
	if err != nil {
		t.Fatal(err)
	}
	if delivery.ReadAt != nil || delivery.ArchivedAt != nil {
		t.Fatalf("archived(read) -> unread = %+v", delivery)
	}

	// Illegal transitions.
	if _, err := s.UpdateInboxState(ctx, "alice", id, DeliveryStateUnread, 3064); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("unread -> unread = %v, want ErrInvalidState", err)
	}
	if _, err := s.UpdateInboxState(ctx, "alice", id, "bogus", 3064); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("bogus target = %v, want ErrInvalidState", err)
	}
	if _, err := s.UpdateInboxState(ctx, "bob", id, DeliveryStateRead, 3064); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross subject patch = %v, want ErrNotFound", err)
	}
	if row, err := s.GetInboxDelivery(ctx, "bob", id); err != nil || row != nil {
		t.Fatalf("cross subject get = %+v, %v", row, err)
	}
	// read -> read invalid
	if _, err := s.UpdateInboxState(ctx, "alice", id, DeliveryStateRead, 3065); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateInboxState(ctx, "alice", id, DeliveryStateRead, 3066); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("read -> read = %v, want ErrInvalidState", err)
	}
	// archive -> archive invalid
	if _, err := s.UpdateInboxState(ctx, "alice", id, DeliveryStateArchived, 3067); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateInboxState(ctx, "alice", id, DeliveryStateArchived, 3068); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("archived -> archived = %v, want ErrInvalidState", err)
	}

	// Soft delete hides the row from every list and operation.
	if err := s.SoftDeleteDelivery(ctx, "alice", id, 3070); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateInboxState(ctx, "alice", id, DeliveryStateRead, 3071); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted patch = %v, want ErrNotFound", err)
	}
	if err := s.SoftDeleteDelivery(ctx, "alice", id, 3072); !errors.Is(err, ErrNotFound) {
		t.Fatalf("repeated delete = %v, want ErrNotFound", err)
	}
	if row, err := s.GetInboxDelivery(ctx, "alice", id); err != nil || row != nil {
		t.Fatalf("deleted get = %+v, %v", row, err)
	}
	for _, state := range []string{"active", "archived", "all"} {
		rows, _, err := s.ListInbox(ctx, "alice", state, 50, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range rows {
			if row.Delivery.ID == id {
				t.Fatalf("deleted delivery visible in %s list", state)
			}
		}
	}
}

func TestListInboxOutboxPaginationSameSecond(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	// 120 messages to alice at the same Unix second exercise the id tie-break.
	for i := 0; i < 120; i++ {
		input := baseSendInput(t, 5000, "alice")
		input.IdempotencyKey = fmt.Sprintf("same-second-key-%03d", i)
		input.Subject = fmt.Sprintf("Subject %03d", i)
		if _, err := s.SendMessage(ctx, input); err != nil {
			t.Fatal(err)
		}
	}
	seen := map[string]bool{}
	var inboxCursor *SeqCursor
	pages := 0
	var lastSeq int64
	for {
		rows, next, err := s.ListInbox(ctx, "alice", "active", 50, inboxCursor)
		if err != nil {
			t.Fatal(err)
		}
		pages++
		for _, row := range rows {
			if seen[row.Delivery.ID] {
				t.Fatalf("duplicate delivery %s", row.Delivery.ID)
			}
			if row.Delivery.Seq <= 0 {
				t.Fatalf("delivery %s seq = %d", row.Delivery.ID, row.Delivery.Seq)
			}
			if lastSeq != 0 && row.Delivery.Seq >= lastSeq {
				t.Fatalf("inbox seq order = %d then %d, want descending", lastSeq, row.Delivery.Seq)
			}
			lastSeq = row.Delivery.Seq
			seen[row.Delivery.ID] = true
		}
		if next == nil {
			break
		}
		if next.Seq <= 0 || next.Seq != lastSeq {
			t.Fatalf("next inbox cursor = %+v, last seq = %d", next, lastSeq)
		}
		inboxCursor = next
		if pages > 10 {
			t.Fatal("pagination did not terminate")
		}
	}
	if len(seen) != 120 || pages != 3 {
		t.Fatalf("seen = %d pages = %d, want 120 and 3", len(seen), pages)
	}

	// Outbox pagination for the sender (each message is unique via idempotency key).
	seenMessages := map[string]bool{}
	var outboxCursor *Cursor
	for {
		messages, next, err := s.ListOutbox(ctx, "user:alice", 50, outboxCursor)
		if err != nil {
			t.Fatal(err)
		}
		for _, message := range messages {
			if seenMessages[message.ID] {
				t.Fatalf("duplicate outbox message %s", message.ID)
			}
			seenMessages[message.ID] = true
		}
		if next == nil {
			break
		}
		outboxCursor = next
	}
	if len(seenMessages) != 120 {
		t.Fatalf("outbox seen = %d, want 120", len(seenMessages))
	}
}

func TestInboxIndexServesSeqPagination(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	for _, query := range []string{
		`EXPLAIN QUERY PLAN
		 SELECT d.seq, d.id FROM deliveries d
		 WHERE d.recipient_auth_sub = 'alice' AND d.deleted_at IS NULL
		   AND d.state IN ('unread', 'read') AND d.seq < 100
		 ORDER BY d.seq DESC LIMIT 51`,
		`EXPLAIN QUERY PLAN
		 SELECT d.seq, d.id FROM deliveries d
		 WHERE d.recipient_auth_sub = 'alice' AND d.deleted_at IS NULL
		 ORDER BY d.seq DESC LIMIT 51`,
	} {
		rows, err := s.db.QueryContext(ctx, query)
		if err != nil {
			t.Fatal(err)
		}
		plan := ""
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			plan += detail + "\n"
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		_ = rows.Close()
		if !strings.Contains(plan, "idx_deliveries_recipient_seq") {
			t.Fatalf("inbox plan did not use seq index: %s", plan)
		}
		if strings.Contains(plan, "TEMP B-TREE") {
			t.Fatalf("inbox plan used a temporary sort: %s", plan)
		}
	}
}

func TestRetentionGCAndTombstones(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	const day = int64(86400)
	now := int64(10000)
	input := baseSendInput(t, now, "alice")
	result, err := s.SendMessage(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	deliveryID := result.Deliveries[0].ID
	if err := s.SoftDeleteDelivery(ctx, "alice", deliveryID, now); err != nil {
		t.Fatal(err)
	}
	policy := GcPolicy{
		SoftDeleteRetentionDays: 90,
		DeliveryMaxAgeDays:      0,
		TombstoneDays:           30,
		EmailJobRetentionDays:   30,
	}
	// Just before retention: nothing purged.
	before := now + 90*day - 1
	gc, err := s.RunGC(ctx, policy, before)
	if err != nil {
		t.Fatal(err)
	}
	if gc.DeliveriesPurged != 0 || gc.MessagesPurged != 0 {
		t.Fatalf("premature purge: %+v", gc)
	}
	// At retention: delivery purged, message removed, tombstone written.
	purgeAt := now + 90*day
	gc, err = s.RunGC(ctx, policy, purgeAt)
	if err != nil {
		t.Fatal(err)
	}
	if gc.DeliveriesPurged != 1 || gc.MessagesPurged != 1 || gc.TombstonesCreated != 1 {
		t.Fatalf("gc = %+v", gc)
	}
	if message, err := s.GetMessage(ctx, result.Message.ID); err != nil || message != nil {
		t.Fatalf("message remains: %+v %v", message, err)
	}
	// Same hash inside tombstone window -> 410; different hash -> 409.
	replay := input
	replay.Now = purgeAt + 10*day
	if _, err := s.SendMessage(ctx, replay); !errors.Is(err, ErrIdempotencyExpired) {
		t.Fatalf("tombstone replay = %v, want ErrIdempotencyExpired", err)
	}
	conflict := input
	conflict.Now = purgeAt + 10*day
	conflict.Body = "changed"
	conflict.RequestHash = mustHash(t, CanonicalSendPayload{
		Recipients: input.Recipients, Kind: input.Kind, Subject: input.Subject, Body: conflict.Body,
	})
	if _, err := s.SendMessage(ctx, conflict); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("tombstone conflict = %v, want ErrIdempotencyConflict", err)
	}
	// After tombstone expiry (even before GC), a new send is allowed.
	afterExpiry := purgeAt + 30*day + 1
	replay.Now = afterExpiry
	newResult, err := s.SendMessage(ctx, replay)
	if err != nil {
		t.Fatal(err)
	}
	if newResult.Replay || newResult.Message.ID == result.Message.ID {
		t.Fatal("expired tombstone blocked a new send")
	}
	// GC removes the expired tombstone.
	gc, err = s.RunGC(ctx, policy, afterExpiry)
	if err != nil {
		t.Fatal(err)
	}
	if gc.TombstonesPurged < 1 {
		t.Fatalf("tombstones purged = %d, want >=1", gc.TombstonesPurged)
	}

	// delivery_max_age_days=0 disables automatic expiry; >0 purges all states.
	oldInput := baseSendInput(t, 20000, "bob")
	oldInput.IdempotencyKey = "old-message-key"
	// Sender principal is alice in base helper; set bob as recipient only; still fine.
	oldResult, err := s.SendMessage(ctx, oldInput)
	if err != nil {
		t.Fatal(err)
	}
	ageNow := 20000 + 40*day
	policyNoAge := policy
	gc, err = s.RunGC(ctx, policyNoAge, ageNow)
	if err != nil {
		t.Fatal(err)
	}
	if row, _ := s.GetInboxDelivery(ctx, "bob", oldResult.Deliveries[0].ID); row == nil {
		t.Fatal("delivery purged while delivery_max_age_days disabled")
	}
	policyAge := policy
	policyAge.DeliveryMaxAgeDays = 30
	gc, err = s.RunGC(ctx, policyAge, ageNow)
	if err != nil {
		t.Fatal(err)
	}
	if row, _ := s.GetInboxDelivery(ctx, "bob", oldResult.Deliveries[0].ID); row != nil {
		t.Fatal("delivery older than max age was not purged")
	}
}

func seedVerifiedAddress(t *testing.T, s *Store, authSub, address string, now int64) {
	t.Helper()
	if _, err := s.db.Exec(`INSERT INTO email_addresses
		(auth_sub, address, verified_at, verification_hash, verification_expires_at,
		 last_verification_at, created_at, updated_at)
		VALUES (?, ?, ?, NULL, NULL, NULL, ?, ?)`,
		authSub, address, now, now, now); err != nil {
		t.Fatal(err)
	}
	if err := s.SetPreference(context.Background(), authSub, true, now); err != nil {
		t.Fatal(err)
	}
}

func TestGCSkipsPendingAndSendingForwardJobs(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	const day = int64(86400)
	now := int64(1000)
	seedVerifiedAddress(t, s, "alice", "alice@example.com", now)
	input := baseSendInput(t, now, "alice")
	input.IdempotencyKey = "forward-block-key"
	input.ForwardToEmail = true
	input.EmailEnabled = true
	result, err := s.SendMessage(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.EmailJobs) != 1 || result.EmailJobs[0].State != EmailStatePending {
		t.Fatalf("forward job = %+v", result.EmailJobs)
	}
	deliveryID := result.Deliveries[0].ID
	if err := s.SoftDeleteDelivery(ctx, "alice", deliveryID, now); err != nil {
		t.Fatal(err)
	}
	policy := GcPolicy{SoftDeleteRetentionDays: 1, TombstoneDays: 30, EmailJobRetentionDays: 30}
	purgeAt := now + 2*day
	gc, err := s.RunGC(ctx, policy, purgeAt)
	if err != nil {
		t.Fatal(err)
	}
	if gc.DeliveriesPurged != 0 {
		t.Fatalf("pending job did not block purge: %+v", gc)
	}
	// Claim job -> sending still blocks.
	job, err := s.ClaimNextEmailJob(ctx, now, EmailLimits{LeaseSeconds: 120}, true)
	if err != nil || job == nil {
		t.Fatalf("claim = %+v, %v", job, err)
	}
	gc, err = s.RunGC(ctx, policy, purgeAt)
	if err != nil {
		t.Fatal(err)
	}
	if gc.DeliveriesPurged != 0 {
		t.Fatalf("sending job did not block purge: %+v", gc)
	}
	if ok, err := s.CompleteEmailJobSent(ctx, job.ID, *job.ClaimToken, purgeAt); err != nil || !ok {
		t.Fatalf("complete = %v, %v", ok, err)
	}
	gc, err = s.RunGC(ctx, policy, purgeAt)
	if err != nil {
		t.Fatal(err)
	}
	if gc.DeliveriesPurged != 1 || gc.MessagesPurged != 1 {
		t.Fatalf("terminal job should allow purge: %+v", gc)
	}
}

func TestAddressLifecycleAndVerificationJobs(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	now := int64(5000)
	address, job, err := s.UpsertAddressAndEnqueueVerification(ctx, AddressUpsertInput{
		AuthSub:          "alice",
		Address:          "alice@example.com",
		VerificationHash: "hash-one",
		VerificationURL:  "https://app.example/confirm?token=t1",
		Now:              now,
		ExpiresAt:        now + 3600,
		CooldownSeconds:  60,
	})
	if err != nil {
		t.Fatal(err)
	}
	if address.VerifiedAt != nil || address.VerificationHash == nil || *address.VerificationHash != "hash-one" {
		t.Fatalf("address = %+v", address)
	}
	if job.Purpose != EmailPurposeVerification || job.State != EmailStatePending || job.VerificationURL == nil {
		t.Fatalf("verification job = %+v", job)
	}
	// Cooldown rejects a resend without changing the row and returns retry seconds.
	if _, _, err := s.UpsertAddressAndEnqueueVerification(ctx, AddressUpsertInput{
		AuthSub: "alice", Address: "alice2@example.com", VerificationHash: "hash-two",
		VerificationURL: "https://app.example/confirm?token=t2", Now: now + 10,
		ExpiresAt: now + 3610, CooldownSeconds: 60,
	}); err == nil {
		t.Fatal("cooldown accepted resend")
	} else {
		var cool *CooldownError
		if !errors.As(err, &cool) || cool.RetryAfter != 50 {
			t.Fatalf("cooldown error = %v", err)
		}
	}
	if current, _ := s.GetAddress(ctx, "alice"); current == nil || current.Address != "alice@example.com" {
		t.Fatalf("cooldown changed address: %+v", current)
	}

	// Confirmation is bound to subject, unexpired, and single-use.
	if ok, err := s.ConfirmAddress(ctx, "bob", "hash-one", now+10); err != nil || ok {
		t.Fatalf("cross-subject confirm = %v %v", ok, err)
	}
	if ok, err := s.ConfirmAddress(ctx, "alice", "wrong", now+10); err != nil || ok {
		t.Fatalf("wrong hash confirm = %v %v", ok, err)
	}
	if ok, err := s.ConfirmAddress(ctx, "alice", "hash-one", now+3600); err != nil || ok {
		t.Fatalf("expired confirm = %v %v", ok, err)
	}
	if ok, err := s.ConfirmAddress(ctx, "alice", "hash-one", now+100); err != nil || !ok {
		t.Fatalf("valid confirm = %v %v", ok, err)
	}
	if ok, err := s.ConfirmAddress(ctx, "alice", "hash-one", now+101); err != nil || ok {
		t.Fatalf("reused confirm = %v %v", ok, err)
	}
	verified, err := s.GetAddress(ctx, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if verified.VerifiedAt == nil || *verified.VerifiedAt != now+100 || verified.VerificationHash != nil {
		t.Fatalf("verified address = %+v", verified)
	}

	// Replacement at cooldown expiry resets verification and skips older pending verification jobs.
	second, secondJob, err := s.UpsertAddressAndEnqueueVerification(ctx, AddressUpsertInput{
		AuthSub: "alice", Address: "new@example.com", VerificationHash: "hash-new",
		VerificationURL: "https://app.example/confirm?token=new", Now: now + 70,
		ExpiresAt: now + 3670, CooldownSeconds: 60,
	})
	if err != nil {
		t.Fatal(err)
	}
	if second.VerifiedAt != nil || second.Address != "new@example.com" || second.VerificationHash == nil || *second.VerificationHash != "hash-new" {
		t.Fatalf("replaced address = %+v", second)
	}
	oldJob, err := s.GetEmailJob(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if oldJob.State != EmailStateSkipped || oldJob.SkipReason == nil || *oldJob.SkipReason != "address_changed" {
		t.Fatalf("old verification job = %+v", oldJob)
	}
	if secondJob.State != EmailStatePending {
		t.Fatalf("new verification job = %+v", secondJob)
	}

	// Preference persistence.
	if forward, err := s.GetPreference(ctx, "alice"); err != nil || forward {
		t.Fatalf("default preference = %v, %v", forward, err)
	}
	if err := s.SetPreference(ctx, "alice", true, now+80); err != nil {
		t.Fatal(err)
	}
	if forward, err := s.GetPreference(ctx, "alice"); err != nil || !forward {
		t.Fatalf("set preference = %v, %v", forward, err)
	}
	removed, err := s.RemoveAddress(ctx, "alice")
	if err != nil || !removed {
		t.Fatalf("remove = %v, %v", removed, err)
	}
	if removed, err := s.RemoveAddress(ctx, "alice"); err != nil || removed {
		t.Fatalf("second remove = %v, %v", removed, err)
	}
	if current, _ := s.GetAddress(ctx, "alice"); current != nil {
		t.Fatalf("removed address remains: %+v", current)
	}

	// Expired verification hash is cleared by GC while the address stays unverified.
	expiring, _, err := s.UpsertAddressAndEnqueueVerification(ctx, AddressUpsertInput{
		AuthSub: "carol", Address: "carol@example.com", VerificationHash: "hash-carol",
		VerificationURL: "https://app.example/confirm?token=carol", Now: now,
		ExpiresAt: now + 10, CooldownSeconds: 0,
	})
	if err != nil {
		t.Fatal(err)
	}
	if expiring.VerificationHash == nil {
		t.Fatal("expected verification hash")
	}
	gc, err := s.RunGC(ctx, GcPolicy{SoftDeleteRetentionDays: 90, TombstoneDays: 30, EmailJobRetentionDays: 30}, now+11)
	if err != nil {
		t.Fatal(err)
	}
	if gc.VerificationHashesCleared < 1 {
		t.Fatalf("verification hashes cleared = %d", gc.VerificationHashesCleared)
	}
	carol, _ := s.GetAddress(ctx, "carol")
	if carol == nil || carol.VerificationHash != nil || carol.VerifiedAt != nil {
		t.Fatalf("cleared address = %+v", carol)
	}
}

func TestEmailJobClaimCASReclaimRetryAndSkip(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	now := int64(1000)
	_, job, err := s.UpsertAddressAndEnqueueVerification(ctx, AddressUpsertInput{
		AuthSub: "alice", Address: "alice@example.com", VerificationHash: "hash",
		VerificationURL: "https://app.example/confirm?token=t", Now: now,
		ExpiresAt: now + 3600,
	})
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := s.ClaimNextEmailJob(ctx, now, EmailLimits{LeaseSeconds: 120}, true)
	if err != nil || claimed == nil {
		t.Fatalf("claim = %+v, %v", claimed, err)
	}
	if claimed.ID != job.ID || claimed.State != EmailStateSending || claimed.Attempts != 1 ||
		claimed.ClaimToken == nil || *claimed.ClaimToken == "" || claimed.LeasedUntil == nil ||
		*claimed.LeasedUntil != now+120 {
		t.Fatalf("claimed job = %+v", claimed)
	}
	if again, err := s.ClaimNextEmailJob(ctx, now, EmailLimits{LeaseSeconds: 120}, true); err != nil || again != nil {
		t.Fatalf("second claim while sending = %+v, %v", again, err)
	}
	if ok, err := s.CompleteEmailJobSent(ctx, claimed.ID, "wrong-token", now+5); err != nil || ok {
		t.Fatalf("wrong token complete = %v, %v", ok, err)
	}
	if _, err := s.RetryOrFailEmailJob(ctx, claimed.ID, "wrong-token", "timeout", 1, 5, now+30, now+5); !errors.Is(err, ErrClaimLost) {
		t.Fatalf("wrong token retry = %v, want ErrClaimLost", err)
	}
	// Lease reclaim happens only after expiry.
	if n, err := s.ReclaimExpiredEmailJobs(ctx, now+119); err != nil || n != 0 {
		t.Fatalf("early reclaim = %d, %v", n, err)
	}
	if n, err := s.ReclaimExpiredEmailJobs(ctx, now+120); err != nil || n != 1 {
		t.Fatalf("reclaim = %d, %v", n, err)
	}
	reclaimed, err := s.GetEmailJob(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if reclaimed.State != EmailStatePending || reclaimed.ClaimToken != nil || reclaimed.LeasedUntil != nil ||
		reclaimed.NextAttemptAt == nil || *reclaimed.NextAttemptAt != now+120 {
		t.Fatalf("reclaimed = %+v", reclaimed)
	}
	// Stale original token is discarded after reclaim.
	if ok, err := s.CompleteEmailJobSent(ctx, claimed.ID, *claimed.ClaimToken, now+121); err != nil || ok {
		t.Fatalf("stale complete = %v, %v", ok, err)
	}
	// Re-claim increments attempts, then transient failure schedules backoff.
	second, err := s.ClaimNextEmailJob(ctx, now+120, EmailLimits{LeaseSeconds: 120}, true)
	if err != nil || second == nil || second.Attempts != 2 {
		t.Fatalf("second claim = %+v, %v", second, err)
	}
	state, err := s.RetryOrFailEmailJob(ctx, second.ID, *second.ClaimToken, "timeout", second.Attempts, 3, now+150, now+125)
	if err != nil || state != EmailStatePending {
		t.Fatalf("transient retry = %q, %v", state, err)
	}
	if early, err := s.ClaimNextEmailJob(ctx, now+149, EmailLimits{LeaseSeconds: 120}, true); err != nil || early != nil {
		t.Fatalf("early claim = %+v, %v", early, err)
	}
	third, err := s.ClaimNextEmailJob(ctx, now+150, EmailLimits{LeaseSeconds: 120}, true)
	if err != nil || third == nil || third.Attempts != 3 || third.LastError == nil || *third.LastError != "timeout" {
		t.Fatalf("third claim = %+v, %v", third, err)
	}
	state, err = s.RetryOrFailEmailJob(ctx, third.ID, *third.ClaimToken, "smtp_550", third.Attempts, 3, 0, now+155)
	if err != nil || state != EmailStateFailed {
		t.Fatalf("exhausted failure = %q, %v", state, err)
	}
	// Admin retry only from failed and resets attempts/error/backoff.
	if _, err := s.RetryFailedEmailJob(ctx, "missing-job", now+160); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing retry = %v", err)
	}
	retried, err := s.RetryFailedEmailJob(ctx, job.ID, now+160)
	if err != nil {
		t.Fatal(err)
	}
	if retried.State != EmailStatePending || retried.Attempts != 0 || retried.LastError != nil ||
		retried.NextAttemptAt == nil || *retried.NextAttemptAt != now+160 {
		t.Fatalf("admin retry = %+v", retried)
	}
	if _, err := s.RetryFailedEmailJob(ctx, job.ID, now+161); !errors.Is(err, ErrInvalidEmailState) {
		t.Fatalf("retry pending = %v, want ErrInvalidEmailState", err)
	}

	// Address mutation between enqueue and claim skips pending forward jobs.
	cases := []struct {
		name   string
		mutate func(t *testing.T, subject string)
		reason string
	}{
		{
			name: "address replaced",
			mutate: func(t *testing.T, subject string) {
				t.Helper()
				if _, err := s.db.Exec(`UPDATE email_addresses SET address = 'other@example.com', verified_at = NULL WHERE auth_sub = ?`, subject); err != nil {
					t.Fatal(err)
				}
			},
			reason: "address_changed",
		},
		{
			name: "address unverified",
			mutate: func(t *testing.T, subject string) {
				t.Helper()
				if _, err := s.db.Exec(`UPDATE email_addresses SET verified_at = NULL WHERE auth_sub = ?`, subject); err != nil {
					t.Fatal(err)
				}
			},
			reason: "no_verified_address",
		},
		{
			name: "preference disabled",
			mutate: func(t *testing.T, subject string) {
				t.Helper()
				if err := s.SetPreference(ctx, subject, false, now); err != nil {
					t.Fatal(err)
				}
			},
			reason: "forwarding_disabled",
		},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			subject := fmt.Sprintf("bob%d", i)
			seedVerifiedAddress(t, s, subject, subject+"@example.com", now)
			input := baseSendInput(t, now, subject)
			input.IdempotencyKey = fmt.Sprintf("skip-test-key-%d", i)
			input.ForwardToEmail = true
			input.EmailEnabled = true
			result, err := s.SendMessage(ctx, input)
			if err != nil {
				t.Fatal(err)
			}
			if len(result.EmailJobs) != 1 {
				t.Fatalf("jobs = %+v", result.EmailJobs)
			}
			tc.mutate(t, subject)
			claimedJob, err := s.ClaimNextEmailJob(ctx, now, EmailLimits{LeaseSeconds: 120}, true)
			if err != nil {
				t.Fatal(err)
			}
			if claimedJob != nil {
				t.Fatalf("mutated job was claimed: %+v", claimedJob)
			}
			stored, err := s.GetEmailJob(ctx, result.EmailJobs[0].ID)
			if err != nil {
				t.Fatal(err)
			}
			if stored.State != EmailStateSkipped || stored.SkipReason == nil || *stored.SkipReason != tc.reason {
				t.Fatalf("skipped job = %+v, want reason %s", stored, tc.reason)
			}
		})
	}

	// Address mutation between enqueue and send is caught at claim time too.
	t.Run("pending verification skipped after replacement", func(t *testing.T) {
		_, verifyJob, err := s.UpsertAddressAndEnqueueVerification(ctx, AddressUpsertInput{
			AuthSub: "replace-me", Address: "old@example.com", VerificationHash: "hash-old",
			VerificationURL: "https://app.example/confirm?token=old", Now: now,
			ExpiresAt: now + 3600, CooldownSeconds: 0,
		})
		if err != nil {
			t.Fatal(err)
		}
		_, newJob, err := s.UpsertAddressAndEnqueueVerification(ctx, AddressUpsertInput{
			AuthSub: "replace-me", Address: "new@example.com", VerificationHash: "hash-new",
			VerificationURL: "https://app.example/confirm?token=new", Now: now + 1,
			ExpiresAt: now + 3601, CooldownSeconds: 0,
		})
		if err != nil {
			t.Fatal(err)
		}
		oldStored, _ := s.GetEmailJob(ctx, verifyJob.ID)
		if oldStored.State != EmailStateSkipped || oldStored.SkipReason == nil ||
			*oldStored.SkipReason != "address_changed" {
			t.Fatalf("old verification job = %+v", oldStored)
		}
		claimedJob, err := s.ClaimNextEmailJob(ctx, now+1, EmailLimits{LeaseSeconds: 120}, true)
		if err != nil || claimedJob == nil || claimedJob.ID != newJob.ID {
			t.Fatalf("claim after replacement = %+v, %v", claimedJob, err)
		}
	})

	// Concurrent confirmation of one token succeeds exactly once.
	t.Run("concurrent single-use confirmation", func(t *testing.T) {
		const contenders = 8
		other := openTestStore(t)
		_, confirmJob, err := other.UpsertAddressAndEnqueueVerification(ctx, AddressUpsertInput{
			AuthSub: "dana", Address: "dana@example.com", VerificationHash: "hash-dana",
			VerificationURL: "https://app.example/confirm?token=dana", Now: now,
			ExpiresAt: now + 3600, CooldownSeconds: 0,
		})
		if err != nil || confirmJob == nil {
			t.Fatalf("enqueue = %v %v", confirmJob, err)
		}
		results := make(chan bool, contenders)
		var start sync.WaitGroup
		start.Add(1)
		for i := 0; i < contenders; i++ {
			go func() {
				start.Wait()
				ok, err := other.ConfirmAddress(ctx, "dana", "hash-dana", now+1)
				if err != nil {
					t.Errorf("confirm: %v", err)
				}
				results <- ok
			}()
		}
		start.Done()
		successes := 0
		for i := 0; i < contenders; i++ {
			if <-results {
				successes++
			}
		}
		if successes != 1 {
			t.Fatalf("concurrent confirmations succeeded = %d, want 1", successes)
		}
		address, err := other.GetAddress(ctx, "dana")
		if err != nil || address == nil || address.VerifiedAt == nil || address.VerificationHash != nil {
			t.Fatalf("confirmed address = %+v, %v", address, err)
		}
	})

	// Expired verification jobs are skipped before sending an unusable link.
	t.Run("expired verification skipped", func(t *testing.T) {
		_, expiredJob, err := s.UpsertAddressAndEnqueueVerification(ctx, AddressUpsertInput{
			AuthSub: "expiring", Address: "expiring@example.com", VerificationHash: "hash-expiring",
			VerificationURL: "https://app.example/confirm?token=expired", Now: now,
			ExpiresAt: now + 10, CooldownSeconds: 0,
		})
		if err != nil {
			t.Fatal(err)
		}
		claimedJob, err := s.ClaimNextEmailJob(ctx, now+10, EmailLimits{LeaseSeconds: 120}, true)
		if err != nil || claimedJob != nil {
			t.Fatalf("expired verification claim = %+v, %v", claimedJob, err)
		}
		stored, err := s.GetEmailJob(ctx, expiredJob.ID)
		if err != nil {
			t.Fatal(err)
		}
		if stored.State != EmailStateSkipped || stored.SkipReason == nil ||
			*stored.SkipReason != "address_changed" {
			t.Fatalf("expired verification job = %+v", stored)
		}
	})

	// Email disabled skips pending jobs too.
	subject := "dave"
	seedVerifiedAddress(t, s, subject, "dave@example.com", now)
	input := baseSendInput(t, now, subject)
	input.IdempotencyKey = "skip-email-disabled"
	input.ForwardToEmail = true
	input.EmailEnabled = true
	result, err := s.SendMessage(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	if claimedJob, err := s.ClaimNextEmailJob(ctx, now, EmailLimits{}, false); err != nil || claimedJob != nil {
		t.Fatalf("claim with email disabled = %+v, %v", claimedJob, err)
	}
	stored, _ := s.GetEmailJob(ctx, result.EmailJobs[0].ID)
	if stored.State != EmailStateSkipped || stored.SkipReason == nil || *stored.SkipReason != "email_disabled" {
		t.Fatalf("email disabled job = %+v", stored)
	}
}

func TestClaimEmailRateCapsAndTerminalRetention(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	now := int64(4000)
	// Create three verification jobs; complete one to seed rate history.
	for i, subject := range []string{"alice", "bob", "carol"} {
		if _, _, err := s.UpsertAddressAndEnqueueVerification(ctx, AddressUpsertInput{
			AuthSub: subject, Address: subject + "@example.com", VerificationHash: "hash",
			VerificationURL: "https://app.example/confirm?token=x", Now: now + int64(i),
			ExpiresAt: now + 3600,
		}); err != nil {
			t.Fatal(err)
		}
	}
	first, err := s.ClaimNextEmailJob(ctx, now+10, EmailLimits{GlobalPerMinute: 0, PerRecipientPerHour: 0}, true)
	if err != nil || first == nil {
		t.Fatalf("claim first = %+v, %v", first, err)
	}
	if ok, err := s.CompleteEmailJobSent(ctx, first.ID, *first.ClaimToken, now+10); err != nil || !ok {
		t.Fatalf("complete = %v, %v", ok, err)
	}
	// Global cap of 1 defers the next job within the same minute.
	if deferred, err := s.ClaimNextEmailJob(ctx, now+20, EmailLimits{GlobalPerMinute: 1, PerRecipientPerHour: 0}, true); err != nil || deferred != nil {
		t.Fatalf("global cap allowed = %+v, %v", deferred, err)
	}
	// After a minute, per-recipient cap can still defer a second job for the same subject.
	second, err := s.ClaimNextEmailJob(ctx, now+71, EmailLimits{GlobalPerMinute: 0, PerRecipientPerHour: 1}, true)
	if err != nil || second == nil {
		t.Fatalf("claim second = %+v, %v", second, err)
	}
	// second belongs to a different subject than first; complete it and add a same-subject job
	// by retrying the admin path? Simpler: directly verify sent_at cap with a new job below.
	if ok, err := s.CompleteEmailJobSent(ctx, second.ID, *second.ClaimToken, now+71); err != nil || !ok {
		t.Fatalf("complete second = %v, %v", ok, err)
	}
	// Third job still pending; global cap blocks at now+72 but allows after window.
	if deferred, err := s.ClaimNextEmailJob(ctx, now+72, EmailLimits{GlobalPerMinute: 1, PerRecipientPerHour: 0}, true); err != nil || deferred != nil {
		t.Fatalf("global cap second window = %+v, %v", deferred, err)
	}
	third, err := s.ClaimNextEmailJob(ctx, now+131, EmailLimits{GlobalPerMinute: 0, PerRecipientPerHour: 0}, true)
	if err != nil || third == nil {
		t.Fatalf("claim third = %+v, %v", third, err)
	}
	if ok, err := s.CompleteEmailJobSent(ctx, third.ID, *third.ClaimToken, now+131); err != nil || !ok {
		t.Fatalf("complete third = %v, %v", ok, err)
	}

	// Per-recipient cap: create a job for alice and verify cap uses sent jobs for alice.
	if _, _, err := s.UpsertAddressAndEnqueueVerification(ctx, AddressUpsertInput{
		AuthSub: "alice", Address: "alice@example.com", VerificationHash: "hash2",
		VerificationURL: "https://app.example/confirm?token=y", Now: now + 200,
		ExpiresAt: now + 5000,
	}); err != nil {
		t.Fatal(err)
	}
	if deferred, err := s.ClaimNextEmailJob(ctx, now+200, EmailLimits{PerRecipientPerHour: 1}, true); err != nil || deferred != nil {
		t.Fatalf("per-recipient cap allowed = %+v, %v", deferred, err)
	}
	// After an hour from the first sent job (now+10), the same subject is eligible.
	if allowed, err := s.ClaimNextEmailJob(ctx, now+3611, EmailLimits{PerRecipientPerHour: 1}, true); err != nil || allowed == nil {
		t.Fatalf("per-recipient after hour = %+v, %v", allowed, err)
	}

	// Terminal job retention deletes old sent/failed/skipped jobs, never pending/sending.
	policy := GcPolicy{SoftDeleteRetentionDays: 90, TombstoneDays: 30, EmailJobRetentionDays: 1}
	gc, err := s.RunGC(ctx, policy, now+3*86400)
	if err != nil {
		t.Fatal(err)
	}
	if gc.EmailJobsPurged < 3 {
		t.Fatalf("terminal jobs purged = %d, want >= 3", gc.EmailJobsPurged)
	}
	// The job claimed at now+3611 is pending? Actually it was returned claimed (sending); must not be deleted.
	var remaining int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM email_jobs WHERE state IN ('pending','sending')`).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining < 1 {
		t.Fatal("pending/sending jobs were deleted by retention")
	}
}

func TestStatsSnapshot(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	result, err := s.SendMessage(ctx, baseSendInput(t, 100, "alice", "bob"))
	if err != nil {
		t.Fatal(err)
	}
	byRecipient := map[string]string{}
	for _, delivery := range result.Deliveries {
		byRecipient[delivery.RecipientAuthSub] = delivery.ID
	}
	if err := s.SoftDeleteDelivery(ctx, "bob", byRecipient["bob"], 101); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateInboxState(ctx, "alice", byRecipient["alice"], DeliveryStateRead, 102); err != nil {
		t.Fatal(err)
	}
	snapshot, err := s.Stats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Messages != 1 || snapshot.Deliveries != 2 || snapshot.Read != 1 ||
		snapshot.SoftDeleted != 1 || snapshot.Unread != 0 {
		t.Fatalf("snapshot = %+v", snapshot)
	}
}

// Ensure json import used for raw data test coverage.
var _ = json.RawMessage(`{}`)
