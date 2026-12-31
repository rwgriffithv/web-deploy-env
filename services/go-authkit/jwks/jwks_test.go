package jwks_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/go-authkit/jwks"
)

func keyMaterial(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey, string) {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	kid, err := jwks.Thumbprint(public)
	if err != nil {
		t.Fatal(err)
	}
	return public, private, kid
}

func keyJSON(t *testing.T, public ed25519.PublicKey, kid string) map[string]any {
	t.Helper()
	return map[string]any{
		"kty": "OKP", "crv": "Ed25519",
		"x":   base64.RawURLEncoding.EncodeToString(public),
		"kid": kid, "alg": "EdDSA", "use": "sig",
	}
}

func document(t *testing.T, keys ...map[string]any) []byte {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"keys": keys})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestParseValidDocument(t *testing.T) {
	public, _, kid := keyMaterial(t)
	set, err := jwks.Parse(document(t, keyJSON(t, public, kid)))
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := set.Keys[kid]; !ok || !got.Equal(public) {
		t.Fatalf("parsed key = %v %v", got, ok)
	}
}

func TestParseRejectsInvalidDocuments(t *testing.T) {
	public, _, kid := keyMaterial(t)
	missingUse := keyJSON(t, public, kid)
	delete(missingUse, "use")
	valid := keyJSON(t, public, kid)

	cases := map[string][]byte{
		"not json":        []byte(`{`),
		"empty":           []byte(`{"keys":[]}`),
		"wrong kty":       document(t, mutate(valid, "kty", "RSA")),
		"wrong crv":       document(t, mutate(valid, "crv", "P-256")),
		"wrong alg":       document(t, mutate(valid, "alg", "ES256")),
		"wrong use":       document(t, mutate(valid, "use", "enc")),
		"private d":       document(t, mutate(valid, "d", "secret")),
		"short x":         document(t, mutate(valid, "x", base64.RawURLEncoding.EncodeToString(make([]byte, 16)))),
		"padded x":        document(t, mutate(valid, "x", base64.URLEncoding.EncodeToString(public))),
		"bad kid":         document(t, mutate(valid, "kid", "bad kid")),
		"thumbprint kid":  document(t, mutate(valid, "kid", "not-the-thumbprint")),
		"duplicate kid":   document(t, valid, valid),
		"no use accepted": document(t, missingUse),
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := jwks.Parse(raw)
			switch name {
			case "no use accepted":
				if err != nil {
					t.Fatalf("absent use should be accepted: %v", err)
				}
			default:
				if !errors.Is(err, jwks.ErrUnavailable) {
					t.Fatalf("err = %v, want ErrUnavailable", err)
				}
			}
		})
	}
}

func mutate(source map[string]any, key string, value any) map[string]any {
	copied := map[string]any{}
	for name, current := range source {
		copied[name] = current
	}
	copied[key] = value
	return copied
}

func TestCacheFetchAndRefresh(t *testing.T) {
	public, _, kid := keyMaterial(t)
	body := document(t, keyJSON(t, public, kid))
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("If-None-Match") == `"v1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"v1"`)
		w.Header().Set("Cache-Control", "max-age=3600")
		_, _ = w.Write(body)
	}))
	defer server.Close()

	cache := jwks.NewCache(server.URL, jwks.WithHTTPClient(server.Client()), jwks.WithCooldown(100*time.Millisecond))
	if err := cache.Ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, ok := cache.PublicKey(kid); !ok {
		t.Fatal("key missing after fetch")
	}
	// max-age is capped at 300s.
	if lifetime := time.Until(cache.ExpiresAt()); lifetime > 301*time.Second {
		t.Fatalf("cache lifetime = %v, want <= 300s", lifetime)
	}
	if err := cache.Ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 1 {
		t.Fatalf("fresh Ensure refetched: %d", requests.Load())
	}
	time.Sleep(150 * time.Millisecond)
	if err := cache.Refresh(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 2 {
		t.Fatalf("force refresh requests = %d", requests.Load())
	}
	if err := cache.Refresh(context.Background(), true); !errors.Is(err, jwks.ErrRefreshCooldown) {
		t.Fatalf("cooldown err = %v", err)
	}
}

func TestCacheHonorsNoStoreAndZeroMaxAge(t *testing.T) {
	public, _, kid := keyMaterial(t)
	body := document(t, keyJSON(t, public, kid))
	for _, header := range []string{"no-store", "max-age=0"} {
		t.Run(header, func(t *testing.T) {
			var requests atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.Header().Set("Cache-Control", header)
				_, _ = w.Write(body)
			}))
			defer server.Close()

			cache := jwks.NewCache(server.URL, jwks.WithHTTPClient(server.Client()))
			if err := cache.Ensure(context.Background()); err != nil {
				t.Fatal(err)
			}
			if _, ok := cache.PublicKey(kid); !ok {
				t.Fatal("key missing after fetch")
			}
			if err := cache.Ensure(context.Background()); err != nil {
				t.Fatal(err)
			}
			if requests.Load() != 2 {
				t.Fatalf("cache-control %q requests = %d, want 2 (not cached)", header, requests.Load())
			}
		})
	}
}

