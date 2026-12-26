// Package jwks fetches, validates, and caches Ed25519 JWKS documents. It keeps
// only public keys and never follows token-supplied key URLs.
package jwks

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultMaxAge       = 300 * time.Second
	defaultCooldown     = 30 * time.Second
	defaultFetchTimeout = 5 * time.Second
	defaultMaxBodyBytes = 1 << 20
	maxCacheControlAge  = 300
)

var (
	ErrUnavailable     = errors.New("jwks unavailable")
	ErrRefreshCooldown = errors.New("jwks refresh cooldown")
	kidPattern         = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
	maxAgePattern      = regexp.MustCompile(`(?:^|,)\s*max-age\s*=\s*(\d+)`)
)

type JWK struct {
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	KID string `json:"kid"`
	Alg string `json:"alg"`
	Use string `json:"use"`
}

type Set struct {
	Keys map[string]ed25519.PublicKey
}

type document struct {
	Keys []json.RawMessage `json:"keys"`
}

// Parse validates and loads a JWKS document. Only Ed25519 signing keys whose
// kid is the RFC 7638 thumbprint are accepted; private key material is rejected.
func Parse(raw []byte) (*Set, error) {
	var doc document
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("%w: parse document", ErrUnavailable)
	}
	if len(doc.Keys) == 0 {
		return nil, fmt.Errorf("%w: empty key set", ErrUnavailable)
	}
	set := &Set{Keys: map[string]ed25519.PublicKey{}}
	for _, rawKey := range doc.Keys {
		key, err := parseKey(rawKey)
		if err != nil {
			return nil, err
		}
		if _, exists := set.Keys[key.KID]; exists {
			return nil, fmt.Errorf("%w: duplicate kid", ErrUnavailable)
		}
		public, err := key.publicKey()
		if err != nil {
			return nil, err
		}
		set.Keys[key.KID] = public
	}
	return set, nil
}

func parseKey(raw []byte) (*JWK, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, fmt.Errorf("%w: parse key", ErrUnavailable)
	}
	if _, present := fields["d"]; present {
		return nil, fmt.Errorf("%w: private key material", ErrUnavailable)
	}
	var key JWK
	if err := json.Unmarshal(raw, &key); err != nil {
		return nil, fmt.Errorf("%w: parse key", ErrUnavailable)
	}
	if key.Kty != "OKP" || key.Crv != "Ed25519" || key.Alg != "EdDSA" {
		return nil, fmt.Errorf("%w: unsupported key type", ErrUnavailable)
	}
	if key.Use != "" && key.Use != "sig" {
		return nil, fmt.Errorf("%w: unsupported key use", ErrUnavailable)
	}
	if !kidPattern.MatchString(key.KID) {
		return nil, fmt.Errorf("%w: invalid kid", ErrUnavailable)
	}
	decoded, err := base64.RawURLEncoding.DecodeString(key.X)
	if err != nil || len(decoded) != ed25519.PublicKeySize ||
		base64.RawURLEncoding.EncodeToString(decoded) != key.X {
		return nil, fmt.Errorf("%w: invalid public key", ErrUnavailable)
	}
	thumbprint, err := Thumbprint(ed25519.PublicKey(decoded))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	if thumbprint != key.KID {
		return nil, fmt.Errorf("%w: kid is not the RFC 7638 thumbprint", ErrUnavailable)
	}
	return &key, nil
}

func (key *JWK) publicKey() (ed25519.PublicKey, error) {
	decoded, err := base64.RawURLEncoding.DecodeString(key.X)
	if err != nil || len(decoded) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("%w: invalid public key", ErrUnavailable)
	}
	return ed25519.PublicKey(decoded), nil
}

// Thumbprint returns the RFC 7638 JWK thumbprint for an Ed25519 public key.
func Thumbprint(public ed25519.PublicKey) (string, error) {
	if len(public) != ed25519.PublicKeySize {
		return "", errors.New("invalid Ed25519 public key")
	}
	canonical, err := json.Marshal(struct {
		Crv string `json:"crv"`
		Kty string `json:"kty"`
		X   string `json:"x"`
	}{
		Crv: "Ed25519",
		Kty: "OKP",
		X:   base64.RawURLEncoding.EncodeToString(public),
	})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canonical)
	return base64.RawURLEncoding.EncodeToString(sum[:]), nil
}

