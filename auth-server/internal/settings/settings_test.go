package settings

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/store"
)

func raw(value string) json.RawMessage {
	return json.RawMessage(value)
}

func makeStore(t *testing.T) (*store.Store, *Store) {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "auth.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	policy, err := New(context.Background(), db, map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	return db, policy
}

func TestSeedsFirstBootOnly(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "auth.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	first, err := New(context.Background(), db, map[string]string{
		"access_ttl_seconds": "600",
	})
	if err != nil {
		t.Fatal(err)
	}
	if first.Get("access_ttl_seconds") != 600 {
		t.Fatalf("seeded access ttl = %d", first.Get("access_ttl_seconds"))
	}
	if first.Get("token_ttl_seconds") != 3600 {
		t.Fatal("absent seed must fall back to the default")
	}
	if first.Get("password_min_length") != 8 {
		t.Fatal("absent seed must fall back to the default")
	}
	if first.Get("session_idle_ttl_seconds") != 1800 {
		t.Fatal("absent seed must fall back to the default")
	}
	if first.Get("rate_limit_max_entries") != 10000 {
		t.Fatal("absent rate-limit capacity seed must fall back to the default")
	}

	// The database is authoritative afterwards.
	if _, err := first.Update(context.Background(), Patch{"access_ttl_seconds": raw("300")}); err != nil {
		t.Fatal(err)
	}
	second, err := New(context.Background(), db, map[string]string{"access_ttl_seconds": "900"})
	if err != nil {
		t.Fatal(err)
	}
	if second.Get("access_ttl_seconds") != 300 {
		t.Fatal("env must not rewrite a stored setting")
	}
}

func TestInvalidSeedsFailStartup(t *testing.T) {
	cases := []struct {
		name  string
		seeds map[string]string
	}{
		{
			name:  "non-numeric",
			seeds: map[string]string{"password_min_length": "not-a-number"},
		},
		{
			name:  "out-of-range",
			seeds: map[string]string{"token_ttl_seconds": "99999"},
		},
		{
			name: "inconsistent values",
			seeds: map[string]string{
				"session_idle_ttl_seconds":     "50000",
				"session_absolute_ttl_seconds": "300",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db, err := store.Open(filepath.Join(t.TempDir(), "auth.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = db.Close() }()

			if _, err := New(context.Background(), db, tc.seeds); err == nil {
				t.Fatal("invalid seed must fail startup")
			}
			if raw, err := db.GetSetting(context.Background(), "access_ttl_seconds"); err != nil || raw != nil {
				t.Fatalf("startup failure must not write settings: %v %v", raw, err)
			}
		})
	}
}

func TestInvalidStoredSettingFails(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "auth.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	if err := db.SetSettings(context.Background(), map[string]string{
		"access_ttl_seconds": "not-a-number",
	}, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := New(context.Background(), db, nil); err == nil {
		t.Fatal("invalid stored setting must fail startup")
	}
}

func TestUpdateValidation(t *testing.T) {
	_, policy := makeStore(t)
	updated, err := policy.Update(context.Background(), Patch{
		"login_rate_limit_per_ip": raw("42"),
		"audit_retention_days":    raw("0"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if updated["login_rate_limit_per_ip"] != 42 || updated["audit_retention_days"] != 0 {
		t.Fatalf("unexpected update: %v", updated)
	}
	if _, err := policy.Update(context.Background(), Patch{"login_rate_limit_per_ip": raw("42")}); err != nil {
		t.Fatal(err)
	}
	if _, err := policy.Update(context.Background(), Patch{"login_rate_limit_per_ip": raw("42.6")}); err == nil {
		t.Fatal("fractional update must fail")
	}
	if policy.Get("login_rate_limit_per_ip") != 42 {
		t.Fatalf("rejected fractional update changed the value to %d", policy.Get("login_rate_limit_per_ip"))
	}
	if _, err := policy.Update(context.Background(), Patch{"login_rate_limit_per_ip": raw("42.0")}); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"NaN", "Inf", "+Inf", "-Inf", "1e300", "-1e300", `"42"`, "true", "null"} {
		if _, err := policy.Update(context.Background(), Patch{"login_rate_limit_per_ip": raw(bad)}); err == nil {
			t.Fatalf("expected rejection for %s", bad)
		}
	}
	if _, err := policy.Update(context.Background(), Patch{"nope": raw("1")}); err == nil {
		t.Fatal("unknown key must fail")
	}
	if _, err := policy.Update(context.Background(), Patch{"access_ttl_seconds": raw("1")}); err == nil {
		t.Fatal("out-of-range value must fail")
	}
	if _, err := policy.Update(context.Background(), Patch{}); err == nil {
		t.Fatal("empty patch must fail")
	}
}

func TestCrossFieldValidation(t *testing.T) {
	_, policy := makeStore(t)
	cases := []Patch{
		// Idle cannot exceed absolute.
		{"session_idle_ttl_seconds": raw("50000")},
		// Touch interval cannot exceed idle.
		{"session_touch_interval_seconds": raw("7200")},
		// Capability default cannot exceed capability max.
		{"capability_max_ttl_seconds": raw("60")},
	}
	for _, patch := range cases {
		if _, err := policy.Update(context.Background(), patch); err == nil {
			t.Fatalf("expected rejection for %v", patch)
		}
	}
	if policy.Get("session_idle_ttl_seconds") != 1800 {
		t.Fatal("a rejected patch must not change stored values")
	}
}
