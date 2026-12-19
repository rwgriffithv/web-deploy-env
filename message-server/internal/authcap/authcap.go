// Package authcap verifies message capabilities with go-authkit. It adapts
// issuer discovery and the shared JWKS cache to the service's four narrow
// purposes: message_read, message_send, message_address, and
// message_group_manage. It never signs tokens and never reads auth data.
package authcap

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	authkitcap "github.com/rwgriffithv/web-deploy-env/go-authkit/capability"
	authkitclient "github.com/rwgriffithv/web-deploy-env/go-authkit/client"
	"github.com/rwgriffithv/web-deploy-env/go-authkit/contract"
	authkitjwks "github.com/rwgriffithv/web-deploy-env/go-authkit/jwks"
	authkitjwt "github.com/rwgriffithv/web-deploy-env/go-authkit/jwt"

	"github.com/rwgriffithv/web-deploy-env/message-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/message-server/internal/authcontract"
)

const (
	maxTokenBytes     = 8192
	issuerRetryDelay  = 5 * time.Second
	maxIdentityLength = 128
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

// ReadVerifier verifies message_read capabilities.
type ReadVerifier interface {
	VerifyRead(ctx context.Context, token string) (*ReadGrant, error)
}

// SendVerifier verifies message_send capabilities.
type SendVerifier interface {
	VerifySend(ctx context.Context, token string) (*SendGrant, error)
}

// AddressVerifier verifies message_address capabilities.
type AddressVerifier interface {
	VerifyAddress(ctx context.Context, token string) (*AddressGrant, error)
}

// GroupManageVerifier verifies message_group_manage capabilities.
type GroupManageVerifier interface {
	VerifyGroupManage(ctx context.Context, token string) (*GroupManageGrant, error)
}

// ServiceVerifier is the full verifier port consumed by the HTTP handlers.
type ServiceVerifier interface {
	ReadVerifier
	SendVerifier
	AddressVerifier
	GroupManageVerifier
}

// ReadGrant is a verified message_read capability.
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

// AddressGrant is a verified message_address capability.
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

// Options configures the verifier.
type Options struct {
	AuthServiceURL string
	JWKSURL        string
	ClockSkew      time.Duration
	HTTPClient     *http.Client
}

// Verifier verifies capability JWTs for the message service.
type Verifier struct {
	client  *authkitclient.Client
	keys    *authkitjwks.Cache
	skew    int64
	schemas map[string]*authkitcap.Schema

	issuerMu      sync.Mutex
	issuerValue   string
	issuerRetryAt time.Time
}

// New builds a verifier. It performs no network I/O; issuer and JWKS
// discovery happen lazily on the first capability request.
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
	if err := validateContract(contract); err != nil {
		return nil, err
	}
	schemas := make(map[string]*authkitcap.Schema, len(contract.Purposes))
	for _, purpose := range contract.Purposes {
		schema, err := authkitcap.ParseSchema(string(purpose.ClaimSchema))
		if err != nil {
			return nil, err
		}
		schemas[purpose.Name] = schema
	}
	authClient := authkitclient.New(options.AuthServiceURL, "")
	authClient.HTTP = httpClient
	return &Verifier{
		client:  authClient,
		keys:    authkitjwks.NewCache(options.JWKSURL, authkitjwks.WithHTTPClient(httpClient)),
		skew:    int64(options.ClockSkew / time.Second),
		schemas: schemas,
	}, nil
}

// validateContract validates the resource-owned contract envelope and purpose
// metadata. The shared go-authkit contract envelope currently pins only
// version 1, while resource services version their own purpose contracts;
// message uses version 2.
func validateContract(value contract.Contract) error {
	if value.Version != authcontract.Version {
		return fmt.Errorf("unexpected message contract version %d", value.Version)
	}
	if value.Audience != authcontract.Audience {
		return fmt.Errorf("unexpected message contract audience %q", value.Audience)
	}
	if len(value.Purposes) == 0 {
		return errors.New("message contract has no purposes")
	}
	seen := map[string]bool{}
	for _, purpose := range value.Purposes {
		if purpose.Name == "" || seen[purpose.Name] {
			return fmt.Errorf("invalid or duplicate purpose %q", purpose.Name)
		}
		seen[purpose.Name] = true
		if purpose.Audience != value.Audience {
			return fmt.Errorf("purpose %q audience mismatch", purpose.Name)
		}
		if purpose.DefaultTTLSeconds < 1 || purpose.MaxTTLSeconds < purpose.DefaultTTLSeconds ||
			purpose.MaxMintsPerMinute < 1 {
			return fmt.Errorf("purpose %q metadata invalid", purpose.Name)
		}
		if _, err := authkitcap.ParseSchema(string(purpose.ClaimSchema)); err != nil {
			return fmt.Errorf("purpose %q claim schema: %w", purpose.Name, err)
		}
	}
	return nil
}

