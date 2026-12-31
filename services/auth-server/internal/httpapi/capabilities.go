package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/access"
	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/capability"
	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/jwt"
	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/store"
	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/token"
	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/validate"
	authkitcap "github.com/rwgriffithv/web-deploy-env/services/go-authkit/capability"
	"github.com/rwgriffithv/web-deploy-env/services/go-authkit/httpauth"
)

func (s *Server) listPurposes(w http.ResponseWriter, r *http.Request) error {
	items, err := s.db.ListPurposes(r.Context())
	if err != nil {
		return err
	}
	s.writeJSON(w, 200, purposeListResponse{Items: items})
	return nil
}

func (s *Server) getPurpose(w http.ResponseWriter, r *http.Request) error {
	purpose, err := s.db.GetPurpose(r.Context(), r.PathValue("name"))
	if err != nil {
		return err
	}
	if purpose == nil {
		return apierr.New(404, "not_found")
	}
	s.writeJSON(w, 200, purpose)
	return nil
}

func (s *Server) upsertPurpose(w http.ResponseWriter, r *http.Request) error {
	pathName := strings.TrimSpace(r.PathValue("name"))
	if !validPurposeName(pathName) {
		return apierr.New(400, "invalid_purpose")
	}
	request, err := decodeObject[upsertPurposeRequest](w, r, apierr.New(400, "body_required"))
	if err != nil {
		return err
	}
	audience, err := validate.String(request.Audience, "audience", 128)
	if err != nil {
		return err
	}
	description := ""
	if request.Description.Present() && !request.Description.Null() {
		if !request.Description.Valid() {
			return apierr.New(400, "invalid_description")
		}
		description = strings.TrimSpace(request.Description.Value())
		if len(description) > 512 {
			return apierr.New(400, "invalid_description")
		}
	}
	if len(request.ClaimSchema) == 0 || string(request.ClaimSchema) == "null" {
		return apierr.New(400, "claimSchema_required")
	}
	schema, err := capability.ParseSchema(string(request.ClaimSchema))
	if err != nil {
		return apierr.New(400, "invalid_claim_schema: "+err.Error())
	}
	canonical, err := json.Marshal(schema)
	if err != nil {
		return err
	}
	defaultTTL := s.settings.Get("capability_default_ttl_seconds")
	if request.DefaultTTLSeconds.Present() && !request.DefaultTTLSeconds.Null() {
		value, ok := integerField(request.DefaultTTLSeconds)
		if !ok {
			return apierr.New(400, "invalid_ttl")
		}
		defaultTTL = int(value)
	}
	maxTTL := s.settings.Get("capability_max_ttl_seconds")
	if request.MaxTTLSeconds.Present() && !request.MaxTTLSeconds.Null() {
		value, ok := integerField(request.MaxTTLSeconds)
		if !ok {
			return apierr.New(400, "invalid_ttl")
		}
		maxTTL = int(value)
	}
	if defaultTTL < 1 || maxTTL < defaultTTL || maxTTL > s.settings.Get("capability_max_ttl_seconds") {
		return apierr.New(400, "invalid_ttl")
	}
	maxMints := 60
	if request.MaxMintsPerMinute.Present() && !request.MaxMintsPerMinute.Null() {
		value, ok := integerField(request.MaxMintsPerMinute)
		if !ok || value < 1 || value > 100000 {
			return apierr.New(400, "invalid_rate_limit")
		}
		maxMints = int(value)
	}
	enabled, err := validate.Boolean(request.Enabled, "enabled", true)
	if err != nil {
		return err
	}
	revocable, err := validate.Boolean(request.Revocable, "revocable", false)
	if err != nil {
		return err
	}
	requireIntrospection, err := validate.Boolean(request.RequireIntrospection, "require_introspection", false)
	if err != nil {
		return err
	}
	if err := s.validateMinters(r, request.ServiceMinters, request.SessionMinters); err != nil {
		return err
	}
	purpose, err := s.db.UpsertPurpose(r.Context(), store.UpsertPurpose{
		Name:                 pathName,
		Audience:             strings.TrimSpace(audience),
		Description:          description,
		DefaultTTLSeconds:    defaultTTL,
		MaxTTLSeconds:        maxTTL,
		ClaimSchema:          string(canonical),
		Revocable:            revocable,
		RequireIntrospection: requireIntrospection,
		MaxMintsPerMinute:    maxMints,
		Enabled:              enabled,
		ServiceMinters:       request.ServiceMinters,
		SessionMinters:       request.SessionMinters,
	})
	if err != nil {
		return err
	}
	access.Audit(r.Context(), s.db, nil, "capability_purpose.upserted", map[string]any{
		"purpose": pathName, "audience": purpose.Audience, "enabled": enabled,
	}, nil)
	s.writeJSON(w, 200, purpose)
	return nil
}

