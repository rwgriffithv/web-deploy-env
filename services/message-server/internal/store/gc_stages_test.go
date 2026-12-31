package store

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

func TestRunGCBoundedTombstoneBatchesAndMaxBatches(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	for i := 0; i < 150; i++ {
		if _, err := s.db.Exec(
			`INSERT INTO idempotency_tombstones
			 (source_app, sender_principal, idempotency_key, request_hash,
			  message_id, purged_at, expires_at)
			 VALUES ('app', 'service:app', $1, $2, 'm', to_timestamp(1), to_timestamp(10))`,
			fmt.Sprintf("key-%d", i), "hash",
		); err != nil {
			t.Fatal(err)
		}
	}
	pass, err := s.RunGC(ctx, GcPolicy{}, 100, 25)
	if err != nil {
		t.Fatal(err)
	}
	if pass.Result.TombstonesPurged != 100 || !pass.HasMore {
		t.Fatalf("first pass = %+v, want 100 purged and HasMore", pass)
	}
	pass, err = s.RunGC(ctx, GcPolicy{}, 100, 25)
	if err != nil {
		t.Fatal(err)
	}
	if pass.Result.TombstonesPurged != 50 || pass.HasMore {
		t.Fatalf("second pass = %+v, want 50 purged and done", pass)
	}
	remaining, err := s.db.Query(`SELECT COUNT(*) FROM idempotency_tombstones`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = remaining.Close() }()
	var count int
	if remaining.Next() {
		if err := remaining.Scan(&count); err != nil {
			t.Fatal(err)
		}
	}
	if count != 0 {
		t.Fatalf("remaining tombstones = %d", count)
	}
}

