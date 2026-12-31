package authcap_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	authkitjwt "github.com/rwgriffithv/web-deploy-env/services/go-authkit/jwt"

	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/authcap"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/authcaptest"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/authcontract"
)

func wantAPIError(t *testing.T, err error, status int, code string) {
	t.Helper()
	var apiErr *apierr.Error
	if !errors.As(err, &apiErr) {
		t.Fatalf("error = %v (%T), want apierr %d %s", err, err, status, code)
	}
	if apiErr.Status != status || apiErr.Message != code {
		t.Fatalf("error = %d %s, want %d %s", apiErr.Status, apiErr.Message, status, code)
	}
}

func authorizationHeader(values ...string) http.Header {
	header := make(http.Header)
	for _, value := range values {
		header.Add("Authorization", value)
	}
	return header
}

func TestVerifyGrantsAndClaims(t *testing.T) {
	harness := authcaptest.New(t)
	ctx := context.Background()

	for _, box := range []string{"inbox", "outbox", "both", "none"} {
		token := harness.Sign(authcontract.PurposeBox, map[string]any{"box": box}, func(c *authkitjwt.Claims) {
			c.Subject = "user:alice"
			c.ClientID = "app-client"
		})
		grant, err := harness.Verifier.VerifyRead(ctx, token)
		if err != nil {
			t.Fatalf("box %s: %v", box, err)
		}
		if grant.AuthSub != "alice" || grant.Principal != "user:alice" ||
			grant.SourceApp != "app-client" || grant.Box != box ||
			grant.Purpose != authcontract.PurposeBox || grant.JTI == "" ||
			grant.SessionID == "" || grant.IssuedAt == 0 || grant.ExpiresAt <= grant.IssuedAt {
			t.Fatalf("read grant = %+v", grant)
		}
		if grant.AllowsInbox() != (box == "inbox" || box == "both") {
			t.Fatalf("box %s inbox scope = %v", box, grant.AllowsInbox())
		}
		if grant.AllowsOutbox() != (box == "outbox" || box == "both") {
			t.Fatalf("box %s outbox scope = %v", box, grant.AllowsOutbox())
		}
	}

	sendToken := harness.Sign(authcontract.PurposeSend, map[string]any{"max_recipients": 25}, func(c *authkitjwt.Claims) {
		c.Subject = "user:alice"
		c.ClientID = "app-client"
	})
	sendGrant, err := harness.Verifier.VerifySend(ctx, sendToken)
	if err != nil {
		t.Fatal(err)
	}
	if sendGrant.AuthSub != "alice" || sendGrant.Principal != "user:alice" ||
		sendGrant.MaxRecipients != 25 || sendGrant.SourceApp != "app-client" ||
		sendGrant.Purpose != authcontract.PurposeSend || sendGrant.SessionID == "" {
		t.Fatalf("send grant = %+v", sendGrant)
	}

	for _, scope := range []string{"member", "all"} {
		token := harness.Sign(authcontract.PurposeBox, map[string]any{"box": "none", "group_scope": scope}, func(c *authkitjwt.Claims) {
			c.Subject = "user:alice"
			c.ClientID = "app-client"
		})
		grant, err := harness.Verifier.VerifyRead(ctx, token)
		if err != nil {
			t.Fatalf("group scope %s: %v", scope, err)
		}
		if grant.Box != "none" || grant.GroupScope != scope || grant.AllowsInbox() || grant.AllowsOutbox() {
			t.Fatalf("group read grant = %+v", grant)
		}
	}

	addressToken := harness.Sign(authcontract.PurposeNotifications, map[string]any{"action": "manage"}, func(c *authkitjwt.Claims) {
		c.Subject = "user:alice"
		c.ClientID = "app-client"
	})
	addressGrant, err := harness.Verifier.VerifyAddress(ctx, addressToken)
	if err != nil {
		t.Fatal(err)
	}
	if addressGrant.AuthSub != "alice" || addressGrant.Principal != "user:alice" ||
		addressGrant.Action != "manage" || addressGrant.SourceApp != "app-client" ||
		addressGrant.SessionID == "" {
		t.Fatalf("address grant = %+v", addressGrant)
	}

	groupToken := harness.Sign(authcontract.PurposeGroupManage, map[string]any{"scope": "owned", "max_members": 25}, func(c *authkitjwt.Claims) {
		c.Subject = "user:alice"
		c.ClientID = "app-client"
	})
	groupGrant, err := harness.Verifier.VerifyGroupManage(ctx, groupToken)
	if err != nil {
		t.Fatal(err)
	}
	if groupGrant.AuthSub != "alice" || groupGrant.Principal != "user:alice" ||
		groupGrant.Scope != "owned" || groupGrant.MaxMembers != 25 ||
		groupGrant.SourceApp != "app-client" || groupGrant.Purpose != authcontract.PurposeGroupManage ||
		groupGrant.SessionID == "" {
		t.Fatalf("group manage grant = %+v", groupGrant)
	}

	for _, action := range []string{"status", "acknowledge"} {
		moderationToken := harness.Sign(authcontract.PurposeModeration, map[string]any{"action": action}, func(c *authkitjwt.Claims) {
			c.Subject = "user:alice"
			c.ClientID = "app-client"
		})
		moderationGrant, err := harness.Verifier.VerifyModeration(ctx, moderationToken)
		if err != nil {
			t.Fatalf("moderation action %s: %v", action, err)
		}
		if moderationGrant.AuthSub != "alice" || moderationGrant.Principal != "user:alice" ||
			moderationGrant.Action != action || moderationGrant.SourceApp != "app-client" ||
			moderationGrant.Purpose != authcontract.PurposeModeration || moderationGrant.SessionID == "" ||
			moderationGrant.JTI == "" || moderationGrant.IssuedAt == 0 ||
			moderationGrant.ExpiresAt <= moderationGrant.IssuedAt {
			t.Fatalf("moderation grant = %+v", moderationGrant)
		}
	}
}