// validate.Purpose needs a validate.Field; the purpose name comes from the
// path. Reuse the same label rules locally.
func validPurposeName(value string) bool {
	if len(value) < 3 || len(value) > 64 {
		return false
	}
	if value[0] < 'a' || value[0] > 'z' {
		return false
	}
	for _, char := range value {
		if (char >= 'a' && char <= 'z') || (char >= '0' && char <= '9') || char == '_' {
			continue
		}
		return false
	}
	return true
}

func (s *Server) validateMinters(r *http.Request, service, session []string) error {
	for _, clientID := range service {
		client, err := s.db.GetClient(r.Context(), clientID)
		if err != nil {
			return err
		}
		if client == nil || client.Kind != "service" || !client.Enabled {
			return apierr.New(400, "invalid_service_minter: "+clientID)
		}
	}
	for _, clientID := range session {
		client, err := s.db.GetClient(r.Context(), clientID)
		if err != nil {
			return err
		}
		if client == nil || client.Kind != "first_party" || !client.Enabled {
			return apierr.New(400, "invalid_session_minter: "+clientID)
		}
	}
	return nil
}

func (s *Server) upsertPurposeMinters(w http.ResponseWriter, r *http.Request) error {
	name := r.PathValue("name")
	purpose, err := s.db.GetPurpose(r.Context(), name)
	if err != nil {
		return err
	}
	if purpose == nil {
		return apierr.New(404, "not_found")
	}
	request, err := decodeObject[purposeMintersRequest](w, r, apierr.New(400, "body_required"))
	if err != nil {
		return err
	}
	if err := s.validateMinters(r, request.ServiceMinters, request.SessionMinters); err != nil {
		return err
	}
	if err := s.db.SetPurposeMinters(r.Context(), name, request.ServiceMinters, request.SessionMinters); err != nil {
		return err
	}
	updated, err := s.db.GetPurpose(r.Context(), name)
	if err != nil {
		return err
	}
	access.Audit(r.Context(), s.db, nil, "capability_purpose.minters_updated", map[string]any{
		"purpose": name, "serviceMinters": len(request.ServiceMinters), "sessionMinters": len(request.SessionMinters),
	}, nil)
	s.writeJSON(w, 200, updated)
	return nil
}

func (s *Server) deletePurpose(w http.ResponseWriter, r *http.Request) error {
	name := r.PathValue("name")
	deleted, err := s.db.DeletePurpose(r.Context(), name)
	if err != nil {
		return err
	}
	if !deleted {
		return apierr.New(404, "not_found")
	}
	access.Audit(r.Context(), s.db, nil, "capability_purpose.deleted", map[string]any{"purpose": name}, nil)
	s.writeJSON(w, 200, successResponse{Success: true})
	return nil
}

func (s *Server) mintCapability(w http.ResponseWriter, r *http.Request) error {
	request, err := decodeObject[mintCapabilityRequest](w, r, apierr.New(400, "body_required"))
	if err != nil {
		return err
	}
	purposeName, err := validate.String(request.Purpose, "purpose", 64)
	if err != nil {
		return err
	}
	purposeName = strings.TrimSpace(purposeName)
	if !validPurposeName(purposeName) {
		return apierr.New(400, "invalid_purpose")
	}
	purpose, err := s.db.GetPurpose(r.Context(), purposeName)
	if err != nil {
		return err
	}
	if purpose == nil || !purpose.Enabled {
		return apierr.New(400, "unknown_purpose")
	}
	clientID, subject, sessionID, isService, err := s.capabilityPrincipal(r, purposeName)
	if err != nil {
		return err
	}
	if isService {
		allowed, err := s.db.IsServiceMinter(r.Context(), purposeName, clientID)
		if err != nil {
			return err
		}
		if !allowed {
			return apierr.New(403, "purpose_not_allowed")
		}
	} else {
		allowed, err := s.db.IsSessionMinter(r.Context(), purposeName, clientID)
		if err != nil {
			return err
		}
		if !allowed {
			return apierr.New(403, "purpose_not_allowed")
		}
	}
	var ttl *int
	if request.TTLSeconds.Present() && !request.TTLSeconds.Null() {
		value, ok := integerField(request.TTLSeconds)
		if !ok {
			return apierr.New(400, "invalid_ttl")
		}
		seconds := int(value)
		ttl = &seconds
	}
	claims := request.Claims
	if claims == nil {
		claims = map[string]any{}
	}
	limit := purpose.MaxMintsPerMinute
	if global := s.settings.Get("capability_mint_rate_limit_per_client"); global < limit {
		limit = global
	}
	limited, err := s.hit(r.Context(), "capability-mint:"+clientID+":"+purposeName,
		"capability_mint_rate_limit_per_client", limit, s.window(), time.Now())
	if err != nil {
		return err
	}
	if !limited.Allowed {
		return s.rateLimited(limited)
	}
	minted, err := capability.Mint(capability.MintInput{
		Purpose: purpose, ClientID: clientID, Subject: subject,
		SessionID: sessionID, Claims: claims, TTL: ttl,
		MaxTTL: s.settings.Get("capability_max_ttl_seconds"),
		Issuer: s.issuer(), Manager: s.keys, Now: time.Now(),
	})
	if err != nil {
		return err
	}
	s.metrics.capabilities.Add(1)
	access.Audit(r.Context(), s.db, nil, "capability.minted", map[string]any{
		"jti": minted.JTI, "purpose": minted.Purpose, "audience": minted.Audience,
		"clientId": clientID, "sub": subject,
	}, nil)
	s.writeJSON(w, 201, capabilityResponse{
		Token: minted.Token, JTI: minted.JTI, ExpiresAt: minted.ExpiresAt,
		Purpose: minted.Purpose, Audience: minted.Audience, Sub: minted.Subject,
	})
	return nil
}

