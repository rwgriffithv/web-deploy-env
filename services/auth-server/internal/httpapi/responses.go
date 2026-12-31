package httpapi

import (
	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/keys"
	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/store"
)

// Wire shapes for the auth API. Every fixed-shape response is a named type so
// the compiler and contract tests pin the exact JSON this service emits.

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

type deleteUserResponse struct {
	Success bool `json:"success"`
	Purged  bool `json:"purged"`
}

type bannedLoginResponse struct {
	Error       string `json:"error"`
	BannedUntil *int64 `json:"bannedUntil"`
}

type identityListResponse struct {
	Items      []store.IdentityUser `json:"items"`
	Total      int                  `json:"total"`
	Limit      int                  `json:"limit"`
	Offset     int                  `json:"offset"`
	NextCursor string               `json:"nextCursor,omitempty"`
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

type passwordResetRequestResponse struct {
	Found     bool    `json:"found"`
	Token     *string `json:"token,omitempty"`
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

type authCounterSnapshot struct {
	Requests       int64 `json:"requests"`
	Logins         int64 `json:"logins"`
	LoginFailures  int64 `json:"loginFailures"`
	SessionLookups int64 `json:"sessionLookups"`
	AccessTokens   int64 `json:"accessTokens"`
	Capabilities   int64 `json:"capabilities"`
	RateLimited    int64 `json:"rateLimited"`
}

type authStatsResponse struct {
	UptimeSeconds int                 `json:"uptimeSeconds"`
	Counters      authCounterSnapshot `json:"counters"`
	Users         countPair           `json:"users"`
	Sessions      countPair           `json:"sessions"`
	Clients       countPair           `json:"clients"`
	Purposes      countPair           `json:"purposes"`
	Settings      map[string]int      `json:"settings"`
}

type authMaintenanceGCResponse struct {
	SessionsPruned            int64 `json:"sessionsPruned"`
	AccountTokensPruned       int64 `json:"accountTokensPruned"`
	EventsPruned              int64 `json:"eventsPruned"`
	RevokedCapabilitiesPruned int64 `json:"revokedCapabilitiesPruned"`
	RateLimitBucketsPruned    int64 `json:"rateLimitBucketsPruned"`
}

type meResponse struct {
	User      store.IdentityUser `json:"user"`
	ExpiresAt int64              `json:"expiresAt"`
}

type authConfigResponse struct {
	PasswordMinLength         int    `json:"passwordMinLength"`
	SessionIdleTTLSeconds     int    `json:"sessionIdleTtlSeconds"`
	SessionAbsoluteTTLSeconds int    `json:"sessionAbsoluteTtlSeconds"`
	AccessTTLSeconds          int    `json:"accessTtlSeconds"`
	TokenTTLSeconds           int    `json:"tokenTtlSeconds"`
	Issuer                    string `json:"issuer"`
	JWKSURL                   string `json:"jwksUrl"`
}

type sessionListResponse struct {
	Items  []store.SessionSummary `json:"items"`
	Total  int                    `json:"total"`
	Limit  int                    `json:"limit"`
	Offset int                    `json:"offset"`
}

type sessionResponse struct {
	ID                string  `json:"id"`
	CreatedAt         string  `json:"createdAt"`
	LastSeenAt        string  `json:"lastSeenAt"`
	IdleExpiresAt     int64   `json:"idleExpiresAt"`
	AbsoluteExpiresAt int64   `json:"absoluteExpiresAt"`
	ClientID          string  `json:"clientId"`
	UserAgent         *string `json:"userAgent"`
	ClientIP          *string `json:"clientIp"`
}

type loginResponse struct {
	SessionToken string             `json:"sessionToken"`
	Session      sessionResponse    `json:"session"`
	User         store.IdentityUser `json:"user"`
}

type currentSessionResponse struct {
	Session sessionResponse    `json:"session"`
	User    store.IdentityUser `json:"user"`
}

type accessTokenResponse struct {
	Token     string   `json:"token"`
	ExpiresAt int64    `json:"expiresAt"`
	Audience  string   `json:"audience"`
	Scopes    []string `json:"scopes"`
	SessionID string   `json:"sessionId"`
}

type capabilityResponse struct {
	Token     string `json:"token"`
	JTI       string `json:"jti"`
	ExpiresAt int64  `json:"expiresAt"`
	Purpose   string `json:"purpose"`
	Audience  string `json:"audience"`
	Sub       string `json:"sub"`
}

// accessIntrospectResponse emits only "active" for an invalid token. Active
// responses include the claims a verifier needs after immediate revocation.
type accessIntrospectResponse struct {
	Active    bool    `json:"active"`
	Sub       *string `json:"sub,omitempty"`
	Username  *string `json:"username,omitempty"`
	Name      *string `json:"name,omitempty"`
	ClientID  *string `json:"clientId,omitempty"`
	SessionID *string `json:"sessionId,omitempty"`
	Audience  *string `json:"audience,omitempty"`
	Scope     *string `json:"scope,omitempty"`
	JTI       *string `json:"jti,omitempty"`
	ExpiresAt *int64  `json:"expiresAt,omitempty"`
}

type capabilityIntrospectResponse struct {
	Active    bool           `json:"active"`
	Sub       *string        `json:"sub,omitempty"`
	ClientID  *string        `json:"clientId,omitempty"`
	Purpose   *string        `json:"purpose,omitempty"`
	Audience  *string        `json:"audience,omitempty"`
	SessionID *string        `json:"sessionId,omitempty"`
	JTI       *string        `json:"jti,omitempty"`
	IssuedAt  *int64         `json:"issuedAt,omitempty"`
	ExpiresAt *int64         `json:"expiresAt,omitempty"`
	Claims    map[string]any `json:"claims,omitempty"`
}

type confirmedAccountTokenResponse struct {
	Sub      string `json:"sub"`
	Username string `json:"username"`
	Purpose  string `json:"purpose"`
}

type clientListResponse struct {
	Items []store.Client `json:"items"`
}

type createdClientSecretResponse struct {
	Secret    string `json:"secret"`
	SecretID  string `json:"secretId"`
	ClientID  string `json:"clientId"`
	ExpiresAt *int64 `json:"expiresAt"`
}

type clientSecretListResponse struct {
	Items []store.ClientSecret `json:"items"`
}

type purposeListResponse struct {
	Items []store.CapabilityPurpose `json:"items"`
}

type jwksResponse struct {
	Keys []keys.JWK `json:"keys"`
}

type keyListResponse struct {
	Keys []keyResponse `json:"keys"`
}

type keyResponse struct {
	KID         string  `json:"kid"`
	Status      string  `json:"status"`
	CreatedAt   string  `json:"createdAt"`
	ActivatedAt string  `json:"activatedAt"`
	RetiresAt   *string `json:"retiresAt"`
}

type keyRotateResponse struct {
	Key             keyResponse `json:"key"`
	RetiredKeys     []string    `json:"retiredKeys,omitempty"`
	SessionsRevoked int64       `json:"sessionsRevoked,omitempty"`
}

func keyWire(entry keys.KeyMeta) keyResponse {
	out := keyResponse{
		KID:         entry.KID,
		Status:      string(entry.Status),
		CreatedAt:   formatUnix(entry.CreatedAt),
		ActivatedAt: formatUnix(entry.ActivatedAt),
	}
	if entry.RetiresAt != nil {
		value := formatUnix(*entry.RetiresAt)
		out.RetiresAt = &value
	}
	return out
}
