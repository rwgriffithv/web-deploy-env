package httpapi

import (
	"encoding/json"

	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/validate"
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

type revokeTokenRequest struct {
	Jti       validate.Field[string]      `json:"jti"`
	ExpiresAt validate.Field[json.Number] `json:"expiresAt"`
}

type passwordResetRequestPayload struct {
	Identifier validate.Field[string] `json:"identifier"`
}

type introspectRequest struct {
	AccessToken validate.Field[string] `json:"accessToken"`
}

type confirmAccountTokenRequest struct {
	Token   validate.Field[string] `json:"token"`
	Purpose validate.Field[string] `json:"purpose"`
}

type loginRequest struct {
	Identifier validate.Field[string] `json:"identifier"`
	Password   validate.Field[string] `json:"password"`
}

type refreshRequest struct {
	RefreshToken validate.Field[string] `json:"refreshToken"`
}

type logoutRequest struct {
	RefreshToken validate.Field[string] `json:"refreshToken"`
}

type revokeRequest struct {
	RefreshToken validate.Field[string] `json:"refreshToken"`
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