func (s *Server) capabilityPrincipal(r *http.Request, purpose string) (clientID, subject, sessionID string, service bool, err error) {
	raw, result := httpauth.ParseAuthorization(r.Header, "Bearer")
	if result != httpauth.OK {
		return "", "", "", false, apierr.New(401, "unauthorized")
	}
	now := time.Now()
	client, lookupErr := s.db.ResolveClientSecret(r.Context(), token.HashOpaque(raw))
	if lookupErr != nil {
		return "", "", "", false, lookupErr
	}
	if client != nil && client.Kind == "service" {
		subject, err := authkitcap.ClientSubject(client.ClientID)
		if err != nil {
			return "", "", "", false, fmt.Errorf("construct client principal: %w", err)
		}
		return client.ClientID, subject, "", true, nil
	}
	session, sessionErr := access.ResolveSession(r.Context(), s.db, s.settings, raw, now)
	if errors.Is(sessionErr, access.ErrInvalidSession) {
		return "", "", "", false, apierr.New(401, "invalid_session")
	}
	if sessionErr != nil {
		return "", "", "", false, sessionErr
	}
	if session.Client.Kind != "first_party" {
		return "", "", "", false, apierr.New(401, "invalid_session")
	}
	subject, err = authkitcap.UserSubject(session.User.Sub)
	if err != nil {
		return "", "", "", false, fmt.Errorf("construct user principal: %w", err)
	}
	return session.Client.ClientID, subject, session.Record.ID, false, nil
}

func (s *Server) introspectCapability(w http.ResponseWriter, r *http.Request) error {
	client, err := s.requireServiceClient(r, true)
	if err != nil {
		return err
	}
	limited, err := s.hit(r.Context(), "capability-introspect:"+client.ClientID,
		"capability_introspect_rate_limit_per_client",
		s.settings.Get("capability_introspect_rate_limit_per_client"), s.window(), time.Now())
	if err != nil {
		return err
	}
	if !limited.Allowed {
		return s.rateLimited(limited)
	}
	request, err := decodeObject[introspectRequest](w, r, apierr.New(400, "body_required"))
	if err != nil {
		return err
	}
	raw, err := validate.String(request.Token, "token", 8192)
	if err != nil {
		return err
	}
	audience, err := validate.String(request.Audience, "audience", 128)
	if err != nil {
		return err
	}
	audience = strings.TrimSpace(audience)
	purpose := ""
	if request.Purpose.Present() && !request.Purpose.Null() {
		value, err := validate.String(request.Purpose, "purpose", 64)
		if err != nil {
			return err
		}
		purpose = strings.TrimSpace(value)
	}
	now := time.Now()
	claims, err := capability.Verify(s.keys, raw, s.issuer(), audience, purpose,
		now, int64(s.settings.Get("clock_skew_seconds")))
	if err != nil {
		s.writeJSON(w, 200, capabilityIntrospectResponse{Active: false})
		return nil
	}
	if _, err := authkitcap.ValidatePrincipal(claims.Subject, claims.SessionID); err != nil ||
		!authkitcap.ValidVisible(claims.ClientID) || !authkitcap.ValidVisible(claims.JTI) {
		s.writeJSON(w, 200, capabilityIntrospectResponse{Active: false})
		return nil
	}
	registered, err := s.db.GetPurpose(r.Context(), claims.Purpose)
	if err != nil {
		return err
	}
	if registered == nil || !registered.Enabled {
		s.writeJSON(w, 200, capabilityIntrospectResponse{Active: false})
		return nil
	}
	if claims.SessionID != "" {
		if _, err := access.ResolveSessionByID(r.Context(), s.db, claims.SessionID, now); err != nil {
			if errors.Is(err, access.ErrInvalidSession) {
				s.writeJSON(w, 200, capabilityIntrospectResponse{Active: false})
				return nil
			}
			return err
		}
	}
	revoked, err := s.db.IsCapabilityRevoked(r.Context(), claims.JTI)
	if err != nil {
		return err
	}
	if revoked {
		s.writeJSON(w, 200, capabilityIntrospectResponse{Active: false})
		return nil
	}
	issuedAt := claims.IssuedAt
	expiresAt := claims.ExpiresAt
	s.writeJSON(w, 200, capabilityIntrospectResponse{
		Active: true, Sub: &claims.Subject, ClientID: &claims.ClientID,
		Purpose: &claims.Purpose, Audience: &claims.Audience,
		SessionID: stringPtrOrNil(claims.SessionID), JTI: &claims.JTI,
		IssuedAt: &issuedAt, ExpiresAt: &expiresAt, Claims: claims.Claims,
	})
	return nil
}

