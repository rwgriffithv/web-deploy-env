// Package authcap is media's capability verifier. It adapts the shared
// authkit JWT/JWKS/capability primitives to the media service: issuer
// discovery, local or introspection verification, and typed read/upload
// grants. It never signs tokens and never stores private keys.
package authcap

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	authkitcap "github.com/rwgriffithv/web-deploy-env/go-authkit/capability"
	authkitclient "github.com/rwgriffithv/web-deploy-env/go-authkit/client"
	authkitjwks "github.com/rwgriffithv/web-deploy-env/go-authkit/jwks"
	authkitjwt "github.com/rwgriffithv/web-deploy-env/go-authkit/jwt"

	"github.com/rwgriffithv/web-deploy-env/media-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/authcontract"
)

const (
	maxTokenBytes     = 8192
	issuerRetryDelay  = 5 * time.Second
	maxIdentityLength = 128
)

var (
	// ErrRequired means the request carried no capability.
	ErrRequired = apierr.New(401, "capability_required")
	// ErrInvalid covers every malformed, expired, or otherwise rejected token.
	ErrInvalid = apierr.New(401, "invalid_capability")
	// ErrUnavailable means auth could not be reached and no usable cache exists.
	ErrUnavailable = apierr.New(503, "auth_unavailable")
	// ErrScope means a valid capability did not cover the requested resource.
	ErrScope = apierr.New(403, "capability_scope")
)

// ReadVerifier is the narrow read port consumed by the HTTP handlers.
type ReadVerifier interface {
	VerifyRead(ctx context.Context, token string) (*ReadGrant, error)
}

// UploadVerifier is the narrow upload port consumed by tus.
type UploadVerifier interface {
	VerifyUpload(ctx context.Context, token string) (*UploadGrant, error)
}

// ServiceVerifier is the full verifier port used to construct both HTTP
// handlers and the tus service.
type ServiceVerifier interface {
	ReadVerifier
	UploadVerifier
}

// RefKey identifies a media reference.
type RefKey struct {
	Namespace string
	Key       string
}

// Grant is implemented by the typed capability grants.
type Grant interface {
	grant()
}

// ReadGrant is a verified asset, reference, or namespace read capability.
type ReadGrant struct {
	Purpose   string
	AssetID   string
	Reference *RefKey
	Namespace string
	Prefix    string
	File      string
	JTI       string
	Subject   string
	ClientID  string
	SessionID string
	IssuedAt  int64
	ExpiresAt int64
}

func (*ReadGrant) grant() {}

// LifetimeSeconds is the claimed token lifetime, enforced against the live
// media setting by the endpoint.
func (g *ReadGrant) LifetimeSeconds() int64 { return g.ExpiresAt - g.IssuedAt }

// UploadGrant is a verified bounded upload capability.
type UploadGrant struct {
	MaxBytes   int64
	Visibility string
	Kind       string
	JTI        string
	Subject    string
	ClientID   string
	SessionID  string
	IssuedAt   int64
	ExpiresAt  int64
}

func (*UploadGrant) grant() {}

// LifetimeSeconds is the claimed token lifetime, enforced against the live
// media setting by the endpoint.
func (g *UploadGrant) LifetimeSeconds() int64 { return g.ExpiresAt - g.IssuedAt }

// Options configures the verifier. Auth URLs are validated by config.Load;
// New validates them again so direct construction stays safe.
type Options struct {
	AuthServiceURL      string
	JWKSURL             string
	ClockSkew           time.Duration
	IntrospectionSecret string
	HTTPClient          *http.Client
}

// Verifier verifies capability JWTs for the media service.
type Verifier struct {
	client   *authkitclient.Client
	keys     *authkitjwks.Cache
	skew     int64
	schemas  map[string]*authkitcap.Schema
	introMap map[string]bool

	issuerMu      sync.Mutex
	issuerValue   string
	issuerRetryAt time.Time
}

