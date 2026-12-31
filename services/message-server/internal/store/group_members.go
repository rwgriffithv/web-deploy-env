package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// BatchMembers applies an idempotent atomic membership batch. E2EE groups are
// immutable.
func (s *Store) BatchMembers(ctx context.Context, input MembershipBatchInput) (*MembershipBatchResult, error) {
	if input.Now == 0 {
		input.Now = nowUnix()
	}
	if len(input.Add)+len(input.Remove) == 0 || len(input.Add)+len(input.Remove) > input.MaxBatchEntries {
		return nil, ErrInvalidRequest
	}
	seen := map[string]bool{}
	for _, value := range input.Add {
		if !visibleOpaque(value) || seen[value] {
			return nil, ErrInvalidRequest
		}
		seen[value] = true
	}
	for _, value := range input.Remove {
		if !visibleOpaque(value) || seen[value] {
			return nil, ErrInvalidRequest
		}
		seen[value] = true
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	group, err := loadGroupByID(ctx, tx, input.SourceApp, input.GroupID)
	if err != nil {
		return nil, err
	}
	if group.DeletedAt != nil {
		return nil, ErrNotFound
	}
	if err := requireGroupOwner(ctx, tx, group.ID, input.ActorAuthSub, input.Scope); err != nil {
		return nil, err
	}
	if group.ContentProtection == ContentProtectionE2EE {
		return nil, ErrGroupMembersImmutable
	}
	active := map[string]string{}
	rows, err := tx.QueryContext(ctx,
		`SELECT auth_sub, role FROM group_memberships
		 WHERE group_id = $1 AND removed_version IS NULL`, group.ID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var authSub, role string
		if err := rows.Scan(&authSub, &role); err != nil {
			_ = rows.Close()
			return nil, err
		}
		active[authSub] = role
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()
	resulting := make(map[string]string, len(active)+len(input.Add))
	for authSub, role := range active {
		resulting[authSub] = role
	}
	added := []string{}
	removed := []string{}
	unchanged := 0
	for _, authSub := range input.Add {
		if _, ok := resulting[authSub]; ok {
			unchanged++
			continue
		}
		resulting[authSub] = GroupRoleMember
		added = append(added, authSub)
	}
	for _, authSub := range input.Remove {
		if _, ok := resulting[authSub]; !ok {
			unchanged++
			continue
		}
		delete(resulting, authSub)
		removed = append(removed, authSub)
	}
	ownerCount := 0
	for _, role := range resulting {
		if role == GroupRoleOwner {
			ownerCount++
		}
	}
	if ownerCount == 0 {
		return nil, ErrGroupOwnerRequired
	}
	if len(resulting) > input.GrantMaxMembers {
		return nil, ErrCapabilityScope
	}
	if len(resulting) > group.MemberLimit || len(resulting) > input.RuntimeMaxGroupSize {
		return nil, ErrGroupMemberLimit
	}
	if len(added) == 0 && len(removed) == 0 {
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return &MembershipBatchResult{
			Added: 0, Removed: 0, Unchanged: unchanged,
			MemberCount: len(resulting), MembershipVersion: group.MembershipVersion,
		}, nil
	}
	newVersion := group.MembershipVersion + 1
	for _, authSub := range removed {
		if _, err := tx.ExecContext(ctx,
			`UPDATE group_memberships
			 SET removed_version = $1, removed_at = $2
			 WHERE group_id = $3 AND auth_sub = $4 AND removed_version IS NULL`,
			newVersion, unixTimestamp(input.Now), group.ID, authSub,
		); err != nil {
			return nil, err
		}
	}
	for _, authSub := range added {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO group_memberships
			 (group_id, auth_sub, role, added_version, removed_version,
			  added_by_auth_sub, added_at, removed_at)
			 VALUES ($1, $2, $3, $4, NULL, $5, $6, NULL)`,
			group.ID, authSub, GroupRoleMember, newVersion, input.ActorAuthSub,
			unixTimestamp(input.Now),
		); err != nil {
			return nil, err
		}
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE groups SET membership_version = $1, updated_at = $2
		 WHERE id = $3 AND deleted_at IS NULL`,
		newVersion, unixTimestamp(input.Now), group.ID,
	); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &MembershipBatchResult{
		Added: len(added), Removed: len(removed), Unchanged: unchanged,
		MemberCount: len(resulting), MembershipVersion: newVersion,
	}, nil
}

// UpdateMemberRole promotes or demotes one active member (allowed on E2EE
// groups as ordinary metadata with the last-owner guard).
func (s *Store) UpdateMemberRole(ctx context.Context, input UpdateMemberRoleInput) (*GroupMember, error) {
	if input.Now == 0 {
		input.Now = nowUnix()
	}
	if input.Role != GroupRoleOwner && input.Role != GroupRoleMember {
		return nil, ErrInvalidRequest
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	group, err := loadGroupByID(ctx, tx, input.SourceApp, input.GroupID)
	if err != nil {
		return nil, err
	}
	if group.DeletedAt != nil {
		return nil, ErrNotFound
	}
	if err := requireGroupOwner(ctx, tx, group.ID, input.ActorAuthSub, input.Scope); err != nil {
		return nil, err
	}
	var currentRole string
	var addedAt time.Time
	err = tx.QueryRowContext(ctx,
		`SELECT role, added_at FROM group_memberships
		 WHERE group_id = $1 AND auth_sub = $2 AND removed_version IS NULL`,
		group.ID, input.TargetAuthSub,
	).Scan(&currentRole, &addedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if currentRole == GroupRoleOwner && input.Role == GroupRoleMember {
		var owners int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM group_memberships
			 WHERE group_id = $1 AND removed_version IS NULL AND role = 'owner'`,
			group.ID,
		).Scan(&owners); err != nil {
			return nil, err
		}
		if owners <= 1 {
			return nil, ErrGroupOwnerRequired
		}
	}
	if currentRole != input.Role {
		if _, err := tx.ExecContext(ctx,
			`UPDATE group_memberships SET role = $1
			 WHERE group_id = $2 AND auth_sub = $3 AND removed_version IS NULL`,
			input.Role, group.ID, input.TargetAuthSub,
		); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE groups SET updated_at = $1 WHERE id = $2 AND deleted_at IS NULL`,
			unixTimestamp(input.Now), group.ID,
		); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &GroupMember{AuthSub: input.TargetAuthSub, Role: input.Role, AddedAt: addedAt.Unix()}, nil
}

// ListGroupMembers returns the active member directory under the access matrix.
func (s *Store) ListGroupMembers(ctx context.Context, sourceApp, groupID, actor, scope string, limit int, cursorAuthSub *string) ([]GroupMember, *string, error) {
	group, err := loadGroupByID(ctx, s.db, sourceApp, groupID)
	if err != nil {
		return nil, nil, err
	}
	if scope != GroupScopeAll {
		role, err := activeRole(ctx, s.db, groupID, actor)
		if err != nil {
			return nil, nil, err
		}
		if role == nil {
			return nil, nil, ErrNotFound
		}
		if group.MemberVisibility == GroupVisibilityOwners && *role != GroupRoleOwner {
			return nil, nil, ErrGroupDirectoryForbidden
		}
	}
	clauses := []string{"group_id = $1", "removed_version IS NULL"}
	args := []any{groupID}
	if cursorAuthSub != nil {
		clauses = append(clauses, "auth_sub > $2")
		args = append(args, *cursorAuthSub)
	}
	limitIdx := len(args) + 1
	args = append(args, limit+1)
	rows, err := s.db.QueryContext(ctx,
		`SELECT auth_sub, role, added_at FROM group_memberships
		 WHERE `+strings.Join(clauses, " AND ")+`
		 ORDER BY auth_sub ASC LIMIT $`+itoa(limitIdx),
		args...,
	)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rows.Close() }()
	items := []GroupMember{}
	for rows.Next() {
		var (
			member  GroupMember
			addedAt time.Time
		)
		if err := rows.Scan(&member.AuthSub, &member.Role, &addedAt); err != nil {
			return nil, nil, err
		}
		member.AddedAt = addedAt.Unix()
		items = append(items, member)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	var next *string
	if len(items) > limit {
		items = items[:limit]
		value := items[len(items)-1].AuthSub
		next = &value
	}
	return items, next, nil
}
