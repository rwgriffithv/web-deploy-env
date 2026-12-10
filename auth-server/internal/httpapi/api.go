package httpapi

import (
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/access"
	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/password"
	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/store"
	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/token"
	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/validate"
)

// maxPaginateOffset matches the TS helper's 2^53 bound in spirit but stays
// portable: on a 32-bit build an untyped 1<<53 converted to int would not
// compile. A 2^31-1 offset is far beyond any real table.
const maxPaginateOffset = math.MaxInt32

// intQuery mirrors the TS helper: non-numeric, NaN, and infinite values fall
// back; fractional values are floored; results are clamped so SQLite always
// receives a finite integer.
func intQuery(raw string, fallback, min, maxValue int) int {
	if raw == "" {
		return fallback
	}
	parsed, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(parsed) || math.IsInf(parsed, 0) {
		return fallback
	}
	floored := math.Floor(parsed)
	if floored < float64(min) {
		return min
	}
	if floored > float64(maxValue) {
		return maxValue
	}
	return int(floored)
}

func (s *Server) getExistingOr404(r *http.Request) (*store.UserRecord, error) {
	user, err := s.db.GetUserBySub(r.Context(), r.PathValue("sub"))
	if err != nil {
		return nil, err
	}
	if user == nil || user.DeletedAt != nil {
		return nil, apierr.New(404, "not_found")
	}
	return user, nil
}

func (s *Server) createUser(w http.ResponseWriter, r *http.Request) error {
	request, err := decodeObject[createUserRequest](w, r, apierr.New(400, "body_required"))
	if err != nil {
		return err
	}
	username, err := validate.Username(request.Username)
	if err != nil {
		return err
	}
	name, err := validate.String(request.Name, "name", 128)
	if err != nil {
		return err
	}
	name = strings.TrimSpace(name)
	rawPassword, err := validate.Password(request.Password, "password", s.settings.Get("password_min_length"))
	if err != nil {
		return err
	}
	existing, err := s.db.GetUserByUsername(r.Context(), username)
	if err != nil {
		return err
	}
	if existing != nil {
		if existing.DeletedAt == nil {
			return apierr.New(409, "username_taken")
		}
		// A tombstone keeps the username reserved. Reuse requires an explicit
		// permanent delete (`DELETE ...?purge=true`), so creation never destroys
		// an account record as a side effect.
		return apierr.New(409, "username_reserved")
	}
	hash, err := password.Hash(rawPassword)
	if err != nil {
		return err
	}
	user, err := s.db.InsertUser(r.Context(), store.NewUser{
		Sub:          token.NewUUID(),
		Username:     username,
		Name:         name,
		PasswordHash: hash,
	})
	if err != nil {
		// The unique index is the backstop for check-then-insert races;
		// any other DB failure surfaces as a 500, not a misleading 409.
		if store.IsUniqueViolation(err) {
			return apierr.New(409, "username_taken")
		}
		return err
	}
	access.Audit(r.Context(), s.db, &user.Sub, "user.created", map[string]any{"username": user.Username}, nil)
	s.writeJSON(w, 201, user.IdentityUser)
	return nil
}

func (s *Server) listUsers(w http.ResponseWriter, r *http.Request) error {
	query := r.URL.Query()
	q := strings.TrimSpace(query.Get("q"))
	if len(q) > 128 {
		q = q[:128]
	}
	username := strings.TrimSpace(query.Get("username"))
	options := store.ListUsersOptions{
		Q:        q,
		Username: username,
		Deleted:  query.Get("deleted") == "true",
		Limit:    intQuery(query.Get("limit"), 50, 1, 200),
		Offset:   intQuery(query.Get("offset"), 0, 0, maxPaginateOffset),
	}
	items, err := s.db.ListUsers(r.Context(), options)
	if err != nil {
		return err
	}
	total, err := s.db.CountMatchingUsers(r.Context(), options)
	if err != nil {
		return err
	}
	s.writeJSON(w, 200, identityListResponse{
		Items: items, Total: total, Limit: options.Limit, Offset: options.Offset,
	})
	return nil
}

