package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/access"
	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/password"
	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/store"
	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/validate"
	"github.com/rwgriffithv/web-deploy-env/services/go-authkit/httpauth"
)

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
	submitted, err := validate.Password(request.Password, "password", 0)
	if err != nil {
		return err
	}
	clientID, err := validate.String(request.ClientID, "clientId", 128)
	if err != nil {
		return err
	}
	clientID = strings.TrimSpace(clientID)

	release, err := s.acquirePasswordSlot(r.Context())
	if err != nil {
		return err
	}
	now := time.Now()
	ip := clientIP(r)
	window := s.window()
	byIP, err := s.hit(r.Context(), "login-ip:"+ip, "login_rate_limit_per_ip", s.settings.Get("login_rate_limit_per_ip"), window, now)
	if err != nil {
		release()
		return err
	}
	if !byIP.Allowed {
		release()
		return s.rateLimited(byIP)
	}
	client, err := s.db.GetClient(r.Context(), clientID)
	if err != nil {
		release()
		return err
	}
	if client == nil || !client.Enabled || client.Kind != "first_party" {
		release()
		return apierr.New(401, "invalid_client")
	}
	user, err := s.db.GetUserByUsername(r.Context(), identifier)
	if err != nil {
		release()
		return err
	}
	stored := dummyPasswordHash
	if user != nil {
		stored = user.PasswordHash
	}
	passwordOK := password.Verify(submitted, stored)
	release()
	if user == nil || !passwordOK {
		byID, err := s.hit(r.Context(), "login-id:"+strings.ToLower(identifier), "login_rate_limit_per_identifier", s.settings.Get("login_rate_limit_per_identifier"), window, now)
		if err != nil {
			return err
		}
		if !byID.Allowed {
			return s.rateLimited(byID)
		}
		s.metrics.loginFailures.Add(1)
		access.Audit(r.Context(), s.db, subOrNil(user), "login.failed", nil, &ip)
		return apierr.New(401, "invalid_credentials")
	}
	_ = s.db.ResetRateLimit(r.Context(), "login-id:"+strings.ToLower(identifier))
	if user.DeletedAt != nil || !user.IsActive {
		s.metrics.loginFailures.Add(1)
		access.Audit(r.Context(), s.db, &user.Sub, "login.failed", map[string]any{"reason": "account_disabled"}, &ip)
		return apierr.New(403, "account_disabled")
	}
	if user.IsBanned(user.ServerNow) {
		s.metrics.loginFailures.Add(1)
		access.Audit(r.Context(), s.db, &user.Sub, "login.failed", map[string]any{"reason": "account_banned"}, &ip)
		s.writeJSON(w, 403, bannedLoginResponse{Error: "account_banned", BannedUntil: user.BannedUntil})
		return nil
	}
	s.rehashPassword(r.Context(), user, submitted, now)

	userAgent := strings.TrimSpace(r.UserAgent())
	if len(userAgent) > 512 {
		userAgent = userAgent[:512]
	}
	var agent *string
	if userAgent != "" {
		agent = &userAgent
	}
	s.metrics.logins.Add(1)
	access.Audit(r.Context(), s.db, &user.Sub, "login.succeeded", nil, &ip)
	raw, record, err := access.CreateSession(r.Context(), s.db, s.settings, client, user, agent, &ip, now)
	if err != nil {
		return err
	}
	access.Audit(r.Context(), s.db, &user.Sub, "session.created", map[string]any{"sessionId": record.ID, "clientId": client.ClientID}, &ip)
	s.writeJSON(w, 200, loginResponse{
		SessionToken: raw,
		Session:      sessionWire(record),
		User:         user.IdentityUser,
	})
	return nil
}

func (s *Server) rehashPassword(ctx context.Context, user *store.UserRecord, submitted string, now time.Time) {
	if !password.NeedsRehash(user.PasswordHash) {
		return
	}
	release, ok := s.passwordGate.TryAcquire()
	if !ok {
		s.logger.Warn("password rehash skipped", "reason", "password_busy")
		return
	}
	next, err := password.Hash(submitted)
	release()
	if err != nil {
		s.logger.Warn("password rehash failed", "err", err)
		return
	}
	if err := s.db.UpdatePasswordHash(ctx, user.Sub, next); err != nil {
		s.logger.Warn("password rehash write failed", "err", err)
	}
}

