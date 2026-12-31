package httpapi

import (
	"encoding/json"

	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/validate"
)

type createUserRequest struct {
	Username validate.Field[string] `json:"username"`
	Name     validate.Field[string] `json:"name"`
	Password validate.Field[string] `json:"password"`
}

type patchUserRequest struct {
	Username validate.Field[string] `json:"username"`
	Name     validate.Field[string] `json:"name"`
	IsActive validate.Field[bool]   `json:"isActive"`
}

type banUserRequest struct {
	DurationSeconds validate.Field[json.Number] `json:"durationSeconds"`
	Reason          validate.Field[string]      `json:"reason"`
}

type mintAccountTokenRequest struct {
	Purpose    validate.Field[string]      `json:"purpose"`
	TTLSeconds validate.Field[json.Number] `json:"ttlSeconds"`
}

type adminResetPasswordRequest struct {
	Password validate.Field[string] `json:"password"`
}

type passwordResetRequestPayload struct {
	Identifier validate.Field[string] `json:"identifier"`
}

type confirmAccountTokenRequest struct {
	Token   validate.Field[string] `json:"token"`
	Purpose validate.Field[string] `json:"purpose"`
}

type loginRequest struct {
	Identifier validate.Field[string] `json:"identifier"`
	Password   validate.Field[string] `json:"password"`
	ClientID   validate.Field[string] `json:"clientId"`
}

type mintAccessTokenRequest struct {
	Audience   validate.Field[string]      `json:"audience"`
	Scopes     []string                    `json:"scopes"`
	TTLSeconds validate.Field[json.Number] `json:"ttlSeconds"`
}

type mintCapabilityRequest struct {
	Purpose    validate.Field[string]      `json:"purpose"`
	TTLSeconds validate.Field[json.Number] `json:"ttlSeconds"`
	Claims     map[string]any              `json:"claims"`
}

type introspectRequest struct {
	Token    validate.Field[string] `json:"token"`
	Audience validate.Field[string] `json:"audience"`
	Purpose  validate.Field[string] `json:"purpose"`
}

type changePasswordRequest struct {
	CurrentPassword validate.Field[string] `json:"currentPassword"`
	NewPassword     validate.Field[string] `json:"newPassword"`
}

type patchMeRequest struct {
	Username validate.Field[string] `json:"username"`
	Name     validate.Field[string] `json:"name"`
}

type passwordResetConfirmRequest struct {
	Token       validate.Field[string] `json:"token"`
	NewPassword validate.Field[string] `json:"newPassword"`
}

type upsertClientRequest struct {
	Name          validate.Field[string] `json:"name"`
	Kind          validate.Field[string] `json:"kind"`
	Enabled       validate.Field[bool]   `json:"enabled"`
	CanIntrospect validate.Field[bool]   `json:"canIntrospect"`
	Audiences     []string               `json:"audiences"`
	Scopes        map[string][]string    `json:"scopes"`
}

type createClientSecretRequest struct {
	ExpiresAt validate.Field[json.Number] `json:"expiresAt"`
}

type upsertPurposeRequest struct {
	Audience             validate.Field[string]      `json:"audience"`
	Description          validate.Field[string]      `json:"description"`
	DefaultTTLSeconds    validate.Field[json.Number] `json:"defaultTtlSeconds"`
	MaxTTLSeconds        validate.Field[json.Number] `json:"maxTtlSeconds"`
	ClaimSchema          json.RawMessage             `json:"claimSchema"`
	Revocable            validate.Field[bool]        `json:"revocable"`
	RequireIntrospection validate.Field[bool]        `json:"requireIntrospection"`
	MaxMintsPerMinute    validate.Field[json.Number] `json:"maxMintsPerMinute"`
	Enabled              validate.Field[bool]        `json:"enabled"`
	ServiceMinters       []string                    `json:"serviceMinters"`
	SessionMinters       []string                    `json:"sessionMinters"`
}

type purposeMintersRequest struct {
	ServiceMinters []string `json:"serviceMinters"`
	SessionMinters []string `json:"sessionMinters"`
}

type revokeCapabilityRequest struct {
	Token  validate.Field[string] `json:"token"`
	Reason validate.Field[string] `json:"reason"`
}

type rotateKeyRequest struct {
	Reason validate.Field[string] `json:"reason"`
}