// Option configures a Cache.
type Option func(*Cache)

// WithHTTPClient replaces the default HTTP client used for JWKS fetches.
func WithHTTPClient(client *http.Client) Option {
	return func(cache *Cache) {
		if client != nil {
			cache.client = client
		}
	}
}

// WithMaxAge sets the fallback cache lifetime used when a response has no
// usable Cache-Control max-age. Values are capped at 300s; non-positive values
// are ignored.
func WithMaxAge(maxAge time.Duration) Option {
	return func(cache *Cache) {
		if maxAge > 0 {
			cache.maxAge = maxAge
		}
	}
}

// WithCooldown sets the fixed cooldown used both for forced refreshes after a
// successful fetch and for retries after a failed fetch. Non-positive values
// are ignored.
func WithCooldown(cooldown time.Duration) Option {
	return func(cache *Cache) {
		if cooldown > 0 {
			cache.cooldown = cooldown
		}
	}
}

// WithClock replaces the clock used for cache lifetime, cooldown, and fetched
// timestamp checks. It is primarily intended for deterministic tests.
func WithClock(now func() time.Time) Option {
	return func(cache *Cache) {
		if now != nil {
			cache.now = now
		}
	}
}

type Cache struct {
	url    string
	client *http.Client

	refreshMu   sync.Mutex
	mu          sync.RWMutex
	keys        *Set
	etag        string
	fetchedAt   time.Time
	expiresAt   time.Time
	lastAttempt time.Time
	lastFailure time.Time
	maxAge      time.Duration
	cooldown    time.Duration
	now         func() time.Time
}

// NewCache returns a cache for the JWKS document at url.
func NewCache(url string, opts ...Option) *Cache {
	cache := &Cache{
		url:      url,
		client:   &http.Client{Timeout: defaultFetchTimeout},
		maxAge:   defaultMaxAge,
		cooldown: defaultCooldown,
		now:      time.Now,
	}
	for _, option := range opts {
		option(cache)
	}
	return cache
}

func (cache *Cache) currentTime() time.Time {
	if cache.now == nil {
		return time.Now()
	}
	return cache.now()
}

// Ensure loads the key set when it is empty or past its cache lifetime. A
// completed upstream failure enters a fixed failure cooldown: requests during
// that window return ErrUnavailable without another HTTP fetch.
func (cache *Cache) Ensure(ctx context.Context) error {
	return cache.Refresh(ctx, false)
}

