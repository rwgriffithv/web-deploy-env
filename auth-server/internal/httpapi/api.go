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
	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/store"
	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/token"
	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/validate"
)

// maxPaginateOffset matches the TS helper's 2^53 bound in spirit but stays
// portable: on a 32-bit build an untyped 1<<53 converted to int would not
// compile. A 2^31-1 offset is far beyond any real table.
const maxPaginateOffset = math.MaxInt32

func asInteger(value any) (int64, bool) {
	number, ok := value.(float64)
	if !ok || math.IsNaN(number) || math.IsInf(number, 0) || number != math.Trunc(number) {
		return 0, false
	}
	// The largest float64 below 2^63 converts safely; 2^63 itself and anything
	// larger overflow int64, so reject them before converting.
	if number < math.MinInt64 || number >= math.MaxInt64 {
		return 0, false
	}
	return int64(number), true
}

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
	body, err := readJSON(w, r)
	if err != nil {
		return err
	}
	record, err := validate.BodyRecord(body)
	if err != nil {
		return err
	}
	username, err := validate.RequireUsername(record)
	if err != nil {
		return err
	}
	name, err := validate.RequireString(record, "name", 128)
	if err != nil {
		return err
	}
	name = strings.TrimSpace(name)
	rawPassword, err := validate.RequirePassword(record, "password", s.settings.Get("password_min_length"))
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
	writeJSON(w, 201, user.IdentityUser)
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
	writeJSON(w, 200, map[string]any{
		"items": items, "total": total, "limit": options.Limit, "offset": options.Offset,
	})
	return nil
}

func (s *Server) getUser(w http.ResponseWriter, r *http.Request) error {
	user, err := s.getExistingOr404(r)
	if err != nil {
		return err
	}
	writeJSON(w, 200, user.IdentityUser)
	return nil
}

