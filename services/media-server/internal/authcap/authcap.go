// Package authcap is media's capability verifier wrapper. It delegates the
// shared verification pipeline to services/go-authkit/verifier and retains only media's
// grant extraction, purpose allowlists, and error envelopes. It never signs
// tokens and never stores private keys.
package authcap

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strings"
	"time"

	authkitcontract "github.com/rwgriffithv/web-deploy-env/services/go-authkit/contract"
	"github.com/rwgriffithv/web-deploy-env/services/go-authkit/httpauth"
	authkitjwt "github.com/rwgriffithv/web-deploy-env/services/go-authkit/jwt"
	authkitverifier "github.com/rwgriffithv/web-deploy-env/services/go-authkit/verifier"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/authcontract"
)

var (
	// ErrRequired means the request carried no capability.
	ErrRequired = apierr.New(401, "capability_required")
	// ErrInvalid covers every malformed or otherwise rejected token.
	ErrInvalid = apierr.New(401, "invalid_capability")
	// ErrExpired reports a structurally valid upload capability whose time
	// window ended; upload routes map it to capability_expired.
	ErrExpired = apierr.New(401, "capability_expired")
	// ErrUnavailable means auth could not be reached and no usable cache exists.
	ErrUnavailable = apierr.New(503, "auth_unavailable")
	// ErrScope means a valid capability did not cover the requested resource.
	ErrScope = apierr.New(403, "capability_scope")
)

// ReadVerifier is the narrow read port consumed by the HTTP handlers.
type ReadVerifier interface {
	VerifyRead(ctx context.Context, token string) (*ReadGrant, error)
}

// UploadVerifier is the narrow upload port consumed by the upload protocol.
type UploadVerifier interface {
	VerifyUpload(ctx context.Context, token string) (*UploadGrant, error)
}

// ServiceVerifier is the full verifier port used to construct both HTTP
// handlers and the upload service.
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
	Issuer     string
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

// Options configures the verifier. Config.Load validates URL syntax; New
// delegates required-value, contract, schema, skew, and introspection-secret
// validation to the shared verifier.
type Options struct {
	AuthServiceURL      string
	JWKSURL             string
	ClockSkew           time.Duration
	IntrospectionSecret string
	HTTPClient          *http.Client
	Now                 func() time.Time
}

// Verifier verifies capability JWTs for the media service.
type Verifier struct {
	verifier *authkitverifier.Verifier
	now      func() time.Time
	skew     time.Duration
}

// New builds a verifier. It performs no network I/O; issuer and JWKS discovery
// happen lazily on the first capability request.
func New(options Options) (*Verifier, error) {
	return newVerifier(options, authcontract.Contract(), authcontract.Audience)
}

func newVerifier(options Options, contract authkitcontract.Contract, audience string) (*Verifier, error) {
	inner, err := authkitverifier.New(authkitverifier.Options{
		Contract:            contract,
		Audience:            audience,
		AuthServiceURL:      options.AuthServiceURL,
		JWKSURL:             options.JWKSURL,
		ClockSkew:           options.ClockSkew,
		HTTPClient:          options.HTTPClient,
		IntrospectionSecret: options.IntrospectionSecret,
		Now:                 options.Now,
	})
	if err != nil {
		return nil, err
	}
	now := options.Now
	if now == nil {
		now = time.Now
	}
	return &Verifier{verifier: inner, now: now, skew: options.ClockSkew}, nil
}

func mapVerifyError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, authkitverifier.ErrUnavailable) {
		return ErrUnavailable
	}
	return ErrInvalid
}

// VerifyRead verifies any read purpose and returns its typed grant.
func (v *Verifier) VerifyRead(ctx context.Context, token string) (*ReadGrant, error) {
	claims, err := v.verifier.Verify(ctx, token,
		authcontract.PurposeReadAsset,
		authcontract.PurposeReadReference,
		authcontract.PurposeReadNamespace,
	)
	if err != nil {
		return nil, mapVerifyError(err)
	}
	return readGrant(claims, claims.Purpose)
}

// VerifyUpload verifies a media_upload capability.
func (v *Verifier) VerifyUpload(ctx context.Context, token string) (*UploadGrant, error) {
	claims, err := v.verifier.Verify(ctx, token, authcontract.PurposeUpload)
	if err != nil {
		mapped := mapVerifyError(err)
		if errors.Is(mapped, ErrInvalid) && uploadCapabilityExpired(token, v.now, v.skew) {
			return nil, ErrExpired
		}
		return nil, mapped
	}
	return uploadGrant(claims)
}

// uploadCapabilityExpired distinguishes an expired upload capability from a
// malformed one after the shared verifier collapses time failures to
// ErrInvalid. It reads the unverified payload only to choose the response code;
// the token has already been rejected and can never authorize an operation.
func uploadCapabilityExpired(token string, now func() time.Time, skew time.Duration) bool {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return false
	}
	var decoded struct {
		Purpose string `json:"purpose"`
		Exp     int64  `json:"exp"`
	}
	if err := json.Unmarshal(payload, &decoded); err != nil {
		return false
	}
	if decoded.Purpose != authcontract.PurposeUpload || decoded.Exp <= 0 {
		return false
	}
	leeway := int64(skew / time.Second)
	if leeway < 0 {
		leeway = 0
	}
	return decoded.Exp <= now().Unix()-leeway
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
// <jwt>" using the shared HTTP credential parser. The scheme stays stable for
// upload clients; the value is a JWT capability.
func UploadCapabilityFromHeader(header http.Header) (string, error) {
	raw, result := httpauth.ParseAuthorization(header, "Upload")
	if result != httpauth.OK {
		return "", ErrRequired
	}
	return raw, nil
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
		Issuer:     claims.Issuer,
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