func TestCapabilityHeader(t *testing.T) {
	empty := http.Header{}
	if _, err := authcap.CapabilityFromHeader(empty); err == nil {
		t.Fatal("empty header accepted")
	} else {
		wantAPIError(t, err, 401, "capability_required")
	}
	if _, err := authcap.CapabilityFromHeader(authorizationHeader("Bearer service-token")); err == nil {
		t.Fatal("Bearer service token accepted as capability")
	} else {
		wantAPIError(t, err, 401, "capability_required")
	}
	for _, values := range [][]string{
		{"Capability"},
		{"Capability a b"},
		{"Capability "},
		{"Capability abc.def.ghi", "Capability abc.def.ghi"},
		{"Capability\tabc.def.ghi extra"},
		{"Capability abc.def.ghi\xc3\xa9"},
	} {
		if _, err := authcap.CapabilityFromHeader(authorizationHeader(values...)); err == nil {
			t.Fatalf("malformed header %q accepted", values)
		} else {
			wantAPIError(t, err, 401, "invalid_capability")
		}
	}
	for _, header := range []string{"capability abc.def.ghi", "  Capability\tabc.def.ghi \t"} {
		token, err := authcap.CapabilityFromHeader(authorizationHeader(header))
		if err != nil || token != "abc.def.ghi" {
			t.Fatalf("header %q parse = %q, %v", header, token, err)
		}
	}
}

func TestHasBearerAuthorization(t *testing.T) {
	for _, tc := range []struct {
		name   string
		values []string
		want   bool
	}{
		{name: "absent", want: false},
		{name: "empty", values: []string{""}, want: false},
		{name: "bearer", values: []string{"Bearer token"}, want: true},
		{name: "case and tab OWS", values: []string{" \tbeArEr\ttoken\t "}, want: true},
		{name: "malformed bearer", values: []string{"Bearer token extra"}, want: true},
		{name: "capability", values: []string{"Capability token"}, want: false},
		{name: "duplicate bearer", values: []string{"Bearer token", "Bearer token"}, want: false},
		{name: "duplicate mixed", values: []string{"Bearer token", "Capability token"}, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := authcap.HasBearerAuthorization(authorizationHeader(tc.values...)); got != tc.want {
				t.Fatalf("HasBearerAuthorization(%q) = %v, want %v", tc.values, got, tc.want)
			}
		})
	}
}