func (s *Server) patchUser(w http.ResponseWriter, r *http.Request) error {
	existing, err := s.getExistingOr404(r)
	if err != nil {
		return err
	}
	body, err := readJSON(w, r)
	if err != nil {
		return err
	}
	record, err := validate.BodyRecord(body)
	if err != nil {
		return err
	}
	patch := store.ProfilePatch{}
	if _, ok := record["username"]; ok {
		username, err := validate.RequireUsername(record)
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
	if _, ok := record["name"]; ok {
		name, err := validate.RequireString(record, "name", 128)
		if err != nil {
			return err
		}
		trimmed := strings.TrimSpace(name)
		patch.Name = &trimmed
	}
	if _, ok := record["isActive"]; ok {
		active, ok := record["isActive"].(bool)
		if !ok {
			return apierr.New(400, "invalid_is_active")
		}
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
	writeJSON(w, 200, updated.IdentityUser)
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
		writeJSON(w, 200, map[string]any{"success": true, "purged": true})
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
	writeJSON(w, 200, map[string]bool{"success": true})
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
	writeJSON(w, 200, restored.IdentityUser)
	return nil
}

func (s *Server) banUser(w http.ResponseWriter, r *http.Request) error {
	user, err := s.getExistingOr404(r)
	if err != nil {
		return err
	}
	body, err := readJSON(w, r)
	if err != nil {
		return err
	}
	record, err := validate.BodyRecord(body)
	if err != nil {
		return err
	}
	duration, ok := asInteger(record["durationSeconds"])
	if !ok || duration <= 0 || duration > 315360000 {
		return apierr.New(400, "invalid_duration")
	}
	var reason *string
	if raw, ok := record["reason"]; ok && raw != nil {
		value, isString := raw.(string)
		trimmed := strings.TrimSpace(value)
		if !isString || trimmed == "" || len(value) > 256 {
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
	writeJSON(w, 200, banned.IdentityUser)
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
	writeJSON(w, 200, unbanned.IdentityUser)
	return nil
}

func (s *Server) mintAccountToken(w http.ResponseWriter, r *http.Request) error {
	user, err := s.getExistingOr404(r)
	if err != nil {
		return err
	}
	body, err := readJSON(w, r)
	if err != nil {
		return err
	}
	record, err := validate.BodyRecord(body)
	if err != nil {
		return err
	}
	purpose, err := validate.RequirePurpose(record)
	if err != nil {
		return err
	}
	var ttl *int
	if raw, ok := record["ttlSeconds"]; ok && raw != nil {
		seconds, isInteger := asInteger(raw)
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
	writeJSON(w, 201, map[string]any{"token": raw, "expiresAt": expiresAt, "purpose": purpose})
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
	writeJSON(w, 200, map[string]any{"items": items, "total": total, "limit": limit, "offset": offset})
	return nil
}

func (s *Server) adminResetPassword(w http.ResponseWriter, r *http.Request) error {
	user, err := s.getExistingOr404(r)
	if err != nil {
		return err
	}
	body, err := readJSON(w, r)
	if err != nil {
		return err
	}
	record, err := validate.BodyRecord(body)
	if err != nil {
		return err
	}
	// A matching password is not a new password: return before the policy so
	// a raised minimum length never rejects an unchanged password.
	if raw, ok := record["password"].(string); ok && raw != "" && len(raw) <= 1024 && password.Verify(raw, user.PasswordHash) {
		writeJSON(w, 200, map[string]any{"success": true, "changed": false})
		return nil
	}
	raw, err := validate.RequirePassword(record, "password", s.settings.Get("password_min_length"))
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
	writeJSON(w, 200, map[string]any{"success": true, "changed": true})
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
	writeJSON(w, 200, map[string]bool{"success": true})
	return nil
}

func (s *Server) revokeToken(w http.ResponseWriter, r *http.Request) error {
	user, err := s.getExistingOr404(r)
	if err != nil {
		return err
	}
	body, err := readJSON(w, r)
	if err != nil {
		return err
	}
	record, err := validate.BodyRecord(body)
	if err != nil {
		return err
	}
	jti, err := validate.RequireString(record, "jti", 128)
	if err != nil {
		return err
	}
	jti = strings.TrimSpace(jti)
	expiresAt, ok := asInteger(record["expiresAt"])
	now := time.Now().Unix()
	if !ok || expiresAt <= now || expiresAt > now+31*24*60*60 {
		return apierr.New(400, "invalid_expires_at")
	}
	if err := s.db.RevokeTokenJti(r.Context(), jti, user.Sub, expiresAt); err != nil {
		return err
	}
	access.Audit(r.Context(), s.db, &user.Sub, "token.revoked", map[string]any{"jti": jti}, nil)
	writeJSON(w, 200, map[string]bool{"success": true})
	return nil
}

func (s *Server) passwordResetRequest(w http.ResponseWriter, r *http.Request) error {
	body, err := readJSON(w, r)
	if err != nil {
		return err
	}
	record, err := validate.BodyRecord(body)
	if err != nil {
		return err
	}
	identifier, err := validate.RequireString(record, "identifier", 254)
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
		writeJSON(w, 200, map[string]bool{"found": false})
		return nil
	}
	raw, expiresAt, err := access.IssueAccountToken(r.Context(), s.db, s.settings, user, "password_reset", nil, now)
	if err != nil {
		return err
	}
	access.Audit(r.Context(), s.db, &user.Sub, "password.reset_requested", map[string]any{"identifier": identifier}, nil)
	writeJSON(w, 200, map[string]any{"found": true, "token": raw, "expiresAt": expiresAt})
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
	writeJSON(w, 200, map[string]any{"items": items, "total": total, "limit": limit, "offset": offset})
	return nil
}

func (s *Server) introspect(w http.ResponseWriter, r *http.Request) error {
	body, err := readJSON(w, r)
	if err != nil {
		return err
	}
	record, _ := body.(map[string]any)
	raw := ""
	if record != nil {
		if value, ok := record["accessToken"].(string); ok {
			raw = value
		}
	}
	claims, user, err := access.ResolveAccessUser(r.Context(), s.cfg, s.db, raw, time.Now())
	if err != nil {
		return err
	}
	if claims == nil || user == nil {
		writeJSON(w, 200, map[string]bool{"active": false})
		return nil
	}
	writeJSON(w, 200, map[string]any{
		"active":    true,
		"sub":       user.Sub,
		"username":  user.Username,
		"name":      user.Name,
		"expiresAt": int64(claims.Exp),
	})
	return nil
}

func (s *Server) getSettings(w http.ResponseWriter, _ *http.Request) error {
	writeJSON(w, 200, map[string]any{"settings": s.settings.All(), "definitions": s.settings.Definitions()})
	return nil
}

func (s *Server) patchSettings(w http.ResponseWriter, r *http.Request) error {
	body, err := readJSON(w, r)
	if err != nil {
		return err
	}
	record, err := validate.BodyRecord(body)
	if err != nil {
		return err
	}
	keys := make([]string, 0, len(record))
	for key := range record {
		keys = append(keys, key)
	}
	updated, err := s.settings.Update(r.Context(), record)
	if err != nil {
		return err
	}
	access.Audit(r.Context(), s.db, nil, "settings.updated", map[string]any{"keys": keys}, nil)
	writeJSON(w, 200, map[string]any{"settings": updated})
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
	writeJSON(w, 200, map[string]any{
		"uptimeSeconds": int(now.Sub(s.started).Seconds() + 0.5),
		"counters":      s.metrics.snapshot(),
		"users":         map[string]int{"total": totalUsers, "active": activeUsers},
		"refreshTokens": map[string]int{"total": totalTokens, "active": activeTokens},
		"settings":      s.settings.All(),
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
	writeJSON(w, 200, map[string]any{
		"pruned":              pruned,
		"accountTokensPruned": accountTokens,
		"eventsPruned":        events,
		"revokedTokensPruned": revoked,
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
	body, err := readJSON(w, r)
	if err != nil {
		return err
	}
	record, err := validate.BodyRecord(body)
	if err != nil {
		return err
	}
	raw, err := validate.RequireString(record, "token", 512)
	if err != nil {
		return err
	}
	purpose, err := validate.RequirePurpose(record)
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
	writeJSON(w, 200, map[string]any{"sub": user.Sub, "username": user.Username, "purpose": purpose})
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
	writeJSON(w, 200, map[string]any{"items": items})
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
	writeJSON(w, 200, map[string]bool{"success": true})
	return nil
}
