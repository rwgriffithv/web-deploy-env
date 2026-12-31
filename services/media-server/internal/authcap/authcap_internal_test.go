package authcap

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	authkitcontract "github.com/rwgriffithv/web-deploy-env/services/go-authkit/contract"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/authcontract"
)

func introspectionContract() authkitcontract.Contract {
	contractValue := authcontract.Contract()
	for i := range contractValue.Purposes {
		if contractValue.Purposes[i].Name == authcontract.PurposeReadAsset {
			contractValue.Purposes[i].RequireIntrospection = true
		}
	}
	return contractValue
}

func peekToken(t *testing.T, purpose string) string {
	t.Helper()
	payload, err := json.Marshal(map[string]any{"purpose": purpose})
	if err != nil {
		t.Fatal(err)
	}
	return "e30." + base64.RawURLEncoding.EncodeToString(payload) + ".c2ln"
}

func TestNewDelegatesValidation(t *testing.T) {
	if _, err := New(Options{}); err == nil {
		t.Fatal("missing required options were accepted")
	}
}

func TestNewDelegatesMissingIntrospectionSecret(t *testing.T) {
	contractValue := introspectionContract()
	options := Options{
		AuthServiceURL: "http://auth.test",
		JWKSURL:        "http://auth.test/jwks.json",
	}
	if _, err := newVerifier(options, contractValue, authcontract.Audience); err == nil ||
		!strings.Contains(err.Error(), "introspection secret") {
		t.Fatalf("missing secret error = %v", err)
	}
	options.IntrospectionSecret = "configured-secret"
	if _, err := newVerifier(options, contractValue, authcontract.Audience); err != nil {
		t.Fatalf("configured secret rejected: %v", err)
	}
}

func TestVerifyReadIntrospectionMapping(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	assetID := strings.Repeat("b", 64)
	contractValue := introspectionContract()

	var mu sync.Mutex
	mode := "active"
	var authorization string
	var requestBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		current := mode
		authorization = r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&requestBody)
		mu.Unlock()
		active := map[string]any{
			"active":    true,
			"sub":       "user:alice",
			"clientId":  "client-1",
			"sessionId": "session-1",
			"purpose":   authcontract.PurposeReadAsset,
			"audience":  authcontract.Audience,
			"jti":       "jti-1",
			"issuedAt":  now.Unix() - 10,
			"expiresAt": now.Unix() + 600,
			"claims":    map[string]any{"asset_id": assetID},
		}
		switch current {
		case "active":
			_ = json.NewEncoder(w).Encode(active)
		case "inactive":
			_ = json.NewEncoder(w).Encode(map[string]any{"active": false})
		case "bad-pair":
			active["sessionId"] = ""
			_ = json.NewEncoder(w).Encode(active)
		case "bad-schema":
			active["claims"] = map[string]any{}
			_ = json.NewEncoder(w).Encode(active)
		case "wrong-audience":
			active["audience"] = "other"
			_ = json.NewEncoder(w).Encode(active)
		case "unauthorized":
			http.Error(w, "denied-body", http.StatusUnauthorized)
		case "rate-limited":
			http.Error(w, "slow-down-body", http.StatusTooManyRequests)
		case "server-error":
			http.Error(w, "failure-body", http.StatusInternalServerError)
		case "malformed":
			_, _ = w.Write([]byte(`{"active":`))
		}
	}))
	defer server.Close()

	verifier, err := newVerifier(Options{
		AuthServiceURL:      server.URL,
		JWKSURL:             server.URL + "/jwks.json",
		IntrospectionSecret: "service-secret",
		HTTPClient:          server.Client(),
		Now:                 func() time.Time { return now },
	}, contractValue, authcontract.Audience)
	if err != nil {
		t.Fatal(err)
	}
	token := peekToken(t, authcontract.PurposeReadAsset)
	setMode := func(value string) {
		mu.Lock()
		mode = value
		mu.Unlock()
	}
	ctx := context.Background()

	grant, err := verifier.VerifyRead(ctx, token)
	if err != nil {
		t.Fatalf("active introspection: %v", err)
	}
	if grant.AssetID != assetID || grant.Subject != "user:alice" ||
		grant.SessionID != "session-1" || grant.ClientID != "client-1" {
		t.Fatalf("grant = %+v", grant)
	}
	mu.Lock()
	if authorization != "Bearer service-secret" {
		t.Errorf("authorization = %q", authorization)
	}
	if requestBody["token"] != token || requestBody["audience"] != authcontract.Audience ||
		requestBody["purpose"] != authcontract.PurposeReadAsset {
		t.Errorf("request body = %v", requestBody)
	}
	mu.Unlock()

	for _, tc := range []struct {
		mode    string
		wantErr error
	}{
		{mode: "inactive", wantErr: ErrInvalid},
		{mode: "bad-pair", wantErr: ErrInvalid},
		{mode: "bad-schema", wantErr: ErrInvalid},
		{mode: "wrong-audience", wantErr: ErrInvalid},
		{mode: "unauthorized", wantErr: ErrUnavailable},
		{mode: "rate-limited", wantErr: ErrUnavailable},
		{mode: "server-error", wantErr: ErrUnavailable},
		{mode: "malformed", wantErr: ErrUnavailable},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			setMode(tc.mode)
			if _, err := verifier.VerifyRead(ctx, token); err != tc.wantErr {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
		})
	}
}
