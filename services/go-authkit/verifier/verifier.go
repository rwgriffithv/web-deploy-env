// Package verifier owns the shared capability verification pipeline used by
// backend services: purpose allowlisting, issuer discovery, JWKS refresh,
// local or introspection verification, identity and claim-schema validation,
// and stable invalid/unavailable error classification. It never signs tokens.
package verifier

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	authkitcap "github.com/rwgriffithv/web-deploy-env/services/go-authkit/capability"
	authkitclient "github.com/rwgriffithv/web-deploy-env/services/go-authkit/client"
	authkitcontract "github.com/rwgriffithv/web-deploy-env/services/go-authkit/contract"
	authkitjwks "github.com/rwgriffithv/web-deploy-env/services/go-authkit/jwks"
	authkitjwt "github.com/rwgriffithv/web-deploy-env/services/go-authkit/jwt"
)

// MaxTokenBytes bounds the raw token accepted by Verify.
const MaxTokenBytes = 8192

var (
	// ErrInvalid classifies a malformed, expired, or otherwise rejected token.
	ErrInvalid = errors.New("invalid capability")
	// ErrUnavailable classifies an auth dependency, refresh, or introspection
	// availability failure.
	ErrUnavailable = errors.New("auth unavailable")
)

const defaultIssuerRetryDelay = 5 * time.Second

// Options configures a Verifier. URL syntax is validated by service config;
// New validates required values and skew so direct construction stays safe.
type Options struct {
	Contract            authkitcontract.Contract
	Audience            string
	AuthServiceURL      string
	JWKSURL             string
	IntrospectionSecret string
	ClockSkew           time.Duration
	HTTPClient          *http.Client
	Now                 func() time.Time
	IssuerRetryDelay    time.Duration
}

// Verifier verifies capability JWTs for one service contract and audience.
type Verifier struct {
	client   *authkitclient.Client
	keys     *authkitjwks.Cache
	audience string
	skew     int64
	now      func() time.Time
	schemas  map[string]*authkitcap.Schema
	intro    map[string]bool

	issuerMu         sync.Mutex
	issuerValue      string
	issuerRetryAt    time.Time
	issuerRetryDelay time.Duration
}

// New builds a verifier and performs no network I/O. Issuer and JWKS discovery
// happen lazily on the first capability request.
func New(options Options) (*Verifier, error) {
	if options.AuthServiceURL == "" {
		return nil, errors.New("auth service URL is required")
	}
	if options.JWKSURL == "" {
		return nil, errors.New("auth JWKS URL is required")
	}
	if options.Audience == "" {
		return nil, errors.New("auth audience is required")
	}
	if options.ClockSkew < 0 {
		return nil, errors.New("clock skew must not be negative")
	}
	if err := options.Contract.Validate(); err != nil {
		return nil, err
	}
	now := options.Now
	if now == nil {
		now = time.Now
	}
	retryDelay := options.IssuerRetryDelay
	if retryDelay <= 0 {
		retryDelay = defaultIssuerRetryDelay
	}
	httpClient := options.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 5 * time.Second}
	}
	schemas := make(map[string]*authkitcap.Schema, len(options.Contract.Purposes))
	intro := make(map[string]bool, len(options.Contract.Purposes))
	requiresIntrospection := false
	for _, purpose := range options.Contract.Purposes {
		schema, err := authkitcap.ParseSchema(string(purpose.ClaimSchema))
		if err != nil {
			return nil, err
		}
		schemas[purpose.Name] = schema
		intro[purpose.Name] = purpose.RequireIntrospection
		if purpose.RequireIntrospection {
			requiresIntrospection = true
		}
	}
	if requiresIntrospection && options.IntrospectionSecret == "" {
		return nil, errors.New("introspection secret is required when a purpose uses introspection")
	}
	authClient := authkitclient.New(options.AuthServiceURL, options.IntrospectionSecret)
	authClient.HTTP = httpClient
	return &Verifier{
		client:           authClient,
		keys:             authkitjwks.NewCache(options.JWKSURL, authkitjwks.WithHTTPClient(httpClient), authkitjwks.WithClock(now)),
		audience:         options.Audience,
		skew:             int64(options.ClockSkew / time.Second),
		now:              now,
		schemas:          schemas,
		intro:            intro,
		issuerRetryDelay: retryDelay,
	}, nil
}