func TestCacheUnavailable(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusInternalServerError)
	}))
	defer server.Close()
	cache := jwks.NewCache(server.URL, jwks.WithHTTPClient(server.Client()))
	if err := cache.Ensure(context.Background()); !errors.Is(err, jwks.ErrUnavailable) {
		t.Fatalf("err = %v", err)
	}
	if _, ok := cache.PublicKey("missing"); ok {
		t.Fatal("empty cache returned a key")
	}
}

func TestThumbprint(t *testing.T) {
	public, _, _ := keyMaterial(t)
	first, err := jwks.Thumbprint(public)
	if err != nil {
		t.Fatal(err)
	}
	second, err := jwks.Thumbprint(public)
	if err != nil || first != second || len(first) == 0 {
		t.Fatalf("thumbprints = %q %q (%v)", first, second, err)
	}
	if _, err := jwks.Thumbprint(make([]byte, 3)); err == nil {
		t.Fatal("expected invalid key length to fail")
	}
}

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(duration time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(duration)
	c.mu.Unlock()
}

func TestCacheFailureCooldownAndRecovery(t *testing.T) {
	public, _, kid := keyMaterial(t)
	body := document(t, keyJSON(t, public, kid))
	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	var requests atomic.Int64
	var fail atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if fail.Load() {
			http.Error(w, "down", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Cache-Control", "max-age=1")
		_, _ = w.Write(body)
	}))
	defer server.Close()

	cache := jwks.NewCache(server.URL,
		jwks.WithHTTPClient(server.Client()),
		jwks.WithClock(clock.Now),
		jwks.WithCooldown(30*time.Second),
	)
	if err := cache.Ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 1 {
		t.Fatalf("initial requests = %d", requests.Load())
	}
	clock.Advance(2 * time.Second)
	fail.Store(true)
	if err := cache.Ensure(context.Background()); !errors.Is(err, jwks.ErrUnavailable) {
		t.Fatalf("stale failure err = %v", err)
	}
	if requests.Load() != 2 {
		t.Fatalf("requests after failure = %d", requests.Load())
	}
	if _, ok := cache.PublicKey(kid); ok {
		t.Fatal("expired keys retained after failure")
	}
	for i := 0; i < 3; i++ {
		if err := cache.Ensure(context.Background()); !errors.Is(err, jwks.ErrUnavailable) {
			t.Fatalf("cooldown Ensure err = %v", err)
		}
		if err := cache.Refresh(context.Background(), true); !errors.Is(err, jwks.ErrUnavailable) {
			t.Fatalf("cooldown forced Refresh err = %v", err)
		}
	}
	if requests.Load() != 2 {
		t.Fatalf("failure cooldown fetched: %d", requests.Load())
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := cache.Ensure(context.Background()); !errors.Is(err, jwks.ErrUnavailable) {
				t.Errorf("concurrent cooldown err = %v", err)
			}
		}()
	}
	wg.Wait()
	if requests.Load() != 2 {
		t.Fatalf("concurrent cooldown fetched: %d", requests.Load())
	}
	clock.Advance(29 * time.Second)
	if err := cache.Ensure(context.Background()); !errors.Is(err, jwks.ErrUnavailable) {
		t.Fatalf("within cooldown err = %v", err)
	}
	if requests.Load() != 2 {
		t.Fatalf("within cooldown fetched: %d", requests.Load())
	}
	clock.Advance(2 * time.Second)
	fail.Store(false)
	if err := cache.Ensure(context.Background()); err != nil {
		t.Fatalf("recovery Ensure: %v", err)
	}
	if requests.Load() != 3 {
		t.Fatalf("recovery requests = %d", requests.Load())
	}
	if _, ok := cache.PublicKey(kid); !ok {
		t.Fatal("key missing after recovery")
	}
	if err := cache.Refresh(context.Background(), true); !errors.Is(err, jwks.ErrRefreshCooldown) {
		t.Fatalf("fresh success cooldown err = %v, want ErrRefreshCooldown", err)
	}
	if requests.Load() != 3 {
		t.Fatalf("success cooldown fetched: %d", requests.Load())
	}
}

func TestCacheNotModifiedClearsFailureCooldown(t *testing.T) {
	public, _, kid := keyMaterial(t)
	body := document(t, keyJSON(t, public, kid))
	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	var requests atomic.Int64
	var fail atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if fail.Load() {
			http.Error(w, "down", http.StatusInternalServerError)
			return
		}
		if r.Header.Get("If-None-Match") == `"v1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"v1"`)
		w.Header().Set("Cache-Control", "max-age=1")
		_, _ = w.Write(body)
	}))
	defer server.Close()

	cache := jwks.NewCache(server.URL,
		jwks.WithHTTPClient(server.Client()),
		jwks.WithClock(clock.Now),
		jwks.WithCooldown(30*time.Second),
	)
	if err := cache.Ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	clock.Advance(2 * time.Second)
	fail.Store(true)
	if err := cache.Ensure(context.Background()); !errors.Is(err, jwks.ErrUnavailable) {
		t.Fatalf("failure err = %v", err)
	}
	clock.Advance(31 * time.Second)
	fail.Store(false)
	if err := cache.Ensure(context.Background()); err != nil {
		t.Fatalf("304 recovery err = %v", err)
	}
	if _, ok := cache.PublicKey(kid); !ok {
		t.Fatal("key missing after 304")
	}
	if requests.Load() != 3 {
		t.Fatalf("requests = %d, want 3", requests.Load())
	}
	if err := cache.Refresh(context.Background(), true); !errors.Is(err, jwks.ErrRefreshCooldown) {
		t.Fatalf("304 did not clear failure cooldown: %v", err)
	}
}