// New builds a verifier. It performs no network I/O; issuer and JWKS discovery
// happen lazily on the first capability request.
func New(options Options) (*Verifier, error) {
	if options.AuthServiceURL == "" {
		return nil, errors.New("auth service URL is required")
	}
	if options.JWKSURL == "" {
		return nil, errors.New("auth JWKS URL is required")
	}
	if options.ClockSkew < 0 {
		return nil, errors.New("clock skew must not be negative")
	}
	httpClient := options.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 5 * time.Second}
	}
	contract := authcontract.Contract()
	if err := contract.Validate(); err != nil {
		return nil, err
	}
	schemas := make(map[string]*authkitcap.Schema, len(contract.Purposes))
	intro := make(map[string]bool, len(contract.Purposes))
	for _, purpose := range contract.Purposes {
		schema, err := authkitcap.ParseSchema(string(purpose.ClaimSchema))
		if err != nil {
			return nil, err
		}
		schemas[purpose.Name] = schema
		intro[purpose.Name] = purpose.RequireIntrospection
	}
	authClient := authkitclient.New(options.AuthServiceURL, options.IntrospectionSecret)
	authClient.HTTP = httpClient
	return &Verifier{
		client:   authClient,
		keys:     authkitjwks.NewCache(options.JWKSURL, authkitjwks.WithHTTPClient(httpClient)),
		skew:     int64(options.ClockSkew / time.Second),
		schemas:  schemas,
		introMap: intro,
	}, nil
}

// VerifyRead verifies any read purpose. The unverified purpose field only
// selects the expected purpose; the signature and every claim are still
// verified against it.
func (v *Verifier) VerifyRead(ctx context.Context, token string) (*ReadGrant, error) {
	purpose, err := peekPurpose(token)
	if err != nil || !authcontract.IsReadPurpose(purpose) {
		return nil, ErrInvalid
	}
	claims, err := v.verify(ctx, purpose, token)
	if err != nil {
		return nil, err
	}
	return readGrant(claims, purpose)
}

// VerifyUpload verifies a media_upload capability.
func (v *Verifier) VerifyUpload(ctx context.Context, token string) (*UploadGrant, error) {
	claims, err := v.verify(ctx, authcontract.PurposeUpload, token)
	if err != nil {
		return nil, err
	}
	return uploadGrant(claims)
}

func (v *Verifier) verify(ctx context.Context, purpose, token string) (*authkitjwt.Claims, error) {
	schema, ok := v.schemas[purpose]
	if !ok {
		return nil, ErrInvalid
	}
	issuer, err := v.issuer(ctx)
	if err != nil {
		return nil, err
	}
	var claims *authkitjwt.Claims
	if v.introMap[purpose] {
		claims, err = v.introspect(ctx, purpose, token)
	} else {
		claims, err = v.verifyLocal(ctx, issuer, purpose, token)
	}
	if err != nil {
		return nil, err
	}
	if err := validateIdentity(claims); err != nil {
		return nil, ErrInvalid
	}
	if err := authkitcap.ValidateClaims(schema, claims.Claims); err != nil {
		return nil, ErrInvalid
	}
	return claims, nil
}

