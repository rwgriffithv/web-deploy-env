package store

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

const testSourceApp = "app-client"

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

func ptrString(v string) *string { return &v }

func opaqueEnvelope(raw string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

func sendHash(t *testing.T, payload MessageSendHashPayload) string {
	t.Helper()
	hash, err := MessageSendRequestHash(payload)
	if err != nil {
		t.Fatal(err)
	}
	return hash
}

func serviceSendInput(t *testing.T, recipients []string, key string, now int64) SendInput {
	t.Helper()
	envelope := opaqueEnvelope(`{"body":"hello"}`)
	hash := sendHash(t, MessageSendHashPayload{
		SourceApp: testSourceApp, Recipients: recipients,
		ContentProtection: ContentProtectionPlaintext,
		ContentEnvelope:   envelope,
	})
	return SendInput{
		SourceApp:         testSourceApp,
		SenderPrincipal:   "service:app-client",
		SenderKind:        SenderKindService,
		ContentProtection: ContentProtectionPlaintext,
		ContentEnvelope:   envelope,
		RequestHash:       hash,
		IdempotencyKey:    key,
		Recipients:        recipients,
		Now:               now,
	}
}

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
	if version != SchemaVersion || SchemaVersion != 1 {
		t.Fatalf("user_version = %d, want 1", version)
	}
	var journal string
	if err := s.db.QueryRow("PRAGMA journal_mode").Scan(&journal); err != nil || journal != "wal" {
		t.Fatalf("journal_mode = %q, %v", journal, err)
	}
	var foreignKeys int
	if err := s.db.QueryRow("PRAGMA foreign_keys").Scan(&foreignKeys); err != nil || foreignKeys != 1 {
		t.Fatalf("foreign_keys = %d, %v", foreignKeys, err)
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
	if len(seen) != 14 {
		t.Fatalf("table count = %d, want 14: %v", len(seen), seen)
	}
	for _, table := range expectedTables {
		ddl, ok := seen[table]
		if !ok {
			t.Fatalf("missing table %s", table)
		}
		if !strings.Contains(strings.ToUpper(ddl), "STRICT") {
			t.Fatalf("table %s is not STRICT: %s", table, ddl)
		}
	}
	for _, forbidden := range []string{"content_kind", "content_subject", "content_body", "content_digest", "forward_to_email", "notify_by_email", "direct_key"} {
		for table, ddl := range seen {
			if strings.Contains(ddl, forbidden) {
				t.Fatalf("table %s retained removed column %s: %s", table, forbidden, ddl)
			}
		}
	}
	if !strings.Contains(seen["messages"], "seq INTEGER PRIMARY KEY AUTOINCREMENT") ||
		!strings.Contains(seen["messages"], "id TEXT NOT NULL UNIQUE") ||
		!strings.Contains(seen["threads"], "root_message_id TEXT NOT NULL UNIQUE") ||
		strings.Contains(seen["threads"], "ON DELETE SET NULL") {
		t.Fatalf("messages/threads shape mismatch:\n%s\n%s", seen["messages"], seen["threads"])
	}
	for _, index := range []string{"idx_messages_group_seq", "idx_messages_thread_seq", "uq_groups_source_creator_client", "uq_email_jobs_notification_delivery"} {
		var found string
		if err := s.db.QueryRow(`SELECT sql FROM sqlite_master WHERE type='index' AND name=?`, index).Scan(&found); err != nil {
			t.Fatalf("missing index %s: %v", index, err)
		}
	}
	// Schema CHECKs reject malformed rows.
	inserts := []string{
		`INSERT INTO messages (id, source_app, sender_principal, sender_kind, content_protection, content_envelope, request_hash, idempotency_key, created_at, recipient_limit)
		 VALUES ('m', 'a', 'service:a', 'service', 'webapp', 'abc', '` + strings.Repeat("a", 64) + `', 'idempotency-key', 1, 1)`,
		`INSERT INTO messages (id, source_app, sender_principal, sender_kind, content_protection, content_envelope, request_hash, idempotency_key, created_at, recipient_limit)
		 VALUES ('m', 'a', 'service:a', 'service', 'plaintext', 'bad=', '` + strings.Repeat("a", 64) + `', 'idempotency-key', 1, 1)`,
		`INSERT INTO messages (id, source_app, sender_principal, sender_kind, sender_auth_sub, sender_display_name, content_protection, content_envelope, request_hash, idempotency_key, created_at, recipient_limit)
		 VALUES ('m', 'a', 'user:a', 'user', 'a', ' name', 'plaintext', 'abc', '` + strings.Repeat("a", 64) + `', 'idempotency-key', 1, 1)`,
		`INSERT INTO messages (id, source_app, sender_principal, sender_kind, content_protection, content_envelope, notification_path, request_hash, idempotency_key, created_at, recipient_limit)
		 VALUES ('m', 'a', 'service:a', 'service', 'plaintext', 'abc', '//evil', '` + strings.Repeat("a", 64) + `', 'idempotency-key', 1, 1)`,
		`INSERT INTO groups (id, source_app, label, kind, display_name, content_protection, post_policy, member_visibility, member_limit, membership_version, created_by_auth_sub, created_at, updated_at)
		 VALUES ('g', 'a', 'ops', 'room', ' ', 'plaintext', 'members', 'members', 10, 1, 'a', 1, 1)`,
		`INSERT INTO groups (id, source_app, label, kind, display_name, content_protection, post_policy, member_visibility, member_limit, membership_version, created_by_auth_sub, client_key, created_at, updated_at)
		 VALUES ('g', 'a', 'ops', 'room', 'Ops', 'plaintext', 'members', 'members', 10, 1, 'a', 'key', 1, 1)`,
		`INSERT INTO email_preferences (auth_sub, muted_direct, updated_at) VALUES ('a', '["x y"]', 1)`,
		`INSERT INTO email_jobs (id, purpose, auth_sub, to_address, state, created_at, updated_at)
		 VALUES ('j', 'forward', 'a', 'a@example.com', 'pending', 1, 1)`,
		`INSERT INTO deliveries (id, message_id, recipient_auth_sub, state, created_at, updated_at)
		 VALUES ('d', 'missing', 'a', 'unread', 1, 1)`,
	}
	for i, statement := range inserts {
		if _, err := s.db.Exec(statement); err == nil {
			t.Fatalf("malformed insert %d accepted: %s", i, statement)
		}
	}
	_ = s.Close()

	badVersionPath := filepath.Join(t.TempDir(), "v2.db")
	raw, err := sql.Open("sqlite", badVersionPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec("PRAGMA user_version = 2"); err != nil {
		t.Fatal(err)
	}
	_ = raw.Close()
	if _, err := Open(badVersionPath); err == nil || !strings.Contains(err.Error(), "delete and recreate") {
		t.Fatalf("wrong user_version error = %v", err)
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
	if _, err := Open(extraPath); err == nil || !strings.Contains(err.Error(), "delete and recreate") {
		t.Fatalf("extra table error = %v", err)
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
	if _, err := Open(legacyPath); err == nil || !strings.Contains(err.Error(), "delete and recreate") {
		t.Fatalf("legacy table error = %v", err)
	}
}

func TestSendReplayConflictAndScope(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	input := serviceSendInput(t, []string{"bob", "alice"}, "service-send-key", 1000)
	first, err := s.SendMessage(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	if first.Replay || len(first.Deliveries) != 2 || first.Message.ID == "" ||
		first.Message.SenderKind != SenderKindService || first.Message.SenderAuthSub != nil ||
		first.Message.SenderPrincipal != "service:app-client" {
		t.Fatalf("unexpected first send: %+v", first)
	}
	replay, err := s.SendMessage(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	if !replay.Replay || replay.Message.ID != first.Message.ID ||
		replay.Deliveries[0].ID != first.Deliveries[0].ID {
		t.Fatalf("replay mismatch: %+v", replay)
	}
	changed := input
	changed.ContentEnvelope = opaqueEnvelope(`{"body":"different"}`)
	changed.RequestHash = sendHash(t, MessageSendHashPayload{
		SourceApp: testSourceApp, Recipients: input.Recipients,
		ContentProtection: ContentProtectionPlaintext,
		ContentEnvelope:   changed.ContentEnvelope,
	})
	if _, err := s.SendMessage(ctx, changed); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("changed hash error = %v, want conflict", err)
	}
	crossPrincipal := input
	crossPrincipal.SenderPrincipal = "service:other"
	otherResult, err := s.SendMessage(ctx, crossPrincipal)
	if err != nil {
		t.Fatal(err)
	}
	if otherResult.Replay || otherResult.Message.ID == first.Message.ID {
		t.Fatal("different principal reused another sender's message")
	}
	otherApp := input
	otherApp.SourceApp = "other-client"
	otherApp.SenderPrincipal = "service:other-client"
	otherAppResult, err := s.SendMessage(ctx, otherApp)
	if err != nil || otherAppResult.Replay {
		t.Fatalf("other app send = %+v, %v", otherAppResult, err)
	}

	invalid := []SendInput{
		func() SendInput { v := input; v.IdempotencyKey = "short"; return v }(),
		func() SendInput { v := input; v.Recipients = nil; v.IdempotencyKey = "no-recipients"; return v }(),
		func() SendInput {
			v := input
			v.Recipients = []string{"bob", "bob"}
			v.IdempotencyKey = "duplicate-recipient"
			return v
		}(),
		func() SendInput {
			v := input
			v.Recipients = []string{"bad recipient"}
			v.IdempotencyKey = "bad-recipient"
			return v
		}(),
		func() SendInput {
			v := input
			v.SenderAuthSub = ptrString("alice")
			v.IdempotencyKey = "user-auth-service"
			return v
		}(),
		func() SendInput {
			v := input
			v.SenderDisplayName = ptrString("Service")
			v.IdempotencyKey = "service-display"
			return v
		}(),
		func() SendInput {
			v := input
			v.ContentProtection = ContentProtectionManaged
			v.IdempotencyKey = "managed-service"
			return v
		}(),
		func() SendInput { v := input; v.ContentEnvelope = "bad="; v.IdempotencyKey = "bad-envelope"; return v }(),
		func() SendInput {
			v := input
			v.NotificationPath = ptrString("https://evil.example")
			v.IdempotencyKey = "bad-path"
			return v
		}(),
	}
	for i, in := range invalid {
		if _, err := s.SendMessage(ctx, in); err == nil {
			t.Fatalf("invalid send %d accepted", i)
		}
	}

	// Service sends create completed explicit fanout/audience rows for admin discovery.
	job, err := s.GetFanoutJob(ctx, first.Message.ID)
	if err != nil || job == nil || job.State != FanoutStateComplete || job.AudienceKind != AudienceKindExplicit ||
		job.TargetCount != 2 || job.DeliveredCount != 2 || job.GroupID != "" || job.MembershipVersion != 0 {
		t.Fatalf("service fanout job = %+v, %v", job, err)
	}
	adminJobs, _, err := s.ListFanoutJobs(ctx, "", 10, nil)
	if err != nil || len(adminJobs) != 3 {
		t.Fatalf("admin fanout list = %+v, %v", adminJobs, err)
	}
	audience, err := s.GetAudience(ctx, testSourceApp, "service:api", job.AudienceID)
	if err != nil || audience.Kind != AudienceKindExplicit || audience.State != AudienceStateSent ||
		audience.TargetCount == nil || *audience.TargetCount != 2 || audience.MessageID == nil || *audience.MessageID != first.Message.ID {
		t.Fatalf("service audience = %+v, %v", audience, err)
	}
}

func TestInboxTransitionMatrixAndSoftDelete(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	input := serviceSendInput(t, []string{"alice", "bob"}, "inbox-key-1", 1000)
	sent, err := s.SendMessage(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	var aliceDelivery Delivery
	for _, delivery := range sent.Deliveries {
		if delivery.RecipientAuthSub == "alice" {
			aliceDelivery = delivery
		}
	}
	if aliceDelivery.ID == "" || aliceDelivery.State != DeliveryStateUnread {
		t.Fatalf("alice delivery = %+v", aliceDelivery)
	}
	if row, err := s.GetInboxDelivery(ctx, "bob", aliceDelivery.ID); err != nil || row != nil {
		t.Fatalf("cross-recipient inbox read = %+v, %v", row, err)
	}
	row, err := s.GetInboxDelivery(ctx, "alice", aliceDelivery.ID)
	if err != nil || row == nil || row.Message.ID != sent.Message.ID || row.Delivery.ID != aliceDelivery.ID {
		t.Fatalf("alice inbox row = %+v, %v", row, err)
	}
	updated, err := s.UpdateInboxState(ctx, "alice", aliceDelivery.ID, DeliveryStateRead, 1100)
	if err != nil || updated.State != DeliveryStateRead || updated.ReadAt == nil || *updated.ReadAt != 1100 || updated.ArchivedAt != nil {
		t.Fatalf("read transition = %+v, %v", updated, err)
	}
	if _, err := s.UpdateInboxState(ctx, "alice", aliceDelivery.ID, DeliveryStateRead, 1200); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("read->read error = %v", err)
	}
	updated, err = s.UpdateInboxState(ctx, "alice", aliceDelivery.ID, DeliveryStateArchived, 1300)
	if err != nil || updated.State != DeliveryStateArchived || updated.ArchivedAt == nil || *updated.ArchivedAt != 1300 || updated.ReadAt == nil {
		t.Fatalf("archive transition = %+v, %v", updated, err)
	}
	updated, err = s.UpdateInboxState(ctx, "alice", aliceDelivery.ID, DeliveryStateUnread, 1400)
	if err != nil || updated.State != DeliveryStateUnread || updated.ReadAt != nil || updated.ArchivedAt != nil {
		t.Fatalf("unread transition = %+v, %v", updated, err)
	}
	updated, err = s.UpdateInboxState(ctx, "alice", aliceDelivery.ID, DeliveryStateArchived, 1500)
	if err != nil || updated.State != DeliveryStateArchived {
		t.Fatalf("archive from unread = %+v, %v", updated, err)
	}
	updated, err = s.UpdateInboxState(ctx, "alice", aliceDelivery.ID, DeliveryStateRead, 1600)
	if err != nil || updated.State != DeliveryStateRead || updated.ArchivedAt != nil || updated.ReadAt == nil || *updated.ReadAt != 1600 {
		t.Fatalf("reopen read transition = %+v, %v", updated, err)
	}
	if _, err := s.UpdateInboxState(ctx, "alice", aliceDelivery.ID, "deleted", 1700); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("invalid target error = %v", err)
	}
	if _, err := s.UpdateInboxState(ctx, "bob", aliceDelivery.ID, DeliveryStateRead, 1700); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-recipient update error = %v", err)
	}
	if err := s.SoftDeleteDelivery(ctx, "bob", aliceDelivery.ID, 1800); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-recipient delete error = %v", err)
	}
	if err := s.SoftDeleteDelivery(ctx, "alice", aliceDelivery.ID, 1800); err != nil {
		t.Fatal(err)
	}
	if err := s.SoftDeleteDelivery(ctx, "alice", aliceDelivery.ID, 1900); !errors.Is(err, ErrNotFound) {
		t.Fatalf("repeat delete error = %v", err)
	}
	if row, err := s.GetInboxDelivery(ctx, "alice", aliceDelivery.ID); err != nil || row != nil {
		t.Fatalf("deleted inbox row = %+v, %v", row, err)
	}
	rows, _, err := s.ListInbox(ctx, "alice", "all", 50, nil)
	if err != nil || len(rows) != 0 {
		t.Fatalf("alice all inbox after delete = %+v, %v", rows, err)
	}
	rows, _, err = s.ListInbox(ctx, "bob", "active", 50, nil)
	if err != nil || len(rows) != 1 || rows[0].Delivery.State != DeliveryStateUnread {
		t.Fatalf("bob inbox = %+v, %v", rows, err)
	}
	if _, _, err := s.ListInbox(ctx, "bob", "bogus", 50, nil); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("bad state filter = %v", err)
	}
}

func TestListInboxOutboxPaginationSameSecond(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	ids := []string{}
	for i := 0; i < 5; i++ {
		in := serviceSendInput(t, []string{"alice"}, "page-key-"+string(rune('a'+i)), 2000)
		res, err := s.SendMessage(ctx, in)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, res.Message.ID)
	}
	seen := []string{}
	var cursor *SeqCursor
	for {
		rows, next, err := s.ListInbox(ctx, "alice", "active", 2, cursor)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range rows {
			seen = append(seen, row.Message.ID)
		}
		if next == nil {
			break
		}
		cursor = next
	}
	if len(seen) != 5 {
		t.Fatalf("paged inbox ids = %v", seen)
	}
	for i := 0; i < len(ids); i++ {
		if seen[i] != ids[len(ids)-1-i] {
			t.Fatalf("inbox order = %v, want reverse %v", seen, ids)
		}
	}
	outSeen := []string{}
	var createdCursor *Cursor
	for {
		rows, next, err := s.ListOutbox(ctx, testSourceApp, "service:app-client", 2, createdCursor)
		if err != nil {
			t.Fatal(err)
		}
		for _, message := range rows {
			outSeen = append(outSeen, message.ID)
		}
		if next == nil {
			break
		}
		createdCursor = next
	}
	if len(outSeen) != 5 {
		t.Fatalf("paged outbox ids = %v", outSeen)
	}
	if _, _, err := s.ListInbox(ctx, "alice", "active", 2, &SeqCursor{Seq: 0}); !errors.Is(err, ErrInvalidCursor) {
		t.Fatalf("zero inbox cursor = %v", err)
	}
}

