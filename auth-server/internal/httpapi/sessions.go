package httpapi

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/access"
	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/password"
	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/store"
	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/token"
	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/validate"
)

// Verified against when the identifier names no account, so unknown-user
// logins cost the same scrypt work as wrong-password logins.
var dummyPasswordHash = func() string {
	hash, err := password.Hash("dummy-password-for-timing-equalization")
	if err != nil {
		panic(err)
	}
	return hash
}()

func subOrNil(user *store.UserRecord) *string {
	if user == nil {
		return nil
	}
	return &user.Sub
}

func (s *Server) requireAccess(r *http.Request) (*accessClaims, error) {
	if s.cfg.SigningSecret == "" {
		return nil, apierr.New(503, "signing_secret_not_configured")
	}
	claims, user, err := access.ResolveAccessUser(r.Context(), s.cfg, s.db, access.BearerToken(r.Header.Get("Authorization")), time.Now())
	if err != nil {
		return nil, err
	}
	if claims == nil || user == nil {
		return nil, apierr.New(401, "invalid_access_token")
	}
	return &accessClaims{claims: claims, user: user}, nil
}

type accessClaims struct {
	claims *token.Claims
	user   *store.UserRecord
}

// enforceAccountMutationLimit bounds authenticated profile/revocation writes
// per client IP and per account. These endpoints do not verify a password, so
// the limit is a volume/abuse backstop rather than brute-force proofing.
func (s *Server) enforceAccountMutationLimit(w http.ResponseWriter, r *http.Request, sub string) error {
	now := time.Now()
	window := s.window()
	byIP := s.limiter.Hit("account-mutation-ip:"+clientIP(r), s.settings.Get("account_mutation_rate_limit_per_ip"), window, now)
	if !byIP.Allowed {
		return s.rateLimited(w, byIP.ResetAt)
	}
	byID := s.limiter.Hit("account-mutation-id:"+sub, s.settings.Get("account_mutation_rate_limit_per_identifier"), window, now)
	if !byID.Allowed {
		return s.rateLimited(w, byID.ResetAt)
	}
	return nil
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) error {
	request, err := decodeObject[loginRequest](w, r, apierr.New(400, "body_required"))
	if err != nil {
		return err
	}
	identifier, err := validate.String(request.Identifier, "identifier", 254)
	if err != nil {
		return err
	}
	identifier = strings.TrimSpace(identifier)
	submitted := request.Password.Value()
	if !request.Password.Valid() || submitted == "" {
		return apierr.New(400, "password_required")
	}

	now := time.Now()
	ip := clientIP(r)
	window := s.window()
	byIP := s.limiter.Hit("login-ip:"+ip, s.settings.Get("login_rate_limit_per_ip"), window, now)
	if !byIP.Allowed {
		return s.rateLimited(w, byIP.ResetAt)
	}

	// Username is the only identifier (it may itself be email-shaped).
	user, err := s.db.GetUserByUsername(r.Context(), identifier)
	if err != nil {
		return err
	}
	stored := dummyPasswordHash
	if user != nil {
		stored = user.PasswordHash
	}
	passwordOK := password.Verify(submitted, stored)
	if user == nil || !passwordOK {
		// The per-identifier limit counts failures only, and a correct
		// password is never blocked by it: otherwise anyone who knows a
		// username could lock its owner out for the window.
		byID := s.limiter.Hit("login-id:"+strings.ToLower(identifier), s.settings.Get("login_rate_limit_per_identifier"), window, now)
		if !byID.Allowed {
			return s.rateLimited(w, byID.ResetAt)
		}
		s.metrics.loginFailures.Add(1)
		// Never store the submitted identifier: a mistyped password can arrive
		// in that field. The sub identifies the account when it is known.
		access.Audit(r.Context(), s.db, subOrNil(user), "login.failed", nil, &ip)
		return apierr.New(401, "invalid_credentials")
	}
	// A proven password clears earlier failures for this identifier.
	s.limiter.Reset("login-id:" + strings.ToLower(identifier))
	if user.DeletedAt != nil || !user.IsActive {
		s.metrics.loginFailures.Add(1)
		access.Audit(r.Context(), s.db, &user.Sub, "login.failed", map[string]any{"reason": "account_disabled"}, &ip)
		return apierr.New(403, "account_disabled")
	}
	if user.IsBanned(now.Unix()) {
		s.metrics.loginFailures.Add(1)
		access.Audit(r.Context(), s.db, &user.Sub, "login.failed", map[string]any{"reason": "account_banned"}, &ip)
		s.writeJSON(w, 403, bannedLoginResponse{Error: "account_banned", BannedUntil: user.BannedUntil})
		return nil
	}
	s.metrics.logins.Add(1)
	access.Audit(r.Context(), s.db, &user.Sub, "login.succeeded", nil, &ip)
	pair, err := access.IssueTokenPair(r.Context(), s.cfg, s.db, s.settings, user, access.NewFamilyID())
	if err != nil {
		return err
	}
	s.writeJSON(w, 200, pair)
	return nil
}

