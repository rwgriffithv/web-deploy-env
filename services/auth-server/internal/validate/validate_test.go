package validate

import (
	"encoding/json"
	"testing"
)

type passwordRequest struct {
	Password Field[string] `json:"password"`
}

func decodePasswordField(t *testing.T, raw string) Field[string] {
	t.Helper()
	var request passwordRequest
	if err := json.Unmarshal([]byte(raw), &request); err != nil {
		t.Fatalf("unmarshal %s: %v", raw, err)
	}
	return request.Password
}

func TestPasswordPresenceMaxAndMinimum(t *testing.T) {
	long := make([]byte, 1024)
	for i := range long {
		long[i] = 'a'
	}
	overlong := append(append([]byte(nil), long...), 'a')
	cases := []struct {
		name      string
		raw       string
		field     string
		minLength int
		wantCode  string
		wantValue string
	}{
		{name: "missing", raw: `{}`, field: "password", minLength: 0, wantCode: "password_required"},
		{name: "null", raw: `{"password":null}`, field: "currentPassword", minLength: 0, wantCode: "currentPassword_required"},
		{name: "wrong type", raw: `{"password":42}`, field: "password", minLength: 0, wantCode: "password_required"},
		{name: "empty", raw: `{"password":""}`, field: "password", minLength: 0, wantCode: "password_required"},
		{name: "spaces accepted without lower bound", raw: `{"password":"        "}`, field: "password", minLength: 0, wantValue: "        "},
		{name: "exact maximum", raw: `{"password":"` + string(long) + `"}`, field: "password", minLength: 0, wantValue: string(long)},
		{name: "over maximum", raw: `{"password":"` + string(overlong) + `"}`, field: "currentPassword", minLength: 0, wantCode: "currentPassword_too_long"},
		{name: "minimum enforced", raw: `{"password":"abc"}`, field: "newPassword", minLength: 4, wantCode: "password_too_short"},
		{name: "minimum boundary", raw: `{"password":"abcd"}`, field: "newPassword", minLength: 4, wantValue: "abcd"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			value, err := Password(decodePasswordField(t, tc.raw), tc.field, tc.minLength)
			if tc.wantCode == "" {
				if err != nil {
					t.Fatalf("Password() error = %v", err)
				}
				if value != tc.wantValue {
					t.Fatalf("Password() = %q, want %q", value, tc.wantValue)
				}
				return
			}
			if err == nil || err.Error() != tc.wantCode {
				t.Fatalf("Password() error = %v, want %q", err, tc.wantCode)
			}
		})
	}
}