func (s *Server) currentSession(w http.ResponseWriter, r *http.Request) error {
	session, err := s.requireSession(r)
	if err != nil {
		return err
	}
	s.writeJSON(w, 200, currentSessionResponse{
		Session: sessionWire(session.Record),
		User:    session.User.IdentityUser,
	})
	return nil
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) error {
	raw, result := httpauth.ParseAuthorization(r.Header, "Bearer")
	if result == httpauth.OK {
		session, err := access.ResolveSession(r.Context(), s.db, s.settings, raw, time.Now())
		if err != nil && !errors.Is(err, access.ErrInvalidSession) {
			return err
		}
		if session != nil {
			if _, err := s.db.RevokeSession(r.Context(), session.User.Sub, session.Record.ID, "logout"); err != nil {
				return err
			}
			access.Audit(r.Context(), s.db, &session.User.Sub, "session.revoked", map[string]any{
				"sessionId": session.Record.ID, "reason": "logout", "actor": "self",
			}, nil)
		}
	}
	s.writeJSON(w, 200, successResponse{Success: true})
	return nil
}

func (s *Server) listSessions(w http.ResponseWriter, r *http.Request) error {
	session, err := s.requireSession(r)
	if err != nil {
		return err
	}
	limit := intQuery(r.URL.Query().Get("limit"), 50, 1, 200)
	offset := intQuery(r.URL.Query().Get("offset"), 0, 0, maxPaginateOffset)
	items, err := s.db.ListSessions(r.Context(), session.User.Sub, false, limit, offset)
	if err != nil {
		return err
	}
	for i := range items {
		items[i].Current = items[i].ID == session.Record.ID
	}
	total, err := s.db.CountSessionsForUser(r.Context(), session.User.Sub, false)
	if err != nil {
		return err
	}
	s.writeJSON(w, 200, sessionListResponse{Items: items, Total: total, Limit: limit, Offset: offset})
	return nil
}

func (s *Server) revokeSession(w http.ResponseWriter, r *http.Request) error {
	session, err := s.requireSession(r)
	if err != nil {
		return err
	}
	id := r.PathValue("id")
	revoked, err := s.db.RevokeSession(r.Context(), session.User.Sub, id, "logout")
	if err != nil {
		return err
	}
	if !revoked {
		return apierr.New(404, "session_not_found")
	}
	access.Audit(r.Context(), s.db, &session.User.Sub, "session.revoked", map[string]any{
		"sessionId": id, "reason": "logout", "actor": "self",
	}, nil)
	s.writeJSON(w, 200, successResponse{Success: true})
	return nil
}

func (s *Server) revokeOtherSessions(w http.ResponseWriter, r *http.Request) error {
	session, err := s.requireSession(r)
	if err != nil {
		return err
	}
	count, err := s.db.RevokeOtherSessions(r.Context(), session.User.Sub, session.Record.ID, "logout")
	if err != nil {
		return err
	}
	access.Audit(r.Context(), s.db, &session.User.Sub, "session.revoked", map[string]any{
		"reason": "logout", "actor": "self", "count": count,
	}, nil)
	s.writeJSON(w, 200, successResponse{Success: true})
	return nil
}

func (s *Server) mintAccessToken(w http.ResponseWriter, r *http.Request) error {
	session, err := s.requireSession(r)
	if err != nil {
		return err
	}
	request, err := decodeObject[mintAccessTokenRequest](w, r, apierr.New(400, "body_required"))
	if err != nil {
		return err
	}
	audience, err := validate.String(request.Audience, "audience", 128)
	if err != nil {
		return err
	}
	scopes, err := access.NormalizeScopes(request.Scopes)
	if err != nil {
		return err
	}
	var ttl *int
	if request.TTLSeconds.Present() && !request.TTLSeconds.Null() {
		seconds, ok := integerField(request.TTLSeconds)
		if !ok {
			return apierr.New(400, "invalid_ttl")
		}
		value := int(seconds)
		ttl = &value
	}
	limited, err := s.hit(r.Context(),
		"access-token-mint:"+session.Record.ID,
		"access_token_mint_rate_limit_per_session",
		s.settings.Get("access_token_mint_rate_limit_per_session"),
		s.window(), time.Now(),
	)
	if err != nil {
		return err
	}
	if !limited.Allowed {
		return s.rateLimited(limited)
	}
	minted, err := access.MintAccessToken(r.Context(), s.db, s.settings, s.keys,
		s.issuer(), session, audience, scopes, ttl, time.Now())
	if err != nil {
		return err
	}
	s.metrics.accessTokens.Add(1)
	access.Audit(r.Context(), s.db, &session.User.Sub, "access_token.minted", map[string]any{
		"sessionId": session.Record.ID, "audience": audience, "clientId": session.Client.ClientID,
	}, nil)
	s.writeJSON(w, 201, accessTokenResponse{
		Token: minted.Token, ExpiresAt: minted.ExpiresAt, Audience: minted.Audience,
		Scopes: minted.Scopes, SessionID: minted.SessionID,
	})
	return nil
}