// Verify validates token for one of allowedPurposes and returns the verified
// capability claims. See the package contract for invalid/unavailable mapping.
func (v *Verifier) Verify(ctx context.Context, token string, allowedPurposes ...string) (*authkitjwt.Claims, error) {
	if len(allowedPurposes) == 0 || len(token) == 0 || len(token) > MaxTokenBytes {
		return nil, ErrInvalid
	}
	purpose, err := peekPurpose(token)
	if err != nil {
		return nil, ErrInvalid
	}
	if _, ok := v.schemas[purpose]; !ok {
		return nil, ErrInvalid
	}
	allowed := false
	for _, candidate := range allowedPurposes {
		if candidate == purpose {
			allowed = true
			break
		}
	}
	if !allowed {
		return nil, ErrInvalid
	}
	var claims *authkitjwt.Claims
	if v.intro[purpose] {
		claims, err = v.introspect(ctx, purpose, token)
	} else {
		claims, err = v.verifyLocal(ctx, purpose, token)
	}
	if err != nil {
		if errors.Is(err, ErrUnavailable) {
			return nil, ErrUnavailable
		}
		return nil, ErrInvalid
	}
	if err := validateIdentity(claims); err != nil {
		return nil, ErrInvalid
	}
	if err := authkitcap.ValidateClaims(v.schemas[purpose], claims.Claims); err != nil {
		return nil, ErrInvalid
	}
	return claims, nil
}

func (v *Verifier) verifyLocal(ctx context.Context, purpose, token string) (*authkitjwt.Claims, error) {
	issuer, err := v.issuer(ctx)
	if err != nil {
		return nil, ErrUnavailable
	}
	if err := v.keys.Ensure(ctx); err != nil {
		return nil, ErrUnavailable
	}
	options := authkitjwt.VerifyOptions{
		Issuer:        issuer,
		Audience:      v.audience,
		Purpose:       purpose,
		TokenUse:      "capability",
		Typ:           "cap+jwt",
		Leeway:        v.skew,
		Now:           v.now(),
		MaxTokenBytes: MaxTokenBytes,
	}
	claims, err := authkitjwt.Verify(v.keys, token, options)
	if errors.Is(err, authkitjwt.ErrUnknownKID) {
		if refreshErr := v.keys.Refresh(ctx, true); refreshErr != nil {
			if errors.Is(refreshErr, authkitjwks.ErrRefreshCooldown) {
				return nil, ErrInvalid
			}
			return nil, ErrUnavailable
		}
		claims, err = authkitjwt.Verify(v.keys, token, options)
	}
	if err != nil {
		return nil, ErrInvalid
	}
	return claims, nil
}

func (v *Verifier) introspect(ctx context.Context, purpose, token string) (*authkitjwt.Claims, error) {
	result, err := v.client.IntrospectCapability(ctx, token, v.audience, purpose)
	if err != nil {
		return nil, ErrUnavailable
	}
	if !result.Active {
		return nil, ErrInvalid
	}
	now := v.now().Unix()
	if result.Purpose != purpose || result.Audience != v.audience ||
		result.ExpiresAt <= 0 || result.IssuedAt <= 0 ||
		result.ExpiresAt <= result.IssuedAt ||
		result.ExpiresAt <= now-v.skew || result.IssuedAt > now+v.skew {
		return nil, ErrInvalid
	}
	claims := result.Claims
	if claims == nil {
		claims = map[string]any{}
	}
	return &authkitjwt.Claims{
		Subject:   result.Sub,
		Audience:  result.Audience,
		ClientID:  result.ClientID,
		SessionID: result.SessionID,
		Purpose:   result.Purpose,
		TokenUse:  "capability",
		JTI:       result.JTI,
		IssuedAt:  result.IssuedAt,
		NotBefore: result.IssuedAt,
		ExpiresAt: result.ExpiresAt,
		Claims:    claims,
	}, nil
}

func (v *Verifier) issuer(ctx context.Context) (string, error) {
	v.issuerMu.Lock()
	defer v.issuerMu.Unlock()
	if err := ctx.Err(); err != nil {
		return "", ErrUnavailable
	}
	if v.issuerValue != "" {
		return v.issuerValue, nil
	}
	now := v.now()
	if !v.issuerRetryAt.IsZero() && now.Before(v.issuerRetryAt) {
		return "", ErrUnavailable
	}
	config, err := v.client.GetConfig(ctx)
	if err != nil {
		if ctx.Err() == nil {
			v.issuerRetryAt = v.now().Add(v.issuerRetryDelay)
		}
		return "", ErrUnavailable
	}
	v.issuerValue = config.Issuer
	v.issuerRetryAt = time.Time{}
	return v.issuerValue, nil
}

func validateIdentity(claims *authkitjwt.Claims) error {
	if claims == nil {
		return ErrInvalid
	}
	if _, err := authkitcap.ValidatePrincipal(claims.Subject, claims.SessionID); err != nil {
		return ErrInvalid
	}
	if !authkitcap.ValidVisible(claims.ClientID) || !authkitcap.ValidVisible(claims.JTI) {
		return ErrInvalid
	}
	return nil
}

func peekPurpose(token string) (string, error) {
	if len(token) == 0 || len(token) > MaxTokenBytes {
		return "", ErrInvalid
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return "", ErrInvalid
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", ErrInvalid
	}
	var envelope struct {
		Purpose string `json:"purpose"`
	}
	if err := json.Unmarshal(payload, &envelope); err != nil || envelope.Purpose == "" {
		return "", ErrInvalid
	}
	return envelope.Purpose, nil
}
