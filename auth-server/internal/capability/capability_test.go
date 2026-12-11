package capability

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/keys"
	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/store"
)

const testSchema = `{
  "required": ["bucket", "object_key"],
  "properties": {
    "bucket": {"type": "string", "minLength": 1, "maxLength": 64},
    "object_key": {"type": "string", "maxLength": 512},
    "max_bytes": {"type": "integer", "minimum": 1},
    "kind": {"type": "string", "enum": ["raw", "cooked"]}
  }
}`

func testManager(t *testing.T) *keys.Manager {
	t.Helper()
	manager, err := keys.Open(filepath.Join(t.TempDir(), "keys"))
	if err != nil {
		t.Fatal(err)
	}
	return manager
}

func testPurpose() *store.CapabilityPurpose {
	return &store.CapabilityPurpose{
		Name: "raw_asset_fetch", Audience: "storage-proxy", Enabled: true,
		DefaultTTLSeconds: 300, MaxTTLSeconds: 600, ClaimSchema: testSchema,
	}
}

func apiStatus(t *testing.T, err error) (int, string) {
	t.Helper()
	var apiErr *apierr.Error
	if !errors.As(err, &apiErr) {
		t.Fatalf("expected apierr, got %v", err)
	}
	return apiErr.Status, apiErr.Message
}

func ptr[V any](value V) *V {
	return &value
}

func TestParseSchema(t *testing.T) {
	schema, err := ParseSchema(testSchema)
	if err != nil {
		t.Fatal(err)
	}
	if len(schema.Required) != 2 || len(schema.Properties) != 4 {
		t.Fatalf("schema: %+v", schema)
	}
	if schema.Properties["max_bytes"].Minimum == nil || *schema.Properties["max_bytes"].Minimum != 1 {
		t.Fatalf("property: %+v", schema.Properties["max_bytes"])
	}
	if _, err := ParseSchema(`{`); err == nil {
		t.Fatal("invalid JSON must fail")
	}
}

func TestValidateSchemaRejectsInvalidShapes(t *testing.T) {
	valid := Property{Type: "string"}
	cases := map[string]*Schema{
		"nil":                 nil,
		"no properties":       {Properties: map[string]Property{}},
		"required undeclared": {Required: []string{"missing"}, Properties: map[string]Property{"a": valid}},
		"reserved claim":      {Properties: map[string]Property{"aud": valid}},
		"empty name":          {Properties: map[string]Property{"": valid}},
		"unsupported type":    {Properties: map[string]Property{"a": {Type: "object"}}},
		"pattern on number":   {Properties: map[string]Property{"a": {Type: "integer", Pattern: ptr(`^1$`)}}},
		"invalid pattern":     {Properties: map[string]Property{"a": {Type: "string", Pattern: ptr(`(`)}}},
		"unsupported format":  {Properties: map[string]Property{"a": {Type: "string", Format: ptr("email")}}},
		"length range":        {Properties: map[string]Property{"a": {Type: "string", MinLength: ptr(10), MaxLength: ptr(2)}}},
		"numeric range":       {Properties: map[string]Property{"a": {Type: "number", Minimum: ptr[float64](10), Maximum: ptr[float64](2)}}},
		"enum type":           {Properties: map[string]Property{"a": {Type: "integer", Enum: []any{"x"}}}},
		"too many properties": func() *Schema {
			properties := map[string]Property{}
			for i := 0; i <= maxClaimProperties; i++ {
				properties["claim_"+strings.Repeat("x", i)] = valid
			}
			return &Schema{Properties: properties}
		}(),
	}
	for name, schema := range cases {
		t.Run(name, func(t *testing.T) {
			if err := ValidateSchema(schema); err == nil {
				t.Fatalf("schema %+v must be rejected", schema)
			}
		})
	}
	if err := ValidateSchema(&Schema{Properties: map[string]Property{"a": valid}}); err != nil {
		t.Fatalf("valid schema: %v", err)
	}
}

func TestValidateClaims(t *testing.T) {
	schema, err := ParseSchema(testSchema)
	if err != nil {
		t.Fatal(err)
	}
	valid := map[string]any{
		"bucket": "media-raw", "object_key": "a/b.wav", "max_bytes": float64(10), "kind": "raw",
	}
	if err := ValidateClaims(schema, valid); err != nil {
		t.Fatalf("valid claims: %v", err)
	}

	cases := map[string]map[string]any{
		"missing required": {"bucket": "media-raw"},
		"unknown claim":    {"bucket": "b", "object_key": "k", "extra": true},
		"reserved claim":   {"bucket": "b", "object_key": "k", "sub": "s"},
		"wrong string":     {"bucket": 1, "object_key": "k"},
		"wrong integer":    {"bucket": "b", "object_key": "k", "max_bytes": 1.5},
		"below minimum":    {"bucket": "b", "object_key": "k", "max_bytes": float64(0)},
		"too short":        {"bucket": "", "object_key": "k"},
		"too long":         {"bucket": strings.Repeat("x", 65), "object_key": "k"},
		"not in enum":      {"bucket": "b", "object_key": "k", "kind": "other"},
	}
	for name, claims := range cases {
		t.Run(name, func(t *testing.T) {
			if err := ValidateClaims(schema, claims); err == nil {
				t.Fatalf("claims %v must be rejected", claims)
			}
		})
	}

	tooMany := map[string]any{}
	for i := 0; i <= maxClaimProperties; i++ {
		tooMany["c"+strings.Repeat("x", i)] = true
	}
	if err := ValidateClaims(schema, tooMany); err == nil {
		t.Fatal("too many claims must be rejected")
	}
	large := map[string]any{"bucket": strings.Repeat("x", maxClaimBytes)}
	if err := ValidateClaims(schema, large); err == nil {
		t.Fatal("oversized claims must be rejected")
	}
}

