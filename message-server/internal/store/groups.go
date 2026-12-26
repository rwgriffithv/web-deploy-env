package store

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"strings"

	"github.com/rwgriffithv/web-deploy-env/message-server/internal/moderation"
)

const (
	GroupKindList   = "list"
	GroupKindRoom   = "room"
	GroupKindDirect = "direct"

	GroupPostPolicyMembers = "members"
	GroupPostPolicyOwners  = "owners"

	GroupVisibilityMembers = "members"
	GroupVisibilityOwners  = "owners"

	GroupRoleOwner  = "owner"
	GroupRoleMember = "member"

	GroupScopeMember = "member"
	GroupScopeAll    = "all"

	GroupManageScopeOwned = "owned"
)

var labelPattern = regexp.MustCompile(`^[a-z][a-z0-9._-]{0,63}$`)

// Group is the durable roster record plus the caller-specific response view.
type Group struct {
	ID                string  `json:"id"`
	SourceApp         string  `json:"-"`
	Label             string  `json:"label"`
	Kind              string  `json:"kind"`
	DisplayName       string  `json:"displayName"`
	ContentProtection string  `json:"contentProtection"`
	PostPolicy        string  `json:"postPolicy"`
	MemberVisibility  string  `json:"memberVisibility"`
	MemberLimit       int     `json:"memberLimit"`
	MemberCount       *int    `json:"memberCount,omitempty"`
	MembershipVersion int     `json:"membershipVersion"`
	Role              *string `json:"role"`
	CreatedByAuthSub  string  `json:"-"`
	ClientKey         *string `json:"-"`
	ClientRequestHash *string `json:"-"`
	CreatedAt         int64   `json:"createdAt"`
	UpdatedAt         int64   `json:"updatedAt"`
	DeletedAt         *int64  `json:"deletedAt,omitempty"`
}

// GroupMember is one active membership directory entry.
type GroupMember struct {
	AuthSub string `json:"authSub"`
	Role    string `json:"role"`
	AddedAt int64  `json:"addedAt"`
}

type CreateGroupInput struct {
	SourceApp           string
	ActorAuthSub        string
	Label               string
	Kind                string
	DisplayName         string
	ContentProtection   string
	PostPolicy          string
	MemberVisibility    string
	MemberLimit         int
	InitialMembers      []string
	ClientKey           *string
	Scope               string
	GrantMaxMembers     int
	RuntimeMaxGroupSize int
	MaxBatchEntries     int
	Now                 int64
}

type CreateGroupResult struct {
	Group   Group
	Created bool
}

type PatchGroupInput struct {
	SourceApp           string
	GroupID             string
	ActorAuthSub        string
	Scope               string
	DisplayName         *string
	PostPolicy          *string
	MemberLimit         *int
	GrantMaxMembers     int
	RuntimeMaxGroupSize int
	Now                 int64
}

type DeleteGroupInput struct {
	SourceApp    string
	GroupID      string
	ActorAuthSub string
	Scope        string
	Now          int64
}

type MembershipBatchInput struct {
	SourceApp           string
	GroupID             string
	ActorAuthSub        string
	Scope               string
	Add                 []string
	Remove              []string
	GrantMaxMembers     int
	RuntimeMaxGroupSize int
	MaxBatchEntries     int
	Now                 int64
}

type MembershipBatchResult struct {
	Added             int `json:"added"`
	Removed           int `json:"removed"`
	Unchanged         int `json:"unchanged"`
	MemberCount       int `json:"memberCount"`
	MembershipVersion int `json:"membershipVersion"`
}

type UpdateMemberRoleInput struct {
	SourceApp     string
	GroupID       string
	ActorAuthSub  string
	Scope         string
	TargetAuthSub string
	Role          string
	Now           int64
}

const groupColumns = `id, source_app, label, kind, display_name,
	content_protection, post_policy, member_visibility, member_limit,
	membership_version, created_by_auth_sub, client_key, client_request_hash,
	created_at, updated_at, deleted_at`

