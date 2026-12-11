// Package access ties opaque sessions and account tokens to accounts. Signed
// access/capability JWTs are minted in their own packages.
package access

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/jwt"
	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/keys"
	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/store"
	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/token"
)

// MaxAccountTokenTTLSeconds is the hard upper bound for an app-requested
// account-token TTL (7 days).
const MaxAccountTokenTTLSeconds = 7 * 24 * 60 * 60

// MaxScopesPerToken bounds a scope set at both client registration and access-
// token minting. It matches the shared capability property bound and keeps a
// maximum-length scope claim below typical proxy header limits.
const MaxScopesPerToken = 32

var ErrInvalidSession = errors.New("invalid session")

type Session struct {
	Record *store.SessionRecord
	User   *store.UserRecord
	Client *store.Client
}

func CreateSession(
	ctx context.Context,
	db *store.Store,
	policy *settings.Store,
	client *store.Client,
	user *store.UserRecord,
	userAgent, clientIP *string,
	now time.Time,
) (string, *store.SessionRecord, error) {
	raw := token.GenerateOpaqueToken()
	created := now.Unix()
	absolute := created + int64(policy.Get("session_absolute_ttl_seconds"))
	idle := created + int64(policy.Get("session_idle_ttl_seconds"))
	if idle > absolute {
		idle = absolute
	}
	record := store.NewSession{
		ID:                token.NewUUID(),
		Sub:               user.Sub,
		TokenHash:         token.HashOpaque(raw),
		CreatedAt:         created,
		LastSeenAt:        created,
		IdleExpiresAt:     idle,
		AbsoluteExpiresAt: absolute,
		ClientID:          client.ClientID,
		UserAgent:         userAgent,
		ClientIP:          clientIP,
	}
	if err := db.CreateSession(ctx, record); err != nil {
		return "", nil, fmt.Errorf("create session: %w", err)
	}
	return raw, &store.SessionRecord{
		ID:                record.ID,
		Sub:               record.Sub,
		TokenHash:         record.TokenHash,
		CreatedAt:         record.CreatedAt,
		LastSeenAt:        record.LastSeenAt,
		IdleExpiresAt:     record.IdleExpiresAt,
		AbsoluteExpiresAt: record.AbsoluteExpiresAt,
		ClientID:          record.ClientID,
		UserAgent:         record.UserAgent,
		ClientIP:          record.ClientIP,
	}, nil
}

// ResolveSession validates the opaque bearer, account state, and client state,
// then extends the idle window at most once per touch interval.
func ResolveSession(
	ctx context.Context,
	db *store.Store,
	policy *settings.Store,
	raw string,
	now time.Time,
) (*Session, error) {
	if raw == "" {
		return nil, ErrInvalidSession
	}
	record, err := db.GetSessionByTokenHash(ctx, token.HashOpaque(raw))
	if err != nil {
		return nil, fmt.Errorf("look up session: %w", err)
	}
	session, err := liveSession(ctx, db, record, now.Unix())
	if err != nil {
		return nil, err
	}
	idleTTL := int64(policy.Get("session_idle_ttl_seconds"))
	touchInterval := int64(policy.Get("session_touch_interval_seconds"))
	if err := db.TouchSession(ctx, record.ID, now.Unix(), idleTTL, touchInterval); err != nil {
		return nil, fmt.Errorf("touch session: %w", err)
	}
	// TouchSession applies under the same conditions; reflect the write in the
	// returned record so responses do not report a stale idle expiry.
	if touchInterval > 0 && record.LastSeenAt <= now.Unix()-touchInterval {
		record.LastSeenAt = now.Unix()
		record.IdleExpiresAt = now.Unix() + idleTTL
		if record.IdleExpiresAt > record.AbsoluteExpiresAt {
			record.IdleExpiresAt = record.AbsoluteExpiresAt
		}
	}
	return session, nil
}

// ResolveSessionByID checks a session referenced by an access token without
// extending it; introspection uses this path.
func ResolveSessionByID(ctx context.Context, db *store.Store, id string, now time.Time) (*Session, error) {
	record, err := db.GetSessionByID(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("look up session: %w", err)
	}
	return liveSession(ctx, db, record, now.Unix())
}

func liveSession(ctx context.Context, db *store.Store, record *store.SessionRecord, now int64) (*Session, error) {
	if record == nil || record.RevokedAt != nil || record.IdleExpiresAt <= now || record.AbsoluteExpiresAt <= now {
		return nil, ErrInvalidSession
	}
	user, err := db.GetUserBySub(ctx, record.Sub)
	if err != nil {
		return nil, fmt.Errorf("look up session user: %w", err)
	}
	if user == nil || user.DeletedAt != nil || !user.IsActive || user.IsBanned(now) {
		return nil, ErrInvalidSession
	}
	client, err := db.GetClient(ctx, record.ClientID)
	if err != nil {
		return nil, fmt.Errorf("look up session client: %w", err)
	}
	if client == nil || !client.Enabled || client.Kind != "first_party" {
		return nil, ErrInvalidSession
	}
	return &Session{Record: record, User: user, Client: client}, nil
}

