package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

const (
	ReservedDirectLabel = "direct"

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

const groupColumns = `id, source_app, label, display_name,
	content_protection, post_policy, member_visibility, member_limit,
	membership_version, created_by_auth_sub, client_key, client_request_hash,
	created_at, updated_at, deleted_at`

func scanGroup(row interface{ Scan(dest ...any) error }) (*Group, error) {
	var (
		group             Group
		clientKey         sql.NullString
		clientRequestHash sql.NullString
		createdAt         time.Time
		updatedAt         time.Time
		deletedAt         sql.NullTime
	)
	if err := row.Scan(
		&group.ID, &group.SourceApp, &group.Label, &group.DisplayName,
		&group.ContentProtection, &group.PostPolicy, &group.MemberVisibility,
		&group.MemberLimit, &group.MembershipVersion, &group.CreatedByAuthSub,
		&clientKey, &clientRequestHash, &createdAt, &updatedAt,
		&deletedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	group.CreatedAt = createdAt.Unix()
	group.UpdatedAt = updatedAt.Unix()
	group.DeletedAt = nullableTimeUnix(deletedAt)
	if clientKey.Valid {
		value := clientKey.String
		group.ClientKey = &value
	}
	if clientRequestHash.Valid {
		value := clientRequestHash.String
		group.ClientRequestHash = &value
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
		 WHERE group_id = $1 AND auth_sub = $2 AND removed_version IS NULL`,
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
		 WHERE group_id = $1 AND removed_version IS NULL`, groupID,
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
		`SELECT `+groupColumns+` FROM groups WHERE id = $1 AND source_app = $2`,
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

func validateGroupFields(label, displayName, protection, postPolicy, visibility string) (string, string, error) {
	if !labelPattern.MatchString(label) || label == ReservedDirectLabel {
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
	cleanName, _, err := validateGroupFields(input.Label, input.DisplayName,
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
			 WHERE source_app = $1 AND created_by_auth_sub = $2 AND client_key = $3`,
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
	if err := s.evaluateModeration([]string{input.DisplayName}); err != nil {
		return nil, err
	}
	groupID := NewID()
	var clientRequestHash *string
	if input.ClientKey != nil {
		clientRequestHash = &hash
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO groups
		 (id, source_app, label, display_name, content_protection,
		  post_policy, member_visibility, member_limit, membership_version,
		  created_by_auth_sub, client_key, client_request_hash, created_at,
		  updated_at, deleted_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 1, $9, $10, $11, $12, $13, NULL)`,
		groupID, input.SourceApp, input.Label, input.DisplayName,
		input.ContentProtection, input.PostPolicy, input.MemberVisibility,
		input.MemberLimit, input.ActorAuthSub, nullString(input.ClientKey),
		nullString(clientRequestHash), unixTimestamp(now), unixTimestamp(now),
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
			 VALUES ($1, $2, $3, 1, NULL, $4, $5, NULL)`,
			groupID, member, roles[member], input.ActorAuthSub, unixTimestamp(now),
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
	clauses := []string{"g.source_app = $1"}
	args := []any{sourceApp}
	if !includeDeleted {
		clauses = append(clauses, "g.deleted_at IS NULL")
	}
	if scope != GroupScopeAll {
		ph := len(args) + 1
		clauses = append(clauses, fmt.Sprintf(`EXISTS (
			SELECT 1 FROM group_memberships gm
			WHERE gm.group_id = g.id AND gm.auth_sub = $%d
			  AND gm.removed_version IS NULL
		)`, ph))
		args = append(args, actor)
	}
	if cursor != nil {
		ph := len(args) + 1
		clauses = append(clauses, fmt.Sprintf(
			"(g.created_at < $%d OR (g.created_at = $%d AND g.id < $%d))",
			ph, ph+1, ph+2))
		args = append(args, unixTimestamp(cursor.CreatedAt), unixTimestamp(cursor.CreatedAt), cursor.ID)
	}
	limitIdx := len(args) + 1
	args = append(args, limit+1)
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+prefixedGroupColumns("g")+` FROM groups g
		 WHERE `+strings.Join(clauses, " AND ")+`
		 ORDER BY g.created_at DESC, g.id DESC LIMIT $`+itoa(limitIdx),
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
	if input.DisplayName != nil {
		if err := s.evaluateModeration([]string{displayName}); err != nil {
			return nil, err
		}
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE groups
		 SET display_name = $1, post_policy = $2, member_limit = $3, updated_at = $4
		 WHERE id = $5 AND deleted_at IS NULL`,
		displayName, postPolicy, memberLimit, unixTimestamp(input.Now), group.ID,
	); err != nil {
		return nil, err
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
			`UPDATE groups SET deleted_at = $1, updated_at = $2 WHERE id = $3 AND deleted_at IS NULL`,
			unixTimestamp(input.Now), unixTimestamp(input.Now), group.ID,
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