func scanGroup(row interface{ Scan(dest ...any) error }) (*Group, error) {
	var (
		group             Group
		clientKey         sql.NullString
		clientRequestHash sql.NullString
		deletedAt         sql.NullInt64
	)
	if err := row.Scan(
		&group.ID, &group.SourceApp, &group.Label, &group.Kind, &group.DisplayName,
		&group.ContentProtection, &group.PostPolicy, &group.MemberVisibility,
		&group.MemberLimit, &group.MembershipVersion, &group.CreatedByAuthSub,
		&clientKey, &clientRequestHash, &group.CreatedAt, &group.UpdatedAt,
		&deletedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	if clientKey.Valid {
		value := clientKey.String
		group.ClientKey = &value
	}
	if clientRequestHash.Valid {
		value := clientRequestHash.String
		group.ClientRequestHash = &value
	}
	if deletedAt.Valid {
		group.DeletedAt = ptrInt(deletedAt.Int64)
	}
	return &group, nil
}

func prefixedGroupColumns(alias string) string {
	columns := strings.Split(groupColumns, ",")
	for i, column := range columns {
		columns[i] = alias + "." + strings.TrimSpace(column)
	}
	return strings.Join(columns, ", ")
}

func activeRole(ctx context.Context, q queryer, groupID, authSub string) (*string, error) {
	var role string
	err := q.QueryRowContext(ctx,
		`SELECT role FROM group_memberships
		 WHERE group_id = ? AND auth_sub = ? AND removed_version IS NULL`,
		groupID, authSub,
	).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &role, nil
}

func countActiveMembers(ctx context.Context, q queryer, groupID string) (int, error) {
	var count int
	err := q.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM group_memberships
		 WHERE group_id = ? AND removed_version IS NULL`, groupID,
	).Scan(&count)
	return count, err
}

func groupViewForActor(ctx context.Context, q queryer, group Group, actor, scope string) (Group, error) {
	role, err := activeRole(ctx, q, group.ID, actor)
	if err != nil {
		return Group{}, err
	}
	group.Role = role
	seeCount := scope == GroupScopeAll || group.MemberVisibility == GroupVisibilityMembers ||
		(role != nil && *role == GroupRoleOwner)
	if seeCount {
		count, err := countActiveMembers(ctx, q, group.ID)
		if err != nil {
			return Group{}, err
		}
		group.MemberCount = &count
	} else {
		group.MemberCount = nil
	}
	return group, nil
}

func requireGroupOwner(ctx context.Context, q queryer, groupID, actor, scope string) error {
	if scope != GroupManageScopeOwned {
		return ErrCapabilityScope
	}
	role, err := activeRole(ctx, q, groupID, actor)
	if err != nil {
		return err
	}
	if role == nil || *role != GroupRoleOwner {
		return ErrNotFound
	}
	return nil
}

func loadGroupByID(ctx context.Context, q queryer, sourceApp, groupID string) (*Group, error) {
	group, err := scanGroup(q.QueryRowContext(ctx,
		`SELECT `+groupColumns+` FROM groups WHERE id = ? AND source_app = ?`,
		groupID, sourceApp,
	))
	if err != nil {
		return nil, err
	}
	if group == nil {
		return nil, ErrNotFound
	}
	return group, nil
}

func validateGroupFields(label, kind, displayName, protection, postPolicy, visibility string) (string, string, error) {
	if !labelPattern.MatchString(label) || label == "direct" {
		return "", "", ErrInvalidRequest
	}
	if kind != GroupKindList && kind != GroupKindRoom {
		return "", "", ErrInvalidRequest
	}
	cleanName, err := ValidateGroupDisplayName(displayName)
	if err != nil {
		return "", "", ErrInvalidRequest
	}
	if protection != ContentProtectionE2EE && protection != ContentProtectionManaged &&
		protection != ContentProtectionPlaintext {
		return "", "", ErrContentProtectionUnsupported
	}
	if postPolicy != GroupPostPolicyMembers && postPolicy != GroupPostPolicyOwners {
		return "", "", ErrInvalidRequest
	}
	if visibility != GroupVisibilityMembers && visibility != GroupVisibilityOwners {
		return "", "", ErrInvalidRequest
	}
	return cleanName, protection, nil
}

func validateInitialMembers(members []string, actor string, maxBatch int) error {
	if maxBatch <= 0 {
		maxBatch = 1000
	}
	if len(members) > maxBatch {
		return ErrInvalidRequest
	}
	seen := map[string]bool{}
	for _, member := range members {
		if !visibleOpaque(member) || member == actor || seen[member] {
			return ErrInvalidRequest
		}
		seen[member] = true
	}
	return nil
}

func validateGroupBudget(total, memberLimit, grantMax, runtimeMax int) error {
	if memberLimit > grantMax {
		return ErrCapabilityScope
	}
	if memberLimit > runtimeMax {
		return ErrGroupMemberLimit
	}
	if total > memberLimit {
		return ErrGroupMemberLimit
	}
	return nil
}

// CreateGroup always creates a fresh generic group unless the creator-scoped
// clientKey replays an active same-hash create. Labels/display names are not
// unique.
func (s *Store) CreateGroup(ctx context.Context, input CreateGroupInput) (*CreateGroupResult, error) {
	if input.Now == 0 {
		input.Now = nowUnix()
	}
	if input.Scope != GroupManageScopeOwned {
		return nil, ErrCapabilityScope
	}
	cleanName, _, err := validateGroupFields(input.Label, input.Kind, input.DisplayName,
		input.ContentProtection, input.PostPolicy, input.MemberVisibility)
	if err != nil {
		return nil, err
	}
	input.DisplayName = cleanName
	if input.MemberLimit < 1 || input.MemberLimit > 1000000 {
		return nil, ErrInvalidRequest
	}
	if input.ClientKey != nil && !visibleOpaque(*input.ClientKey) {
		return nil, ErrInvalidRequest
	}
	if err := validateInitialMembers(input.InitialMembers, input.ActorAuthSub, input.MaxBatchEntries); err != nil {
		return nil, err
	}
	if input.ContentProtection == ContentProtectionE2EE && len(input.InitialMembers) == 0 {
		return nil, ErrInvalidRequest
	}
	if err := validateGroupBudget(1+len(input.InitialMembers), input.MemberLimit,
		input.GrantMaxMembers, input.RuntimeMaxGroupSize); err != nil {
		return nil, err
	}
	hash, err := GroupCreateRequestHash(GroupCreateHashPayload{
		SourceApp:         input.SourceApp,
		Label:             input.Label,
		Kind:              input.Kind,
		DisplayName:       input.DisplayName,
		ContentProtection: input.ContentProtection,
		PostPolicy:        input.PostPolicy,
		MemberVisibility:  input.MemberVisibility,
		MemberLimit:       input.MemberLimit,
		InitialMembers:    append([]string(nil), input.InitialMembers...),
	})
	if err != nil {
		return nil, ErrInvalidRequest
	}
	return s.createGroupRecord(ctx, input, input.InitialMembers, hash, false)
}

func (s *Store) createGroupRecord(ctx context.Context, input CreateGroupInput,
	initialMembers []string, hash string, direct bool) (*CreateGroupResult, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	now := input.Now
	if input.ClientKey != nil {
		existing, err := scanGroup(tx.QueryRowContext(ctx,
			`SELECT `+groupColumns+` FROM groups
			 WHERE source_app = ? AND created_by_auth_sub = ? AND client_key = ?`,
			input.SourceApp, input.ActorAuthSub, *input.ClientKey,
		))
		if err != nil {
			return nil, err
		}
		if existing != nil {
			if existing.DeletedAt != nil {
				return nil, ErrInvalidState
			}
			role, err := activeRole(ctx, tx, existing.ID, input.ActorAuthSub)
			if err != nil {
				return nil, err
			}
			if role == nil {
				return nil, ErrInvalidState
			}
			if existing.ClientRequestHash == nil || *existing.ClientRequestHash != hash {
				return nil, ErrIdempotencyConflict
			}
			view, err := groupViewForActor(ctx, tx, *existing, input.ActorAuthSub, GroupScopeMember)
			if err != nil {
				return nil, err
			}
			if err := tx.Commit(); err != nil {
				return nil, err
			}
			return &CreateGroupResult{Group: view, Created: false}, nil
		}
	}
	verdict, err := s.evaluateModeration([]string{input.DisplayName})
	if err != nil {
		return nil, err
	}
	groupID := NewID()
	var clientRequestHash *string
	if input.ClientKey != nil {
		clientRequestHash = &hash
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO groups
		 (id, source_app, label, kind, display_name, content_protection,
		  post_policy, member_visibility, member_limit, membership_version,
		  created_by_auth_sub, client_key, client_request_hash, created_at,
		  updated_at, deleted_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?, ?, ?, NULL)`,
		groupID, input.SourceApp, input.Label, input.Kind, input.DisplayName,
		input.ContentProtection, input.PostPolicy, input.MemberVisibility,
		input.MemberLimit, input.ActorAuthSub, nullString(input.ClientKey),
		nullString(clientRequestHash), now, now,
	)
	if err != nil {
		if input.ClientKey != nil && IsUniqueViolation(err) {
			_ = tx.Rollback()
			return s.createGroupRecord(ctx, input, initialMembers, hash, direct)
		}
		return nil, err
	}
	roles := map[string]string{input.ActorAuthSub: GroupRoleOwner}
	for _, member := range initialMembers {
		if direct && len(initialMembers) == 1 {
			roles[member] = GroupRoleOwner
		} else {
			roles[member] = GroupRoleMember
		}
	}
	members := []string{input.ActorAuthSub}
	members = append(members, initialMembers...)
	for _, member := range members {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO group_memberships
			 (group_id, auth_sub, role, added_version, removed_version,
			  added_by_auth_sub, added_at, removed_at)
			 VALUES (?, ?, ?, 1, NULL, ?, ?, NULL)`,
			groupID, member, roles[member], input.ActorAuthSub, now,
		); err != nil {
			return nil, err
		}
	}
	group, err := loadGroupByID(ctx, tx, input.SourceApp, groupID)
	if err != nil {
		return nil, err
	}
	view, err := groupViewForActor(ctx, tx, *group, input.ActorAuthSub, GroupScopeMember)
	if err != nil {
		return nil, err
	}
	if err := insertWarningForVerdictTx(ctx, tx, input.ActorAuthSub, verdict, nil, now); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &CreateGroupResult{Group: view, Created: true}, nil
}

// GetGroup returns group metadata under the read access matrix.
func (s *Store) GetGroup(ctx context.Context, sourceApp, groupID, actor, scope string) (*Group, error) {
	group, err := loadGroupByID(ctx, s.db, sourceApp, groupID)
	if err != nil {
		return nil, err
	}
	if scope != GroupScopeAll {
		role, err := activeRole(ctx, s.db, groupID, actor)
		if err != nil {
			return nil, err
		}
		if role == nil {
			return nil, ErrNotFound
		}
	}
	view, err := groupViewForActor(ctx, s.db, *group, actor, scope)
	if err != nil {
		return nil, err
	}
	return &view, nil
}

// ListGroups returns groups visible to the caller with (created_at, id) keyset paging.
func (s *Store) ListGroups(ctx context.Context, sourceApp, actor, scope string, includeDeleted bool, limit int, cursor *Cursor) ([]Group, *Cursor, error) {
	clauses := []string{"g.source_app = ?"}
	args := []any{sourceApp}
	if !includeDeleted {
		clauses = append(clauses, "g.deleted_at IS NULL")
	}
	if scope != GroupScopeAll {
		clauses = append(clauses, `EXISTS (
			SELECT 1 FROM group_memberships gm
			WHERE gm.group_id = g.id AND gm.auth_sub = ?
			  AND gm.removed_version IS NULL
		)`)
		args = append(args, actor)
	}
	if cursor != nil {
		clauses = append(clauses, "(g.created_at < ? OR (g.created_at = ? AND g.id < ?))")
		args = append(args, cursor.CreatedAt, cursor.CreatedAt, cursor.ID)
	}
	args = append(args, limit+1)
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+prefixedGroupColumns("g")+` FROM groups g
		 WHERE `+strings.Join(clauses, " AND ")+`
		 ORDER BY g.created_at DESC, g.id DESC LIMIT ?`,
		args...,
	)
	if err != nil {
		return nil, nil, err
	}
	raw := []Group{}
	for rows.Next() {
		group, err := scanGroup(rows)
		if err != nil {
			_ = rows.Close()
			return nil, nil, err
		}
		raw = append(raw, *group)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, nil, err
	}
	_ = rows.Close()
	var next *Cursor
	if len(raw) > limit {
		raw = raw[:limit]
		last := raw[len(raw)-1]
		next = &Cursor{CreatedAt: last.CreatedAt, ID: last.ID}
	}
	items := make([]Group, 0, len(raw))
	for _, group := range raw {
		view, err := groupViewForActor(ctx, s.db, group, actor, scope)
		if err != nil {
			return nil, nil, err
		}
		items = append(items, view)
	}
	return items, next, nil
}

// PatchGroup updates mutable policy/limit/display name on an active group.
func (s *Store) PatchGroup(ctx context.Context, input PatchGroupInput) (*Group, error) {
	if input.Now == 0 {
		input.Now = nowUnix()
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
	displayName := group.DisplayName
	if input.DisplayName != nil {
		clean, err := ValidateGroupDisplayName(*input.DisplayName)
		if err != nil {
			return nil, ErrInvalidRequest
		}
		displayName = clean
	}
	postPolicy := group.PostPolicy
	if input.PostPolicy != nil {
		if *input.PostPolicy != GroupPostPolicyMembers && *input.PostPolicy != GroupPostPolicyOwners {
			return nil, ErrInvalidRequest
		}
		postPolicy = *input.PostPolicy
	}
	memberLimit := group.MemberLimit
	if input.MemberLimit != nil {
		if *input.MemberLimit < 1 || *input.MemberLimit > 1000000 {
			return nil, ErrInvalidRequest
		}
		if *input.MemberLimit > input.GrantMaxMembers {
			return nil, ErrCapabilityScope
		}
		count, err := countActiveMembers(ctx, tx, group.ID)
		if err != nil {
			return nil, err
		}
		if *input.MemberLimit > input.RuntimeMaxGroupSize || *input.MemberLimit < count {
			return nil, ErrGroupMemberLimit
		}
		memberLimit = *input.MemberLimit
	}
	var warnTerm *string
	if input.DisplayName != nil {
		verdict, err := s.evaluateModeration([]string{displayName})
		if err != nil {
			return nil, err
		}
		if verdict.Action == moderation.ActionWarn {
			value := verdict.MatchedTerm
			warnTerm = &value
		}
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE groups
		 SET display_name = ?, post_policy = ?, member_limit = ?, updated_at = ?
		 WHERE id = ? AND deleted_at IS NULL`,
		displayName, postPolicy, memberLimit, input.Now, group.ID,
	); err != nil {
		return nil, err
	}
	if warnTerm != nil {
		if err := issueSensitiveWarningTx(ctx, tx, input.ActorAuthSub, *warnTerm, nil, input.Now); err != nil {
			return nil, err
		}
	}
	updated, err := loadGroupByID(ctx, tx, input.SourceApp, input.GroupID)
	if err != nil {
		return nil, err
	}
	view, err := groupViewForActor(ctx, tx, *updated, input.ActorAuthSub, GroupScopeMember)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &view, nil
}

