package httpapi

import (
	"net/http"
	"strings"
	"time"

	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/access"
	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/store"
	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/token"
	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/validate"
)

func (s *Server) listClients(w http.ResponseWriter, r *http.Request) error {
	items, err := s.db.ListClients(r.Context())
	if err != nil {
		return err
	}
	s.writeJSON(w, 200, clientListResponse{Items: items})
	return nil
}

func (s *Server) getClient(w http.ResponseWriter, r *http.Request) error {
	client, err := s.db.GetClient(r.Context(), r.PathValue("clientID"))
	if err != nil {
		return err
	}
	if client == nil {
		return apierr.New(404, "not_found")
	}
	s.writeJSON(w, 200, client)
	return nil
}

func (s *Server) upsertClient(w http.ResponseWriter, r *http.Request) error {
	clientID := strings.TrimSpace(r.PathValue("clientID"))
	if err := validateClientID(clientID); err != nil {
		return err
	}
	request, err := decodeObject[upsertClientRequest](w, r, apierr.New(400, "body_required"))
	if err != nil {
		return err
	}
	name, err := validate.String(request.Name, "name", 128)
	if err != nil {
		return err
	}
	kind, err := validate.String(request.Kind, "kind", 32)
	if err != nil {
		return err
	}
	if kind != "first_party" && kind != "service" {
		return apierr.New(400, "invalid_kind")
	}
	enabled, err := validate.Boolean(request.Enabled, "enabled", false)
	if err != nil {
		return err
	}
	introspect, err := validate.Boolean(request.CanIntrospect, "can_introspect", false)
	if err != nil {
		return err
	}
	if introspect && kind != "service" {
		return apierr.New(400, "introspection_requires_service_client")
	}
	audiences, err := validateAudiences(request.Audiences)
	if err != nil {
		return err
	}
	scopes := map[string][]string{}
	for audience, values := range request.Scopes {
		if !contains(audiences, audience) {
			return apierr.New(400, "scope_audience_not_registered")
		}
		clean, err := validateScopes(values)
		if err != nil {
			return err
		}
		scopes[audience] = clean
	}
	client, err := s.db.UpsertClient(r.Context(), store.UpsertClient{
		ClientID: clientID, Name: strings.TrimSpace(name), Kind: kind,
		Enabled: enabled, CanIntrospect: introspect,
		Audiences: audiences, Scopes: scopes,
	}, time.Now().Unix())
	if err != nil {
		return err
	}
	access.Audit(r.Context(), s.db, nil, "client.upserted", map[string]any{
		"clientId": clientID, "kind": kind, "enabled": enabled,
	}, nil)
	s.writeJSON(w, 200, client)
	return nil
}

func validateClientID(value string) error {
	if len(value) < 1 || len(value) > 128 {
		return apierr.New(400, "invalid_client_id")
	}
	for _, char := range value {
		if !validClientIDChar(char) {
			return apierr.New(400, "invalid_client_id")
		}
	}
	return nil
}

func validClientIDChar(char rune) bool {
	return char == '-' || char == '_' || char == '.' ||
		(char >= 'a' && char <= 'z') ||
		(char >= 'A' && char <= 'Z') ||
		(char >= '0' && char <= '9')
}

func validateAudiences(values []string) ([]string, error) {
	seen := map[string]struct{}{}
	out := []string{}
	for _, raw := range values {
		value := strings.TrimSpace(raw)
		if value == "" || len(value) > 128 {
			return nil, apierr.New(400, "invalid_audience")
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	if len(out) == 0 {
		return nil, apierr.New(400, "audience_required")
	}
	return out, nil
}

func validateScopes(values []string) ([]string, error) {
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
	return out, nil
}

func contains(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func (s *Server) createClientSecret(w http.ResponseWriter, r *http.Request) error {
	clientID := r.PathValue("clientID")
	client, err := s.db.GetClient(r.Context(), clientID)
	if err != nil {
		return err
	}
	if client == nil {
		return apierr.New(404, "not_found")
	}
	if client.Kind != "service" {
		return apierr.New(400, "secret_requires_service_client")
	}
	request, err := decodeObject[createClientSecretRequest](w, r, apierr.New(400, "body_required"))
	if err != nil {
		return err
	}
	now := time.Now().Unix()
	var expiresAt *int64
	if request.ExpiresAt.Present() && !request.ExpiresAt.Null() {
		value, ok := integerField(request.ExpiresAt)
		if !ok || value <= now || value > now+10*365*24*60*60 {
			return apierr.New(400, "invalid_expires_at")
		}
		expiresAt = &value
	}
	raw := token.GenerateOpaqueToken()
	secretID := token.NewUUID()
	if err := s.db.CreateClientSecret(r.Context(), secretID, clientID,
		token.HashOpaque(raw), now, expiresAt); err != nil {
		return err
	}
	access.Audit(r.Context(), s.db, nil, "client.secret_created", map[string]any{
		"clientId": clientID, "secretId": secretID,
	}, nil)
	s.writeJSON(w, 201, createdClientSecretResponse{
		Secret: raw, SecretID: secretID, ClientID: clientID, ExpiresAt: expiresAt,
	})
	return nil
}

func (s *Server) listClientSecrets(w http.ResponseWriter, r *http.Request) error {
	clientID := r.PathValue("clientID")
	client, err := s.db.GetClient(r.Context(), clientID)
	if err != nil {
		return err
	}
	if client == nil {
		return apierr.New(404, "not_found")
	}
	items, err := s.db.ListClientSecrets(r.Context(), clientID)
	if err != nil {
		return err
	}
	s.writeJSON(w, 200, clientSecretListResponse{Items: items})
	return nil
}

func (s *Server) revokeClientSecret(w http.ResponseWriter, r *http.Request) error {
	clientID := r.PathValue("clientID")
	secretID := r.PathValue("secretID")
	revoked, err := s.db.RevokeClientSecret(r.Context(), clientID, secretID, time.Now().Unix())
	if err != nil {
		return err
	}
	if !revoked {
		return apierr.New(404, "not_found")
	}
	access.Audit(r.Context(), s.db, nil, "client.secret_revoked", map[string]any{
		"clientId": clientID, "secretId": secretID,
	}, nil)
	s.writeJSON(w, 200, successResponse{Success: true})
	return nil
}