func TestVerifyRejectsWrongPurposeAndMalformedClaims(t *testing.T) {
	harness := authcaptest.New(t)
	ctx := context.Background()
	readToken := harness.Sign(authcontract.PurposeBox, map[string]any{"box": "inbox"}, nil)
	sendToken := harness.Sign(authcontract.PurposeSend, map[string]any{"max_recipients": 1}, nil)

	if _, err := harness.Verifier.VerifySend(ctx, readToken); err == nil {
		t.Fatal("read token accepted as send")
	} else {
		wantAPIError(t, err, 401, "invalid_capability")
	}
	if _, err := harness.Verifier.VerifyRead(ctx, sendToken); err == nil {
		t.Fatal("send token accepted as read")
	} else {
		wantAPIError(t, err, 401, "invalid_capability")
	}
	if _, err := harness.Verifier.VerifyAddress(ctx, readToken); err == nil {
		t.Fatal("read token accepted as address")
	} else {
		wantAPIError(t, err, 401, "invalid_capability")
	}
	if _, err := harness.Verifier.VerifyModeration(ctx, readToken); err == nil {
		t.Fatal("read token accepted as moderation")
	} else {
		wantAPIError(t, err, 401, "invalid_capability")
	}

	badClaimCases := []struct {
		name    string
		purpose string
		claims  map[string]any
		verify  func(context.Context, string) error
	}{
		{"read missing box", authcontract.PurposeBox, map[string]any{}, func(ctx context.Context, token string) error {
			_, err := harness.Verifier.VerifyRead(ctx, token)
			return err
		}},
		{"read bad box", authcontract.PurposeBox, map[string]any{"box": "spam"}, func(ctx context.Context, token string) error {
			_, err := harness.Verifier.VerifyRead(ctx, token)
			return err
		}},
		{"read extra claim", authcontract.PurposeBox, map[string]any{"box": "inbox", "admin": true}, func(ctx context.Context, token string) error {
			_, err := harness.Verifier.VerifyRead(ctx, token)
			return err
		}},
		{"send missing claim", authcontract.PurposeSend, map[string]any{}, func(ctx context.Context, token string) error {
			_, err := harness.Verifier.VerifySend(ctx, token)
			return err
		}},
		{"send zero recipients", authcontract.PurposeSend, map[string]any{"max_recipients": float64(0)}, func(ctx context.Context, token string) error {
			_, err := harness.Verifier.VerifySend(ctx, token)
			return err
		}},
		{"send too many recipients", authcontract.PurposeSend, map[string]any{"max_recipients": float64(1000001)}, func(ctx context.Context, token string) error {
			_, err := harness.Verifier.VerifySend(ctx, token)
			return err
		}},
		{"send fractional recipients", authcontract.PurposeSend, map[string]any{"max_recipients": 1.5}, func(ctx context.Context, token string) error {
			_, err := harness.Verifier.VerifySend(ctx, token)
			return err
		}},
		{"address missing action", authcontract.PurposeNotifications, map[string]any{}, func(ctx context.Context, token string) error {
			_, err := harness.Verifier.VerifyAddress(ctx, token)
			return err
		}},
		{"address wrong action", authcontract.PurposeNotifications, map[string]any{"action": "read"}, func(ctx context.Context, token string) error {
			_, err := harness.Verifier.VerifyAddress(ctx, token)
			return err
		}},
		{"moderation missing action", authcontract.PurposeModeration, map[string]any{}, func(ctx context.Context, token string) error {
			_, err := harness.Verifier.VerifyModeration(ctx, token)
			return err
		}},
		{"moderation wrong action", authcontract.PurposeModeration, map[string]any{"action": "manage"}, func(ctx context.Context, token string) error {
			_, err := harness.Verifier.VerifyModeration(ctx, token)
			return err
		}},
		{"moderation extra claim", authcontract.PurposeModeration, map[string]any{"action": "status", "admin": true}, func(ctx context.Context, token string) error {
			_, err := harness.Verifier.VerifyModeration(ctx, token)
			return err
		}},
		{"read bad group scope", authcontract.PurposeBox, map[string]any{"box": "none", "group_scope": "global"}, func(ctx context.Context, token string) error {
			_, err := harness.Verifier.VerifyRead(ctx, token)
			return err
		}},
		{"group missing scope", authcontract.PurposeGroupManage, map[string]any{"max_members": float64(10)}, func(ctx context.Context, token string) error {
			_, err := harness.Verifier.VerifyGroupManage(ctx, token)
			return err
		}},
		{"group bad scope", authcontract.PurposeGroupManage, map[string]any{"scope": "all", "max_members": float64(10)}, func(ctx context.Context, token string) error {
			_, err := harness.Verifier.VerifyGroupManage(ctx, token)
			return err
		}},
		{"group zero members", authcontract.PurposeGroupManage, map[string]any{"scope": "owned", "max_members": float64(0)}, func(ctx context.Context, token string) error {
			_, err := harness.Verifier.VerifyGroupManage(ctx, token)
			return err
		}},
		{"group too many members", authcontract.PurposeGroupManage, map[string]any{"scope": "owned", "max_members": float64(1000001)}, func(ctx context.Context, token string) error {
			_, err := harness.Verifier.VerifyGroupManage(ctx, token)
			return err
		}},
		{"group fractional members", authcontract.PurposeGroupManage, map[string]any{"scope": "owned", "max_members": 1.5}, func(ctx context.Context, token string) error {
			_, err := harness.Verifier.VerifyGroupManage(ctx, token)
			return err
		}},
		{"client subject", authcontract.PurposeBox, map[string]any{"box": "inbox"}, func(ctx context.Context, token string) error {
			_, err := harness.Verifier.VerifyRead(ctx, token)
			return err
		}},
		{"paired client principal", authcontract.PurposeBox, map[string]any{"box": "inbox"}, func(ctx context.Context, token string) error {
			_, err := harness.Verifier.VerifyRead(ctx, token)
			return err
		}},
	}
	for _, tc := range badClaimCases {
		t.Run(tc.name, func(t *testing.T) {
			token := harness.Sign(tc.purpose, tc.claims, func(c *authkitjwt.Claims) {
				switch tc.name {
				case "client subject":
					c.Subject = "client:other"
					c.SessionID = ""
				case "paired client principal":
					c.Subject = "client:other"
					c.SessionID = ""
				}
			})
			wantAPIError(t, tc.verify(ctx, token), 401, "invalid_capability")
		})
	}

	// Identity pair and bounds are validated by the shared verifier, then the
	// message service rejects valid client principals.
	identities := []struct {
		name      string
		configure func(*authkitjwt.Claims)
	}{
		{"empty auth sub", func(c *authkitjwt.Claims) { c.Subject = "user:" }},
		{"whitespace auth sub", func(c *authkitjwt.Claims) { c.Subject = "user:bad sub" }},
		{"long auth sub", func(c *authkitjwt.Claims) { c.Subject = "user:" + strings.Repeat("a", 129) }},
		{"user missing sid", func(c *authkitjwt.Claims) { c.SessionID = "" }},
		{"client with sid", func(c *authkitjwt.Claims) { c.Subject = "client:other" }},
		{"empty client id", func(c *authkitjwt.Claims) { c.ClientID = "" }},
		{"long client id", func(c *authkitjwt.Claims) { c.ClientID = strings.Repeat("c", 129) }},
		{"long session id", func(c *authkitjwt.Claims) { c.SessionID = strings.Repeat("s", 129) }},
	}
	for _, tc := range identities {
		t.Run(tc.name, func(t *testing.T) {
			token := harness.Sign(authcontract.PurposeBox, map[string]any{"box": "inbox"}, tc.configure)
			_, err := harness.Verifier.VerifyRead(ctx, token)
			wantAPIError(t, err, 401, "invalid_capability")
		})
	}

	// Wrong audience, purpose, use, header type, issuer, or expiry are invalid.
	tokenCases := []struct {
		name      string
		purpose   string
		claims    map[string]any
		configure func(*authkitjwt.Claims)
	}{
		{"wrong audience", authcontract.PurposeBox, map[string]any{"box": "inbox"}, func(c *authkitjwt.Claims) { c.Audience = "media" }},
		{"wrong token use", authcontract.PurposeBox, map[string]any{"box": "inbox"}, func(c *authkitjwt.Claims) { c.TokenUse = "session" }},
		{"wrong issuer", authcontract.PurposeBox, map[string]any{"box": "inbox"}, func(c *authkitjwt.Claims) { c.Issuer = "http://evil.example" }},
		{"expired", authcontract.PurposeBox, map[string]any{"box": "inbox"}, func(c *authkitjwt.Claims) {
			now := time.Now().Unix()
			c.IssuedAt = now - 7200
			c.NotBefore = now - 7200
			c.ExpiresAt = now - 120
		}},
		{"not yet valid", authcontract.PurposeBox, map[string]any{"box": "inbox"}, func(c *authkitjwt.Claims) {
			now := time.Now().Unix()
			c.IssuedAt = now + 3600
			c.NotBefore = now + 3600
			c.ExpiresAt = now + 7200
		}},
	}
	for _, tc := range tokenCases {
		t.Run(tc.name, func(t *testing.T) {
			token := harness.Sign(tc.purpose, tc.claims, tc.configure)
			_, err := harness.Verifier.VerifyRead(ctx, token)
			wantAPIError(t, err, 401, "invalid_capability")
		})
	}

	// Clock-skew leeway still accepts a just-expired token.
	skewed := harness.Sign(authcontract.PurposeBox, map[string]any{"box": "inbox"}, func(c *authkitjwt.Claims) {
		now := time.Now().Unix()
		c.IssuedAt = now - 120
		c.NotBefore = now - 120
		c.ExpiresAt = now - 30
	})
	if _, err := harness.Verifier.VerifyRead(ctx, skewed); err != nil {
		t.Fatalf("within clock skew rejected: %v", err)
	}

	// Non-capability JOSE type is rejected.
	jwtTyped := harness.SignWithHeader(authkitjwt.Header{Typ: "JWT"}, authkitjwt.Claims{
		Subject: "user:alice", SessionID: "sid-1", Audience: authcontract.Audience, ClientID: "app", Purpose: authcontract.PurposeBox,
		TokenUse: "capability", Claims: map[string]any{"box": "inbox"},
	})
	_, err := harness.Verifier.VerifyRead(ctx, jwtTyped)
	wantAPIError(t, err, 401, "invalid_capability")

	// Untrusted key, unknown kid, and junk strings are invalid.
	for name, token := range map[string]string{
		"untrusted key": harness.SignWithKey(authcontract.PurposeBox, map[string]any{"box": "inbox"}),
		"unknown kid":   harness.SignUnknownKID(authcontract.PurposeBox, map[string]any{"box": "inbox"}),
		"junk":          "not-a-jwt",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := harness.Verifier.VerifyRead(ctx, token)
			wantAPIError(t, err, 401, "invalid_capability")
		})
	}
}

func TestVerifyAuthUnavailableFailsClosed(t *testing.T) {
	harness := authcaptest.New(t)
	token := harness.Sign(authcontract.PurposeBox, map[string]any{"box": "inbox"}, nil)
	verifier, err := authcap.New(authcap.Options{
		AuthServiceURL: "http://127.0.0.1:1",
		JWKSURL:        "http://127.0.0.1:1/auth/api/v1/jwks.json",
		ClockSkew:      60 * time.Second,
		HTTPClient:     &http.Client{Timeout: 200 * time.Millisecond},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = verifier.VerifyRead(context.Background(), token)
	wantAPIError(t, err, 503, "auth_unavailable")
}

func TestNewValidatesOptions(t *testing.T) {
	if _, err := authcap.New(authcap.Options{}); err == nil {
		t.Fatal("missing URLs accepted")
	}
	if _, err := authcap.New(authcap.Options{
		AuthServiceURL: "http://auth", JWKSURL: "http://auth/jwks", ClockSkew: -time.Second,
	}); err == nil {
		t.Fatal("negative skew accepted")
	}
}
