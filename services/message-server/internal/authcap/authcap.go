// Package authcap is message's capability verifier wrapper. It delegates the
// shared verification pipeline to services/go-authkit/verifier and retains only
// message's purpose allowlists, grant extraction, user-principal policy, and
// error envelopes. It never signs tokens and never stores private keys.
package authcap

import (
	"context"
	"errors"
	"math"
	"net/http"
	"strings"
	"time"

	authkitcap "github.com/rwgriffithv/web-deploy-env/services/go-authkit/capability"
	authkitcontract "github.com/rwgriffithv/web-deploy-env/services/go-authkit/contract"
	"github.com/rwgriffithv/web-deploy-env/services/go-authkit/httpauth"
	authkitjwt "github.com/rwgriffithv/web-deploy-env/services/go-authkit/jwt"
	authkitverifier "github.com/rwgriffithv/web-deploy-env/services/go-authkit/verifier"

	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/authcontract"
)

var (
	// ErrRequired means the request carried no capability.
	ErrRequired = apierr.New(401, "capability_required")
	// ErrInvalid covers every malformed, expired, or wrong-purpose token.
	ErrInvalid = apierr.New(401, "invalid_capability")
	// ErrUnavailable means auth could not be reached and no usable cache exists.
	ErrUnavailable = apierr.New(503, "auth_unavailable")
	// ErrScope means a valid capability's narrowing claim does not cover the
	// requested route or operation.
	ErrScope = apierr.New(403, "capability_scope")
)

// ReadVerifier verifies message_box capabilities.
type ReadVerifier interface {
	VerifyRead(ctx context.Context, token string) (*ReadGrant, error)
}

// SendVerifier verifies message_send capabilities.
type SendVerifier interface {
	VerifySend(ctx context.Context, token string) (*SendGrant, error)
}

// AddressVerifier verifies message_notifications capabilities.
type AddressVerifier interface {
	VerifyAddress(ctx context.Context, token string) (*AddressGrant, error)
}

// GroupManageVerifier verifies message_group_manage capabilities.
type GroupManageVerifier interface {
	VerifyGroupManage(ctx context.Context, token string) (*GroupManageGrant, error)
}

// ModerationVerifier verifies message_moderation capabilities.
type ModerationVerifier interface {
	VerifyModeration(ctx context.Context, token string) (*ModerationGrant, error)
}

// ServiceVerifier is the full verifier port consumed by the HTTP handlers.
type ServiceVerifier interface {
	ReadVerifier
	SendVerifier
	AddressVerifier
	GroupManageVerifier
	ModerationVerifier
}

// ReadGrant is a verified message_box capability.
type ReadGrant struct {
	Purpose    string
	AuthSub    string
	Box        string
	GroupScope string
	Principal  string
	SourceApp  string
	JTI        string
	Subject    string
	ClientID   string
	SessionID  string
	IssuedAt   int64
	ExpiresAt  int64
}

// AllowsInbox reports whether the box claim covers inbox operations.
func (g *ReadGrant) AllowsInbox() bool { return g.Box == "inbox" || g.Box == "both" }

// AllowsOutbox reports whether the box claim covers outbox operations.
func (g *ReadGrant) AllowsOutbox() bool { return g.Box == "outbox" || g.Box == "both" }

// SendGrant is a verified message_send capability.
type SendGrant struct {
	Purpose       string
	AuthSub       string
	MaxRecipients int
	Principal     string
	SourceApp     string
	JTI           string
	Subject       string
	ClientID      string
	SessionID     string
	IssuedAt      int64
	ExpiresAt     int64
}

// AddressGrant is a verified message_notifications capability.
type AddressGrant struct {
	Purpose   string
	AuthSub   string
	Action    string
	Principal string
	SourceApp string
	JTI       string
	Subject   string
	ClientID  string
	SessionID string
	IssuedAt  int64
	ExpiresAt int64
}

// GroupManageGrant is a verified message_group_manage capability.
type GroupManageGrant struct {
	Purpose    string
	AuthSub    string
	Scope      string
	MaxMembers int
	Principal  string
	SourceApp  string
	JTI        string
	Subject    string
	ClientID   string
	SessionID  string
	IssuedAt   int64
	ExpiresAt  int64
}