func (s *Server) getUser(w http.ResponseWriter, r *http.Request) error {
	user, err := s.getExistingOr404(r)
	if err != nil {
		return err
	}
	s.writeJSON(w, 200, user.IdentityUser)
	return nil
}

func (s *Server) patchUser(w http.ResponseWriter, r *http.Request) error {
	existing, err := s.getExistingOr404(r)
	if err != nil {
		return err
	}
	request, err := decodeObject[patchUserRequest](w, r, apierr.New(400, "body_required"))
	if err != nil {
		return err
	}
	patch := store.ProfilePatch{}
	if request.Username.Present() {
		username, err := validate.Username(request.Username)
		if err != nil {
			return err
		}
		clash, err := s.db.GetUserByUsername(r.Context(), username)
		if err != nil {
			return err
		}
		if clash != nil && clash.Sub != existing.Sub {
			if clash.DeletedAt != nil {
				return apierr.New(409, "username_reserved")
			}
			return apierr.New(409, "username_taken")
		}
		patch.Username = &username
	}
	if request.Name.Present() {
		name, err := validate.String(request.Name, "name", 128)
		if err != nil {
			return err
		}
		trimmed := strings.TrimSpace(name)
		patch.Name = &trimmed
	}
	if request.IsActive.Present() {
		if !request.IsActive.Valid() {
			return apierr.New(400, "invalid_is_active")
		}
		active := request.IsActive.Value()
		patch.IsActive = &active
	}
	if patch.Username == nil && patch.Name == nil && patch.IsActive == nil {
		return apierr.New(400, "no_fields_provided")
	}
	updated, err := s.db.UpdateProfile(r.Context(), existing.Sub, patch)
	if err != nil {
		if store.IsUniqueViolation(err) {
			return apierr.New(409, "username_taken")
		}
		return err
	}
	if updated == nil {
		return apierr.New(404, "not_found")
	}
	fields := []string{}
	if patch.Username != nil {
		fields = append(fields, "username")
	}
	if patch.Name != nil {
		fields = append(fields, "name")
	}
	if patch.IsActive != nil {
		fields = append(fields, "isActive")
	}
	access.Audit(r.Context(), s.db, &updated.Sub, "user.updated", map[string]any{"fields": fields}, nil)
	s.writeJSON(w, 200, updated.IdentityUser)
	return nil
}

func (s *Server) deleteUser(w http.ResponseWriter, r *http.Request) error {
	if r.URL.Query().Get("purge") == "true" {
		user, err := s.db.GetUserBySub(r.Context(), r.PathValue("sub"))
		if err != nil {
			return err
		}
		if user == nil {
			return apierr.New(404, "not_found")
		}
		if user.DeletedAt == nil {
			return apierr.New(409, "user_not_deleted")
		}
		purged, err := s.db.PurgeUser(r.Context(), user.Sub)
		if err != nil {
			return err
		}
		if !purged {
			return apierr.New(404, "not_found")
		}
		access.Audit(r.Context(), s.db, nil, "user.purged", map[string]any{"purgedSub": user.Sub, "username": user.Username}, nil)
		s.writeJSON(w, 200, deleteUserResponse{Success: true, Purged: true})
		return nil
	}
	user, err := s.getExistingOr404(r)
	if err != nil {
		return err
	}
	if _, err := s.db.RevokeAllRefreshTokens(r.Context(), user.Sub); err != nil {
		return err
	}
	if _, err := s.db.SoftDeleteUser(r.Context(), user.Sub); err != nil {
		return err
	}
	access.Audit(r.Context(), s.db, &user.Sub, "user.deleted", nil, nil)
	s.writeJSON(w, 200, successResponse{Success: true})
	return nil
}

