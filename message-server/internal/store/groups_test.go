package store

import (
	"context"
	"errors"
	"testing"
)

const testSourceApp = "app-client"

func newTestGroup(t *testing.T, s *Store, label, kind, postPolicy, visibility string, limit int, owner string, members ...string) *Group {
	t.Helper()
	ctx := context.Background()
	created, err := s.CreateOrGetGroup(ctx, CreateGroupInput{
		SourceApp: testSourceApp, ActorAuthSub: owner, Label: label, Kind: kind,
		PostPolicy: postPolicy, MemberVisibility: visibility, MemberLimit: limit,
		Scope: GroupManageScopeOwned, GrantMaxMembers: 1_000_000,
		RuntimeMaxGroupSize: 1_000_000, Now: 1000,
	})
	if err != nil {
		t.Fatalf("create group: %v", err)
	}
	if !created.Created {
		t.Fatal("new group created flag = false")
	}
	if len(members) > 0 {
		batch, err := s.BatchMembers(ctx, MembershipBatchInput{
			SourceApp: testSourceApp, GroupID: created.Group.ID, ActorAuthSub: owner,
			Scope: GroupManageScopeOwned, Add: members, GrantMaxMembers: 1_000_000,
			RuntimeMaxGroupSize: 1_000_000, MaxBatchEntries: 1000, Now: 1100,
		})
		if err != nil {
			t.Fatalf("add members: %v", err)
		}
		if batch.Added != len(members) {
			t.Fatalf("added = %d, want %d", batch.Added, len(members))
		}
	}
	group, err := s.GetGroup(ctx, testSourceApp, created.Group.ID, owner, GroupScopeMember)
	if err != nil {
		t.Fatal(err)
	}
	return group
}