func (s *Server) getMe(w http.ResponseWriter, r *http.Request) error {
	session, err := s.requireSession(r)
	if err != nil {
		return err
	}
	s.writeJSON(w, 200, meResponse{
		User:      session.User.IdentityUser,
		ExpiresAt: session.Record.IdleExpiresAt,
	})
	return nil
}

func (s *Server) patchMe(w http.ResponseWriter, r *http.Request) error {
	session, err := s.requireSession(r)
	if err != nil {
		return err
	}
	if err := s.enforceAccountMutationLimit(w, r, session.User.Sub); err != nil {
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
		if clash != nil && clash.Sub != session.User.Sub {
			return apierr.New(409, "username_taken")
		}
		username = &value
		changed = append(changed, "username")
	}
	if name == nil && username == nil {
		return apierr.New(400, "no_fields_provided")
	}
	updated, err := s.db.UpdateProfile(r.Context(), session.User.Sub,
		store.ProfilePatch{Username: username, Name: name})
	if err != nil {
		if store.IsUniqueViolation(err) {
			return apierr.New(409, "username_taken")
		}
		return err
	}
	if updated == nil {
		return apierr.New(401, "invalid_session")
	}
	if len(changed) > 0 {
		ip := clientIP(r)
		access.Audit(r.Context(), s.db, &session.User.Sub, "user.updated", map[string]any{"fields": changed}, &ip)
	}
	s.writeJSON(w, 200, updated.IdentityUser)
	return nil
}

func (s *Server) changePassword(w http.ResponseWriter, r *http.Request) error {
	session, err := s.requireSession(r)
	if err != nil {
		return err
	}
	request, err := decodeObject[changePasswordRequest](w, r, apierr.New(400, "body_required"))
	if err != nil {
		return err
	}
	current, err := validate.Password(request.CurrentPassword, "currentPassword", 0)
	if err != nil {
		return err
	}
	release, err := s.acquirePasswordSlot(r.Context())
	if err != nil {
		return err
	}
	now := time.Now()
	ip := clientIP(r)
	window := s.window()
	byIP, err := s.hit(r.Context(), "change-password-ip:"+ip, "change_password_rate_limit_per_ip", s.settings.Get("change_password_rate_limit_per_ip"), window, now)
	if err != nil {
		release()
		return err
	}
	if !byIP.Allowed {
		release()
		return s.rateLimited(byIP)
	}
	if !password.Verify(current, session.User.PasswordHash) {
		release()
		byID, err := s.hit(r.Context(), "change-password-id:"+session.User.Sub, "change_password_rate_limit_per_identifier", s.settings.Get("change_password_rate_limit_per_identifier"), window, now)
		if err != nil {
			return err
		}
		if !byID.Allowed {
			return s.rateLimited(byID)
		}
		access.Audit(r.Context(), s.db, &session.User.Sub, "password.change_failed", map[string]any{"reason": "invalid_current_password"}, &ip)
		return apierr.New(401, "invalid_credentials")
	}
	next, err := validate.Password(request.NewPassword, "newPassword", s.settings.Get("password_min_length"))
	if err != nil {
		release()
		return err
	}
	newHash, err := password.Hash(next)
	if err != nil {
		release()
		return err
	}
	release()
	if err := s.db.SetPasswordAndRevoke(r.Context(), session.User.Sub, newHash); err != nil {
		return err
	}
	_ = s.db.ResetRateLimit(r.Context(), "change-password-id:"+session.User.Sub)
	access.Audit(r.Context(), s.db, &session.User.Sub, "password.changed", nil, &ip)

	updated, err := s.db.GetUserBySub(r.Context(), session.User.Sub)
	if err != nil {
		return err
	}
	if updated == nil {
		return apierr.New(401, "invalid_session")
	}
	agent := session.Record.UserAgent
	raw, record, err := access.CreateSession(r.Context(), s.db, s.settings, session.Client, updated, agent, &ip, now)
	if err != nil {
		return err
	}
	access.Audit(r.Context(), s.db, &updated.Sub, "session.created", map[string]any{
		"sessionId": record.ID, "clientId": session.Client.ClientID,
	}, &ip)
	s.writeJSON(w, 200, loginResponse{
		SessionToken: raw,
		Session:      sessionWire(record),
		User:         updated.IdentityUser,
	})
	return nil
}

