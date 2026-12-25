package store

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestSecretHashFieldsAreOmittedFromJSON(t *testing.T) {
	const secret = "secret-hash-must-not-serialize"
	cases := []struct {
		name    string
		payload any
		field   string
		visible []string
	}{
		{
			name:    "UserRecord",
			payload: UserRecord{IdentityUser: IdentityUser{Sub: "sub-1", Username: "alice"}, PasswordHash: secret},
			field:   "PasswordHash",
			visible: []string{"sub", "username"},
		},
		{
			name:    "NewUser",
			payload: NewUser{Sub: "sub-1", Username: "alice", Name: "Alice", PasswordHash: secret},
			field:   "PasswordHash",
			visible: []string{"Sub", "Username"},
		},
		{
			name:    "SessionRecord",
			payload: SessionRecord{ID: "sid-1", Sub: "sub-1", TokenHash: secret},
			field:   "TokenHash",
			visible: []string{"ID", "Sub"},
		},
		{
			name:    "NewSession",
			payload: NewSession{ID: "sid-1", Sub: "sub-1", TokenHash: secret},
			field:   "TokenHash",
			visible: []string{"ID", "Sub"},
		},
		{
			name:    "AccountTokenRow",
			payload: AccountTokenRow{Jti: "jti-1", Sub: "sub-1", TokenHash: secret},
			field:   "TokenHash",
			visible: []string{"Jti", "Sub"},
		},
		{
			name:    "NewAccountToken",
			payload: NewAccountToken{Jti: "jti-1", Sub: "sub-1", TokenHash: secret},
			field:   "TokenHash",
			visible: []string{"Jti", "Sub"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			encoded, err := json.Marshal(tc.payload)
			if err != nil {
				t.Fatalf("marshal %s: %v", tc.name, err)
			}
			raw := string(encoded)
			if strings.Contains(raw, secret) {
				t.Fatalf("%s leaked secret value in JSON: %s", tc.name, raw)
			}
			if strings.Contains(raw, tc.field) {
				t.Fatalf("%s leaked field name %q in JSON: %s", tc.name, tc.field, raw)
			}
			var object map[string]json.RawMessage
			if err := json.Unmarshal(encoded, &object); err != nil {
				t.Fatalf("unmarshal %s: %v", tc.name, err)
			}
			if _, present := object[tc.field]; present {
				t.Fatalf("%s serialized %q", tc.name, tc.field)
			}
			for _, field := range tc.visible {
				if _, present := object[field]; !present {
					t.Fatalf("%s omitted non-secret field %q from %s", tc.name, field, raw)
				}
			}
		})
	}
}