func TestPreferencesDefaultsStrictCanonicalAndAddressIndependence(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	defaults, err := s.GetNotificationPreferences(ctx, "alice")
	if err != nil || !defaults.Direct || !defaults.Group || !defaults.Thread ||
		len(defaults.MutedDirect) != 0 || len(defaults.MutedGroup) != 0 || len(defaults.MutedThread) != 0 {
		t.Fatalf("defaults = %+v, %v", defaults, err)
	}
	stored, err := s.PutNotificationPreferences(ctx, "alice", NotificationPreferences{
		Direct: false, Group: true, Thread: false,
		MutedDirect: []string{"zoe", "alice", "bob"},
		MutedGroup:  []string{},
		MutedThread: []string{"carol"},
	}, 100)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Direct || !stored.Group || stored.Thread ||
		len(stored.MutedDirect) != 3 || stored.MutedDirect[0] != "alice" ||
		stored.MutedDirect[1] != "bob" || stored.MutedDirect[2] != "zoe" ||
		len(stored.MutedThread) != 1 || stored.MutedThread[0] != "carol" {
		t.Fatalf("stored prefs = %+v", stored)
	}
	var rawDirect string
	if err := s.db.QueryRow(`SELECT muted_direct FROM email_preferences WHERE auth_sub = 'alice'`).Scan(&rawDirect); err != nil {
		t.Fatal(err)
	}
	if rawDirect != `["alice","bob","zoe"]` {
		t.Fatalf("stored canonical JSON = %q", rawDirect)
	}
	// Full replacement writes all six fields; last write wins.
	stored, err = s.PutNotificationPreferences(ctx, "alice", NotificationPreferences{
		Direct: true, Group: false, Thread: false,
		MutedDirect: []string{"bob"}, MutedGroup: []string{"zoe"}, MutedThread: []string{"bob"},
	}, 200)
	if err != nil || !stored.Direct || stored.Group || stored.Thread ||
		len(stored.MutedGroup) != 1 || stored.MutedGroup[0] != "zoe" {
		t.Fatalf("replacement prefs = %+v, %v", stored, err)
	}
	// Existing preferences are preserved across address verification/removal.
	if _, _, err := s.UpsertAddressAndEnqueueVerification(ctx, AddressUpsertInput{
		AuthSub: "alice", Address: "alice@example.com", VerificationHash: "v1",
		VerificationURL: "https://app.example/confirm?token=1", Now: 300, ExpiresAt: 4000,
	}); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.ConfirmAddress(ctx, "alice", "v1", 301); err != nil || !ok {
		t.Fatalf("confirm = %v, %v", ok, err)
	}
	if _, err := s.RemoveAddress(ctx, "alice"); err != nil {
		t.Fatal(err)
	}
	after, err := s.GetNotificationPreferences(ctx, "alice")
	if err != nil || !after.Direct || after.Group || after.Thread ||
		len(after.MutedDirect) != 1 || after.MutedDirect[0] != "bob" {
		t.Fatalf("prefs after address lifecycle = %+v, %v", after, err)
	}
	// Preference writes never require an address row and preserve unknown subjects.
	if _, err := s.PutNotificationPreferences(ctx, "nobody", NotificationPreferences{
		Direct: true, Group: true, Thread: true,
		MutedDirect: []string{}, MutedGroup: []string{}, MutedThread: []string{},
	}, 400); err != nil {
		t.Fatal(err)
	}
	invalid := []NotificationPreferences{
		{Direct: true, Group: true, Thread: true, MutedDirect: []string{"a", "a"}},
		{Direct: true, Group: true, Thread: true, MutedDirect: []string{"has space"}},
		{Direct: true, Group: true, Thread: true, MutedDirect: []string{""}},
		{Direct: true, Group: true, Thread: true, MutedDirect: []string{strings.Repeat("a", 129)}},
		{Direct: true, Group: true, Thread: true, MutedDirect: make([]string, 501)},
		{Direct: true, Group: true, Thread: true, MutedGroup: []string{"line\nbreak"}},
	}
	for i, prefs := range invalid {
		if _, err := s.PutNotificationPreferences(ctx, "alice", prefs, 500); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("invalid prefs %d error = %v, want invalid_request", i, err)
		}
	}
}