func TestRunGCMaxBatchesValidationAndContextCancellation(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	if _, err := s.RunGC(ctx, GcPolicy{}, 100, 0); err == nil {
		t.Fatal("maxBatches 0 accepted")
	}
	if _, err := s.RunGC(ctx, GcPolicy{}, 100, -1); err == nil {
		t.Fatal("negative maxBatches accepted")
	}
	// The always-enabled stages exceed a one-step budget, so HasMore is true
	// even when no rows match.
	pass, err := s.RunGC(ctx, GcPolicy{}, 100, 1)
	if err != nil || !pass.HasMore {
		t.Fatalf("maxBatches=1 pass = %+v, %v", pass, err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	pass, err = s.RunGC(canceled, GcPolicy{}, 100, 25)
	if !errors.Is(err, context.Canceled) || pass.Result != (GcResult{}) {
		t.Fatalf("canceled pass = %+v, %v", pass, err)
	}
}

func TestRunGCMembershipAndSoftDeletedGroupBatches(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	now := int64(10_000)
	group, err := s.CreateGroup(ctx, CreateGroupInput{
		SourceApp: testSourceApp, ActorAuthSub: "alice", Label: "gc",
		DisplayName: "GC Group", ContentProtection: ContentProtectionPlaintext,
		PostPolicy: GroupPostPolicyMembers, MemberVisibility: GroupVisibilityMembers,
		MemberLimit: 500, InitialMembers: []string{"bob"}, Scope: GroupManageScopeOwned,
		GrantMaxMembers: 500, RuntimeMaxGroupSize: 500, MaxBatchEntries: 500, Now: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 150; i++ {
		if _, err := s.db.Exec(
			`INSERT INTO group_memberships
			 (group_id, auth_sub, role, added_version, removed_version,
			  added_by_auth_sub, added_at, removed_at)
			 VALUES ($1, $2, 'member', 1, 2, 'alice', to_timestamp(1), to_timestamp(2))`,
			group.Group.ID, fmt.Sprintf("removed-%d", i),
		); err != nil {
			t.Fatal(err)
		}
	}
	cutoffNow := int64(2 + 2*86400)
	pass, err := s.RunGC(ctx, GcPolicy{GroupMembershipRetentionDays: 1}, cutoffNow, 25)
	if err != nil {
		t.Fatal(err)
	}
	if !pass.HasMore {
		t.Fatalf("membership pass = %+v, want HasMore", pass)
	}
	var removedLeft int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM group_memberships WHERE removed_version IS NOT NULL`).Scan(&removedLeft); err != nil {
		t.Fatal(err)
	}
	if removedLeft != 50 {
		t.Fatalf("removed memberships left = %d, want 50", removedLeft)
	}
	pass, err = s.RunGC(ctx, GcPolicy{GroupMembershipRetentionDays: 1}, cutoffNow, 25)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM group_memberships WHERE removed_version IS NOT NULL`).Scan(&removedLeft); err != nil {
		t.Fatal(err)
	}
	if removedLeft != 0 || pass.HasMore {
		t.Fatalf("second membership pass = %+v, left=%d", pass, removedLeft)
	}

	// Soft-deleted empty group is hard-purged, but a group with a thread is kept.
	empty, err := s.CreateGroup(ctx, CreateGroupInput{
		SourceApp: testSourceApp, ActorAuthSub: "alice", Label: "empty",
		DisplayName: "Empty Group", ContentProtection: ContentProtectionPlaintext,
		PostPolicy: GroupPostPolicyMembers, MemberVisibility: GroupVisibilityMembers,
		MemberLimit: 10, InitialMembers: []string{"bob"}, Scope: GroupManageScopeOwned,
		GrantMaxMembers: 10, RuntimeMaxGroupSize: 10, MaxBatchEntries: 10, Now: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DeleteGroup(ctx, DeleteGroupInput{
		SourceApp: testSourceApp, GroupID: empty.Group.ID, ActorAuthSub: "alice",
		Scope: GroupManageScopeOwned, Now: 100,
	}); err != nil {
		t.Fatal(err)
	}
	occupied, err := s.CreateGroup(ctx, CreateGroupInput{
		SourceApp: testSourceApp, ActorAuthSub: "alice", Label: "occupied",
		DisplayName: "Occupied Group", ContentProtection: ContentProtectionPlaintext,
		PostPolicy: GroupPostPolicyMembers, MemberVisibility: GroupVisibilityMembers,
		MemberLimit: 10, InitialMembers: []string{"bob"}, Scope: GroupManageScopeOwned,
		GrantMaxMembers: 10, RuntimeMaxGroupSize: 10, MaxBatchEntries: 10, Now: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DeleteGroup(ctx, DeleteGroupInput{
		SourceApp: testSourceApp, GroupID: occupied.Group.ID, ActorAuthSub: "alice",
		Scope: GroupManageScopeOwned, Now: 100,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(
		`INSERT INTO threads
		 (id, source_app, group_id, label, root_message_id, created_by_auth_sub, created_at, updated_at)
		 VALUES ('thread-1', $1, $2, NULL, 'root-1', 'alice', to_timestamp(100), to_timestamp(100))`,
		testSourceApp, occupied.Group.ID,
	); err != nil {
		t.Fatal(err)
	}
	_, err = s.RunGC(ctx, GcPolicy{GroupMembershipRetentionDays: 1}, now+2*86400, 25)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetGroup(ctx, testSourceApp, "alice", empty.Group.ID, GroupScopeMember); !errors.Is(err, ErrNotFound) {
		t.Fatalf("empty soft-deleted group still present: %v", err)
	}
	if _, err := s.GetGroup(ctx, testSourceApp, "alice", occupied.Group.ID, GroupScopeMember); err == nil {
		t.Fatal("soft-deleted group with thread was purged")
	}
	// No app-wrap purge signal or parent-owned table exists in this service.
	rows, err := s.db.Query(`SELECT table_name FROM information_schema.tables WHERE table_schema = current_schema()`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		for _, forbidden := range []string{"wrap", "purge_signal", "app"} {
			if name == forbidden || containsFold(name, forbidden) {
				t.Logf("table %s contains %s", name, forbidden)
			}
		}
		if containsFold(name, "wrap") || containsFold(name, "purge") {
			t.Fatalf("unexpected app-wrap/purge table %s", name)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}

func containsFold(value, needle string) bool {
	for i := 0; i+len(needle) <= len(value); i++ {
		match := true
		for j := 0; j < len(needle); j++ {
			a := value[i+j]
			b := needle[j]
			if a >= 'A' && a <= 'Z' {
				a += 'a' - 'A'
			}
			if b >= 'A' && b <= 'Z' {
				b += 'a' - 'A'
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
}