func (s *Server) restoreUser(w http.ResponseWriter, r *http.Request) error {
	user, err := s.db.GetUserBySub(r.Context(), r.PathValue("sub"))
	if err != nil {
		return err
	}
	if user == nil {
		return apierr.New(404, "not_found")
	}
	if user.DeletedAt == nil {
		return apierr.New(409, "user_not_deleted")
	}
	restored, err := s.db.RestoreUser(r.Context(), user.Sub)
	if err != nil {
		return err
	}
	if restored == nil {
		return apierr.New(404, "not_found")
	}
	access.Audit(r.Context(), s.db, &restored.Sub, "user.restored", nil, nil)
	s.writeJSON(w, 200, restored.IdentityUser)
	return nil
}

func (s *Server) banUser(w http.ResponseWriter, r *http.Request) error {
	user, err := s.getExistingOr404(r)
	if err != nil {
		return err
	}
	request, err := decodeObject[banUserRequest](w, r, apierr.New(400, "body_required"))
	if err != nil {
		return err
	}
	duration, ok := integerField(request.DurationSeconds)
	if !ok || duration <= 0 || duration > 315360000 {
		return apierr.New(400, "invalid_duration")
	}
	var reason *string
	if request.Reason.Present() && !request.Reason.Null() {
		value := request.Reason.Value()
		trimmed := strings.TrimSpace(value)
		if !request.Reason.Valid() || trimmed == "" || len(value) > 256 {
			return apierr.New(400, "invalid_reason")
		}
		reason = &trimmed
	}
	bannedUntil := time.Now().Unix() + duration
	banned, err := s.db.BanUser(r.Context(), user.Sub, bannedUntil, reason)
	if err != nil {
		return err
	}
	if banned == nil {
		return apierr.New(404, "not_found")
	}
	access.Audit(r.Context(), s.db, &banned.Sub, "user.banned", map[string]any{"bannedUntil": bannedUntil, "reason": reason}, nil)
	s.writeJSON(w, 200, banned.IdentityUser)
	return nil
}

func (s *Server) unbanUser(w http.ResponseWriter, r *http.Request) error {
	user, err := s.getExistingOr404(r)
	if err != nil {
		return err
	}
	if !user.IsBanned(time.Now().Unix()) {
		return apierr.New(409, "user_not_banned")
	}
	unbanned, err := s.db.UnbanUser(r.Context(), user.Sub)
	if err != nil {
		return err
	}
	if unbanned == nil {
		return apierr.New(404, "not_found")
	}
	access.Audit(r.Context(), s.db, &unbanned.Sub, "user.unbanned", nil, nil)
	s.writeJSON(w, 200, unbanned.IdentityUser)
	return nil
}

func (s *Server) mintAccountToken(w http.ResponseWriter, r *http.Request) error {
	user, err := s.getExistingOr404(r)
	if err != nil {
		return err
	}
	request, err := decodeObject[mintAccountTokenRequest](w, r, apierr.New(400, "body_required"))
	if err != nil {
		return err
	}
	purpose, err := validate.Purpose(request.Purpose)
	if err != nil {
		return err
	}
	var ttl *int
	if request.TTLSeconds.Present() && !request.TTLSeconds.Null() {
		seconds, isInteger := integerField(request.TTLSeconds)
		if !isInteger || seconds < 60 || seconds > access.MaxAccountTokenTTLSeconds {
			return apierr.New(400, "invalid_ttl")
		}
		value := int(seconds)
		ttl = &value
	}
	raw, expiresAt, err := access.IssueAccountToken(r.Context(), s.db, s.settings, user, purpose, ttl, time.Now())
	if err != nil {
		return err
	}
	access.Audit(r.Context(), s.db, &user.Sub, "token.issued", map[string]any{"purpose": purpose}, nil)
	s.writeJSON(w, 201, issuedAccountTokenResponse{Token: raw, ExpiresAt: expiresAt, Purpose: purpose})
	return nil
}