func TestRetentionGCAndTombstones(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	input := serviceSendInput(t, []string{"alice"}, "gc-key-1", 1000)
	sent, err := s.SendMessage(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	if len(sent.Deliveries) != 1 {
		t.Fatalf("deliveries = %+v", sent.Deliveries)
	}
	delivery := sent.Deliveries[0]
	if err := s.SoftDeleteDelivery(ctx, "alice", delivery.ID, 2000); err != nil {
		t.Fatal(err)
	}
	now := int64(2000 + 3*86400)
	result, err := s.RunGC(ctx, GcPolicy{
		SoftDeleteRetentionDays: 1,
		TombstoneDays:           2,
		EmailJobRetentionDays:   1,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if result.DeliveriesPurged != 1 || result.MessagesPurged != 1 || result.TombstonesCreated != 1 {
		t.Fatalf("gc result = %+v", result)
	}
	if msg, err := s.GetMessage(ctx, sent.Message.ID); err != nil || msg != nil {
		t.Fatalf("message after gc = %+v, %v", msg, err)
	}
	if _, err := s.SendMessage(ctx, input); !errors.Is(err, ErrIdempotencyExpired) {
		t.Fatalf("expired replay = %v", err)
	}
	changed := input
	changed.ContentEnvelope = opaqueEnvelope(`{"body":"other"}`)
	changed.RequestHash = sendHash(t, MessageSendHashPayload{
		SourceApp: testSourceApp, Recipients: input.Recipients,
		ContentProtection: ContentProtectionPlaintext,
		ContentEnvelope:   changed.ContentEnvelope,
	})
	if _, err := s.SendMessage(ctx, changed); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("tombstone conflict = %v", err)
	}
	// Tombstone expires after its window and is removed by GC.
	after := now + 3*86400
	result, err = s.RunGC(ctx, GcPolicy{TombstoneDays: 2}, after)
	if err != nil || result.TombstonesPurged != 1 {
		t.Fatalf("tombstone gc = %+v, %v", result, err)
	}
	if _, err := s.SendMessage(ctx, changed); err != nil {
		t.Fatalf("send after tombstone expiry = %v", err)
	}
}

func TestGCSkipsPendingFanoutAndClearsExpiredVerificationHash(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	// Pending fanout message with no deliveries retains its message and delivery exemption.
	hash, _ := MessageSendRequestHash(MessageSendHashPayload{
		SourceApp: testSourceApp, Recipients: []string{"alice"},
		ContentProtection: ContentProtectionPlaintext,
		ContentEnvelope:   opaqueEnvelope(`{"body":"hi"}`),
	})
	group, err := s.CreateGroup(ctx, CreateGroupInput{
		SourceApp: testSourceApp, ActorAuthSub: "alice", Label: "ops", Kind: GroupKindRoom,
		DisplayName: "Ops", ContentProtection: ContentProtectionPlaintext,
		PostPolicy: GroupPostPolicyMembers, MemberVisibility: GroupVisibilityMembers,
		MemberLimit: 10, InitialMembers: []string{"bob"}, Scope: GroupManageScopeOwned,
		GrantMaxMembers: 10, RuntimeMaxGroupSize: 10, MaxBatchEntries: 10, Now: 1000,
	})
	if err != nil {
		t.Fatal(err)
	}
	hash, _ = MessageSendRequestHash(MessageSendHashPayload{
		SourceApp: testSourceApp, GroupID: group.Group.ID,
		ContentProtection: ContentProtectionPlaintext,
		ContentEnvelope:   opaqueEnvelope(`{"body":"pending"}`),
	})
	sent, err := s.SendGroupMessage(ctx, GroupMessageInput{
		SourceApp: testSourceApp, SenderPrincipal: "user:alice", SenderAuthSub: "alice",
		IdempotencyKey: "pending-gc-key", RequestHash: hash, GroupID: group.Group.ID,
		Content: ConversationContent{ContentProtection: ContentProtectionPlaintext, ContentEnvelope: opaqueEnvelope(`{"body":"pending"}`)},
		Limits:  ConversationLimits{GrantMaxRecipients: 10, RuntimeMaxGroupRecipients: 10, RuntimeMaxSyncRecipients: 10, MaxGroupBatchRecipients: 10, Now: 1000},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.UpsertAddressAndEnqueueVerification(ctx, AddressUpsertInput{
		AuthSub: "alice", Address: "alice@example.com", VerificationHash: "expired-hash",
		VerificationURL: "https://app.example/confirm?token=x", Now: 1000, ExpiresAt: 1000,
	}); err != nil {
		t.Fatal(err)
	}
	now := int64(1000 + 100*86400)
	result, err := s.RunGC(ctx, GcPolicy{
		DeliveryMaxAgeDays: 1, TombstoneDays: 1,
		SoftDeleteRetentionDays: 1, EmailJobRetentionDays: 1,
		GroupMembershipRetentionDays: 1, AudienceRetentionDays: 1, FanoutFailedRetentionDays: 1,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if msg, err := s.GetMessage(ctx, sent.Message.ID); err != nil || msg == nil {
		t.Fatalf("pending fanout message purged = %+v, %v", msg, err)
	}
	if result.VerificationHashesCleared != 1 {
		t.Fatalf("verification hashes cleared = %d", result.VerificationHashesCleared)
	}
	address, err := s.GetAddress(ctx, "alice")
	if err != nil || address == nil || address.VerificationHash != nil {
		t.Fatalf("address after gc = %+v, %v", address, err)
	}
}

func TestAddressLifecycleAndVerificationJobs(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	address, job, err := s.UpsertAddressAndEnqueueVerification(ctx, AddressUpsertInput{
		AuthSub: "alice", Address: "alice@example.com", VerificationHash: "hash-1",
		VerificationURL: "https://app.example/confirm?token=abc", Now: 1000, ExpiresAt: 4600,
		CooldownSeconds: 60,
	})
	if err != nil || address == nil || address.VerifiedAt != nil || job == nil || job.State != EmailStatePending {
		t.Fatalf("upsert = %+v, %+v, %v", address, job, err)
	}
	if _, _, err := s.UpsertAddressAndEnqueueVerification(ctx, AddressUpsertInput{
		AuthSub: "alice", Address: "alice@example.com", VerificationHash: "hash-2",
		VerificationURL: "https://app.example/confirm?token=def", Now: 1010, ExpiresAt: 4610,
		CooldownSeconds: 60,
	}); err == nil {
		t.Fatal("cooldown not enforced")
	} else {
		var cooldown *CooldownError
		if !errors.As(err, &cooldown) || cooldown.RetryAfter != 50 {
			t.Fatalf("cooldown error = %#v", err)
		}
	}
	if ok, err := s.ConfirmAddress(ctx, "alice", "wrong-hash", 1020); err != nil || ok {
		t.Fatalf("wrong confirm = %v, %v", ok, err)
	}
	if ok, err := s.ConfirmAddress(ctx, "alice", "hash-1", 1020); err != nil || !ok {
		t.Fatalf("confirm = %v, %v", ok, err)
	}
	if ok, err := s.ConfirmAddress(ctx, "alice", "hash-1", 1021); err != nil || ok {
		t.Fatalf("reused confirm = %v, %v", ok, err)
	}
	// Replacing an address marks older pending verification jobs skipped.
	_, _, err = s.UpsertAddressAndEnqueueVerification(ctx, AddressUpsertInput{
		AuthSub: "alice", Address: "new@example.com", VerificationHash: "hash-2",
		VerificationURL: "https://app.example/confirm?token=def", Now: 2000, ExpiresAt: 5600,
	})
	if err != nil {
		t.Fatal(err)
	}
	firstStored, _ := s.GetEmailJob(ctx, job.ID)
	if firstStored.State != EmailStateSkipped || firstStored.SkipReason == nil || *firstStored.SkipReason != "address_changed" {
		t.Fatalf("first job after address replacement = %+v", firstStored)
	}
	// A pending verification job replaced by another address becomes skipped.
	oldPending, oldJob, err := s.UpsertAddressAndEnqueueVerification(ctx, AddressUpsertInput{
		AuthSub: "bob", Address: "bob@example.com", VerificationHash: "h-bob-1",
		VerificationURL: "https://app.example/confirm?token=b1", Now: 3000, ExpiresAt: 6600,
	})
	if err != nil || oldPending == nil || oldJob == nil {
		t.Fatalf("bob upsert = %+v, %+v, %v", oldPending, oldJob, err)
	}
	_, newJob, err := s.UpsertAddressAndEnqueueVerification(ctx, AddressUpsertInput{
		AuthSub: "bob", Address: "bob2@example.com", VerificationHash: "h-bob-2",
		VerificationURL: "https://app.example/confirm?token=b2", Now: 3100, ExpiresAt: 6700,
	})
	if err != nil || newJob == nil {
		t.Fatal(err)
	}
	storedOld, _ := s.GetEmailJob(ctx, oldJob.ID)
	if storedOld.State != EmailStateSkipped || storedOld.SkipReason == nil || *storedOld.SkipReason != "address_changed" {
		t.Fatalf("old verification job = %+v", storedOld)
	}
	// Expired token is rejected.
	if ok, err := s.ConfirmAddress(ctx, "bob", "h-bob-2", 99999); err != nil || ok {
		t.Fatalf("expired confirm = %v, %v", ok, err)
	}
	if removed, err := s.RemoveAddress(ctx, "alice"); err != nil || !removed {
		t.Fatalf("remove = %v, %v", removed, err)
	}
	if removed, err := s.RemoveAddress(ctx, "alice"); err != nil || removed {
		t.Fatalf("repeat remove = %v, %v", removed, err)
	}
}

func TestEmailJobClaimCASReclaimRetryAndSkip(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	_, job, err := s.UpsertAddressAndEnqueueVerification(ctx, AddressUpsertInput{
		AuthSub: "alice", Address: "alice@example.com", VerificationHash: "vh",
		VerificationURL: "https://app.example/confirm?token=x", Now: 1000, ExpiresAt: 5000,
	})
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := s.ClaimNextEmailJob(ctx, 1000, EmailLimits{LeaseSeconds: 10}, true)
	if err != nil || claimed == nil || claimed.ID != job.ID || claimed.State != EmailStateSending ||
		claimed.Attempts != 1 || claimed.ClaimToken == nil {
		t.Fatalf("claim = %+v, %v", claimed, err)
	}
	token := *claimed.ClaimToken
	if updated, err := s.CompleteEmailJobSent(ctx, job.ID, "wrong", 1001); err != nil || updated {
		t.Fatalf("stale complete = %v, %v", updated, err)
	}
	if updated, err := s.CompleteEmailJobSent(ctx, job.ID, token, 1002); err != nil || !updated {
		t.Fatalf("complete = %v, %v", updated, err)
	}
	stored, _ := s.GetEmailJob(ctx, job.ID)
	if stored.State != EmailStateSent || stored.SentAt == nil || *stored.SentAt != 1002 || stored.ClaimToken != nil {
		t.Fatalf("sent job = %+v", stored)
	}

	// Reclaim expired lease returns job to pending; retry/fail CAS works.
	_, job2, err := s.UpsertAddressAndEnqueueVerification(ctx, AddressUpsertInput{
		AuthSub: "bob", Address: "bob@example.com", VerificationHash: "vh2",
		VerificationURL: "https://app.example/confirm?token=y", Now: 2000, ExpiresAt: 6000,
	})
	if err != nil {
		t.Fatal(err)
	}
	claimed, err = s.ClaimNextEmailJob(ctx, 2000, EmailLimits{LeaseSeconds: 10}, true)
	if err != nil || claimed == nil || claimed.ID != job2.ID {
		t.Fatalf("claim 2 = %+v, %v", claimed, err)
	}
	if n, err := s.ReclaimExpiredEmailJobs(ctx, 2010); err != nil || n != 1 {
		t.Fatalf("reclaim = %d, %v", n, err)
	}
	stored, _ = s.GetEmailJob(ctx, job2.ID)
	if stored.State != EmailStatePending || stored.NextAttemptAt == nil || stored.ClaimToken != nil {
		t.Fatalf("reclaimed = %+v", stored)
	}
	claimed, err = s.ClaimNextEmailJob(ctx, 2010, EmailLimits{LeaseSeconds: 10}, true)
	if err != nil || claimed == nil || claimed.Attempts != 2 {
		t.Fatalf("reclaim claim = %+v, %v", claimed, err)
	}
	state, err := s.RetryOrFailEmailJob(ctx, job2.ID, *claimed.ClaimToken, "smtp_450", 2, 5, 2020, 2011)
	if err != nil || state != EmailStatePending {
		t.Fatalf("retry result = %q, %v", state, err)
	}
	stored, _ = s.GetEmailJob(ctx, job2.ID)
	if stored.Attempts != 2 || stored.NextAttemptAt == nil || *stored.NextAttemptAt != 2020 || stored.LastError == nil || *stored.LastError != "smtp_450" {
		t.Fatalf("after retry = %+v", stored)
	}
	claimed, err = s.ClaimNextEmailJob(ctx, 2020, EmailLimits{LeaseSeconds: 10}, true)
	if err != nil || claimed == nil || claimed.Attempts != 3 {
		t.Fatalf("claim 3 = %+v, %v", claimed, err)
	}
	state, err = s.RetryOrFailEmailJob(ctx, job2.ID, *claimed.ClaimToken, "smtp_550", 3, 3, 0, 2021)
	if err != nil || state != EmailStateFailed {
		t.Fatalf("fail result = %q, %v", state, err)
	}
	if _, err := s.RetryFailedEmailJob(ctx, job2.ID, 2030); err != nil {
		t.Fatal(err)
	}
	stored, _ = s.GetEmailJob(ctx, job2.ID)
	if stored.State != EmailStatePending || stored.Attempts != 0 || stored.LastError != nil || stored.NextAttemptAt == nil || *stored.NextAttemptAt != 2030 {
		t.Fatalf("admin retry = %+v", stored)
	}

	// Disabled email marks pending jobs skipped as email_disabled.
	_, job3, err := s.UpsertAddressAndEnqueueVerification(ctx, AddressUpsertInput{
		AuthSub: "carol", Address: "carol@example.com", VerificationHash: "vh3",
		VerificationURL: "https://app.example/confirm?token=z", Now: 3000, ExpiresAt: 7000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if claimed, err := s.ClaimNextEmailJob(ctx, 3000, EmailLimits{LeaseSeconds: 10}, false); err != nil || claimed != nil {
		t.Fatalf("disabled claim = %+v, %v", claimed, err)
	}
	stored, _ = s.GetEmailJob(ctx, job3.ID)
	if stored.State != EmailStateSkipped || stored.SkipReason == nil || *stored.SkipReason != "email_disabled" {
		t.Fatalf("disabled skipped job = %+v", stored)
	}
	if stored.ClaimToken != nil || stored.LeasedUntil != nil {
		t.Fatalf("skipped job has claim fields = %+v", stored)
	}
}

func TestClaimEmailRateCaps(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	for i, sub := range []string{"alice", "bob"} {
		_, _, err := s.UpsertAddressAndEnqueueVerification(ctx, AddressUpsertInput{
			AuthSub: sub, Address: sub + "@example.com", VerificationHash: "h-" + sub,
			VerificationURL: "https://app.example/confirm?token=" + sub, Now: int64(1000 + i), ExpiresAt: 9999,
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	// Global cap of 1 per minute: first claim succeeds, second is deferred.
	claimed, err := s.ClaimNextEmailJob(ctx, 1010, EmailLimits{GlobalPerMinute: 1}, true)
	if err != nil || claimed == nil {
		t.Fatalf("first claim = %+v, %v", claimed, err)
	}
	if updated, err := s.CompleteEmailJobSent(ctx, claimed.ID, *claimed.ClaimToken, 1011); err != nil || !updated {
		t.Fatalf("complete = %v, %v", updated, err)
	}
	if claimed, err := s.ClaimNextEmailJob(ctx, 1012, EmailLimits{GlobalPerMinute: 1}, true); err != nil || claimed != nil {
		t.Fatalf("capped claim = %+v, %v", claimed, err)
	}
	// After the minute window, the second job is claimable.
	claimed, err = s.ClaimNextEmailJob(ctx, 1080, EmailLimits{GlobalPerMinute: 1}, true)
	if err != nil || claimed == nil {
		t.Fatalf("post-window claim = %+v, %v", claimed, err)
	}
}

func TestStatsSnapshot(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	input := serviceSendInput(t, []string{"alice", "bob"}, "stats-key-1", 1000)
	if _, err := s.SendMessage(ctx, input); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PutNotificationPreferences(ctx, "alice", NotificationPreferences{
		Direct: true, Group: true, Thread: true,
		MutedDirect: []string{}, MutedGroup: []string{}, MutedThread: []string{},
	}, 1000); err != nil {
		t.Fatal(err)
	}
	stats, err := s.Stats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Messages != 1 || stats.Deliveries != 2 || stats.Unread != 2 ||
		stats.Preferences != 1 || stats.EmailJobs.Pending != 0 || stats.EmailJobs.Skipped != 0 {
		t.Fatalf("stats = %+v", stats)
	}
}

func TestConcurrentDuplicateIdempotentSend(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	input := serviceSendInput(t, []string{"alice"}, "concurrent-send-key", 1000)
	var wg sync.WaitGroup
	results := make([]*SendResult, 4)
	errs := make([]error, 4)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = s.SendMessage(ctx, input)
		}(i)
	}
	wg.Wait()
	ids := map[string]bool{}
	replays := 0
	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent send %d: %v", i, err)
		}
		ids[results[i].Message.ID] = true
		if results[i].Replay {
			replays++
		}
	}
	if len(ids) != 1 || replays != 3 {
		t.Fatalf("concurrent sends ids=%v replays=%d", ids, replays)
	}
	message, err := s.GetMessage(ctx, results[0].Message.ID)
	if err != nil || message == nil {
		t.Fatalf("message = %+v, %v", message, err)
	}
}
