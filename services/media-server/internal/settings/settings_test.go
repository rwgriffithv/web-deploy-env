package settings

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/store"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/testdb"
)

func raw(value string) json.RawMessage {
	return json.RawMessage(value)
}

func newSettings(t *testing.T, caps map[string]int, seeds map[string]string) (*Store, *store.Store) {
	t.Helper()
	db, err := store.Open(context.Background(), store.DBConfig{URL: testdb.DSN(t)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	policy, err := New(context.Background(), db, caps, seeds)
	if err != nil {
		t.Fatal(err)
	}
	return policy, db
}

func TestSeedsEveryDefinition(t *testing.T) {
	policy, _ := newSettings(t, nil, nil)
	if len(policy.All()) != len(definitions) {
		t.Fatalf("settings = %d, definitions = %d", len(policy.All()), len(definitions))
	}
	if policy.Get("max_total_gb") != 20 {
		t.Fatalf("max_total_gb = %d", policy.Get("max_total_gb"))
	}
}

func TestUpdateValidatesAndPersists(t *testing.T) {
	policy, db := newSettings(t, nil, nil)
	updated, err := policy.Update(context.Background(), Patch{"rate_limit_public": raw("99")})
	if err != nil || updated["rate_limit_public"] != 99 {
		t.Fatalf("update: %v, %v", updated, err)
	}
	if policy.Get("rate_limit_public") != 99 {
		t.Fatal("value not applied")
	}
	for _, patch := range []Patch{
		{"rate_limit_public": raw("0")},
		{"not_a_setting": raw("1")},
		{},
	} {
		if _, err := policy.Update(context.Background(), patch); err == nil {
			t.Fatalf("expected rejection for %v", patch)
		}
	}
	if policy.Get("rate_limit_public") != 99 {
		t.Fatal("rejected update changed the value")
	}
	reloaded, err := New(context.Background(), db, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Get("rate_limit_public") != 99 {
		t.Fatal("value did not persist")
	}
}

func TestUpdateRoundsLikeTypeScript(t *testing.T) {
	policy, _ := newSettings(t, nil, nil)
	updated, err := policy.Update(context.Background(), Patch{"rate_limit_public": raw("99.7")})
	if err != nil || updated["rate_limit_public"] != 100 {
		t.Fatalf("fractional update: %v, %v", updated, err)
	}
	updated, err = policy.Update(context.Background(), Patch{"rate_limit_public": raw(`"120"`)})
	if err != nil || updated["rate_limit_public"] != 120 {
		t.Fatalf("string update: %v, %v", updated, err)
	}
}

func TestRuntimeCaps(t *testing.T) {
	policy, _ := newSettings(t, map[string]int{"max_upload_mb": 150}, nil)
	for _, def := range policy.Definitions() {
		if def.Key == "max_upload_mb" && def.Max != 150 {
			t.Fatalf("max_upload_mb max = %d, want 150", def.Max)
		}
	}
	if _, err := policy.Update(context.Background(), Patch{"max_upload_mb": raw("151")}); err == nil {
		t.Fatal("expected cap rejection")
	}
	if updated, err := policy.Update(context.Background(), Patch{"max_upload_mb": raw("150")}); err != nil || updated["max_upload_mb"] != 150 {
		t.Fatalf("cap update: %v, %v", updated, err)
	}
}

func TestStoredValueAboveRuntimeCapIsClamped(t *testing.T) {
	db, err := store.Open(context.Background(), store.DBConfig{URL: testdb.DSN(t)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	// Simulate a row written while the deployment cap was higher.
	if err := db.SetSetting(context.Background(), "max_upload_mb", "500"); err != nil {
		t.Fatal(err)
	}
	policy, err := New(context.Background(), db, map[string]int{"max_upload_mb": 150}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := policy.Get("max_upload_mb"); got != 150 {
		t.Fatalf("effective max_upload_mb = %d, want 150", got)
	}
	stored, err := db.GetSetting(context.Background(), "max_upload_mb")
	if err != nil || stored == nil || *stored != "500" {
		t.Fatalf("stored row = %v, %v", stored, err)
	}
}

func TestSeedAboveRuntimeCapIsClamped(t *testing.T) {
	policy, db := newSettings(t, map[string]int{"max_upload_mb": 150}, map[string]string{"max_upload_mb": "500"})
	if got := policy.Get("max_upload_mb"); got != 150 {
		t.Fatalf("seeded max_upload_mb = %d, want 150", got)
	}
	stored, err := db.GetSetting(context.Background(), "max_upload_mb")
	if err != nil || stored == nil || *stored != "150" {
		t.Fatalf("seed stored value = %v, %v", stored, err)
	}
}

func TestRejectsMalformedSeed(t *testing.T) {
	db, err := store.Open(context.Background(), store.DBConfig{URL: testdb.DSN(t)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := New(context.Background(), db, nil, map[string]string{"max_upload_mb": "abc"}); err == nil {
		t.Fatal("expected a non-numeric seed to fail")
	}
}

func TestRejectsMalformedStoredValue(t *testing.T) {
	db, err := store.Open(context.Background(), store.DBConfig{URL: testdb.DSN(t)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.SetSetting(context.Background(), "private_url_ttl", "ten-minutes"); err != nil {
		t.Fatal(err)
	}
	if _, err := New(context.Background(), db, nil, nil); err == nil {
		t.Fatal("expected a malformed stored value to fail")
	}
}

func TestSeedsOnlyFirstBoot(t *testing.T) {
	policy, db := newSettings(t, nil, map[string]string{"private_url_ttl": "120"})
	if policy.Get("private_url_ttl") != 120 {
		t.Fatalf("seeded ttl = %d", policy.Get("private_url_ttl"))
	}
	policy2, err := New(context.Background(), db, nil, map[string]string{"private_url_ttl": "300"})
	if err != nil {
		t.Fatal(err)
	}
	if policy2.Get("private_url_ttl") != 120 {
		t.Fatal("existing setting was overwritten by a seed")
	}
}

func TestUploadLimitDefaultsAndSeeds(t *testing.T) {
	policy, _ := newSettings(t, nil, nil)
	defaults := map[string]int{
		"upload_sessions_per_subject":    3,
		"upload_sessions_total":          128,
		"upload_stream_concurrency":      4,
		"upload_finish_concurrency":      2,
		"upload_rate_mb_per_min":         120,
		"upload_rate_burst_mb":           32,
		"upload_service_sessions":        4,
		"upload_service_rate_mb_per_min": 240,
		"upload_service_rate_burst_mb":   64,
	}
	for key, want := range defaults {
		if got := policy.Get(key); got != want {
			t.Fatalf("default %s = %d, want %d", key, got, want)
		}
	}
	for _, removed := range []string{"upload_grant_max_ttl", "upload_session_retention_hours", "tus_expiration_hours", "temp_file_grace_hours"} {
		if _, ok := definition(removed); ok {
			t.Fatalf("removed setting %s is still defined", removed)
		}
	}
	if _, err := policy.Update(context.Background(), Patch{"upload_stream_concurrency": raw("5")}); err == nil {
		t.Fatal("stream concurrency above request reserve max should be rejected")
	}
	if _, err := policy.Update(context.Background(), Patch{"upload_finish_concurrency": raw("3")}); err == nil {
		t.Fatal("finish concurrency above max should be rejected")
	}

	seeded, _ := newSettings(t, nil, map[string]string{
		"upload_sessions_per_subject":    "5",
		"upload_sessions_total":          "200",
		"upload_stream_concurrency":      "2",
		"upload_finish_concurrency":      "1",
		"upload_rate_mb_per_min":         "90",
		"upload_rate_burst_mb":           "10",
		"upload_service_sessions":        "6",
		"upload_service_rate_mb_per_min": "180",
		"upload_service_rate_burst_mb":   "20",
	})
	for key, want := range map[string]int{
		"upload_sessions_per_subject":    5,
		"upload_sessions_total":          200,
		"upload_stream_concurrency":      2,
		"upload_finish_concurrency":      1,
		"upload_rate_mb_per_min":         90,
		"upload_rate_burst_mb":           10,
		"upload_service_sessions":        6,
		"upload_service_rate_mb_per_min": 180,
		"upload_service_rate_burst_mb":   20,
	} {
		if got := seeded.Get(key); got != want {
			t.Fatalf("seed %s = %d, want %d", key, got, want)
		}
	}
}