func (s *Server) listAccountTokens(w http.ResponseWriter, r *http.Request) error {
	user, err := s.getExistingOr404(r)
	if err != nil {
		return err
	}
	query := r.URL.Query()
	var purpose *string
	if value := query.Get("purpose"); value != "" {
		purpose = &value
	}
	limit := intQuery(query.Get("limit"), 50, 1, 200)
	offset := intQuery(query.Get("offset"), 0, 0, maxPaginateOffset)
	items, err := s.db.ListAccountTokensMetadata(r.Context(), user.Sub, purpose, limit, offset)
	if err != nil {
		return err
	}
	total, err := s.db.CountAccountTokens(r.Context(), user.Sub, purpose)
	if err != nil {
		return err
	}
	s.writeJSON(w, 200, accountTokenListResponse{
		Items: items, Total: total, Limit: limit, Offset: offset,
	})
	return nil
}

func (s *Server) adminResetPassword(w http.ResponseWriter, r *http.Request) error {
	user, err := s.getExistingOr404(r)
	if err != nil {
		return err
	}
	request, err := decodeObject[adminResetPasswordRequest](w, r, apierr.New(400, "body_required"))
	if err != nil {
		return err
	}
	// A matching password is not a new password: return before the policy so
	// a raised minimum length never rejects an unchanged password.
	if request.Password.Valid() && request.Password.Value() != "" && len(request.Password.Value()) <= 1024 && password.Verify(request.Password.Value(), user.PasswordHash) {
		s.writeJSON(w, 200, successChangedResponse{Success: true, Changed: false})
		return nil
	}
	raw, err := validate.Password(request.Password, "password", s.settings.Get("password_min_length"))
	if err != nil {
		return err
	}
	hash, err := password.Hash(raw)
	if err != nil {
		return err
	}
	if err := s.db.SetPasswordAndRevoke(r.Context(), user.Sub, hash); err != nil {
		return err
	}
	access.Audit(r.Context(), s.db, &user.Sub, "password.reset", nil, nil)
	s.writeJSON(w, 200, successChangedResponse{Success: true, Changed: true})
	return nil
}

func (s *Server) revokeTokens(w http.ResponseWriter, r *http.Request) error {
	user, err := s.getExistingOr404(r)
	if err != nil {
		return err
	}
	if err := s.db.BumpTokenVersion(r.Context(), user.Sub); err != nil {
		return err
	}
	if _, err := s.db.RevokeAllRefreshTokens(r.Context(), user.Sub); err != nil {
		return err
	}
	access.Audit(r.Context(), s.db, &user.Sub, "tokens.revoked", nil, nil)
	s.writeJSON(w, 200, successResponse{Success: true})
	return nil
}

func (s *Server) revokeToken(w http.ResponseWriter, r *http.Request) error {
	user, err := s.getExistingOr404(r)
	if err != nil {
		return err
	}
	request, err := decodeObject[revokeTokenRequest](w, r, apierr.New(400, "body_required"))
	if err != nil {
		return err
	}
	jti, err := validate.String(request.Jti, "jti", 128)
	if err != nil {
		return err
	}
	jti = strings.TrimSpace(jti)
	expiresAt, ok := integerField(request.ExpiresAt)
	now := time.Now().Unix()
	if !ok || expiresAt <= now || expiresAt > now+31*24*60*60 {
		return apierr.New(400, "invalid_expires_at")
	}
	if err := s.db.RevokeTokenJti(r.Context(), jti, user.Sub, expiresAt); err != nil {
		return err
	}
	access.Audit(r.Context(), s.db, &user.Sub, "token.revoked", map[string]any{"jti": jti}, nil)
	s.writeJSON(w, 200, successResponse{Success: true})
	return nil
}

