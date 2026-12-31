package settings

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/store"

	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/testdb"
)

func raw(value string) json.RawMessage {
	return json.RawMessage(value)
}

func makeStore(t *testing.T) (*store.Store, *Store) {
	t.Helper()
	db, err := store.Open(context.Background(), store.Options{DSN: testdb.DSN(t)})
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
	db, err := store.Open(context.Background(), store.Options{DSN: testdb.DSN(t)})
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
	if first.Get("password_concurrency") != 2 || first.Get("password_queue") != 8 {
		t.Fatalf("password work defaults = %d/%d, want 2/8",
			first.Get("password_concurrency"), first.Get("password_queue"))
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
			db, err := store.Open(context.Background(), store.Options{DSN: testdb.DSN(t)})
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
	db, err := store.Open(context.Background(), store.Options{DSN: testdb.DSN(t)})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if err := db.Startup(context.Background(), nil); err != nil {
		t.Fatal(err)
	}

	if err := db.SetSettings(context.Background(), map[string]string{
		"access_ttl_seconds": "not-a-number",
	}); err != nil {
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

func TestCapabilityTTLDefinitionCoversMediaUpload(t *testing.T) {
	def, ok := definition("capability_max_ttl_seconds")
	if !ok {
		t.Fatal("capability_max_ttl_seconds definition missing")
	}
	if def.Default != 172800 || def.Max != 172800 {
		t.Fatalf("capability_max_ttl_seconds definition = %+v, want default/max 172800", def)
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

func TestPasswordWorkSettings(t *testing.T) {
	_, policy := makeStore(t)
	if policy.Get("password_concurrency") != 2 || policy.Get("password_queue") != 8 {
		t.Fatal("unexpected password work defaults")
	}
	foundConcurrency := false
	foundQueue := false
	for _, def := range policy.Definitions() {
		switch def.Key {
		case "password_concurrency":
			foundConcurrency = true
			if def.Default != 2 || def.Min != 1 || def.Max != 16 || def.Unit != "slots" {
				t.Fatalf("password_concurrency definition = %+v", def)
			}
		case "password_queue":
			foundQueue = true
			if def.Default != 8 || def.Min != 0 || def.Max != 128 || def.Unit != "waiters" {
				t.Fatalf("password_queue definition = %+v", def)
			}
		}
	}
	if !foundConcurrency || !foundQueue {
		t.Fatal("password work definitions missing")
	}

	updated, err := policy.Update(context.Background(), Patch{
		"password_concurrency": raw("16"),
		"password_queue":       raw("0"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if updated["password_concurrency"] != 16 || updated["password_queue"] != 0 {
		t.Fatalf("boundary update = %v", updated)
	}
	for _, patch := range []Patch{
		{"password_concurrency": raw("0")},
		{"password_concurrency": raw("17")},
		{"password_queue": raw("-1")},
		{"password_queue": raw("129")},
	} {
		if _, err := policy.Update(context.Background(), patch); err == nil {
			t.Fatalf("expected rejection for %v", patch)
		}
	}
	if policy.Get("password_concurrency") != 16 || policy.Get("password_queue") != 0 {
		t.Fatal("rejected password work patches must not change values")
	}
}

func TestAllReturnsAtomicSettingsSnapshot(t *testing.T) {
	_, policy := makeStore(t)
	done := make(chan struct{})
	errs := make(chan string, 1)
	go func() {
		for i := 0; i < 500; i++ {
			patch := Patch{
				"password_concurrency": raw("2"),
				"password_queue":       raw("8"),
			}
			if i%2 == 1 {
				patch = Patch{
					"password_concurrency": raw("3"),
					"password_queue":       raw("4"),
				}
			}
			if _, err := policy.Update(context.Background(), patch); err != nil {
				select {
				case errs <- err.Error():
				default:
				}
				close(done)
				return
			}
		}
		close(done)
	}()
	for {
		select {
		case <-done:
			select {
			case err := <-errs:
				t.Fatal(err)
			default:
			}
			return
		default:
		}
		all := policy.All()
		concurrency, queue := all["password_concurrency"], all["password_queue"]
		if !((concurrency == 2 && queue == 8) || (concurrency == 3 && queue == 4)) {
			t.Fatalf("All() returned a mixed snapshot: concurrency=%d queue=%d", concurrency, queue)
		}
	}
}
