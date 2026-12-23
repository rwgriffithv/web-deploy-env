package store

import "context"

// DirectGroupInput is a validated fresh direct-group create request. Every
// logical direct start (N=1 or N>1) creates a fresh kind='direct' group unless
// the per-request creator-scoped clientKey replays the same canonical request.
type DirectGroupInput struct {
	SourceApp           string
	ActorAuthSub        string
	Recipients          []string
	DisplayName         string
	ContentProtection   string
	ClientKey           *string
	Scope               string
	GrantMaxRecipients  int
	RuntimeMaxGroupSize int
	MaxBatchEntries     int
	Now                 int64
}

// CreateDirectGroup creates a fresh direct group with no message. N=1 gives
// both participants owner roles; N>1 gives sender owner and recipients member.
func (s *Store) CreateDirectGroup(ctx context.Context, input DirectGroupInput) (*CreateGroupResult, error) {
	if input.Now == 0 {
		input.Now = nowUnix()
	}
	if input.Scope != GroupManageScopeOwned {
		return nil, ErrCapabilityScope
	}
	cleanName, err := ValidateGroupDisplayName(input.DisplayName)
	if err != nil {
		return nil, ErrInvalidRequest
	}
	if input.ContentProtection != ContentProtectionE2EE &&
		input.ContentProtection != ContentProtectionManaged &&
		input.ContentProtection != ContentProtectionPlaintext {
		return nil, ErrContentProtectionUnsupported
	}
	maxBatch := input.MaxBatchEntries
	if maxBatch <= 0 {
		maxBatch = 1000
	}
	if len(input.Recipients) < 1 || len(input.Recipients) > 100 || len(input.Recipients) > maxBatch {
		return nil, ErrInvalidRequest
	}
	if err := validateInitialMembers(input.Recipients, input.ActorAuthSub, maxBatch); err != nil {
		return nil, err
	}
	if input.ClientKey != nil && !visibleOpaque(*input.ClientKey) {
		return nil, ErrInvalidRequest
	}
	if input.GrantMaxRecipients > 0 && len(input.Recipients) > input.GrantMaxRecipients {
		return nil, ErrCapabilityScope
	}
	total := 1 + len(input.Recipients)
	memberLimit := input.RuntimeMaxGroupSize
	if memberLimit <= 0 {
		memberLimit = 1000000
	}
	if total > memberLimit {
		return nil, ErrGroupMemberLimit
	}
	hash, err := GroupCreateRequestHash(GroupCreateHashPayload{
		SourceApp:         input.SourceApp,
		Label:             "direct",
		Kind:              GroupKindDirect,
		DisplayName:       cleanName,
		ContentProtection: input.ContentProtection,
		PostPolicy:        GroupPostPolicyMembers,
		MemberVisibility:  GroupVisibilityMembers,
		MemberLimit:       memberLimit,
		InitialMembers:    append([]string(nil), input.Recipients...),
	})
	if err != nil {
		return nil, ErrInvalidRequest
	}
	return s.createGroupRecord(ctx, CreateGroupInput{
		SourceApp:         input.SourceApp,
		ActorAuthSub:      input.ActorAuthSub,
		Label:             "direct",
		Kind:              GroupKindDirect,
		DisplayName:       cleanName,
		ContentProtection: input.ContentProtection,
		PostPolicy:        GroupPostPolicyMembers,
		MemberVisibility:  GroupVisibilityMembers,
		MemberLimit:       memberLimit,
		ClientKey:         input.ClientKey,
		Scope:             input.Scope,
		Now:               input.Now,
	}, input.Recipients, hash, true)
}