// VerifyRead verifies a message_read capability.
func (v *Verifier) VerifyRead(ctx context.Context, token string) (*ReadGrant, error) {
	purpose, err := peekPurpose(token)
	if err != nil || purpose != authcontract.PurposeRead {
		return nil, ErrInvalid
	}
	claims, err := v.verify(ctx, purpose, token)
	if err != nil {
		return nil, err
	}
	authSub, err := userAuthSub(claims)
	if err != nil {
		return nil, err
	}
	box, ok := claims.Claims["box"].(string)
	if !ok || (box != "inbox" && box != "outbox" && box != "both" && box != "none") {
		return nil, ErrInvalid
	}
	groupScope := ""
	if raw, exists := claims.Claims["group_scope"]; exists {
		value, ok := raw.(string)
		if !ok || (value != "member" && value != "all") {
			return nil, ErrInvalid
		}
		groupScope = value
	}
	return &ReadGrant{
		Purpose:    purpose,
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
	purpose, err := peekPurpose(token)
	if err != nil || purpose != authcontract.PurposeSend {
		return nil, ErrInvalid
	}
	claims, err := v.verify(ctx, purpose, token)
	if err != nil {
		return nil, err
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
		Purpose:       purpose,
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

// VerifyAddress verifies a message_address capability.
func (v *Verifier) VerifyAddress(ctx context.Context, token string) (*AddressGrant, error) {
	purpose, err := peekPurpose(token)
	if err != nil || purpose != authcontract.PurposeAddress {
		return nil, ErrInvalid
	}
	claims, err := v.verify(ctx, purpose, token)
	if err != nil {
		return nil, err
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
		Purpose:   purpose,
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
	purpose, err := peekPurpose(token)
	if err != nil || purpose != authcontract.PurposeGroupManage {
		return nil, ErrInvalid
	}
	claims, err := v.verify(ctx, purpose, token)
	if err != nil {
		return nil, err
	}
	authSub, err := userAuthSub(claims)
	if err != nil {
		return nil, err
	}
	scope, ok := claims.Claims["scope"].(string)
	if !ok || (scope != "owned" && scope != "all") {
		return nil, ErrInvalid
	}
	number, ok := claims.Claims["max_members"].(float64)
	if !ok || math.IsNaN(number) || math.IsInf(number, 0) ||
		number < 1 || number > authcontract.MaxGroupMembers ||
		math.Trunc(number) != number {
		return nil, ErrInvalid
	}
	return &GroupManageGrant{
		Purpose:    purpose,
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

func (v *Verifier) verify(ctx context.Context, purpose, token string) (*authkitjwt.Claims, error) {
	schema, ok := v.schemas[purpose]
	if !ok {
		return nil, ErrInvalid
	}
	issuer, err := v.issuer(ctx)
	if err != nil {
		return nil, err
	}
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
	if err := validateIdentity(claims); err != nil {
		return nil, ErrInvalid
	}
	if err := authkitcap.ValidateClaims(schema, claims.Claims); err != nil {
		return nil, ErrInvalid
	}
	return claims, nil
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

func validVisible(value string, maxRunes int) bool {
	if value == "" || !utf8.ValidString(value) {
		return false
	}
	count := 0
	for _, r := range value {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return false
		}
		count++
		if count > maxRunes {
			return false
		}
	}
	return true
}

func validateIdentity(claims *authkitjwt.Claims) error {
	if claims == nil {
		return ErrInvalid
	}
	if !strings.HasPrefix(claims.Subject, "user:") ||
		!validVisible(strings.TrimPrefix(claims.Subject, "user:"), maxIdentityLength) {
		return ErrInvalid
	}
	if !validVisible(claims.ClientID, maxIdentityLength) ||
		!validVisible(claims.JTI, maxIdentityLength) {
		return ErrInvalid
	}
	if claims.SessionID != "" && !validVisible(claims.SessionID, maxIdentityLength) {
		return ErrInvalid
	}
	return nil
}

func userAuthSub(claims *authkitjwt.Claims) (string, error) {
	if claims == nil || !strings.HasPrefix(claims.Subject, "user:") {
		return "", ErrInvalid
	}
	authSub := strings.TrimPrefix(claims.Subject, "user:")
	if !validVisible(authSub, maxIdentityLength) {
		return "", ErrInvalid
	}
	return authSub, nil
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

// CapabilityFromHeader returns the JWT from "Authorization: Capability <jwt>".
// A service-token Bearer header is not a capability and never falls back.
func CapabilityFromHeader(header string) (string, error) {
	fields := strings.Fields(header)
	if len(fields) == 0 || !strings.EqualFold(fields[0], "Capability") {
		return "", ErrRequired
	}
	if len(fields) != 2 || fields[1] == "" {
		return "", ErrInvalid
	}
	return fields[1], nil
}
