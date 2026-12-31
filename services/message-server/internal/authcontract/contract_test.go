package authcontract_test

import (
	"encoding/json"
	"testing"

	authkitcap "github.com/rwgriffithv/web-deploy-env/services/go-authkit/capability"

	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/authcontract"
)

func TestContractV3FivePurposesAndSchemas(t *testing.T) {
	value := authcontract.Contract()
	if value.Version != 3 || value.Audience != "message" {
		t.Fatalf("contract = %+v", value)
	}
	want := []struct {
		name               string
		ttl, maxTTL, mints int
	}{
		{authcontract.PurposeBox, 600, 3600, 6000},
		{authcontract.PurposeSend, 900, 3600, 600},
		{authcontract.PurposeNotifications, 600, 3600, 600},
		{authcontract.PurposeGroupManage, 900, 3600, 600},
		{authcontract.PurposeModeration, 600, 3600, 600},
	}
	if len(value.Purposes) != len(want) {
		t.Fatalf("purposes = %d, want %d", len(value.Purposes), len(want))
	}
	for i, expected := range want {
		purpose := value.Purposes[i]
		if purpose.Name != expected.name || purpose.Audience != "message" ||
			purpose.DefaultTTLSeconds != expected.ttl || purpose.MaxTTLSeconds != expected.maxTTL ||
			purpose.MaxMintsPerMinute != expected.mints || purpose.Revocable ||
			purpose.RequireIntrospection {
			t.Fatalf("purpose %d = %+v", i, purpose)
		}
		schema, err := authkitcap.ParseSchema(string(purpose.ClaimSchema))
		if err != nil {
			t.Fatalf("purpose %s schema: %v", purpose.Name, err)
		}
		switch purpose.Name {
		case authcontract.PurposeBox:
			for _, claims := range []map[string]any{
				{"box": "inbox"},
				{"box": "none", "group_scope": "member"},
				{"box": "none", "group_scope": "all"},
			} {
				if err := authkitcap.ValidateClaims(schema, claims); err != nil {
					t.Fatalf("read claims %v: %v", claims, err)
				}
			}
			for _, claims := range []map[string]any{
				{}, {"box": "none", "group_scope": "global"}, {"box": "inbox", "extra": true},
			} {
				if err := authkitcap.ValidateClaims(schema, claims); err == nil {
					t.Fatalf("read claims %v accepted", claims)
				}
			}
		case authcontract.PurposeSend:
			for _, value := range []float64{1, 100, 1_000_000} {
				if err := authkitcap.ValidateClaims(schema, map[string]any{"max_recipients": value}); err != nil {
					t.Fatalf("send max %v: %v", value, err)
				}
			}
			for _, value := range []any{0, 1_000_001, 1.5, "10"} {
				if err := authkitcap.ValidateClaims(schema, map[string]any{"max_recipients": value}); err == nil {
					t.Fatalf("send max %v accepted", value)
				}
			}
		case authcontract.PurposeNotifications:
			if err := authkitcap.ValidateClaims(schema, map[string]any{"action": "manage"}); err != nil {
				t.Fatal(err)
			}
			if err := authkitcap.ValidateClaims(schema, map[string]any{"action": "read"}); err == nil {
				t.Fatal("address action read accepted")
			}
		case authcontract.PurposeGroupManage:
			if err := authkitcap.ValidateClaims(schema, map[string]any{"scope": "owned", "max_members": float64(1)}); err != nil {
				t.Fatalf("group manage claims: %v", err)
			}
			for _, claims := range []map[string]any{
				{}, {"scope": "owned", "max_members": float64(0)},
				{"scope": "owned", "max_members": float64(1_000_001)},
				{"scope": "all", "max_members": float64(1)},
				{"scope": "member", "max_members": float64(1)},
			} {
				if err := authkitcap.ValidateClaims(schema, claims); err == nil {
					t.Fatalf("group manage claims %v accepted", claims)
				}
			}
		case authcontract.PurposeModeration:
			for _, action := range []string{"status", "acknowledge"} {
				if err := authkitcap.ValidateClaims(schema, map[string]any{"action": action}); err != nil {
					t.Fatalf("moderation action %s: %v", action, err)
				}
			}
			for _, claims := range []map[string]any{{}, {"action": "manage"}, {"action": "status", "extra": true}} {
				if err := authkitcap.ValidateClaims(schema, claims); err == nil {
					t.Fatalf("moderation claims %v accepted", claims)
				}
			}
		}
	}
	// Returned contract copies can be mutated without changing package state.
	value.Purposes[0].Name = "mutated"
	if authcontract.Contract().Purposes[0].Name != authcontract.PurposeBox {
		t.Fatal("contract purposes shared mutable backing array")
	}
	if _, ok := authcontract.Purpose("message_group_manage"); !ok {
		t.Fatal("purpose lookup failed")
	}
	if _, ok := authcontract.Purpose("message_moderation"); !ok {
		t.Fatal("moderation purpose lookup failed")
	}
	if authcontract.IsPurpose("message_unknown") {
		t.Fatal("unknown purpose reported valid")
	}
	var decoded map[string]any
	raw, _ := json.Marshal(authcontract.Contract())
	if err := json.Unmarshal(raw, &decoded); err != nil || decoded["version"] != float64(3) {
		t.Fatalf("contract JSON = %s, %v", raw, err)
	}
}