func TestValidatePropertyFormatsAndPatterns(t *testing.T) {
	schema := &Schema{Properties: map[string]Property{
		"id":    {Type: "string", Format: ptr("uuid")},
		"when":  {Type: "string", Format: ptr("date-time")},
		"where": {Type: "string", Format: ptr("uri")},
		"slug":  {Type: "string", Pattern: ptr(`^[a-z]+$`)},
	}}
	valid := map[string]any{
		"id":    "123e4567-e89b-12d3-a456-426614174000",
		"when":  "2026-01-01T00:00:00Z",
		"where": "https://example.com/a",
		"slug":  "abc",
	}
	if err := ValidateClaims(schema, valid); err != nil {
		t.Fatalf("valid formats: %v", err)
	}
	for name, claims := range map[string]map[string]any{
		"uuid":      {"id": "short"},
		"date-time": {"when": "yesterday"},
		"uri":       {"where": "/relative"},
		"pattern":   {"slug": "ABC"},
	} {
		t.Run(name, func(t *testing.T) {
			if err := ValidateClaims(schema, claims); err == nil {
				t.Fatalf("format %s must be rejected", name)
			}
		})
	}
}

func TestMintAndVerify(t *testing.T) {
	manager := testManager(t)
	now := time.Unix(1_700_000_000, 0)
	purpose := testPurpose()
	minted, err := Mint(context.Background(), nil, MintInput{
		Purpose: purpose, ClientID: "ingest", Subject: "client:ingest",
		Claims: map[string]any{"bucket": "media-raw", "object_key": "a/b.wav", "max_bytes": float64(10)},
		MaxTTL: 3600, Issuer: "https://auth.test", Manager: manager, Now: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	if minted.JTI == "" || minted.ExpiresAt != now.Unix()+300 || minted.Audience != "storage-proxy" {
		t.Fatalf("minted: %+v", minted)
	}
	claims, err := Verify(manager, minted.Token, "https://auth.test", "storage-proxy", "raw_asset_fetch", now, 60)
	if err != nil {
		t.Fatal(err)
	}
	if claims.Subject != "client:ingest" || claims.ClientID != "ingest" || claims.Purpose != "raw_asset_fetch" {
		t.Fatalf("claims: %+v", claims)
	}
	if claims.Claims["bucket"] != "media-raw" {
		t.Fatalf("custom claims: %+v", claims.Claims)
	}
	if _, err := Verify(manager, minted.Token, "https://auth.test", "other", "raw_asset_fetch", now, 60); err == nil {
		t.Fatal("wrong audience must fail")
	}
	if _, err := Verify(manager, minted.Token, "https://auth.test", "storage-proxy", "other", now, 60); err == nil {
		t.Fatal("wrong purpose must fail")
	}
}

func TestMintRejectsInvalidInputs(t *testing.T) {
	manager := testManager(t)
	now := time.Unix(1_700_000_000, 0)
	claims := map[string]any{"bucket": "b", "object_key": "k"}

	cases := []struct {
		name   string
		input  MintInput
		status int
	}{
		{
			name: "disabled purpose",
			input: MintInput{
				Purpose: func() *store.CapabilityPurpose { p := testPurpose(); p.Enabled = false; return p }(),
				Claims:  claims, MaxTTL: 3600, Issuer: "https://auth.test", Manager: manager, Now: now,
			},
			status: 400,
		},
		{
			name: "missing required claim",
			input: MintInput{
				Purpose: testPurpose(), Claims: map[string]any{"object_key": "k"},
				MaxTTL: 3600, Issuer: "https://auth.test", Manager: manager, Now: now,
			},
			status: 400,
		},
		{
			name: "zero ttl",
			input: MintInput{
				Purpose: testPurpose(), Claims: claims, TTL: ptr(0),
				MaxTTL: 3600, Issuer: "https://auth.test", Manager: manager, Now: now,
			},
			status: 400,
		},
		{
			name: "over purpose max",
			input: MintInput{
				Purpose: testPurpose(), Claims: claims, TTL: ptr(601),
				MaxTTL: 3600, Issuer: "https://auth.test", Manager: manager, Now: now,
			},
			status: 400,
		},
		{
			name: "over global max",
			input: MintInput{
				Purpose: testPurpose(), Claims: claims, TTL: ptr(500),
				MaxTTL: 400, Issuer: "https://auth.test", Manager: manager, Now: now,
			},
			status: 400,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Mint(context.Background(), nil, tc.input)
			if err == nil {
				t.Fatal("mint must fail")
			}
			if status, _ := apiStatus(t, err); status != tc.status {
				t.Fatalf("status = %d, want %d (%v)", status, tc.status, err)
			}
		})
	}

	ttl := 500
	minted, err := Mint(context.Background(), nil, MintInput{
		Purpose: testPurpose(), Claims: claims, TTL: &ttl,
		MaxTTL: 3600, Issuer: "https://auth.test", Manager: manager, Now: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	if minted.ExpiresAt != now.Unix()+500 {
		t.Fatalf("explicit ttl = %d", minted.ExpiresAt)
	}
}

func TestMintRequiresValidStoredSchema(t *testing.T) {
	manager := testManager(t)
	now := time.Unix(1_700_000_000, 0)
	purpose := testPurpose()
	purpose.ClaimSchema = `{`
	if _, err := Mint(context.Background(), nil, MintInput{
		Purpose: purpose, Claims: map[string]any{}, MaxTTL: 3600,
		Issuer: "https://auth.test", Manager: manager, Now: now,
	}); err == nil {
		t.Fatal("a corrupt stored schema must fail")
	}
}
