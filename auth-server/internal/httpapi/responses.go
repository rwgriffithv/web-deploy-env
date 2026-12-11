package httpapi

import (
	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/store"
)

// Wire shapes for the auth API. Every fixed-shape response is a named type so
// the compiler and the contract tests in responses_test.go pin the exact JSON
// this service emits. Clients are expected to follow this contract; the runtime
// guards in src/lib/auth-client.ts model the full envelope for every endpoint
// the web app calls, including fields the UI does not render yet. Endpoints
// with no client remain unguarded. Fields that are always emitted never carry
// omitempty; optional branches use pointers so a present zero value still
// marshals.

type errorResponse struct {
	Error string `json:"error"`
}

type healthResponse struct {
	Status string `json:"status"`
}

type successResponse struct {
	Success bool `json:"success"`
}

type successChangedResponse struct {
	Success bool `json:"success"`
	Changed bool `json:"changed"`
}

// deleteUserResponse is the purge branch only. The soft-delete branch emits
// successResponse so "purged" is not introduced as false.
type deleteUserResponse struct {
	Success bool `json:"success"`
	Purged  bool `json:"purged"`
}

// bannedLoginResponse keeps "bannedUntil" always emitted, matching the current
// payload where a nil pointer marshals as null.
type bannedLoginResponse struct {
	Error       string `json:"error"`
	BannedUntil *int64 `json:"bannedUntil"`
}

type identityListResponse struct {
	Items  []store.IdentityUser `json:"items"`
	Total  int                  `json:"total"`
	Limit  int                  `json:"limit"`
	Offset int                  `json:"offset"`
}

type accountTokenListResponse struct {
	Items  []store.AccountTokenSummary `json:"items"`
	Total  int                         `json:"total"`
	Limit  int                         `json:"limit"`
	Offset int                         `json:"offset"`
}

type auditEventListResponse struct {
	Items  []store.AuditEvent `json:"items"`
	Total  int                `json:"total"`
	Limit  int                `json:"limit"`
	Offset int                `json:"offset"`
}

type issuedAccountTokenResponse struct {
	Token     string `json:"token"`
	ExpiresAt int64  `json:"expiresAt"`
	Purpose   string `json:"purpose"`
}

// found=false emits only "found". The token branch uses pointers so a present
// value is emitted even if it were an empty string or zero.
type passwordResetRequestResponse struct {
	Found     bool    `json:"found"`
	Token     *string `json:"token,omitempty"`
	ExpiresAt *int64  `json:"expiresAt,omitempty"`
}

// inactive emits only "active". Active-only fields are pointers so an empty
// display name still marshals as "name":"".
type introspectResponse struct {
	Active    bool    `json:"active"`
	Sub       *string `json:"sub,omitempty"`
	Username  *string `json:"username,omitempty"`
	Name      *string `json:"name,omitempty"`
	ExpiresAt *int64  `json:"expiresAt,omitempty"`
}

type authSettingsResponse struct {
	Settings    map[string]int        `json:"settings"`
	Definitions []settings.Definition `json:"definitions"`
}

type settingsUpdateResponse struct {
	Settings map[string]int `json:"settings"`
}

type countPair struct {
	Total  int `json:"total"`
	Active int `json:"active"`
}

// authCounterSnapshot is a closed set: one field per metric. It replaces the
// map previously returned by (*counters).snapshot().
type authCounterSnapshot struct {
	Requests      int64 `json:"requests"`
	Logins        int64 `json:"logins"`
	LoginFailures int64 `json:"loginFailures"`
	Refreshes     int64 `json:"refreshes"`
	RateLimited   int64 `json:"rateLimited"`
}

type authStatsResponse struct {
	UptimeSeconds int                 `json:"uptimeSeconds"`
	Counters      authCounterSnapshot `json:"counters"`
	Users         countPair           `json:"users"`
	RefreshTokens countPair           `json:"refreshTokens"`
	Settings      map[string]int      `json:"settings"`
}

type authMaintenanceGCResponse struct {
	Pruned              int64 `json:"pruned"`
	AccountTokensPruned int64 `json:"accountTokensPruned"`
	EventsPruned        int64 `json:"eventsPruned"`
	RevokedTokensPruned int64 `json:"revokedTokensPruned"`
}

type meResponse struct {
	User      store.IdentityUser `json:"user"`
	ExpiresAt int64              `json:"expiresAt"`
}

type authConfigResponse struct {
	PasswordMinLength int `json:"passwordMinLength"`
	AccessTTLSeconds  int `json:"accessTtlSeconds"`
	RefreshTTLSeconds int `json:"refreshTtlSeconds"`
	TokenTTLSeconds   int `json:"tokenTtlSeconds"`
}

type sessionListResponse struct {
	Items []store.SessionSummary `json:"items"`
}

type confirmedAccountTokenResponse struct {
	Sub      string `json:"sub"`
	Username string `json:"username"`
	Purpose  string `json:"purpose"`
}
