package httpapi

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"

	"github.com/rwgriffithv/web-deploy-env/message-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/message-server/internal/authcap"
	"github.com/rwgriffithv/web-deploy-env/message-server/internal/store"
)

var labelPattern = regexp.MustCompile(`^[a-z][a-z0-9._-]{0,63}$`)

func (s *Server) groupManageGrant(r *http.Request) (*authcap.GroupManageGrant, error) {
	tokenValue, err := authcap.CapabilityFromHeader(r.Header.Get("Authorization"))
	if err != nil {
		return nil, err
	}
	return s.verifier.VerifyGroupManage(r.Context(), tokenValue)
}

func requireGroupScope(grant *authcap.ReadGrant) error {
	if grant.GroupScope != "member" && grant.GroupScope != "all" {
		return authcap.ErrScope
	}
	return nil
}

func parseGroupLimit(raw string, fallback, max int) (int, error) {
	if raw == "" {
		return fallback, nil
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value < 1 || value > max {
		return 0, apierr.New(400, "invalid_request")
	}
	return value, nil
}

func parseIncludeDeleted(raw string) (bool, error) {
	if raw == "" || raw == "false" {
		return false, nil
	}
	if raw == "true" {
		return true, nil
	}
	return false, apierr.New(400, "invalid_request")
}

type createGroupRequest struct {
	Label            *string `json:"label"`
	Kind             *string `json:"kind"`
	PostPolicy       *string `json:"postPolicy"`
	MemberVisibility *string `json:"memberVisibility"`
	MemberLimit      *int    `json:"memberLimit"`
}

func (s *Server) groups(w http.ResponseWriter, r *http.Request) error {
	switch r.Method {
	case http.MethodGet:
		return s.listGroups(w, r)
	case http.MethodPost:
		return s.createGroup(w, r)
	default:
		return apierr.New(404, "not_found")
	}
}

func (s *Server) listGroups(w http.ResponseWriter, r *http.Request) error {
	grant, err := s.readGrant(r)
	if err != nil {
		return err
	}
	if err := requireGroupScope(grant); err != nil {
		return err
	}
	if err := s.acquire(w, "read", grant.Principal); err != nil {
		return err
	}
	values := r.URL.Query()
	limit, err := parseGroupLimit(values.Get("limit"), 50, 50)
	if err != nil {
		return err
	}
	includeDeleted, err := parseIncludeDeleted(values.Get("includeDeleted"))
	if err != nil {
		return err
	}
	var cursor *store.Cursor
	if raw := values.Get("cursor"); raw != "" {
		cursor, err = s.decodeCreatedCursor("groups", raw)
		if err != nil {
			return err
		}
	}
	groups, next, err := s.db.ListGroups(r.Context(), grant.SourceApp, grant.AuthSub,
		grant.GroupScope, includeDeleted, limit, cursor)
	if err != nil {
		return err
	}
	if groups == nil {
		groups = []store.Group{}
	}
	response := groupListResponse{Groups: groups}
	if next != nil {
		encoded, err := s.encodeCreatedCursor("groups", *next)
		if err != nil {
			return err
		}
		response.NextCursor = &encoded
	}
	s.writeJSON(w, http.StatusOK, response)
	return nil
}

func (s *Server) createGroup(w http.ResponseWriter, r *http.Request) error {
	grant, err := s.groupManageGrant(r)
	if err != nil {
		return err
	}
	var request createGroupRequest
	if err := decodeStrict(w, r, &request); err != nil {
		return err
	}
	if request.Label == nil || request.Kind == nil || request.PostPolicy == nil ||
		request.MemberVisibility == nil || request.MemberLimit == nil {
		return apierr.New(400, "invalid_request")
	}
	label := *request.Label
	if !labelPattern.MatchString(label) {
		return apierr.New(400, "invalid_request")
	}
	kind := *request.Kind
	if kind != store.GroupKindList && kind != store.GroupKindRoom {
		return apierr.New(400, "invalid_request")
	}
	postPolicy := *request.PostPolicy
	if postPolicy != store.GroupPostPolicyMembers && postPolicy != store.GroupPostPolicyOwners {
		return apierr.New(400, "invalid_request")
	}
	memberVisibility := *request.MemberVisibility
	if memberVisibility != store.GroupVisibilityMembers &&
		memberVisibility != store.GroupVisibilityOwners {
		return apierr.New(400, "invalid_request")
	}
	memberLimit := *request.MemberLimit
	if memberLimit < 1 || memberLimit > 1000000 {
		return apierr.New(400, "invalid_request")
	}
	if err := s.acquire(w, "group_manage", grant.Principal); err != nil {
		return err
	}
	result, err := s.db.CreateOrGetGroup(r.Context(), store.CreateGroupInput{
		SourceApp:           grant.SourceApp,
		ActorAuthSub:        grant.AuthSub,
		Label:               label,
		Kind:                kind,
		PostPolicy:          postPolicy,
		MemberVisibility:    memberVisibility,
		MemberLimit:         memberLimit,
		Scope:               grant.Scope,
		GrantMaxMembers:     grant.MaxMembers,
		RuntimeMaxGroupSize: s.settings.Get("max_group_members"),
		Now:                 s.nowUnix(),
	})
	if err != nil {
		return err
	}
	status := http.StatusOK
	if result.Created {
		status = http.StatusCreated
	}
	s.writeJSON(w, status, createGroupResponse{Group: result.Group, Created: result.Created})
	return nil
}

type patchGroupRequest struct {
	PostPolicy  *string `json:"postPolicy"`
	MemberLimit *int    `json:"memberLimit"`
}

func (s *Server) groupItem(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("id")
	if id == "" {
		return apierr.New(404, "not_found")
	}
	switch r.Method {
	case http.MethodGet:
		grant, err := s.readGrant(r)
		if err != nil {
			return err
		}
		if err := requireGroupScope(grant); err != nil {
			return err
		}
		if err := s.acquire(w, "read", grant.Principal); err != nil {
			return err
		}
		group, err := s.db.GetGroup(r.Context(), grant.SourceApp, id, grant.AuthSub, grant.GroupScope)
		if err != nil {
			return err
		}
		s.writeJSON(w, http.StatusOK, groupResponse{Group: *group})
		return nil
	case http.MethodPatch:
		grant, err := s.groupManageGrant(r)
		if err != nil {
			return err
		}
		var request patchGroupRequest
		if err := decodeStrict(w, r, &request); err != nil {
			return err
		}
		if request.PostPolicy == nil && request.MemberLimit == nil {
			return apierr.New(400, "invalid_request")
		}
		if request.PostPolicy != nil &&
			*request.PostPolicy != store.GroupPostPolicyMembers &&
			*request.PostPolicy != store.GroupPostPolicyOwners {
			return apierr.New(400, "invalid_request")
		}
		if request.MemberLimit != nil && (*request.MemberLimit < 1 || *request.MemberLimit > 1000000) {
			return apierr.New(400, "invalid_request")
		}
		if err := s.acquire(w, "group_manage", grant.Principal); err != nil {
			return err
		}
		group, err := s.db.PatchGroup(r.Context(), store.PatchGroupInput{
			SourceApp:           grant.SourceApp,
			GroupID:             id,
			ActorAuthSub:        grant.AuthSub,
			Scope:               grant.Scope,
			PostPolicy:          request.PostPolicy,
			MemberLimit:         request.MemberLimit,
			GrantMaxMembers:     grant.MaxMembers,
			RuntimeMaxGroupSize: s.settings.Get("max_group_members"),
			Now:                 s.nowUnix(),
		})
		if err != nil {
			return err
		}
		s.writeJSON(w, http.StatusOK, groupResponse{Group: *group})
		return nil
	case http.MethodDelete:
		grant, err := s.groupManageGrant(r)
		if err != nil {
			return err
		}
		if err := s.acquire(w, "group_manage", grant.Principal); err != nil {
			return err
		}
		group, err := s.db.DeleteGroup(r.Context(), store.DeleteGroupInput{
			SourceApp:    grant.SourceApp,
			GroupID:      id,
			ActorAuthSub: grant.AuthSub,
			Scope:        grant.Scope,
			Now:          s.nowUnix(),
		})
		if err != nil {
			return err
		}
		s.writeJSON(w, http.StatusOK, groupResponse{Group: *group})
		return nil
	default:
		return apierr.New(404, "not_found")
	}
}

type membershipBatchRequest struct {
	Add    *[]string `json:"add"`
	Remove *[]string `json:"remove"`
}

func (s *Server) groupMembers(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("id")
	if id == "" {
		return apierr.New(404, "not_found")
	}
	switch r.Method {
	case http.MethodGet:
		grant, err := s.readGrant(r)
		if err != nil {
			return err
		}
		if err := requireGroupScope(grant); err != nil {
			return err
		}
		if err := s.acquire(w, "read", grant.Principal); err != nil {
			return err
		}
		values := r.URL.Query()
		limit, err := parseGroupLimit(values.Get("limit"), 50, 200)
		if err != nil {
			return err
		}
		var cursorAuthSub *string
		if raw := values.Get("cursor"); raw != "" {
			value, err := s.decodeAuthSubCursor("group_members", raw)
			if err != nil {
				return err
			}
			cursorAuthSub = &value
		}
		members, next, err := s.db.ListGroupMembers(r.Context(), grant.SourceApp, id,
			grant.AuthSub, grant.GroupScope, limit, cursorAuthSub)
		if err != nil {
			return err
		}
		if members == nil {
			members = []store.GroupMember{}
		}
		response := groupMembersResponse{Members: members}
		if next != nil {
			encoded, err := s.encodeAuthSubCursor("group_members", *next)
			if err != nil {
				return err
			}
			response.NextCursor = &encoded
		}
		s.writeJSON(w, http.StatusOK, response)
		return nil
	case http.MethodPost:
		grant, err := s.groupManageGrant(r)
		if err != nil {
			return err
		}
		var request membershipBatchRequest
		if err := decodeStrict(w, r, &request); err != nil {
			return err
		}
		add := []string{}
		if request.Add != nil {
			add = *request.Add
		}
		remove := []string{}
		if request.Remove != nil {
			remove = *request.Remove
		}
		maxEntries := s.settings.Get("max_group_batch_recipients")
		if len(add)+len(remove) == 0 || len(add)+len(remove) > maxEntries {
			return apierr.New(400, "invalid_request")
		}
		seen := map[string]bool{}
		for _, list := range [][]string{add, remove} {
			for _, authSub := range list {
				if !visibleString(authSub, 128) || seen[authSub] {
					return apierr.New(400, "invalid_request")
				}
				seen[authSub] = true
			}
		}
		if err := s.acquire(w, "group_manage", grant.Principal); err != nil {
			return err
		}
		result, err := s.db.BatchMembers(r.Context(), store.MembershipBatchInput{
			SourceApp:           grant.SourceApp,
			GroupID:             id,
			ActorAuthSub:        grant.AuthSub,
			Scope:               grant.Scope,
			Add:                 add,
			Remove:              remove,
			GrantMaxMembers:     grant.MaxMembers,
			RuntimeMaxGroupSize: s.settings.Get("max_group_members"),
			MaxBatchEntries:     maxEntries,
			Now:                 s.nowUnix(),
		})
		if err != nil {
			return err
		}
		s.writeJSON(w, http.StatusOK, membershipBatchResponse{
			Added:             result.Added,
			Removed:           result.Removed,
			Unchanged:         result.Unchanged,
			MemberCount:       result.MemberCount,
			MembershipVersion: result.MembershipVersion,
		})
		return nil
	default:
		return apierr.New(404, "not_found")
	}
}

type memberRoleRequest struct {
	Role *string `json:"role"`
}

func (s *Server) groupMemberItem(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodPatch {
		return apierr.New(404, "not_found")
	}
	id := r.PathValue("id")
	target := r.PathValue("auth_sub")
	if id == "" || target == "" {
		return apierr.New(404, "not_found")
	}
	grant, err := s.groupManageGrant(r)
	if err != nil {
		return err
	}
	var request memberRoleRequest
	if err := decodeStrict(w, r, &request); err != nil {
		return err
	}
	if request.Role == nil ||
		(*request.Role != store.GroupRoleOwner && *request.Role != store.GroupRoleMember) {
		return apierr.New(400, "invalid_request")
	}
	if !visibleString(target, 128) {
		return apierr.New(400, "invalid_request")
	}
	if err := s.acquire(w, "group_manage", grant.Principal); err != nil {
		return err
	}
	member, err := s.db.UpdateMemberRole(r.Context(), store.UpdateMemberRoleInput{
		SourceApp:     grant.SourceApp,
		GroupID:       id,
		ActorAuthSub:  grant.AuthSub,
		Scope:         grant.Scope,
		TargetAuthSub: target,
		Role:          *request.Role,
		Now:           s.nowUnix(),
	})
	if err != nil {
		return err
	}
	s.writeJSON(w, http.StatusOK, groupMemberResponse{Member: *member})
	return nil
}

// groupMessages handles GET /groups/{id}/messages and
// POST /groups/{id}/messages (top-level send or thread start).
func (s *Server) groupMessages(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("id")
	if id == "" {
		return apierr.New(404, "not_found")
	}
	switch r.Method {
	case http.MethodGet:
		return s.listGroupMessages(w, r, id)
	case http.MethodPost:
		return s.sendGroupMessage(w, r, id)
	default:
		return apierr.New(404, "not_found")
	}
}

func (s *Server) listGroupMessages(w http.ResponseWriter, r *http.Request, id string) error {
	grant, err := s.readGrant(r)
	if err != nil {
		return err
	}
	if err := requireGroupScope(grant); err != nil {
		return err
	}
	if err := s.acquire(w, "read", grant.Principal); err != nil {
		return err
	}
	values := r.URL.Query()
	limit, err := parseGroupLimit(values.Get("limit"), 20, 50)
	if err != nil {
		return err
	}
	var cursor *store.Cursor
	if raw := values.Get("cursor"); raw != "" {
		cursor, err = s.decodeCreatedCursor("group_messages", raw)
		if err != nil {
			return err
		}
	}
	rows, hasMore, err := s.db.ListGroupMessages(r.Context(), grant.SourceApp, id,
		grant.AuthSub, limit, cursor)
	if err != nil {
		return err
	}
	return s.writeGroupMessagePage(w, rows, hasMore)
}

// groupMessageRequest intentionally declares recipients so a supplied list
// can be rejected as invalid_request (top-level group messages take no
// explicit recipient list).
type groupMessageRequest struct {
	ThreadLabel    *string         `json:"threadLabel"`
	Recipients     json.RawMessage `json:"recipients"`
	Kind           *string         `json:"kind"`
	Subject        *string         `json:"subject"`
	Body           *string         `json:"body"`
	Data           json.RawMessage `json:"data"`
	ActionURL      *string         `json:"actionUrl"`
	SourceRef      *string         `json:"sourceRef"`
	IdempotencyKey *string         `json:"idempotencyKey"`
	ForwardToEmail *bool           `json:"forwardToEmail"`
	SourceApp      *string         `json:"sourceApp"`
}