func (s *Server) passwordResetConfirm(w http.ResponseWriter, r *http.Request) error {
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
	release, err := s.acquirePasswordSlot(r.Context())
	if err != nil {
		return err
	}
	now := time.Now()
	ip := clientIP(r)
	byIP, err := s.hit(r.Context(), "token-confirm-ip:"+ip, "token_confirm_rate_limit_per_ip", s.settings.Get("token_confirm_rate_limit_per_ip"), s.window(), now)
	if err != nil {
		release()
		return err
	}
	if !byIP.Allowed {
		release()
		return s.rateLimited(byIP)
	}
	jti, user, err := access.ResolveAccountToken(r.Context(), s.db, raw, "password_reset", now)
	if err != nil {
		release()
		return err
	}
	newHash, err := password.Hash(newPassword)
	if err != nil {
		release()
		return err
	}
	release()
	consumed, err := s.db.SetPasswordWithResetToken(r.Context(), user.Sub, jti, newHash)
	if err != nil {
		return err
	}
	if !consumed {
		return apierr.New(401, "invalid_token")
	}
	access.Audit(r.Context(), s.db, &user.Sub, "password.reset_completed", nil, &ip)
	s.writeJSON(w, 200, successResponse{Success: true})
	return nil
}

func (s *Server) adminListSessions(w http.ResponseWriter, r *http.Request) error {
	user, err := s.getExistingOr404(r)
	if err != nil {
		return err
	}
	includeRevoked := r.URL.Query().Get("includeRevoked") == "true"
	limit := intQuery(r.URL.Query().Get("limit"), 50, 1, 200)
	offset := intQuery(r.URL.Query().Get("offset"), 0, 0, maxPaginateOffset)
	items, err := s.db.ListSessions(r.Context(), user.Sub, includeRevoked, limit, offset)
	if err != nil {
		return err
	}
	total, err := s.db.CountSessionsForUser(r.Context(), user.Sub, includeRevoked)
	if err != nil {
		return err
	}
	s.writeJSON(w, 200, sessionListResponse{Items: items, Total: total, Limit: limit, Offset: offset})
	return nil
}

func (s *Server) adminRevokeSession(w http.ResponseWriter, r *http.Request) error {
	user, err := s.getExistingOr404(r)
	if err != nil {
		return err
	}
	id := r.PathValue("id")
	revoked, err := s.db.RevokeSession(r.Context(), user.Sub, id, "admin_revoke")
	if err != nil {
		return err
	}
	if !revoked {
		return apierr.New(404, "session_not_found")
	}
	access.Audit(r.Context(), s.db, &user.Sub, "session.revoked", map[string]any{
		"sessionId": id, "reason": "admin_revoke", "actor": "admin",
	}, nil)
	s.writeJSON(w, 200, successResponse{Success: true})
	return nil
}

func (s *Server) adminRevokeAllSessions(w http.ResponseWriter, r *http.Request) error {
	user, err := s.getExistingOr404(r)
	if err != nil {
		return err
	}
	count, err := s.db.RevokeAllSessions(r.Context(), user.Sub, "admin_revoke_all")
	if err != nil {
		return err
	}
	access.Audit(r.Context(), s.db, &user.Sub, "session.revoked", map[string]any{
		"reason": "admin_revoke_all", "actor": "admin", "count": count,
	}, nil)
	s.writeJSON(w, 200, successResponse{Success: true})
	return nil
}

func (s *Server) enforceAccountMutationLimit(w http.ResponseWriter, r *http.Request, sub string) error {
	now := time.Now()
	window := s.window()
	byIP, err := s.hit(r.Context(), "account-mutation-ip:"+clientIP(r), "account_mutation_rate_limit_per_ip", s.settings.Get("account_mutation_rate_limit_per_ip"), window, now)
	if err != nil {
		return err
	}
	if !byIP.Allowed {
		return s.rateLimited(byIP)
	}
	byID, err := s.hit(r.Context(), "account-mutation-id:"+sub, "account_mutation_rate_limit_per_identifier", s.settings.Get("account_mutation_rate_limit_per_identifier"), window, now)
	if err != nil {
		return err
	}
	if !byID.Allowed {
		return s.rateLimited(byID)
	}
	return nil
}

func (s *Server) getConfig(w http.ResponseWriter, _ *http.Request) error {
	s.writeJSON(w, 200, authConfigResponse{
		PasswordMinLength:         s.settings.Get("password_min_length"),
		SessionIdleTTLSeconds:     s.settings.Get("session_idle_ttl_seconds"),
		SessionAbsoluteTTLSeconds: s.settings.Get("session_absolute_ttl_seconds"),
		AccessTTLSeconds:          s.settings.Get("access_ttl_seconds"),
		TokenTTLSeconds:           s.settings.Get("token_ttl_seconds"),
		Issuer:                    s.issuer(),
		JWKSURL:                   s.jwksURL(),
	})
	return nil
}