func (s *Server) passwordResetRequest(w http.ResponseWriter, r *http.Request) error {
	request, err := decodeObject[passwordResetRequestPayload](w, r, apierr.New(400, "body_required"))
	if err != nil {
		return err
	}
	identifier, err := validate.String(request.Identifier, "identifier", 254)
	if err != nil {
		return err
	}
	identifier = strings.TrimSpace(identifier)
	now := time.Now()
	limited := s.limiter.Hit("password-reset-request:"+strings.ToLower(identifier), s.settings.Get("login_rate_limit_per_identifier"), s.window(), now)
	if !limited.Allowed {
		return s.rateLimited(w, limited.ResetAt)
	}
	user, err := s.db.GetUserByUsername(r.Context(), identifier)
	if err != nil {
		return err
	}
	if user == nil || user.DeletedAt != nil || !user.IsActive || user.IsBanned(now.Unix()) {
		s.writeJSON(w, 200, passwordResetRequestResponse{Found: false})
		return nil
	}
	raw, expiresAt, err := access.IssueAccountToken(r.Context(), s.db, s.settings, user, "password_reset", nil, now)
	if err != nil {
		return err
	}
	// The sub identifies the account; do not duplicate the submitted
	// identifier in the audit metadata.
	access.Audit(r.Context(), s.db, &user.Sub, "password.reset_requested", nil, nil)
	s.writeJSON(w, 200, passwordResetRequestResponse{
		Found: true, Token: &raw, ExpiresAt: &expiresAt,
	})
	return nil
}

func (s *Server) listEvents(w http.ResponseWriter, r *http.Request) error {
	query := r.URL.Query()
	limit := intQuery(query.Get("limit"), 50, 1, 200)
	offset := intQuery(query.Get("offset"), 0, 0, maxPaginateOffset)
	sub := query.Get("sub")
	typ := query.Get("type")
	items, err := s.db.ListEvents(r.Context(), sub, typ, limit, offset)
	if err != nil {
		return err
	}
	total, err := s.db.CountEvents(r.Context(), sub, typ)
	if err != nil {
		return err
	}
	s.writeJSON(w, 200, auditEventListResponse{
		Items: items, Total: total, Limit: limit, Offset: offset,
	})
	return nil
}

func (s *Server) introspect(w http.ResponseWriter, r *http.Request) error {
	request, err := decodeObject[introspectRequest](w, r, nil)
	if err != nil {
		return err
	}
	raw := ""
	if request.AccessToken.Valid() {
		raw = request.AccessToken.Value()
	}
	claims, user, err := access.ResolveAccessUser(r.Context(), s.cfg, s.db, raw, time.Now())
	if err != nil {
		return err
	}
	if claims == nil || user == nil {
		s.writeJSON(w, 200, introspectResponse{Active: false})
		return nil
	}
	expiresAt := int64(claims.Exp)
	s.writeJSON(w, 200, introspectResponse{
		Active:    true,
		Sub:       &user.Sub,
		Username:  &user.Username,
		Name:      &user.Name,
		ExpiresAt: &expiresAt,
	})
	return nil
}

func (s *Server) getSettings(w http.ResponseWriter, _ *http.Request) error {
	s.writeJSON(w, 200, authSettingsResponse{
		Settings: s.settings.All(), Definitions: s.settings.Definitions(),
	})
	return nil
}

func (s *Server) patchSettings(w http.ResponseWriter, r *http.Request) error {
	patch, err := decodeObject[settings.Patch](w, r, apierr.New(400, "body_required"))
	if err != nil {
		return err
	}
	keys := make([]string, 0, len(patch))
	for key := range patch {
		keys = append(keys, key)
	}
	updated, err := s.settings.Update(r.Context(), patch)
	if err != nil {
		return err
	}
	access.Audit(r.Context(), s.db, nil, "settings.updated", map[string]any{"keys": keys}, nil)
	s.writeJSON(w, 200, settingsUpdateResponse{Settings: updated})
	return nil
}