func (s *Server) refresh(w http.ResponseWriter, r *http.Request) error {
	request, err := decodeObject[refreshRequest](w, r, apierr.New(400, "body_required"))
	if err != nil {
		return err
	}
	raw, err := validate.String(request.RefreshToken, "refreshToken", 512)
	if err != nil {
		return err
	}

	now := time.Now()
	byIP := s.limiter.Hit("refresh-ip:"+clientIP(r), s.settings.Get("refresh_rate_limit_per_ip"), s.window(), now)
	if !byIP.Allowed {
		return s.rateLimited(w, byIP.ResetAt)
	}

	row, err := s.db.GetRefreshByHash(r.Context(), token.HashOpaque(raw))
	if err != nil {
		return err
	}
	if row == nil {
		return apierr.New(401, "invalid_refresh_token")
	}
	if row.RevokedAt != nil {
		// A rotated-away token presented again means it leaked: kill the family.
		if row.ReplacedByJti != nil {
			if _, err := s.db.RevokeRefreshFamily(r.Context(), row.FamilyID); err != nil {
				return fmt.Errorf("revoke reused refresh family: %w", err)
			}
			ip := clientIP(r)
			access.Audit(r.Context(), s.db, &row.Sub, "session.reuse_detected", map[string]any{"familyId": row.FamilyID}, &ip)
			return apierr.New(401, "refresh_reuse_detected")
		}
		return apierr.New(401, "invalid_refresh_token")
	}
	if row.ExpiresAt <= now.Unix() {
		return apierr.New(401, "invalid_refresh_token")
	}
	user, err := s.db.GetUserBySub(r.Context(), row.Sub)
	if err != nil {
		return err
	}
	if user == nil || user.DeletedAt != nil || !user.IsActive || user.IsBanned(now.Unix()) || user.TokenVersion != row.TokenVersion {
		return apierr.New(401, "invalid_refresh_token")
	}
	issued, err := access.BuildTokenPair(s.cfg, s.settings, user, row.FamilyID, now)
	if err != nil {
		return err
	}
	rotated, err := s.db.RotateRefreshToken(r.Context(), row.Jti, issued.RefreshRow)
	if err != nil {
		return err
	}
	if !rotated {
		// Lost a race with a concurrent rotation: indistinguishable from
		// reuse, so fail closed and kill the family.
		if _, err := s.db.RevokeRefreshFamily(r.Context(), row.FamilyID); err != nil {
			return fmt.Errorf("revoke racing refresh family: %w", err)
		}
		ip := clientIP(r)
		access.Audit(r.Context(), s.db, &row.Sub, "session.reuse_detected", map[string]any{"familyId": row.FamilyID}, &ip)
		return apierr.New(401, "refresh_reuse_detected")
	}
	s.metrics.refreshes.Add(1)
	s.writeJSON(w, 200, issued.Pair)
	return nil
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) error {
	request, err := decodeObject[logoutRequest](w, r, apierr.New(400, "body_required"))
	if err != nil {
		return err
	}
	if request.RefreshToken.Present() && !request.RefreshToken.Null() {
		value := request.RefreshToken.Value()
		if !request.RefreshToken.Valid() || value == "" {
			return apierr.New(400, "invalid_refresh_token")
		}
		row, err := s.db.GetRefreshByHash(r.Context(), token.HashOpaque(value))
		if err != nil {
			return err
		}
		if row != nil {
			// Best effort: logout must clear the browser session even if the
			// server-side revocation fails; the refresh token still expires.
			_, _ = s.db.RevokeRefreshFamily(r.Context(), row.FamilyID)
			ip := clientIP(r)
			access.Audit(r.Context(), s.db, &row.Sub, "session.revoked", map[string]any{"familyId": row.FamilyID}, &ip)
		}
	}
	s.writeJSON(w, 200, successResponse{Success: true})
	return nil
}