// Refresh reloads the key set. A non-forced refresh returns nil while the
// cache is still fresh. A refresh inside the failure cooldown returns
// ErrUnavailable without fetching. A forced refresh while the cache is fresh
// and inside the successful-refresh cooldown returns ErrRefreshCooldown.
func (cache *Cache) Refresh(ctx context.Context, force bool) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%w: canceled", ErrUnavailable)
	}
	cache.refreshMu.Lock()
	defer cache.refreshMu.Unlock()
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%w: canceled", ErrUnavailable)
	}

	now := cache.currentTime()
	cache.mu.RLock()
	fresh := cache.keys != nil && now.Before(cache.expiresAt)
	lastAttempt := cache.lastAttempt
	lastFailure := cache.lastFailure
	etag := cache.etag
	cache.mu.RUnlock()
	if fresh && !force {
		return nil
	}
	if !lastFailure.IsZero() && now.Sub(lastFailure) < cache.cooldown {
		cache.discardExpired(now)
		return ErrUnavailable
	}
	if force && fresh && !lastAttempt.IsZero() && now.Sub(lastAttempt) < cache.cooldown {
		return ErrRefreshCooldown
	}

	requestCtx := ctx
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		requestCtx, cancel = context.WithTimeout(ctx, defaultFetchTimeout)
		defer cancel()
	}
	request, err := http.NewRequestWithContext(requestCtx, http.MethodGet, cache.url, nil)
	if err != nil {
		cache.recordFailure(cache.currentTime())
		return fmt.Errorf("%w: create request", ErrUnavailable)
	}
	request.Header.Set("Accept", "application/json")
	if etag != "" && !force {
		request.Header.Set("If-None-Match", etag)
	}
	response, err := cache.client.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("%w: fetch", ErrUnavailable)
		}
		cache.recordFailure(cache.currentTime())
		return fmt.Errorf("%w: fetch", ErrUnavailable)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode == http.StatusNotModified {
		completed := cache.currentTime()
		cache.mu.Lock()
		cache.fetchedAt = completed
		cache.expiresAt = completed.Add(cache.cacheLifetime(response.Header.Get("Cache-Control")))
		cache.lastAttempt = completed
		cache.lastFailure = time.Time{}
		cache.mu.Unlock()
		return nil
	}
	if response.StatusCode != http.StatusOK {
		cache.recordFailure(cache.currentTime())
		return fmt.Errorf("%w: status %d", ErrUnavailable, response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, defaultMaxBodyBytes+1))
	if err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("%w: read body", ErrUnavailable)
		}
		cache.recordFailure(cache.currentTime())
		return fmt.Errorf("%w: read body", ErrUnavailable)
	}
	if len(body) > defaultMaxBodyBytes {
		cache.recordFailure(cache.currentTime())
		return fmt.Errorf("%w: body too large", ErrUnavailable)
	}
	set, err := Parse(body)
	if err != nil {
		cache.recordFailure(cache.currentTime())
		return err
	}
	lifetime := cache.cacheLifetime(response.Header.Get("Cache-Control"))
	completed := cache.currentTime()
	cache.mu.Lock()
	cache.keys = set
	cache.etag = response.Header.Get("ETag")
	cache.fetchedAt = completed
	cache.expiresAt = completed.Add(lifetime)
	cache.lastAttempt = completed
	cache.lastFailure = time.Time{}
	cache.mu.Unlock()
	return nil
}

func (cache *Cache) recordFailure(now time.Time) {
	cache.mu.Lock()
	cache.lastAttempt = now
	cache.lastFailure = now
	if cache.keys != nil && !now.Before(cache.expiresAt) {
		cache.keys = nil
		cache.etag = ""
	}
	cache.mu.Unlock()
}

func (cache *Cache) discardExpired(now time.Time) {
	cache.mu.Lock()
	if cache.keys != nil && !now.Before(cache.expiresAt) {
		cache.keys = nil
		cache.etag = ""
	}
	cache.mu.Unlock()
}

func (cache *Cache) cacheLifetime(header string) time.Duration {
	if header != "" {
		lower := strings.ToLower(header)
		if strings.Contains(lower, "no-store") {
			return 0
		}
		if match := maxAgePattern.FindStringSubmatch(lower); match != nil {
			seconds, err := strconv.Atoi(match[1])
			if err == nil {
				if seconds > maxCacheControlAge {
					seconds = maxCacheControlAge
				}
				return time.Duration(seconds) * time.Second
			}
		}
	}
	lifetime := cache.maxAge
	if lifetime > maxCacheControlAge*time.Second {
		return maxCacheControlAge * time.Second
	}
	return lifetime
}

// PublicKey returns the key for kid, if it has been loaded. It is a raw lookup
// and does not check freshness; callers must complete Ensure or a successful
// Refresh before trusting a returned key.
func (cache *Cache) PublicKey(kid string) (ed25519.PublicKey, bool) {
	cache.mu.RLock()
	defer cache.mu.RUnlock()
	if cache.keys == nil {
		return nil, false
	}
	key, ok := cache.keys.Keys[kid]
	return key, ok
}

// FetchedAt reports when the key set was last successfully fetched or
// revalidated. It is zero before the first successful fetch.
func (cache *Cache) FetchedAt() time.Time {
	cache.mu.RLock()
	defer cache.mu.RUnlock()
	return cache.fetchedAt
}

// ExpiresAt reports when the current key set stops being fresh. It is zero
// before the first successful fetch.
func (cache *Cache) ExpiresAt() time.Time {
	cache.mu.RLock()
	defer cache.mu.RUnlock()
	return cache.expiresAt
}
