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
	"sync/atomic"
	"testing"
	"time"

	"github.com/rwgriffithv/web-deploy-env/go-authkit/jwks"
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

	cache := jwks.NewCache(server.URL, jwks.WithHTTPClient(server.Client()), jwks.WithCooldown(5*time.Millisecond))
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
	time.Sleep(10 * time.Millisecond)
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