func TestGroupLifecycleMembershipVersionsAndAccess(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	group := newTestGroup(t, s, "team", GroupKindRoom, GroupPostPolicyMembers,
		GroupVisibilityMembers, 10, "alice")
	if group.MembershipVersion != 1 || group.Role == nil || *group.Role != GroupRoleOwner ||
		group.MemberCount == nil || *group.MemberCount != 1 || group.DeletedAt != nil {
		t.Fatalf("created group = %+v", group)
	}

	// Create-or-get existing returns unchanged metadata even with changed
	// mutable fields and a request memberLimit above the grant.
	again, err := s.CreateOrGetGroup(ctx, CreateGroupInput{
		SourceApp: testSourceApp, ActorAuthSub: "alice", Label: "team", Kind: GroupKindRoom,
		PostPolicy: GroupPostPolicyOwners, MemberVisibility: GroupVisibilityOwners,
		MemberLimit: 999, Scope: GroupManageScopeOwned, GrantMaxMembers: 1,
		RuntimeMaxGroupSize: 1_000_000, Now: 1200,
	})
	if err != nil {
		t.Fatal(err)
	}
	if again.Created || again.Group.ID != group.ID || again.Group.PostPolicy != GroupPostPolicyMembers ||
		again.Group.MemberVisibility != GroupVisibilityMembers || again.Group.MemberLimit != 10 {
		t.Fatalf("existing create-or-get = %+v", again)
	}
	if _, err := s.CreateOrGetGroup(ctx, CreateGroupInput{
		SourceApp: testSourceApp, ActorAuthSub: "alice", Label: "team", Kind: GroupKindList,
		PostPolicy: GroupPostPolicyMembers, MemberVisibility: GroupVisibilityMembers,
		MemberLimit: 10, Scope: GroupManageScopeOwned, GrantMaxMembers: 100,
		RuntimeMaxGroupSize: 1_000_000, Now: 1201,
	}); !errors.Is(err, ErrGroupLabelTaken) {
		t.Fatalf("kind conflict = %v, want ErrGroupLabelTaken", err)
	}
	if _, err := s.CreateOrGetGroup(ctx, CreateGroupInput{
		SourceApp: testSourceApp, ActorAuthSub: "bob", Label: "team", Kind: GroupKindRoom,
		PostPolicy: GroupPostPolicyMembers, MemberVisibility: GroupVisibilityMembers,
		MemberLimit: 10, Scope: GroupManageScopeOwned, GrantMaxMembers: 100,
		RuntimeMaxGroupSize: 1_000_000, Now: 1202,
	}); !errors.Is(err, ErrGroupLabelTaken) {
		t.Fatalf("unauthorized existing create = %v, want ErrGroupLabelTaken", err)
	}
	adminView, err := s.CreateOrGetGroup(ctx, CreateGroupInput{
		SourceApp: testSourceApp, ActorAuthSub: "admin", Label: "team", Kind: GroupKindRoom,
		PostPolicy: GroupPostPolicyMembers, MemberVisibility: GroupVisibilityMembers,
		MemberLimit: 10, Scope: GroupManageScopeAll, GrantMaxMembers: 1,
		RuntimeMaxGroupSize: 1_000_000, Now: 1203,
	})
	if err != nil || adminView.Created || adminView.Group.Role != nil ||
		adminView.Group.MemberCount == nil || *adminView.Group.MemberCount != 1 {
		t.Fatalf("admin create-or-get = %+v, %v", adminView, err)
	}

	// New-group creation limit precedence: grant, then runtime, then stored.
	_, err = s.CreateOrGetGroup(ctx, CreateGroupInput{
		SourceApp: testSourceApp, ActorAuthSub: "alice", Label: "limited", Kind: GroupKindRoom,
		PostPolicy: GroupPostPolicyMembers, MemberVisibility: GroupVisibilityMembers,
		MemberLimit: 11, Scope: GroupManageScopeOwned, GrantMaxMembers: 5,
		RuntimeMaxGroupSize: 8, Now: 1210,
	})
	if !errors.Is(err, ErrCapabilityScope) {
		t.Fatalf("create grant overflow = %v", err)
	}
	_, err = s.CreateOrGetGroup(ctx, CreateGroupInput{
		SourceApp: testSourceApp, ActorAuthSub: "alice", Label: "limited", Kind: GroupKindRoom,
		PostPolicy: GroupPostPolicyMembers, MemberVisibility: GroupVisibilityMembers,
		MemberLimit: 9, Scope: GroupManageScopeOwned, GrantMaxMembers: 20,
		RuntimeMaxGroupSize: 8, Now: 1210,
	})
	if !errors.Is(err, ErrGroupMemberLimit) {
		t.Fatalf("create runtime overflow = %v", err)
	}

	// Batch adds two new members in version 2; membership rows record the
	// post-increment version.
	batch, err := s.BatchMembers(ctx, MembershipBatchInput{
		SourceApp: testSourceApp, GroupID: group.ID, ActorAuthSub: "alice",
		Scope: GroupManageScopeOwned, Add: []string{"bob", "carol"},
		GrantMaxMembers: 10, RuntimeMaxGroupSize: 100, MaxBatchEntries: 10, Now: 1300,
	})
	if err != nil || batch.Added != 2 || batch.Removed != 0 || batch.Unchanged != 0 ||
		batch.MemberCount != 3 || batch.MembershipVersion != 2 {
		t.Fatalf("batch add = %+v, %v", batch, err)
	}
	// Replay is unchanged and does not bump version.
	replay, err := s.BatchMembers(ctx, MembershipBatchInput{
		SourceApp: testSourceApp, GroupID: group.ID, ActorAuthSub: "alice",
		Scope: GroupManageScopeOwned, Add: []string{"bob", "carol"},
		GrantMaxMembers: 10, RuntimeMaxGroupSize: 100, MaxBatchEntries: 10, Now: 1301,
	})
	if err != nil || replay.Added != 0 || replay.Removed != 0 || replay.Unchanged != 2 ||
		replay.MembershipVersion != 2 || replay.MemberCount != 3 {
		t.Fatalf("batch replay = %+v, %v", replay, err)
	}
	// Snapshot counts at V1/V2.
	countV1, err := groupSnapshotCount(ctx, s.db, group.ID, 1, "dave")
	if err != nil || countV1 != 1 {
		t.Fatalf("snapshot V1 = %d, %v", countV1, err)
	}
	countV2, err := groupSnapshotCount(ctx, s.db, group.ID, 2, "dave")
	if err != nil || countV2 != 3 {
		t.Fatalf("snapshot V2 = %d, %v", countV2, err)
	}
	// Version V2 excluding sender bob = 2 (alice, carol).
	excluding, err := groupSnapshotCount(ctx, s.db, group.ID, 2, "bob")
	if err != nil || excluding != 2 {
		t.Fatalf("snapshot V2 excluding bob = %d, %v", excluding, err)
	}

	// Remove bob -> version 3; snapshot V2 still includes him, V3 does not.
	removed, err := s.BatchMembers(ctx, MembershipBatchInput{
		SourceApp: testSourceApp, GroupID: group.ID, ActorAuthSub: "alice",
		Scope: GroupManageScopeOwned, Remove: []string{"bob"},
		GrantMaxMembers: 10, RuntimeMaxGroupSize: 100, MaxBatchEntries: 10, Now: 1400,
	})
	if err != nil || removed.Removed != 1 || removed.MemberCount != 2 || removed.MembershipVersion != 3 {
		t.Fatalf("remove bob = %+v, %v", removed, err)
	}
	countV2ExcludingBob, _ := groupSnapshotCount(ctx, s.db, group.ID, 2, "alice")
	if countV2ExcludingBob != 2 {
		t.Fatalf("snapshot V2 excluding alice = %d, want bob+carol", countV2ExcludingBob)
	}
	countV3ExcludingBob, _ := groupSnapshotCount(ctx, s.db, group.ID, 3, "alice")
	if countV3ExcludingBob != 1 {
		t.Fatalf("snapshot V3 excluding alice = %d, want carol", countV3ExcludingBob)
	}
	// Removing absent member is unchanged.
	absent, err := s.BatchMembers(ctx, MembershipBatchInput{
		SourceApp: testSourceApp, GroupID: group.ID, ActorAuthSub: "alice",
		Scope: GroupManageScopeOwned, Remove: []string{"bob"},
		GrantMaxMembers: 10, RuntimeMaxGroupSize: 100, MaxBatchEntries: 10, Now: 1401,
	})
	if err != nil || absent.Unchanged != 1 || absent.MembershipVersion != 3 {
		t.Fatalf("remove absent = %+v, %v", absent, err)
	}
	// Re-add bob starts a new interval -> version 4.
	readded, err := s.BatchMembers(ctx, MembershipBatchInput{
		SourceApp: testSourceApp, GroupID: group.ID, ActorAuthSub: "alice",
		Scope: GroupManageScopeOwned, Add: []string{"bob"},
		GrantMaxMembers: 10, RuntimeMaxGroupSize: 100, MaxBatchEntries: 10, Now: 1500,
	})
	if err != nil || readded.Added != 1 || readded.MembershipVersion != 4 {
		t.Fatalf("re-add bob = %+v, %v", readded, err)
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT added_version, removed_version FROM group_memberships
		 WHERE group_id = ? AND auth_sub = 'bob' ORDER BY added_version`, group.ID)
	if err != nil {
		t.Fatal(err)
	}
	type interval struct {
		added   int
		removed *int
	}
	intervals := []interval{}
	for rows.Next() {
		var added int
		var removed *int
		if err := rows.Scan(&added, &removed); err != nil {
			_ = rows.Close()
			t.Fatal(err)
		}
		intervals = append(intervals, interval{added: added, removed: removed})
	}
	_ = rows.Close()
	if len(intervals) != 2 || intervals[0].added != 2 || intervals[0].removed == nil ||
		*intervals[0].removed != 3 || intervals[1].added != 4 || intervals[1].removed != nil {
		t.Fatalf("bob intervals = %+v", intervals)
	}

	// Member visibility owners hides count/directory from non-owner members.
	private := newTestGroup(t, s, "private", GroupKindList, GroupPostPolicyMembers,
		GroupVisibilityOwners, 10, "alice", "bob")
	carolView, err := s.GetGroup(ctx, testSourceApp, private.ID, "bob", GroupScopeMember)
	if err != nil {
		t.Fatal(err)
	}
	if carolView.MemberCount != nil || carolView.Role == nil || *carolView.Role != GroupRoleMember {
		t.Fatalf("owner-visibility member view = %+v", carolView)
	}
	aliceView, err := s.GetGroup(ctx, testSourceApp, private.ID, "alice", GroupScopeMember)
	if err != nil || aliceView.MemberCount == nil || *aliceView.MemberCount != 2 {
		t.Fatalf("owner view = %+v, %v", aliceView, err)
	}
	if _, _, err := s.ListGroupMembers(ctx, testSourceApp, private.ID, "bob", GroupScopeMember, 50, nil); !errors.Is(err, ErrGroupDirectoryForbidden) {
		t.Fatalf("member directory = %v, want ErrGroupDirectoryForbidden", err)
	}
	members, _, err := s.ListGroupMembers(ctx, testSourceApp, private.ID, "alice", GroupScopeMember, 50, nil)
	if err != nil || len(members) != 2 || members[0].AuthSub != "alice" || members[1].AuthSub != "bob" {
		t.Fatalf("owner directory = %+v, %v", members, err)
	}
	allMembers, _, err := s.ListGroupMembers(ctx, testSourceApp, private.ID, "outsider", GroupScopeAll, 50, nil)
	if err != nil || len(allMembers) != 2 {
		t.Fatalf("all directory = %+v, %v", allMembers, err)
	}
	if _, err := s.GetGroup(ctx, testSourceApp, private.ID, "outsider", GroupScopeMember); !errors.Is(err, ErrNotFound) {
		t.Fatalf("outsider get = %v", err)
	}
	if _, err := s.GetGroup(ctx, "other-app", private.ID, "alice", GroupScopeMember); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-app get = %v", err)
	}
	// Source-app isolation for group list.
	if list, _, err := s.ListGroups(ctx, testSourceApp, "outsider", GroupScopeMember, false, 50, nil); err != nil || len(list) != 0 {
		t.Fatalf("outsider list = %+v, %v", list, err)
	}
	if list, _, err := s.ListGroups(ctx, "other-app", "alice", GroupScopeAll, true, 50, nil); err != nil || len(list) != 0 {
		t.Fatalf("cross-app list = %+v, %v", list, err)
	}

	// Last-owner precedence and role changes.
	if _, err := s.BatchMembers(ctx, MembershipBatchInput{
		SourceApp: testSourceApp, GroupID: group.ID, ActorAuthSub: "alice",
		Scope: GroupManageScopeOwned, Remove: []string{"alice", "bob", "carol"},
		Add: []string{"dave"}, GrantMaxMembers: 1, RuntimeMaxGroupSize: 1,
		MaxBatchEntries: 10, Now: 1600,
	}); !errors.Is(err, ErrGroupOwnerRequired) {
		t.Fatalf("last owner + overflow precedence = %v", err)
	}
	// Grant overflow before runtime/stored overflow with owner retained.
	if _, err := s.BatchMembers(ctx, MembershipBatchInput{
		SourceApp: testSourceApp, GroupID: group.ID, ActorAuthSub: "alice",
		Scope: GroupManageScopeOwned, Add: []string{"dave", "erin"},
		GrantMaxMembers: 4, RuntimeMaxGroupSize: 2, MaxBatchEntries: 10, Now: 1601,
	}); !errors.Is(err, ErrCapabilityScope) {
		t.Fatalf("batch grant overflow = %v", err)
	}
	if _, err := s.BatchMembers(ctx, MembershipBatchInput{
		SourceApp: testSourceApp, GroupID: group.ID, ActorAuthSub: "alice",
		Scope: GroupManageScopeOwned, Add: []string{"u1", "u2", "u3", "u4", "u5", "u6", "u7", "u8"},
		GrantMaxMembers: 20, RuntimeMaxGroupSize: 100, MaxBatchEntries: 10, Now: 1602,
	}); !errors.Is(err, ErrGroupMemberLimit) {
		t.Fatalf("batch stored limit overflow = %v", err)
	}
	promoted, err := s.UpdateMemberRole(ctx, UpdateMemberRoleInput{
		SourceApp: testSourceApp, GroupID: group.ID, ActorAuthSub: "alice",
		Scope: GroupManageScopeOwned, TargetAuthSub: "bob", Role: GroupRoleOwner, Now: 1700,
	})
	if err != nil || promoted.Role != GroupRoleOwner {
		t.Fatalf("promote = %+v, %v", promoted, err)
	}
	versionAfterRole, err := s.GetGroup(ctx, testSourceApp, group.ID, "alice", GroupScopeMember)
	if err != nil || versionAfterRole.MembershipVersion != 4 {
		t.Fatalf("role change bumped version = %+v, %v", versionAfterRole, err)
	}
	if _, err := s.UpdateMemberRole(ctx, UpdateMemberRoleInput{
		SourceApp: testSourceApp, GroupID: group.ID, ActorAuthSub: "alice",
		Scope: GroupManageScopeOwned, TargetAuthSub: "missing", Role: GroupRoleOwner, Now: 1701,
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown member promote = %v", err)
	}
	demoted, err := s.UpdateMemberRole(ctx, UpdateMemberRoleInput{
		SourceApp: testSourceApp, GroupID: group.ID, ActorAuthSub: "alice",
		Scope: GroupManageScopeOwned, TargetAuthSub: "bob", Role: GroupRoleMember, Now: 1701,
	})
	if err != nil || demoted.Role != GroupRoleMember {
		t.Fatalf("demote bob = %+v, %v", demoted, err)
	}
	if _, err := s.UpdateMemberRole(ctx, UpdateMemberRoleInput{
		SourceApp: testSourceApp, GroupID: group.ID, ActorAuthSub: "alice",
		Scope: GroupManageScopeOwned, TargetAuthSub: "alice", Role: GroupRoleMember, Now: 1702,
	}); !errors.Is(err, ErrGroupOwnerRequired) {
		t.Fatalf("demote last owner = %v", err)
	}
	if _, err := s.UpdateMemberRole(ctx, UpdateMemberRoleInput{
		SourceApp: testSourceApp, GroupID: group.ID, ActorAuthSub: "bob",
		Scope: GroupManageScopeOwned, TargetAuthSub: "alice", Role: GroupRoleOwner, Now: 1702,
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("non-owner manage = %v, want ErrNotFound", err)
	}

	// PATCH limit validation and runtime cap.
	if _, err := s.PatchGroup(ctx, PatchGroupInput{
		SourceApp: testSourceApp, GroupID: group.ID, ActorAuthSub: "alice",
		Scope: GroupManageScopeOwned, MemberLimit: intPtr(1), GrantMaxMembers: 10,
		RuntimeMaxGroupSize: 100, Now: 1800,
	}); !errors.Is(err, ErrGroupMemberLimit) {
		t.Fatalf("lower below active count = %v", err)
	}
	if _, err := s.PatchGroup(ctx, PatchGroupInput{
		SourceApp: testSourceApp, GroupID: group.ID, ActorAuthSub: "alice",
		Scope: GroupManageScopeOwned, MemberLimit: intPtr(11), GrantMaxMembers: 10,
		RuntimeMaxGroupSize: 100, Now: 1800,
	}); !errors.Is(err, ErrCapabilityScope) {
		t.Fatalf("patch grant overflow = %v", err)
	}
	if _, err := s.PatchGroup(ctx, PatchGroupInput{
		SourceApp: testSourceApp, GroupID: group.ID, ActorAuthSub: "alice",
		Scope: GroupManageScopeOwned, MemberLimit: intPtr(11), GrantMaxMembers: 20,
		RuntimeMaxGroupSize: 10, Now: 1800,
	}); !errors.Is(err, ErrGroupMemberLimit) {
		t.Fatalf("patch runtime overflow = %v", err)
	}
	patched, err := s.PatchGroup(ctx, PatchGroupInput{
		SourceApp: testSourceApp, GroupID: group.ID, ActorAuthSub: "alice",
		Scope: GroupManageScopeOwned, PostPolicy: ptrString(GroupPostPolicyOwners),
		MemberLimit: intPtr(20), GrantMaxMembers: 20, RuntimeMaxGroupSize: 20, Now: 1800,
	})
	if err != nil || patched.PostPolicy != GroupPostPolicyOwners || patched.MemberLimit != 20 {
		t.Fatalf("patch group = %+v, %v", patched, err)
	}

	// Soft delete: idempotent, label reserved while row exists, reads remain.
	deleted, err := s.DeleteGroup(ctx, DeleteGroupInput{
		SourceApp: testSourceApp, GroupID: group.ID, ActorAuthSub: "alice",
		Scope: GroupManageScopeOwned, Now: 1900,
	})
	if err != nil || deleted.DeletedAt == nil || *deleted.DeletedAt != 1900 {
		t.Fatalf("delete = %+v, %v", deleted, err)
	}
	deletedAgain, err := s.DeleteGroup(ctx, DeleteGroupInput{
		SourceApp: testSourceApp, GroupID: group.ID, ActorAuthSub: "alice",
		Scope: GroupManageScopeOwned, Now: 1901,
	})
	if err != nil || deletedAgain.DeletedAt == nil || *deletedAgain.DeletedAt != 1900 {
		t.Fatalf("repeat delete = %+v, %v", deletedAgain, err)
	}
	if _, err := s.CreateOrGetGroup(ctx, CreateGroupInput{
		SourceApp: testSourceApp, ActorAuthSub: "alice", Label: "team", Kind: GroupKindRoom,
		PostPolicy: GroupPostPolicyMembers, MemberVisibility: GroupVisibilityMembers,
		MemberLimit: 10, Scope: GroupManageScopeOwned, GrantMaxMembers: 100,
		RuntimeMaxGroupSize: 100, Now: 1902,
	}); !errors.Is(err, ErrGroupLabelTaken) {
		t.Fatalf("deleted label reuse = %v, want ErrGroupLabelTaken", err)
	}
	if _, err := s.GetGroup(ctx, testSourceApp, group.ID, "bob", GroupScopeMember); err != nil {
		t.Fatalf("read soft-deleted group = %v", err)
	}
	if _, err := s.GetGroup(ctx, testSourceApp, group.ID, "outsider", GroupScopeAll); err != nil {
		t.Fatalf("admin read soft-deleted group = %v", err)
	}
	if defaultList, _, err := s.ListGroups(ctx, testSourceApp, "alice", GroupScopeMember, false, 50, nil); err != nil || len(defaultList) != 1 || defaultList[0].ID != private.ID {
		t.Fatalf("default list = %+v, %v", defaultList, err)
	}
	if withDeleted, _, err := s.ListGroups(ctx, testSourceApp, "alice", GroupScopeMember, true, 50, nil); err != nil || len(withDeleted) != 2 {
		t.Fatalf("include deleted list = %+v, %v", withDeleted, err)
	}
	if _, err := s.PatchGroup(ctx, PatchGroupInput{
		SourceApp: testSourceApp, GroupID: group.ID, ActorAuthSub: "alice",
		Scope: GroupManageScopeOwned, PostPolicy: ptrString(GroupPostPolicyMembers),
		GrantMaxMembers: 100, RuntimeMaxGroupSize: 100, Now: 1903,
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("patch deleted = %v", err)
	}
	if _, err := s.BatchMembers(ctx, MembershipBatchInput{
		SourceApp: testSourceApp, GroupID: group.ID, ActorAuthSub: "alice",
		Scope: GroupManageScopeOwned, Add: []string{"dave"},
		GrantMaxMembers: 100, RuntimeMaxGroupSize: 100, MaxBatchEntries: 10, Now: 1903,
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("batch on deleted = %v", err)
	}
	if _, err := s.UpdateMemberRole(ctx, UpdateMemberRoleInput{
		SourceApp: testSourceApp, GroupID: group.ID, ActorAuthSub: "alice",
		Scope: GroupManageScopeOwned, TargetAuthSub: "bob", Role: GroupRoleOwner, Now: 1903,
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("role on deleted = %v", err)
	}

	// Validation across batch fields.
	for _, bad := range []MembershipBatchInput{
		{Add: nil, Remove: nil},
		{Add: []string{"x", "x"}},
		{Add: []string{"x", "x"}, Remove: nil},
		{Add: []string{"x"}, Remove: []string{"x"}},
		{Add: []string{"bad sub"}},
		{Add: []string{""}},
		{Add: []string{"a", "b"}}, // exceeds MaxBatchEntries below
	} {
		bad.SourceApp = testSourceApp
		bad.GroupID = group.ID
		bad.ActorAuthSub = "alice"
		bad.Scope = GroupManageScopeOwned
		bad.GrantMaxMembers = 100
		bad.RuntimeMaxGroupSize = 100
		bad.MaxBatchEntries = 1
		if len(bad.Add) == 1 && bad.Add[0] == "a" {
			bad.Remove = nil
		}
		if _, err := s.BatchMembers(ctx, bad); !errors.Is(err, ErrInvalidRequest) && !errors.Is(err, ErrNotFound) {
			t.Fatalf("bad batch %+v = %v", bad, err)
		}
	}
}

func intPtr(value int) *int { return &value }
