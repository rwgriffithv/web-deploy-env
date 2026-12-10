// Package access ties tokens to accounts: it issues token pairs, resolves
// presented credentials to live users, and records audit events.
package access

import (
	"context"
	"fmt"
	"regexp"
	"time"

	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/store"
	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/token"
)

// MaxAccountTokenTTLSeconds is the hard upper bound for an app-requested
// account-token TTL (7 days).
const MaxAccountTokenTTLSeconds = 7 * 24 * 60 * 60

type TokenPair struct {
	AccessToken      string             `json:"accessToken"`
	AccessExpiresAt  int64              `json:"accessExpiresAt"`
	RefreshToken     string             `json:"refreshToken"`
	RefreshExpiresAt int64              `json:"refreshExpiresAt"`
	User             store.IdentityUser `json:"user"`
}

type IssuedTokenPair struct {
	Pair       TokenPair
	RefreshRow store.NewRefresh
}

// BuildTokenPair constructs a pair and its refresh row without persisting.
func BuildTokenPair(
	cfg config.Config,
	policy *settings.Store,
	user *store.UserRecord,
	familyID string,
	now time.Time,
) (IssuedTokenPair, error) {
	if cfg.SigningSecret == "" {
		return IssuedTokenPair{}, apierr.New(503, "signing_secret_not_configured")
	}
	rawAccess, accessExpiresAt := token.CreateAccessToken(
		cfg.SigningSecret,
		token.UserClaims{Sub: user.Sub, Username: user.Username, Name: user.Name, TV: user.TokenVersion},
		int64(policy.Get("access_ttl_seconds")),
		familyID,
		now,
	)
	refreshToken := token.GenerateOpaqueToken()
	refreshExpiresAt := now.Unix() + int64(policy.Get("refresh_ttl_seconds"))
	return IssuedTokenPair{
		Pair: TokenPair{
			AccessToken:      rawAccess,
			AccessExpiresAt:  accessExpiresAt,
			RefreshToken:     refreshToken,
			RefreshExpiresAt: refreshExpiresAt,
			User:             user.IdentityUser,
		},
		RefreshRow: store.NewRefresh{
			Jti:          token.NewUUID(),
			Sub:          user.Sub,
			FamilyID:     familyID,
			TokenHash:    token.HashOpaque(refreshToken),
			TokenVersion: user.TokenVersion,
			ExpiresAt:    refreshExpiresAt,
		},
	}, nil
}

func IssueTokenPair(
	ctx context.Context,
	cfg config.Config,
	db *store.Store,
	policy *settings.Store,
	user *store.UserRecord,
	familyID string,
) (TokenPair, error) {
	issued, err := BuildTokenPair(cfg, policy, user, familyID, time.Now())
	if err != nil {
		return TokenPair{}, err
	}
	if err := db.InsertRefresh(ctx, issued.RefreshRow); err != nil {
		return TokenPair{}, err
	}
	return issued.Pair, nil
}

func NewFamilyID() string {
	return token.NewUUID()
}

// ResolveAccessUser resolves an access token to its live user record:
// signature and expiry, then existence, deletion, activation, ban, the
// revocation counter, the jti denylist, and the session family. Ordinary
// failures return (nil, nil, nil) so callers answer with one generic error;
// store failures are returned so an outage is not reported as a bad token.
func ResolveAccessUser(
	ctx context.Context,
	cfg config.Config,
	db *store.Store,
	raw string,
	now time.Time,
) (*token.Claims, *store.UserRecord, error) {
	if cfg.SigningSecret == "" || raw == "" {
		return nil, nil, nil
	}
	claims, ok := token.VerifyAccessToken(cfg.SigningSecret, raw, now)
	if !ok {
		return nil, nil, nil
	}
	user, err := db.GetUserBySub(ctx, claims.Sub)
	if err != nil {
		return nil, nil, fmt.Errorf("look up access user: %w", err)
	}
	if user == nil || user.DeletedAt != nil || !user.IsActive || user.IsBanned(now.Unix()) {
		return nil, nil, nil
	}
	if int(claims.TV) != user.TokenVersion {
		return nil, nil, nil
	}
	revoked, err := db.IsTokenRevoked(ctx, claims.Jti)
	if err != nil {
		return nil, nil, fmt.Errorf("check access token revocation: %w", err)
	}
	if revoked {
		return nil, nil, nil
	}
	active, err := db.HasActiveRefreshFamily(ctx, user.Sub, claims.Fam, now.Unix())
	if err != nil {
		return nil, nil, fmt.Errorf("check refresh family: %w", err)
	}
	if !active {
		return nil, nil, nil
	}
	return claims, user, nil
}

// Audit records an event. Best effort: auditing must never fail the
// operation it describes.
func Audit(ctx context.Context, db *store.Store, sub *string, typ string, metadata map[string]any, ip *string) {
	_ = db.InsertEvent(ctx, sub, typ, metadata, ip)
}

// IssueAccountToken mints a single-use token for an app-defined purpose. The
// raw token is returned once for the app to deliver out of band; only its
// digest is stored. ttlSeconds nil means the token_ttl_seconds setting.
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
	}); err != nil {
		return "", 0, fmt.Errorf("issue account token: %w", err)
	}
	return raw, expiresAt, nil
}

// ResolveAccountToken validates a presented account token for one exact
// purpose. All failures collapse to one generic 401.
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

var bearerPattern = regexp.MustCompile(`^Bearer\s+(.+)$`)

func BearerToken(header string) string {
	match := bearerPattern.FindStringSubmatch(header)
	if match == nil {
		return ""
	}
	return match[1]
}