func TestCacheCallerCancellationDoesNotPoisonCooldown(t *testing.T) {
	public, _, kid := keyMaterial(t)
	body := document(t, keyJSON(t, public, kid))
	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	var requests atomic.Int64
	var block atomic.Bool
	started := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if block.Load() {
			select {
			case started <- struct{}{}:
			default:
			}
			<-r.Context().Done()
			return
		}
		w.Header().Set("Cache-Control", "max-age=60")
		_, _ = w.Write(body)
	}))
	defer server.Close()
	block.Store(true)

	cache := jwks.NewCache(server.URL,
		jwks.WithHTTPClient(server.Client()),
		jwks.WithClock(clock.Now),
		jwks.WithCooldown(30*time.Second),
	)
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() { result <- cache.Ensure(ctx) }()
	<-started
	cancel()
	if err := <-result; !errors.Is(err, jwks.ErrUnavailable) {
		t.Fatalf("canceled err = %v", err)
	}
	if requests.Load() != 1 {
		t.Fatalf("requests after cancel = %d", requests.Load())
	}
	block.Store(false)
	if err := cache.Ensure(context.Background()); err != nil {
		t.Fatalf("retry after cancellation: %v", err)
	}
	if requests.Load() != 2 {
		t.Fatalf("retry requests = %d", requests.Load())
	}
	if _, ok := cache.PublicKey(kid); !ok {
		t.Fatal("key missing after retry")
	}
}

func TestCacheCanceledWaiterDoesNotFetchOrPoison(t *testing.T) {
	public, _, kid := keyMaterial(t)
	body := document(t, keyJSON(t, public, kid))
	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	var requests atomic.Int64
	started := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			close(started)
			<-release
		}
		w.Header().Set("Cache-Control", "max-age=60")
		_, _ = w.Write(body)
	}))
	defer server.Close()

	cache := jwks.NewCache(server.URL,
		jwks.WithHTTPClient(server.Client()),
		jwks.WithClock(clock.Now),
		jwks.WithCooldown(30*time.Second),
	)
	first := make(chan error, 1)
	go func() { first <- cache.Ensure(context.Background()) }()
	<-started
	waitCtx, cancel := context.WithCancel(context.Background())
	waiter := make(chan error, 1)
	go func() { waiter <- cache.Ensure(waitCtx) }()
	// Let the waiter block on the refresh mutex, then cancel it.
	time.Sleep(10 * time.Millisecond)
	cancel()
	close(release)
	if err := <-first; err != nil {
		t.Fatalf("first Ensure: %v", err)
	}
	if err := <-waiter; !errors.Is(err, jwks.ErrUnavailable) {
		t.Fatalf("canceled waiter err = %v, want ErrUnavailable", err)
	}
	if requests.Load() != 1 {
		t.Fatalf("requests = %d, want 1", requests.Load())
	}
	if _, ok := cache.PublicKey(kid); !ok {
		t.Fatal("key missing after first fetch")
	}
	if err := cache.Ensure(context.Background()); err != nil {
		t.Fatalf("later Ensure: %v", err)
	}
	if requests.Load() != 1 {
		t.Fatalf("later Ensure refetched: %d", requests.Load())
	}
}

func TestCacheConcurrentStaleFailureSingleFetch(t *testing.T) {
	public, _, kid := keyMaterial(t)
	body := document(t, keyJSON(t, public, kid))
	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	var requests atomic.Int64
	var fail atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if fail.Load() {
			time.Sleep(10 * time.Millisecond)
			http.Error(w, "down", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Cache-Control", "max-age=1")
		_, _ = w.Write(body)
	}))
	defer server.Close()
	cache := jwks.NewCache(server.URL,
		jwks.WithHTTPClient(server.Client()),
		jwks.WithClock(clock.Now),
		jwks.WithCooldown(30*time.Second),
	)
	if err := cache.Ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	clock.Advance(2 * time.Second)
	fail.Store(true)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := cache.Ensure(context.Background()); !errors.Is(err, jwks.ErrUnavailable) {
				t.Errorf("err = %v", err)
			}
		}()
	}
	wg.Wait()
	if requests.Load() != 2 {
		t.Fatalf("concurrent stale failure fetches = %d, want 2", requests.Load())
	}
}