// NormalizeScopes trims, deduplicates, and rejects empty scope values.
func NormalizeScopes(values []string) ([]string, error) {
	seen := map[string]struct{}{}
	out := []string{}
	for _, raw := range values {
		value := strings.TrimSpace(raw)
		if value == "" || len(value) > 128 {
			return nil, apierr.New(400, "invalid_scope")
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	if len(out) == 0 {
		return nil, apierr.New(400, "scope_required")
	}
	if len(out) > MaxScopesPerToken {
		return nil, apierr.New(400, "too_many_scopes")
	}
	return out, nil
}

type MintedAccessToken struct {
	Token     string   `json:"token"`
	ExpiresAt int64    `json:"expiresAt"`
	Audience  string   `json:"audience"`
	Scopes    []string `json:"scopes"`
	SessionID string   `json:"sessionId"`
}

func MintAccessToken(
	ctx context.Context,
	db *store.Store,
	policy *settings.Store,
	manager *keys.Manager,
	issuer string,
	session *Session,
	audience string,
	scopes []string,
	ttlSeconds *int,
	now time.Time,
) (*MintedAccessToken, error) {
	if session == nil || session.Client == nil {
		return nil, apierr.New(401, "invalid_session")
	}
	audience = strings.TrimSpace(audience)
	if audience == "" || len(audience) > 128 {
		return nil, apierr.New(400, "invalid_audience")
	}
	normalized, err := NormalizeScopes(scopes)
	if err != nil {
		return nil, err
	}
	scopes = normalized
	for _, scope := range scopes {
		allowed, err := db.ClientAllows(ctx, session.Client.ClientID, audience, scope)
		if err != nil {
			return nil, err
		}
		if !allowed {
			return nil, apierr.New(403, "scope_not_allowed")
		}
	}
	ttl := policy.Get("access_ttl_seconds")
	if ttlSeconds != nil {
		if *ttlSeconds < 60 || *ttlSeconds > policy.Get("access_ttl_seconds") {
			return nil, apierr.New(400, "invalid_ttl")
		}
		ttl = *ttlSeconds
	}
	issuedAt := now.Unix()
	claims := jwt.Claims{
		Issuer:    issuer,
		Subject:   session.User.Sub,
		Audience:  audience,
		Scope:     strings.Join(scopes, " "),
		ClientID:  session.Client.ClientID,
		SessionID: session.Record.ID,
		TokenUse:  "access",
		JTI:       token.NewUUID(),
		IssuedAt:  issuedAt,
		NotBefore: issuedAt,
		ExpiresAt: issuedAt + int64(ttl),
	}
	signed, err := jwt.Sign(manager, jwt.Header{Typ: "at+jwt"}, claims)
	if err != nil {
		return nil, err
	}
	return &MintedAccessToken{
		Token:     signed,
		ExpiresAt: claims.ExpiresAt,
		Audience:  audience,
		Scopes:    scopes,
		SessionID: session.Record.ID,
	}, nil
}

// Audit records an event. Best effort: auditing must never fail the operation
// it describes.
func Audit(ctx context.Context, db *store.Store, sub *string, typ string, metadata map[string]any, ip *string) {
	_ = db.InsertEvent(ctx, sub, typ, metadata, ip, time.Now().Unix())
}

func IssueAccountToken(
	ctx context.Context,
	db *store.Store,
	policy *settings.Store,
	user *store.UserRecord,
	purpose string,
	ttlSeconds *int,
	now time.Time,
) (string, int64, error) {
	ttl := policy.Get("token_ttl_seconds")
	if ttlSeconds != nil {
		ttl = *ttlSeconds
	}
	raw := token.GenerateOpaqueToken()
	expiresAt := now.Unix() + int64(ttl)
	if err := db.IssueAccountToken(ctx, store.NewAccountToken{
		Jti:       token.NewUUID(),
		Sub:       user.Sub,
		Purpose:   purpose,
		TokenHash: token.HashOpaque(raw),
		ExpiresAt: expiresAt,
	}, now.Unix()); err != nil {
		return "", 0, fmt.Errorf("issue account token: %w", err)
	}
	return raw, expiresAt, nil
}

func ResolveAccountToken(
	ctx context.Context,
	db *store.Store,
	raw string,
	purpose string,
	now time.Time,
) (string, *store.UserRecord, error) {
	row, err := db.GetAccountTokenByHash(ctx, token.HashOpaque(raw))
	if err != nil {
		return "", nil, err
	}
	if row == nil || row.Purpose != purpose || row.ConsumedAt != nil || row.ExpiresAt <= now.Unix() {
		return "", nil, apierr.New(401, "invalid_token")
	}
	user, err := db.GetUserBySub(ctx, row.Sub)
	if err != nil {
		return "", nil, err
	}
	if user == nil || user.DeletedAt != nil || !user.IsActive || user.IsBanned(now.Unix()) {
		return "", nil, apierr.New(401, "invalid_token")
	}
	return row.Jti, user, nil
}

var bearerPattern = regexp.MustCompile(`(?i)^Bearer\s+(.+)$`)

func BearerToken(header string) string {
	match := bearerPattern.FindStringSubmatch(header)
	if match == nil {
		return ""
	}
	return match[1]
}
