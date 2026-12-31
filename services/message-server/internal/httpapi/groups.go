package httpapi

import (
	"net/http"

	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/authcap"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/cursor"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/store"
)

func (s *Server) groupManageGrant(r *http.Request) (*authcap.GroupManageGrant, error) {
	tokenValue, err := authcap.CapabilityFromHeader(r.Header)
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
	return parsePositiveLimit(raw, fallback, max)
}

func parseIncludeDeleted(raw string) (bool, error) {
	switch raw {
	case "", "false":
		return false, nil
	case "true":
		return true, nil
	default:
		return false, apierr.New(400, "invalid_request")
	}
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
	values, err := queryValues(r, "limit", "cursor", "includeDeleted")
	if err != nil {
		return err
	}
	if err := s.acquire(r.Context(), "read", grant.Principal); err != nil {
		return err
	}
	limit, err := parseGroupLimit(values.Get("limit"), 50, 50)
	if err != nil {
		return err
	}
	includeDeleted, err := parseIncludeDeleted(values.Get("includeDeleted"))
	if err != nil {
		return err
	}
	var createdCursor *store.Cursor
	if raw := values.Get("cursor"); raw != "" {
		createdCursor, err = s.decodeCreatedCursor(cursor.RouteGroups, raw)
		if err != nil {
			return err
		}
	}
	groups, next, err := s.db.ListGroups(r.Context(), grant.SourceApp, grant.AuthSub,
		grant.GroupScope, includeDeleted, limit, createdCursor)
	if err != nil {
		return err
	}
	if groups == nil {
		groups = []store.Group{}
	}
	response := groupListResponse{Groups: groups}
	if next != nil {
		encoded, err := s.encodeCreatedCursor(cursor.RouteGroups, *next)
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
	if err := s.requireNotBanned(r, grant.AuthSub); err != nil {
		return err
	}
	if _, err := queryValues(r); err != nil {
		return err
	}
	fields, err := readFields(w, r)
	if err != nil {
		return err
	}
	if err := rejectUnknownFields(fields, "label", "displayName",
		"contentProtection", "postPolicy", "memberVisibility", "memberLimit",
		"initialMembers", "clientKey"); err != nil {
		return err
	}
	label, err := requiredStringField(fields, "label")
	if err != nil {
		return err
	}
	displayName, err := requiredStringField(fields, "displayName")
	if err != nil {
		return err
	}
	protection, err := requiredStringField(fields, "contentProtection")
	if err != nil {
		return err
	}
	postPolicy, err := requiredStringField(fields, "postPolicy")
	if err != nil {
		return err
	}
	memberVisibility, err := requiredStringField(fields, "memberVisibility")
	if err != nil {
		return err
	}
	memberLimit, err := requiredIntField(fields, "memberLimit")
	if err != nil {
		return err
	}
	initialMembers := []string{}
	if raw, present := fields["initialMembers"]; present {
		initialMembers, err = stringArrayField(raw)
		if err != nil {
			return err
		}
	}
	clientKey, err := optionalStringField(fields, "clientKey")
	if err != nil {
		return err
	}
	if err := s.acquire(r.Context(), "group_manage", grant.Principal); err != nil {
		return err
	}
	result, err := s.db.CreateGroup(r.Context(), store.CreateGroupInput{
		SourceApp:           grant.SourceApp,
		ActorAuthSub:        grant.AuthSub,
		Label:               label,
		DisplayName:         displayName,
		ContentProtection:   protection,
		PostPolicy:          postPolicy,
		MemberVisibility:    memberVisibility,
		MemberLimit:         memberLimit,
		InitialMembers:      initialMembers,
		ClientKey:           clientKey,
		Scope:               grant.Scope,
		GrantMaxMembers:     grant.MaxMembers,
		RuntimeMaxGroupSize: s.settings.Get("max_group_members"),
		MaxBatchEntries:     s.settings.Get("max_group_batch_recipients"),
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

func (s *Server) createDirectGroup(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodPost {
		return apierr.New(404, "not_found")
	}
	grant, err := s.sendGrant(r)
	if err != nil {
		return err
	}
	if err := s.requireNotBanned(r, grant.AuthSub); err != nil {
		return err
	}
	if _, err := queryValues(r); err != nil {
		return err
	}
	fields, err := readFields(w, r)
	if err != nil {
		return err
	}
	if err := rejectUnknownFields(fields, "recipients", "displayName",
		"contentProtection", "clientKey"); err != nil {
		return err
	}
	rawRecipients, present := fields["recipients"]
	if !present {
		return apierr.New(400, "invalid_request")
	}
	recipients, err := stringArrayField(rawRecipients)
	if err != nil {
		return err
	}
	displayName, err := requiredStringField(fields, "displayName")
	if err != nil {
		return err
	}
	protection, err := requiredStringField(fields, "contentProtection")
	if err != nil {
		return err
	}
	clientKey, err := optionalStringField(fields, "clientKey")
	if err != nil {
		return err
	}
	if err := s.acquireSend(r.Context(), grant.Principal); err != nil {
		return err
	}
	result, err := s.db.CreateDirectGroup(r.Context(), store.DirectGroupInput{
		SourceApp:           grant.SourceApp,
		ActorAuthSub:        grant.AuthSub,
		Recipients:          recipients,
		DisplayName:         displayName,
		ContentProtection:   protection,
		ClientKey:           clientKey,
		Scope:               store.GroupManageScopeOwned,
		GrantMaxRecipients:  grant.MaxRecipients,
		RuntimeMaxGroupSize: s.settings.Get("max_group_members"),
		MaxBatchEntries:     s.settings.Get("max_group_batch_recipients"),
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
		if _, err := queryValues(r); err != nil {
			return err
		}
		if err := s.acquire(r.Context(), "read", grant.Principal); err != nil {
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
		if err := s.requireNotBanned(r, grant.AuthSub); err != nil {
			return err
		}
		if _, err := queryValues(r); err != nil {
			return err
		}
		fields, err := readFields(w, r)
		if err != nil {
			return err
		}
		if err := rejectUnknownFields(fields, "displayName", "postPolicy", "memberLimit"); err != nil {
			return err
		}
		if len(fields) == 0 {
			return apierr.New(400, "invalid_request")
		}
		displayName, err := optionalStringField(fields, "displayName")
		if err != nil {
			return err
		}
		postPolicy, err := optionalStringField(fields, "postPolicy")
		if err != nil {
			return err
		}
		var memberLimit *int
		if _, present := fields["memberLimit"]; present {
			value, err := requiredIntField(fields, "memberLimit")
			if err != nil {
				return err
			}
			memberLimit = &value
		}
		if err := s.acquire(r.Context(), "group_manage", grant.Principal); err != nil {
			return err
		}
		group, err := s.db.PatchGroup(r.Context(), store.PatchGroupInput{
			SourceApp:           grant.SourceApp,
			GroupID:             id,
			ActorAuthSub:        grant.AuthSub,
			Scope:               grant.Scope,
			DisplayName:         displayName,
			PostPolicy:          postPolicy,
			MemberLimit:         memberLimit,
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
		if _, err := queryValues(r); err != nil {
			return err
		}
		if err := requireEmptyBody(w, r); err != nil {
			return err
		}
		if err := s.acquire(r.Context(), "group_manage", grant.Principal); err != nil {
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
		values, err := queryValues(r, "limit", "cursor")
		if err != nil {
			return err
		}
		if err := s.acquire(r.Context(), "read", grant.Principal); err != nil {
			return err
		}
		limit, err := parseGroupLimit(values.Get("limit"), 50, 200)
		if err != nil {
			return err
		}
		var cursorAuthSub *string
		if raw := values.Get("cursor"); raw != "" {
			value, err := s.decodeAuthSubCursor(cursor.RouteGroupMembers, raw)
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
			encoded, err := s.encodeAuthSubCursor(cursor.RouteGroupMembers, *next)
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
		if err := s.requireNotBanned(r, grant.AuthSub); err != nil {
			return err
		}
		if _, err := queryValues(r); err != nil {
			return err
		}
		fields, err := readFields(w, r)
		if err != nil {
			return err
		}
		if err := rejectUnknownFields(fields, "add", "remove"); err != nil {
			return err
		}
		add := []string{}
		remove := []string{}
		if raw, present := fields["add"]; present {
			add, err = stringArrayField(raw)
			if err != nil {
				return err
			}
		}
		if raw, present := fields["remove"]; present {
			remove, err = stringArrayField(raw)
			if err != nil {
				return err
			}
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
		if err := s.acquire(r.Context(), "group_manage", grant.Principal); err != nil {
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

func (s *Server) groupMemberItem(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodPatch {
		return apierr.New(404, "not_found")
	}
	id := r.PathValue("id")
	target := r.PathValue("auth_sub")
	if id == "" || target == "" {
		return apierr.New(404, "not_found")
	}
	if !visibleString(target, 128) {
		return apierr.New(400, "invalid_request")
	}
	grant, err := s.groupManageGrant(r)
	if err != nil {
		return err
	}
	if err := s.requireNotBanned(r, grant.AuthSub); err != nil {
		return err
	}
	if _, err := queryValues(r); err != nil {
		return err
	}
	fields, err := readFields(w, r)
	if err != nil {
		return err
	}
	if err := rejectUnknownFields(fields, "role"); err != nil {
		return err
	}
	role, err := requiredStringField(fields, "role")
	if err != nil {
		return err
	}
	if role != store.GroupRoleOwner && role != store.GroupRoleMember {
		return apierr.New(400, "invalid_request")
	}
	if err := s.acquire(r.Context(), "group_manage", grant.Principal); err != nil {
		return err
	}
	member, err := s.db.UpdateMemberRole(r.Context(), store.UpdateMemberRoleInput{
		SourceApp:     grant.SourceApp,
		GroupID:       id,
		ActorAuthSub:  grant.AuthSub,
		Scope:         grant.Scope,
		TargetAuthSub: target,
		Role:          role,
		Now:           s.nowUnix(),
	})
	if err != nil {
		return err
	}
	s.writeJSON(w, http.StatusOK, groupMemberResponse{Member: *member})
	return nil
}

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
	values, err := queryValues(r, "limit", "cursor", "includeContent")
	if err != nil {
		return err
	}
	if err := s.acquire(r.Context(), "read", grant.Principal); err != nil {
		return err
	}
	limit, err := parseGroupLimit(values.Get("limit"), 20, 50)
	if err != nil {
		return err
	}
	includeContent, err := parseIncludeContent(values)
	if err != nil {
		return err
	}
	var seqCursor *store.SeqCursor
	if raw := values.Get("cursor"); raw != "" {
		seqCursor, err = s.decodeSeqCursor(cursor.RouteGroupMessages, raw)
		if err != nil {
			return err
		}
	}
	rows, next, err := s.db.ListGroupMessages(r.Context(), grant.SourceApp, id,
		grant.AuthSub, grant.GroupScope, includeContent, limit, seqCursor)
	if err != nil {
		return err
	}
	return s.writeGroupMessagePage(w, rows, next)
}
