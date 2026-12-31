package settings_test

import (
	"context"
	"errors"
	"math"
	"testing"

	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/store"

	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/testdb"
)

func openStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(context.Background(), store.Options{DatabaseURL: testdb.DSN(t)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func wantInvalidSetting(t *testing.T, err error) {
	t.Helper()
	var apiErr *apierr.Error
	if !errors.As(err, &apiErr) || apiErr.Status != 400 || apiErr.Message != "invalid_setting" {
		t.Fatalf("error = %v, want 400 invalid_setting", err)
	}
}

func TestDefaultsSeedsAndPersistence(t *testing.T) {
	ctx := context.Background()
	db := openStore(t)
	policy, err := settings.New(ctx, db, nil)
	if err != nil {
		t.Fatal(err)
	}
	wantDefaults := map[string]int{
		"rate_limit_send":                       30,
		"rate_limit_send_global":                300,
		"rate_limit_read":                       120,
		"rate_limit_address":                    10,
		"rate_limit_gc":                         2,
		"rate_limit_settings_write":             10,
		"rate_limit_window_seconds":             60,
		"rate_limit_max_entries":                10000,
		"soft_delete_retention_days":            90,
		"delivery_max_age_days":                 0,
		"idempotency_tombstone_days":            30,
		"email_job_retention_days":              30,
		"gc_interval_hours":                     24,
		"verification_resend_cooldown_seconds":  60,
		"email_max_attempts":                    5,
		"email_backoff_base_seconds":            30,
		"email_backoff_max_seconds":             3600,
		"email_global_per_minute":               60,
		"email_per_recipient_per_hour":          20,
		"max_group_members":                     100000,
		"max_group_recipients":                  100000,
		"max_group_batch_recipients":            1000,
		"max_sync_recipients":                   1000,
		"fanout_batch_size":                     1000,
		"fanout_max_attempts":                   5,
		"fanout_retry_base_seconds":             30,
		"fanout_retry_max_seconds":              3600,
		"fanout_failed_retention_days":          7,
		"fanout_max_pending_deliveries":         1000000,
		"fanout_max_pending_jobs_per_principal": 10,
		"max_open_audiences_per_principal":      4,
		"group_membership_retention_days":       90,
		"audience_retention_days":               90,
		"rate_limit_group_manage":               60,
		"rate_limit_group_send":                 30,
		"rate_limit_group_send_global":          300,
		"rate_limit_moderation_write":           60,
		"moderation_history_retention_days":     365,
	}
	all := policy.All()
	if len(all) != len(wantDefaults) {
		t.Fatalf("settings count = %d, want %d", len(all), len(wantDefaults))
	}
	for key, want := range wantDefaults {
		if got := policy.Get(key); got != want {
			t.Fatalf("%s = %d, want %d", key, got, want)
		}
	}
	if len(policy.Definitions()) != len(wantDefaults) {
		t.Fatalf("definitions count = %d", len(policy.Definitions()))
	}

	// First boot seeds clamp to definition bounds.
	db2 := openStore(t)
	invalidSeed := map[string]string{
		"rate_limit_send":           "500",
		"delivery_max_age_days":     "-5",
		"email_max_attempts":        "999",
		"rate_limit_window_seconds": "abc",
	}
	if _, err := settings.New(ctx, db2, invalidSeed); err == nil {
		t.Fatal("non-numeric seed accepted")
	}
	// A failed seed pass must not leave an earlier seed row committed.
	for _, key := range []string{"rate_limit_send", "delivery_max_age_days", "email_max_attempts"} {
		stored, err := db2.GetSetting(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		if stored != nil {
			t.Fatalf("partial seed %s = %q after failed startup", key, *stored)
		}
	}
	seeded, err := settings.New(ctx, db2, map[string]string{
		"rate_limit_send":       "500",
		"delivery_max_age_days": "-5",
		"email_max_attempts":    "999",
	})
	if err != nil {
		t.Fatal(err)
	}
	if seeded.Get("rate_limit_send") != 500 || seeded.Get("delivery_max_age_days") != 0 ||
		seeded.Get("email_max_attempts") != 20 {
		t.Fatalf("clamped seeds = %d %d %d",
			seeded.Get("rate_limit_send"), seeded.Get("delivery_max_age_days"), seeded.Get("email_max_attempts"))
	}

	// The database is authoritative after first boot.
	reloaded, err := settings.New(ctx, db, map[string]string{"rate_limit_send": "99"})
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Get("rate_limit_send") != 30 {
		t.Fatalf("reload replaced stored value: %d", reloaded.Get("rate_limit_send"))
	}

	// Corrupt persisted value fails startup instead of silently falling back.
	if err := db.SetSetting(ctx, "rate_limit_read", "not-a-number"); err != nil {
		t.Fatal(err)
	}
	if _, err := settings.New(ctx, db, nil); err == nil {
		t.Fatal("invalid stored setting accepted")
	}
}

func TestUpdateValidationAndPersistence(t *testing.T) {
	ctx := context.Background()
	db := openStore(t)
	policy, err := settings.New(ctx, db, nil)
	if err != nil {
		t.Fatal(err)
	}
	updated, err := policy.Update(ctx, settings.Patch{
		"rate_limit_send":       float64(250),
		"rate_limit_read":       "300",
		"delivery_max_age_days": float64(7),
	})
	if err != nil {
		t.Fatal(err)
	}
	if updated["rate_limit_send"] != 250 || updated["rate_limit_read"] != 300 ||
		updated["delivery_max_age_days"] != 7 || policy.Get("rate_limit_send") != 250 {
		t.Fatalf("updated = %+v", updated)
	}
	// Stored transaction persists.
	reloaded, err := settings.New(ctx, db, map[string]string{"rate_limit_send": "1"})
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Get("rate_limit_send") != 250 || reloaded.Get("delivery_max_age_days") != 7 {
		t.Fatal("updated settings did not persist")
	}

	badPatches := []settings.Patch{
		{},
		{"unknown_key": 1},
		{"rate_limit_send": 0},
		{"rate_limit_send": 100001},
		{"rate_limit_send": true},
		{"rate_limit_send": "nope"},
		{"rate_limit_send": 1.5},
		{"rate_limit_send": "1.5"},
		{"rate_limit_send": math.NaN()},
		{"rate_limit_send": math.Inf(1)},
		{"rate_limit_send": float64(20), "unknown_key": 1},
	}
	for i, patch := range badPatches {
		if _, err := policy.Update(ctx, patch); err == nil {
			t.Fatalf("bad patch %d accepted: %+v", i, patch)
		} else {
			wantInvalidSetting(t, err)
		}
	}
	// A failed multi-key patch writes nothing.
	if _, err := policy.Update(ctx, settings.Patch{"rate_limit_send": float64(123), "unknown_key": 1}); err == nil {
		t.Fatal("mixed patch accepted")
	}
	if policy.Get("rate_limit_send") != 250 {
		t.Fatalf("failed patch changed memory to %d", policy.Get("rate_limit_send"))
	}
}