// DeleteGroup soft-deletes a group idempotently.
func (s *Store) DeleteGroup(ctx context.Context, input DeleteGroupInput) (*Group, error) {
	if input.Now == 0 {
		input.Now = nowUnix()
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
	if err := requireGroupOwner(ctx, tx, group.ID, input.ActorAuthSub, input.Scope); err != nil {
		return nil, err
	}
	if group.DeletedAt == nil {
		if _, err := tx.ExecContext(ctx,
			`UPDATE groups SET deleted_at = ?, updated_at = ? WHERE id = ? AND deleted_at IS NULL`,
			input.Now, input.Now, group.ID,
		); err != nil {
			return nil, err
		}
	}
	updated, err := loadGroupByID(ctx, tx, input.SourceApp, input.GroupID)
	if err != nil {
		return nil, err
	}
	view, err := groupViewForActor(ctx, tx, *updated, input.ActorAuthSub, GroupScopeMember)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &view, nil
}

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
		 WHERE group_id = ? AND removed_version IS NULL`, group.ID)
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
			 SET removed_version = ?, removed_at = ?
			 WHERE group_id = ? AND auth_sub = ? AND removed_version IS NULL`,
			newVersion, input.Now, group.ID, authSub,
		); err != nil {
			return nil, err
		}
	}
	for _, authSub := range added {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO group_memberships
			 (group_id, auth_sub, role, added_version, removed_version,
			  added_by_auth_sub, added_at, removed_at)
			 VALUES (?, ?, ?, ?, NULL, ?, ?, NULL)`,
			group.ID, authSub, GroupRoleMember, newVersion, input.ActorAuthSub, input.Now,
		); err != nil {
			return nil, err
		}
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE groups SET membership_version = ?, updated_at = ?
		 WHERE id = ? AND deleted_at IS NULL`,
		newVersion, input.Now, group.ID,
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
	var addedAt int64
	err = tx.QueryRowContext(ctx,
		`SELECT role, added_at FROM group_memberships
		 WHERE group_id = ? AND auth_sub = ? AND removed_version IS NULL`,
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
			 WHERE group_id = ? AND removed_version IS NULL AND role = 'owner'`,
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
			`UPDATE group_memberships SET role = ?
			 WHERE group_id = ? AND auth_sub = ? AND removed_version IS NULL`,
			input.Role, group.ID, input.TargetAuthSub,
		); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE groups SET updated_at = ? WHERE id = ? AND deleted_at IS NULL`,
			input.Now, group.ID,
		); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &GroupMember{AuthSub: input.TargetAuthSub, Role: input.Role, AddedAt: addedAt}, nil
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
	clauses := []string{"group_id = ?", "removed_version IS NULL"}
	args := []any{groupID}
	if cursorAuthSub != nil {
		clauses = append(clauses, "auth_sub > ?")
		args = append(args, *cursorAuthSub)
	}
	args = append(args, limit+1)
	rows, err := s.db.QueryContext(ctx,
		`SELECT auth_sub, role, added_at FROM group_memberships
		 WHERE `+strings.Join(clauses, " AND ")+`
		 ORDER BY auth_sub ASC LIMIT ?`,
		args...,
	)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rows.Close() }()
	items := []GroupMember{}
	for rows.Next() {
		var member GroupMember
		if err := rows.Scan(&member.AuthSub, &member.Role, &member.AddedAt); err != nil {
			return nil, nil, err
		}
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