func (s *Server) getMe(w http.ResponseWriter, r *http.Request) error {
	auth, err := s.requireAccess(r)
	if err != nil {
		return err
	}
	s.writeJSON(w, 200, meResponse{User: auth.user.IdentityUser, ExpiresAt: int64(auth.claims.Exp)})
	return nil
}

func (s *Server) revoke(w http.ResponseWriter, r *http.Request) error {
	auth, err := s.requireAccess(r)
	if err != nil {
		return err
	}
	if err := s.enforceAccountMutationLimit(w, r, auth.user.Sub); err != nil {
		return err
	}
	if err := s.db.RevokeTokenJti(r.Context(), auth.claims.Jti, auth.user.Sub, int64(auth.claims.Exp)); err != nil {
		return err
	}
	ip := clientIP(r)
	access.Audit(r.Context(), s.db, &auth.user.Sub, "token.revoked", map[string]any{"jti": auth.claims.Jti}, &ip)

	request, err := decodeObject[revokeRequest](w, r, nil)
	if err != nil {
		return err
	}
	if request.RefreshToken.Valid() && request.RefreshToken.Value() != "" {
		raw := request.RefreshToken.Value()
		row, err := s.db.GetRefreshByHash(r.Context(), token.HashOpaque(raw))
		if err != nil {
			return err
		}
		if row != nil && row.Sub == auth.user.Sub {
			if _, err := s.db.RevokeRefreshFamily(r.Context(), row.FamilyID); err != nil {
				return fmt.Errorf("revoke refresh family: %w", err)
			}
			access.Audit(r.Context(), s.db, &auth.user.Sub, "session.revoked", map[string]any{"familyId": row.FamilyID}, &ip)
		}
	}
	s.writeJSON(w, 200, successResponse{Success: true})
	return nil
}

func (s *Server) changePassword(w http.ResponseWriter, r *http.Request) error {
	auth, err := s.requireAccess(r)
	if err != nil {
		return err
	}
	now := time.Now()
	ip := clientIP(r)
	byIP := s.limiter.Hit("change-password-ip:"+ip, s.settings.Get("change_password_rate_limit_per_ip"), s.window(), now)
	if !byIP.Allowed {
		return s.rateLimited(w, byIP.ResetAt)
	}
	request, err := decodeObject[changePasswordRequest](w, r, apierr.New(400, "body_required"))
	if err != nil {
		return err
	}
	current := request.CurrentPassword.Value()
	if !request.CurrentPassword.Valid() || current == "" {
		return apierr.New(400, "currentPassword_required")
	}
	if !password.Verify(current, auth.user.PasswordHash) {
		byID := s.limiter.Hit("change-password-id:"+auth.user.Sub, s.settings.Get("change_password_rate_limit_per_identifier"), s.window(), now)
		if !byID.Allowed {
			return s.rateLimited(w, byID.ResetAt)
		}
		access.Audit(r.Context(), s.db, &auth.user.Sub, "password.change_failed", map[string]any{"reason": "invalid_current_password"}, &ip)
		return apierr.New(401, "invalid_credentials")
	}
	// A correct current password clears earlier failures for this account;
	// the per-IP bucket still bounds total request volume.
	s.limiter.Reset("change-password-id:" + auth.user.Sub)
	next, err := validate.Password(request.NewPassword, "newPassword", s.settings.Get("password_min_length"))
	if err != nil {
		return err
	}
	newHash, err := password.Hash(next)
	if err != nil {
		return err
	}
	// Any password change invalidates outstanding reset links for this user.
	if err := s.db.SetPasswordAndRevoke(r.Context(), auth.user.Sub, newHash); err != nil {
		return err
	}
	access.Audit(r.Context(), s.db, &auth.user.Sub, "password.changed", nil, &ip)

	updated, err := s.db.GetUserBySub(r.Context(), auth.user.Sub)
	if err != nil {
		return err
	}
	if updated == nil {
		return apierr.New(401, "invalid_access_token")
	}
	pair, err := access.IssueTokenPair(r.Context(), s.cfg, s.db, s.settings, updated, access.NewFamilyID())
	if err != nil {
		return err
	}
	s.writeJSON(w, 200, pair)
	return nil
}

func (s *Server) getConfig(w http.ResponseWriter, _ *http.Request) error {
	s.writeJSON(w, 200, authConfigResponse{
		PasswordMinLength: s.settings.Get("password_min_length"),
		AccessTTLSeconds:  s.settings.Get("access_ttl_seconds"),
		RefreshTTLSeconds: s.settings.Get("refresh_ttl_seconds"),
		TokenTTLSeconds:   s.settings.Get("token_ttl_seconds"),
	})
	return nil
}