func (s *Server) stats(w http.ResponseWriter, r *http.Request) error {
	now := time.Now()
	totalUsers, activeUsers, err := s.db.CountUsers(r.Context())
	if err != nil {
		return err
	}
	totalTokens, activeTokens, err := s.db.CountRefreshTokens(r.Context(), now.Unix())
	if err != nil {
		return err
	}
	s.writeJSON(w, 200, authStatsResponse{
		UptimeSeconds: int(now.Sub(s.started).Seconds() + 0.5),
		Counters:      s.metrics.snapshot(),
		Users:         countPair{Total: totalUsers, Active: activeUsers},
		RefreshTokens: countPair{Total: totalTokens, Active: activeTokens},
		Settings:      s.settings.All(),
	})
	return nil
}

func (s *Server) maintenanceGC(w http.ResponseWriter, r *http.Request) error {
	now := time.Now().Unix()
	pruned, err := s.db.PruneExpiredRefreshTokens(r.Context(), now)
	if err != nil {
		return err
	}
	accountTokens, err := s.db.PruneExpiredAccountTokens(r.Context(), now)
	if err != nil {
		return err
	}
	events := int64(0)
	if retention := s.settings.Get("audit_retention_days"); retention > 0 {
		events, err = s.db.PruneEventsOlderThan(r.Context(), retention)
		if err != nil {
			return err
		}
	}
	revoked, err := s.db.PruneRevokedTokens(r.Context(), now)
	if err != nil {
		return err
	}
	s.writeJSON(w, 200, authMaintenanceGCResponse{
		Pruned:              pruned,
		AccountTokensPruned: accountTokens,
		EventsPruned:        events,
		RevokedTokensPruned: revoked,
	})
	return nil
}

func (s *Server) confirmAccountToken(w http.ResponseWriter, r *http.Request) error {
	now := time.Now()
	ip := clientIP(r)
	limited := s.limiter.Hit("token-confirm-ip:"+ip, s.settings.Get("token_confirm_rate_limit_per_ip"), s.window(), now)
	if !limited.Allowed {
		return s.rateLimited(w, limited.ResetAt)
	}
	request, err := decodeObject[confirmAccountTokenRequest](w, r, apierr.New(400, "body_required"))
	if err != nil {
		return err
	}
	raw, err := validate.String(request.Token, "token", 512)
	if err != nil {
		return err
	}
	purpose, err := validate.Purpose(request.Purpose)
	if err != nil {
		return err
	}
	if purpose == "password_reset" {
		return apierr.New(400, "use_password_reset_confirm")
	}
	jti, user, err := access.ResolveAccountToken(r.Context(), s.db, raw, purpose, now)
	if err != nil {
		return err
	}
	consumed, err := s.db.ConsumeAccountToken(r.Context(), jti)
	if err != nil {
		return err
	}
	if !consumed {
		return apierr.New(401, "invalid_token")
	}
	access.Audit(r.Context(), s.db, &user.Sub, "token.consumed", map[string]any{"purpose": purpose}, &ip)
	s.writeJSON(w, 200, confirmedAccountTokenResponse{
		Sub: user.Sub, Username: user.Username, Purpose: purpose,
	})
	return nil
}

func (s *Server) adminListSessions(w http.ResponseWriter, r *http.Request) error {
	user, err := s.getExistingOr404(r)
	if err != nil {
		return err
	}
	items, err := s.db.ListActiveSessions(r.Context(), user.Sub, time.Now().Unix())
	if err != nil {
		return err
	}
	s.writeJSON(w, 200, sessionListResponse{Items: items})
	return nil
}

func (s *Server) adminRevokeSession(w http.ResponseWriter, r *http.Request) error {
	user, err := s.getExistingOr404(r)
	if err != nil {
		return err
	}
	familyID := r.PathValue("familyID")
	revoked, err := s.db.RevokeRefreshFamilyForUser(r.Context(), user.Sub, familyID)
	if err != nil {
		return err
	}
	if revoked == 0 {
		return apierr.New(404, "session_not_found")
	}
	access.Audit(r.Context(), s.db, &user.Sub, "session.revoked", map[string]any{"familyId": familyID}, nil)
	s.writeJSON(w, 200, successResponse{Success: true})
	return nil
}
