// Package authcap is speech's capability verifier. It adapts the shared
// authkit JWT/JWKS/capability primitives to the speech service: issuer
// discovery, local verification, and typed recognition/synthesis grants. It
// never signs tokens and never stores private keys.
package authcap

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	authkitcap "github.com/rwgriffithv/web-deploy-env/go-authkit/capability"
	authkitclient "github.com/rwgriffithv/web-deploy-env/go-authkit/client"
	authkitjwks "github.com/rwgriffithv/web-deploy-env/go-authkit/jwks"
	authkitjwt "github.com/rwgriffithv/web-deploy-env/go-authkit/jwt"

	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/authcontract"
)

const (
	maxTokenBytes     = 8192
	issuerRetryDelay  = 5 * time.Second
	maxIdentityLength = 128
)

var (
	// ErrRequired means the request carried no capability.
	ErrRequired = errors.New("capability required")
	// ErrInvalid covers every malformed, expired, or otherwise rejected token.
	ErrInvalid = errors.New("invalid capability")
	// ErrUnavailable means auth could not be reached and no usable cache
	// exists.
	ErrUnavailable = errors.New("auth unavailable")
)

// Options configures the verifier. URLs are validated by config.Load; New
// validates the required values again so direct construction stays safe.
type Options struct {
	AuthServiceURL string
	JWKSURL        string
	Audience       string
	ClockSkew      time.Duration
	HTTPClient     *http.Client
}

// Verifier verifies capability JWTs for the speech service.
type Verifier struct {
	client   *authkitclient.Client
	keys     *authkitjwks.Cache
	audience string
	skew     int64
	schemas  map[string]*authkitcap.Schema

	issuerMu      sync.Mutex
	issuerValue   string
	issuerRetryAt time.Time
}

// StreamGrant is a verified recognition capability (speech_stt,
// speech_interrupt, or speech_phrases).
type StreamGrant struct {
	Purpose           string
	MaxSessionSeconds int
	PhraseProfile     string
	JTI               string
	Subject           string
	ClientID          string
	SessionID         string
	IssuedAt          int64
	ExpiresAt         int64
}

// SessionMinted reports whether the grant came from a signed-in session. Auth
// mints session capabilities with a non-empty sid and a user: subject; service
// capabilities have an empty sid and a client: subject.
func (g *StreamGrant) SessionMinted() bool { return g.SessionID != "" }

// SynthesisGrant is a verified speech_tts capability.
type SynthesisGrant struct {
	MaxChars    int
	MaxRequests int
	JTI         string
	Subject     string
	ClientID    string
	SessionID   string
	IssuedAt    int64
	ExpiresAt   int64
}

// SessionMinted reports whether the grant came from a signed-in session.
func (g *SynthesisGrant) SessionMinted() bool { return g.SessionID != "" }

// New builds a verifier. It performs no network I/O; issuer discovery and key
// loading happen lazily on the first capability request.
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
	httpClient := options.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 5 * time.Second}
	}
	contract := authcontract.ReleaseContract()
	if err := contract.Validate(); err != nil {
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
		client:   authClient,
		keys:     authkitjwks.NewCache(options.JWKSURL, authkitjwks.WithHTTPClient(httpClient)),
		audience: options.Audience,
		skew:     int64(options.ClockSkew / time.Second),
		schemas:  schemas,
	}, nil
}

// VerifyStream verifies a recognition capability. The unverified purpose field
// only selects the expected purpose; the signature and every claim are still
// verified against it.
func (v *Verifier) VerifyStream(ctx context.Context, token string) (*StreamGrant, error) {
	purpose, err := peekPurpose(token)
	if err != nil || !authcontract.IsStreamPurpose(purpose) {
		return nil, ErrInvalid
	}
	claims, err := v.verify(ctx, purpose, token)
	if err != nil {
		return nil, err
	}
	return streamGrant(claims, purpose)
}

// VerifySynthesis verifies a speech_tts capability.
func (v *Verifier) VerifySynthesis(ctx context.Context, token string) (*SynthesisGrant, error) {
	purpose, err := peekPurpose(token)
	if err != nil || !authcontract.IsSynthesisPurpose(purpose) {
		return nil, ErrInvalid
	}
	claims, err := v.verify(ctx, purpose, token)
	if err != nil {
		return nil, err
	}
	return synthesisGrant(claims)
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
	claims, err := v.verifyLocal(ctx, issuer, purpose, token)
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
		Audience: v.audience,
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

// validateIdentity enforces the shared identity rules and the mint-principal
// invariant: a session-minted capability has a non-empty sid and a user:
// subject, while a service-minted capability has an empty sid and a client:
// subject. v1 endpoints reject service-minted capabilities by requiring a
// non-empty sid.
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
	session := claims.SessionID != ""
	user := strings.HasPrefix(claims.Subject, "user:")
	if session != user {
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

func intClaim(claims map[string]any, name string) (int, bool) {
	number, ok := claims[name].(float64)
	if !ok || number < 0 || number > float64(1<<31-1) {
		return 0, false
	}
	return int(number), true
}

func streamGrant(claims *authkitjwt.Claims, purpose string) (*StreamGrant, error) {
	maxSession, ok := intClaim(claims.Claims, "max_session_seconds")
	if !ok {
		return nil, ErrInvalid
	}
	grant := &StreamGrant{
		Purpose:           purpose,
		MaxSessionSeconds: maxSession,
		JTI:               claims.JTI,
		Subject:           claims.Subject,
		ClientID:          claims.ClientID,
		SessionID:         claims.SessionID,
		IssuedAt:          claims.IssuedAt,
		ExpiresAt:         claims.ExpiresAt,
	}
	if purpose == authcontract.PurposeInterrupt || purpose == authcontract.PurposePhrases {
		profile, ok := claims.Claims["phrase_profile"].(string)
		if !ok || profile == "" {
			return nil, ErrInvalid
		}
		grant.PhraseProfile = profile
	}
	return grant, nil
}

func synthesisGrant(claims *authkitjwt.Claims) (*SynthesisGrant, error) {
	maxChars, ok := intClaim(claims.Claims, "max_chars")
	if !ok {
		return nil, ErrInvalid
	}
	maxRequests, ok := intClaim(claims.Claims, "max_requests")
	if !ok {
		return nil, ErrInvalid
	}
	return &SynthesisGrant{
		MaxChars:    maxChars,
		MaxRequests: maxRequests,
		JTI:         claims.JTI,
		Subject:     claims.Subject,
		ClientID:    claims.ClientID,
		SessionID:   claims.SessionID,
		IssuedAt:    claims.IssuedAt,
		ExpiresAt:   claims.ExpiresAt,
	}, nil
}