func (v *Verifier) verifyLocal(ctx context.Context, issuer, purpose, token string) (*authkitjwt.Claims, error) {
	if err := v.keys.Ensure(ctx); err != nil {
		return nil, ErrUnavailable
	}
	options := authkitjwt.VerifyOptions{
		Issuer:   issuer,
		Audience: authcontract.Audience,
		Purpose:  purpose,
		TokenUse: "capability",
		Typ:      "cap+jwt",
		Leeway:   v.skew,
		Now:      time.Now(),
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
	result, err := v.client.IntrospectCapability(ctx, token, authcontract.Audience, purpose)
	if err != nil {
		// Any auth failure other than an explicit inactive result is an
		// availability/configuration problem, not proof the token is bad.
		return nil, ErrUnavailable
	}
	if !result.Active {
		return nil, ErrInvalid
	}
	now := time.Now().Unix()
	if result.Purpose != purpose || result.Audience != authcontract.Audience ||
		result.ExpiresAt <= 0 || result.IssuedAt <= 0 ||
		result.ExpiresAt <= result.IssuedAt ||
		result.ExpiresAt <= now-v.skew || result.IssuedAt > now+v.skew {
		return nil, ErrInvalid
	}
	return &authkitjwt.Claims{
		Issuer:    "",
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
		Claims:    result.Claims,
	}, nil
}

func (v *Verifier) issuer(ctx context.Context) (string, error) {
	v.issuerMu.Lock()
	defer v.issuerMu.Unlock()
	if v.issuerValue != "" {
		return v.issuerValue, nil
	}
	now := time.Now()
	if now.Before(v.issuerRetryAt) {
		return "", ErrUnavailable
	}
	config, err := v.client.GetConfig(ctx)
	if err != nil {
		v.issuerRetryAt = now.Add(issuerRetryDelay)
		return "", ErrUnavailable
	}
	v.issuerValue = config.Issuer
	return v.issuerValue, nil
}

func validateIdentity(claims *authkitjwt.Claims) error {
	if claims == nil || len(claims.Subject) > maxIdentityLength ||
		(!strings.HasPrefix(claims.Subject, "user:") && !strings.HasPrefix(claims.Subject, "client:")) {
		return ErrInvalid
	}
	if claims.ClientID == "" || len(claims.ClientID) > maxIdentityLength ||
		claims.JTI == "" || len(claims.JTI) > maxIdentityLength ||
		len(claims.SessionID) > maxIdentityLength {
		return ErrInvalid
	}
	if len(claims.Subject) <= len("user:") && strings.HasPrefix(claims.Subject, "user:") {
		return ErrInvalid
	}
	if len(claims.Subject) <= len("client:") && strings.HasPrefix(claims.Subject, "client:") {
		return ErrInvalid
	}
	return nil
}

func peekPurpose(token string) (string, error) {
	if len(token) == 0 || len(token) > maxTokenBytes {
		return "", ErrInvalid
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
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

// CapabilityFromQuery returns the single cap query parameter. Missing,
// empty, and duplicated values are rejected instead of choosing one.
func CapabilityFromQuery(r *http.Request) (string, error) {
	values, present := r.URL.Query()["cap"]
	if !present || len(values) == 0 {
		return "", ErrRequired
	}
	if len(values) != 1 || values[0] == "" {
		return "", ErrInvalid
	}
	return values[0], nil
}

// UploadCapabilityFromHeader returns the JWT from "Authorization: Upload
// <jwt>". The scheme stays stable for tus clients; the value is now a JWT.
func UploadCapabilityFromHeader(header string) (string, error) {
	fields := strings.Fields(header)
	if len(fields) != 2 || fields[0] != "Upload" || fields[1] == "" {
		return "", ErrRequired
	}
	return fields[1], nil
}

func readGrant(claims *authkitjwt.Claims, purpose string) (*ReadGrant, error) {
	grant := &ReadGrant{
		Purpose:   purpose,
		JTI:       claims.JTI,
		Subject:   claims.Subject,
		ClientID:  claims.ClientID,
		SessionID: claims.SessionID,
		IssuedAt:  claims.IssuedAt,
		ExpiresAt: claims.ExpiresAt,
	}
	switch purpose {
	case authcontract.PurposeReadAsset:
		assetID, ok := claims.Claims["asset_id"].(string)
		if !ok {
			return nil, ErrInvalid
		}
		grant.AssetID = assetID
	case authcontract.PurposeReadReference:
		namespace, okNamespace := claims.Claims["namespace"].(string)
		key, okKey := claims.Claims["key"].(string)
		if !okNamespace || !okKey {
			return nil, ErrInvalid
		}
		grant.Reference = &RefKey{Namespace: namespace, Key: key}
	case authcontract.PurposeReadNamespace:
		namespace, ok := claims.Claims["namespace"].(string)
		if !ok {
			return nil, ErrInvalid
		}
		grant.Namespace = namespace
		if prefix, ok := claims.Claims["prefix"].(string); ok {
			grant.Prefix = prefix
		}
	default:
		return nil, ErrInvalid
	}
	if file, ok := claims.Claims["file"].(string); ok {
		grant.File = file
	}
	return grant, nil
}

func uploadGrant(claims *authkitjwt.Claims) (*UploadGrant, error) {
	number, ok := claims.Claims["max_bytes"].(float64)
	if !ok || math.IsNaN(number) || math.IsInf(number, 0) ||
		number < 1 || number > authcontract.MaxUploadClaimBytes ||
		math.Trunc(number) != number {
		return nil, ErrInvalid
	}
	visibility, ok := claims.Claims["visibility"].(string)
	if !ok || (visibility != "public" && visibility != "private") {
		return nil, ErrInvalid
	}
	grant := &UploadGrant{
		MaxBytes:   int64(number),
		Visibility: visibility,
		JTI:        claims.JTI,
		Subject:    claims.Subject,
		ClientID:   claims.ClientID,
		SessionID:  claims.SessionID,
		IssuedAt:   claims.IssuedAt,
		ExpiresAt:  claims.ExpiresAt,
	}
	if kind, ok := claims.Claims["kind"].(string); ok {
		grant.Kind = kind
	}
	return grant, nil
}