func (s *Server) listSessions(w http.ResponseWriter, r *http.Request) error {
	auth, err := s.requireAccess(r)
	if err != nil {
		return err
	}
	items, err := s.db.ListActiveSessions(r.Context(), auth.user.Sub, time.Now().Unix())
	if err != nil {
		return err
	}
	s.writeJSON(w, 200, sessionListResponse{Items: items})
	return nil
}

func (s *Server) revokeSession(w http.ResponseWriter, r *http.Request) error {
	auth, err := s.requireAccess(r)
	if err != nil {
		return err
	}
	familyID := r.PathValue("familyID")
	revoked, err := s.db.RevokeRefreshFamilyForUser(r.Context(), auth.user.Sub, familyID)
	if err != nil {
		return err
	}
	if revoked == 0 {
		return apierr.New(404, "session_not_found")
	}
	ip := clientIP(r)
	access.Audit(r.Context(), s.db, &auth.user.Sub, "session.revoked", map[string]any{"familyId": familyID}, &ip)
	s.writeJSON(w, 200, successResponse{Success: true})
	return nil
}

func (s *Server) patchMe(w http.ResponseWriter, r *http.Request) error {
	auth, err := s.requireAccess(r)
	if err != nil {
		return err
	}
	if err := s.enforceAccountMutationLimit(w, r, auth.user.Sub); err != nil {
		return err
	}
	request, err := decodeObject[patchMeRequest](w, r, apierr.New(400, "body_required"))
	if err != nil {
		return err
	}
	var name, username *string
	changed := []string{}
	if request.Name.Present() && !request.Name.Null() {
		value, err := validate.String(request.Name, "name", 128)
		if err != nil {
			return err
		}
		trimmed := strings.TrimSpace(value)
		name = &trimmed
		changed = append(changed, "name")
	}
	if request.Username.Present() && !request.Username.Null() {
		value, err := validate.Username(request.Username)
		if err != nil {
			return err
		}
		clash, err := s.db.GetUserByUsername(r.Context(), value)
		if err != nil {
			return err
		}
		if clash != nil && clash.Sub != auth.user.Sub {
			return apierr.New(409, "username_taken")
		}
		username = &value
		changed = append(changed, "username")
	}
	if name == nil && username == nil {
		return apierr.New(400, "no_fields_provided")
	}
	updated, err := s.db.UpdateProfile(r.Context(), auth.user.Sub, store.ProfilePatch{Username: username, Name: name})
	if err != nil {
		if store.IsUniqueViolation(err) {
			return apierr.New(409, "username_taken")
		}
		return err
	}
	if len(changed) > 0 {
		ip := clientIP(r)
		access.Audit(r.Context(), s.db, &auth.user.Sub, "user.updated", map[string]any{"fields": changed}, &ip)
	}
	if updated == nil {
		return apierr.New(401, "invalid_access_token")
	}
	s.writeJSON(w, 200, updated.IdentityUser)
	return nil
}

func (s *Server) passwordResetConfirm(w http.ResponseWriter, r *http.Request) error {
	now := time.Now()
	byIP := s.limiter.Hit("token-confirm-ip:"+clientIP(r), s.settings.Get("token_confirm_rate_limit_per_ip"), s.window(), now)
	if !byIP.Allowed {
		return s.rateLimited(w, byIP.ResetAt)
	}
	request, err := decodeObject[passwordResetConfirmRequest](w, r, apierr.New(400, "body_required"))
	if err != nil {
		return err
	}
	raw, err := validate.String(request.Token, "token", 512)
	if err != nil {
		return err
	}
	newPassword, err := validate.Password(request.NewPassword, "newPassword", s.settings.Get("password_min_length"))
	if err != nil {
		return err
	}
	jti, user, err := access.ResolveAccountToken(r.Context(), s.db, raw, "password_reset", now)
	if err != nil {
		return err
	}
	newHash, err := password.Hash(newPassword)
	if err != nil {
		return err
	}
	// The token is consumed in the same transaction as the password update, so
	// a store failure cannot burn a still-valid reset link.
	consumed, err := s.db.SetPasswordWithResetToken(r.Context(), user.Sub, jti, newHash)
	if err != nil {
		return err
	}
	if !consumed {
		return apierr.New(401, "invalid_token")
	}
	ip := clientIP(r)
	access.Audit(r.Context(), s.db, &user.Sub, "password.reset_completed", nil, &ip)
	s.writeJSON(w, 200, successResponse{Success: true})
	return nil
}