func (s *Server) introspectAccessToken(w http.ResponseWriter, r *http.Request) error {
	client, err := s.requireServiceClient(r, true)
	if err != nil {
		return err
	}
	limited, err := s.hit(r.Context(), "access-introspect:"+client.ClientID,
		"access_introspect_rate_limit_per_client",
		s.settings.Get("access_introspect_rate_limit_per_client"), s.window(), time.Now())
	if err != nil {
		return err
	}
	if !limited.Allowed {
		return s.rateLimited(limited)
	}
	request, err := decodeObject[introspectRequest](w, r, apierr.New(400, "body_required"))
	if err != nil {
		return err
	}
	raw, err := validate.String(request.Token, "token", 8192)
	if err != nil {
		return err
	}
	audience, err := validate.String(request.Audience, "audience", 128)
	if err != nil {
		return err
	}
	now := time.Now()
	claims, err := jwt.Verify(s.keys, raw, jwt.VerifyOptions{
		Issuer: s.issuer(), Audience: strings.TrimSpace(audience),
		TokenUse: "access", Typ: "at+jwt",
		Leeway: int64(s.settings.Get("clock_skew_seconds")), Now: now,
	})
	if err != nil || claims.SessionID == "" {
		s.writeJSON(w, 200, accessIntrospectResponse{Active: false})
		return nil
	}
	session, err := access.ResolveSessionByID(r.Context(), s.db, claims.SessionID, now)
	if err != nil {
		if errors.Is(err, access.ErrInvalidSession) {
			s.writeJSON(w, 200, accessIntrospectResponse{Active: false})
			return nil
		}
		return err
	}
	if session.User.Sub != claims.Subject || session.Client.ClientID != claims.ClientID {
		s.writeJSON(w, 200, accessIntrospectResponse{Active: false})
		return nil
	}
	expiresAt := claims.ExpiresAt
	scope := claims.Scope
	s.writeJSON(w, 200, accessIntrospectResponse{
		Active: true, Sub: &session.User.Sub, Username: &session.User.Username,
		Name: &session.User.Name, ClientID: &claims.ClientID,
		SessionID: &claims.SessionID, Audience: &claims.Audience,
		Scope: &scope, JTI: &claims.JTI, ExpiresAt: &expiresAt,
	})
	return nil
}

func (s *Server) revokeCapability(w http.ResponseWriter, r *http.Request) error {
	request, err := decodeObject[revokeCapabilityRequest](w, r, apierr.New(400, "body_required"))
	if err != nil {
		return err
	}
	raw, err := validate.String(request.Token, "token", 8192)
	if err != nil {
		return err
	}
	claims, err := jwt.Verify(s.keys, raw, jwt.VerifyOptions{
		Issuer: s.issuer(), TokenUse: "capability", Typ: "cap+jwt",
		Leeway: int64(s.settings.Get("clock_skew_seconds")), Now: time.Now(),
	})
	if err != nil {
		return apierr.New(400, "invalid_token")
	}
	var reason *string
	if request.Reason.Present() && !request.Reason.Null() {
		if !request.Reason.Valid() {
			return apierr.New(400, "invalid_reason")
		}
		value := strings.TrimSpace(request.Reason.Value())
		if len(value) > 256 {
			return apierr.New(400, "invalid_reason")
		}
		if value != "" {
			reason = &value
		}
	}
	if err := s.db.RevokeCapability(r.Context(), claims.JTI, claims.Purpose, claims.ClientID,
		claims.Subject, claims.ExpiresAt, reason); err != nil {
		return err
	}
	access.Audit(r.Context(), s.db, nil, "capability.revoked", map[string]any{
		"jti": claims.JTI, "purpose": claims.Purpose, "clientId": claims.ClientID,
	}, nil)
	s.writeJSON(w, 200, successResponse{Success: true})
	return nil
}

func stringPtrOrNil(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}
