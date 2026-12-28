// Package client is the bounded auth HTTP client used by Go backend services.
// It handles config discovery and capability introspection; it never logs raw
// tokens.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	defaultTimeout      = 5 * time.Second
	defaultMaxBodyBytes = 1 << 20
)

type Config struct {
	Issuer  string `json:"issuer"`
	JWKSURL string `json:"jwksUrl"`
}

type Introspection struct {
	Active    bool           `json:"active"`
	Sub       string         `json:"sub,omitempty"`
	ClientID  string         `json:"clientId,omitempty"`
	Purpose   string         `json:"purpose,omitempty"`
	Audience  string         `json:"audience,omitempty"`
	SessionID string         `json:"sessionId,omitempty"`
	JTI       string         `json:"jti,omitempty"`
	IssuedAt  int64          `json:"issuedAt,omitempty"`
	ExpiresAt int64          `json:"expiresAt,omitempty"`
	Claims    map[string]any `json:"claims,omitempty"`
}

type ServiceError struct {
	Status int
	Body   string
}

func (e *ServiceError) Error() string {
	return fmt.Sprintf("auth service error (%d)", e.Status)
}

type Client struct {
	BaseURL      string
	ServiceToken string
	HTTP         *http.Client
}

func New(baseURL, serviceToken string) *Client {
	return &Client{
		BaseURL:      strings.TrimRight(baseURL, "/"),
		ServiceToken: serviceToken,
		HTTP:         &http.Client{Timeout: defaultTimeout},
	}
}

func (c *Client) GetConfig(ctx context.Context) (*Config, error) {
	var config Config
	if err := c.do(ctx, http.MethodGet, "/config", nil, &config); err != nil {
		return nil, err
	}
	issuer, err := normalizeIssuer(config.Issuer)
	if err != nil {
		return nil, err
	}
	config.Issuer = issuer
	return &config, nil
}

func (c *Client) IntrospectCapability(ctx context.Context, token, audience, purpose string) (*Introspection, error) {
	body := map[string]string{"token": token, "audience": audience}
	if purpose != "" {
		body["purpose"] = purpose
	}
	var result Introspection
	if err := c.do(ctx, http.MethodPost, "/auth/api/v1/capabilities/introspect", body, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

func (c *Client) do(ctx context.Context, method, path string, body any, out any) error {
	requestCtx := ctx
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		requestCtx, cancel = context.WithTimeout(ctx, defaultTimeout)
		defer cancel()
	}
	var payload io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return err
		}
		payload = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(requestCtx, method, c.BaseURL+path, payload)
	if err != nil {
		return err
	}
	request.Header.Set("Accept", "application/json")
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if c.ServiceToken != "" {
		request.Header.Set("Authorization", "Bearer "+c.ServiceToken)
	}
	response, err := c.HTTP.Do(request)
	if err != nil {
		return err
	}
	defer func() { _ = response.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(response.Body, defaultMaxBodyBytes+1))
	if err != nil {
		return err
	}
	if len(raw) > defaultMaxBodyBytes {
		return errors.New("auth response body too large")
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return &ServiceError{Status: response.StatusCode, Body: strings.TrimSpace(string(raw))}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("decode auth response: %w", err)
	}
	return nil
}

func normalizeIssuer(raw string) (string, error) {
	raw = strings.TrimRight(strings.TrimSpace(raw), "/")
	if raw == "" {
		return "", errors.New("auth config has no issuer")
	}
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") ||
		parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" ||
		parsed.Fragment != "" || (parsed.Path != "" && parsed.Path != "/") {
		return "", fmt.Errorf("invalid auth issuer %q", raw)
	}
	return raw, nil
}