// ModerationGrant is a verified message_moderation capability.
type ModerationGrant struct {
	Purpose   string
	AuthSub   string
	Action    string
	Principal string
	SourceApp string
	JTI       string
	Subject   string
	ClientID  string
	SessionID string
	IssuedAt  int64
	ExpiresAt int64
}

// Options configures the verifier. Config.Load validates URL syntax; New
// delegates required-value, contract, schema, skew, identity, and error
// classification to the shared verifier.
type Options struct {
	AuthServiceURL string
	JWKSURL        string
	ClockSkew      time.Duration
	HTTPClient     *http.Client
	Now            func() time.Time
}

// Verifier verifies capability JWTs for the message service.
type Verifier struct {
	verifier *authkitverifier.Verifier
}

// New builds a verifier. It performs no network I/O; issuer and JWKS
// discovery happen lazily on the first capability request.
func New(options Options) (*Verifier, error) {
	return newVerifier(options, authcontract.Contract(), authcontract.Audience)
}

func newVerifier(options Options, contract authkitcontract.Contract, audience string) (*Verifier, error) {
	inner, err := authkitverifier.New(authkitverifier.Options{
		Contract:       contract,
		Audience:       audience,
		AuthServiceURL: options.AuthServiceURL,
		JWKSURL:        options.JWKSURL,
		ClockSkew:      options.ClockSkew,
		HTTPClient:     options.HTTPClient,
		Now:            options.Now,
	})
	if err != nil {
		return nil, err
	}
	return &Verifier{verifier: inner}, nil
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

// VerifyRead verifies a message_box capability.
func (v *Verifier) VerifyRead(ctx context.Context, token string) (*ReadGrant, error) {
	claims, err := v.verifier.Verify(ctx, token, authcontract.PurposeBox)
	if err != nil {
		return nil, mapVerifyError(err)
	}
	authSub, err := userAuthSub(claims)
	if err != nil {
		return nil, err
	}
	box, ok := claims.Claims["box"].(string)
	if !ok {
		return nil, ErrInvalid
	}
	groupScope := ""
	if raw, exists := claims.Claims["group_scope"]; exists {
		value, ok := raw.(string)
		if !ok {
			return nil, ErrInvalid
		}
		groupScope = value
	}
	return &ReadGrant{
		Purpose:    claims.Purpose,
		AuthSub:    authSub,
		Box:        box,
		GroupScope: groupScope,
		Principal:  "user:" + authSub,
		SourceApp:  claims.ClientID,
		JTI:        claims.JTI,
		Subject:    claims.Subject,
		ClientID:   claims.ClientID,
		SessionID:  claims.SessionID,
		IssuedAt:   claims.IssuedAt,
		ExpiresAt:  claims.ExpiresAt,
	}, nil
}

// VerifySend verifies a message_send capability.
func (v *Verifier) VerifySend(ctx context.Context, token string) (*SendGrant, error) {
	claims, err := v.verifier.Verify(ctx, token, authcontract.PurposeSend)
	if err != nil {
		return nil, mapVerifyError(err)
	}
	authSub, err := userAuthSub(claims)
	if err != nil {
		return nil, err
	}
	number, ok := claims.Claims["max_recipients"].(float64)
	if !ok || math.IsNaN(number) || math.IsInf(number, 0) ||
		number < 1 || number > authcontract.MaxRecipients ||
		math.Trunc(number) != number {
		return nil, ErrInvalid
	}
	return &SendGrant{
		Purpose:       claims.Purpose,
		AuthSub:       authSub,
		MaxRecipients: int(number),
		Principal:     "user:" + authSub,
		SourceApp:     claims.ClientID,
		JTI:           claims.JTI,
		Subject:       claims.Subject,
		ClientID:      claims.ClientID,
		SessionID:     claims.SessionID,
		IssuedAt:      claims.IssuedAt,
		ExpiresAt:     claims.ExpiresAt,
	}, nil
}

// VerifyAddress verifies a message_notifications capability.
func (v *Verifier) VerifyAddress(ctx context.Context, token string) (*AddressGrant, error) {
	claims, err := v.verifier.Verify(ctx, token, authcontract.PurposeNotifications)
	if err != nil {
		return nil, mapVerifyError(err)
	}
	authSub, err := userAuthSub(claims)
	if err != nil {
		return nil, err
	}
	action, ok := claims.Claims["action"].(string)
	if !ok || action != "manage" {
		return nil, ErrInvalid
	}
	return &AddressGrant{
		Purpose:   claims.Purpose,
		AuthSub:   authSub,
		Action:    action,
		Principal: "user:" + authSub,
		SourceApp: claims.ClientID,
		JTI:       claims.JTI,
		Subject:   claims.Subject,
		ClientID:  claims.ClientID,
		SessionID: claims.SessionID,
		IssuedAt:  claims.IssuedAt,
		ExpiresAt: claims.ExpiresAt,
	}, nil
}

// VerifyGroupManage verifies a message_group_manage capability.
func (v *Verifier) VerifyGroupManage(ctx context.Context, token string) (*GroupManageGrant, error) {
	claims, err := v.verifier.Verify(ctx, token, authcontract.PurposeGroupManage)
	if err != nil {
		return nil, mapVerifyError(err)
	}
	authSub, err := userAuthSub(claims)
	if err != nil {
		return nil, err
	}
	scope, ok := claims.Claims["scope"].(string)
	if !ok || scope != "owned" {
		return nil, ErrInvalid
	}
	number, ok := claims.Claims["max_members"].(float64)
	if !ok || math.IsNaN(number) || math.IsInf(number, 0) ||
		number < 1 || number > authcontract.MaxGroupMembers ||
		math.Trunc(number) != number {
		return nil, ErrInvalid
	}
	return &GroupManageGrant{
		Purpose:    claims.Purpose,
		AuthSub:    authSub,
		Scope:      scope,
		MaxMembers: int(number),
		Principal:  "user:" + authSub,
		SourceApp:  claims.ClientID,
		JTI:        claims.JTI,
		Subject:    claims.Subject,
		ClientID:   claims.ClientID,
		SessionID:  claims.SessionID,
		IssuedAt:   claims.IssuedAt,
		ExpiresAt:  claims.ExpiresAt,
	}, nil
}

// VerifyModeration verifies a message_moderation capability.
func (v *Verifier) VerifyModeration(ctx context.Context, token string) (*ModerationGrant, error) {
	claims, err := v.verifier.Verify(ctx, token, authcontract.PurposeModeration)
	if err != nil {
		return nil, mapVerifyError(err)
	}
	authSub, err := userAuthSub(claims)
	if err != nil {
		return nil, err
	}
	action, ok := claims.Claims["action"].(string)
	if !ok || (action != "status" && action != "acknowledge") {
		return nil, ErrInvalid
	}
	return &ModerationGrant{
		Purpose:   claims.Purpose,
		AuthSub:   authSub,
		Action:    action,
		Principal: "user:" + authSub,
		SourceApp: claims.ClientID,
		JTI:       claims.JTI,
		Subject:   claims.Subject,
		ClientID:  claims.ClientID,
		SessionID: claims.SessionID,
		IssuedAt:  claims.IssuedAt,
		ExpiresAt: claims.ExpiresAt,
	}, nil
}

// userAuthSub enforces message's service policy: every message grant is a
// session-minted user principal. Client principals are valid for the shared
// verifier but rejected by message routes.
func userAuthSub(claims *authkitjwt.Claims) (string, error) {
	if claims == nil {
		return "", ErrInvalid
	}
	kind, err := authkitcap.ValidatePrincipal(claims.Subject, claims.SessionID)
	if err != nil || kind != authkitcap.PrincipalKindUser {
		return "", ErrInvalid
	}
	return strings.TrimPrefix(claims.Subject, "user:"), nil
}

// HasBearerAuthorization reports whether header carries a single Authorization
// value in the Bearer scheme according to the shared credential parser. The
// sender-only retry route uses it to hide itself from service-token callers.
// Duplicate field values stay malformed for the capability parser.
func HasBearerAuthorization(header http.Header) bool {
	if len(header.Values("Authorization")) != 1 {
		return false
	}
	_, result := httpauth.ParseAuthorization(header, "Bearer")
	return result != httpauth.NoMatch
}

// CapabilityFromHeader returns the JWT from "Authorization: Capability <jwt>"
// using the shared HTTP credential parser. A service-token Bearer header is
// not a capability and never falls back.
func CapabilityFromHeader(header http.Header) (string, error) {
	token, result := httpauth.ParseAuthorization(header, "Capability")
	switch result {
	case httpauth.OK:
		return token, nil
	case httpauth.NoMatch:
		return "", ErrRequired
	default:
		return "", ErrInvalid
	}
}
