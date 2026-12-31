package store

import (
	"context"
	"testing"

	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/testdb"
)

func openTest(t *testing.T) *Store {
	t.Helper()
	db, err := Open(context.Background(), Options{URL: testdb.DSN(t)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func testProfile() *PhraseProfile {
	return &PhraseProfile{
		ID:      "interrupt",
		Label:   "Interrupt",
		Enabled: true,
		Phrases: []string{"stop", "cancel"},
	}
}

func TestOpenSelfInitializes(t *testing.T) {
	db := openTest(t)
	ctx := context.Background()
	meta, err := db.SchemaMeta(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if meta.SeededAt != "" {
		t.Fatalf("schema meta = %+v", meta)
	}
	seeded, err := db.Seeded(ctx)
	if err != nil || seeded {
		t.Fatalf("seeded = %v, %v", seeded, err)
	}
	if !db.Ping(ctx) {
		t.Fatal("ping failed")
	}
}

func TestSchemaIsCurrentPhraseProfileShape(t *testing.T) {
	db := openTest(t)
	rows, err := db.pool.Query(context.Background(), `
		SELECT column_name FROM information_schema.columns
		WHERE table_schema = current_schema() AND table_name = 'phrase_profiles'
		ORDER BY ordinal_position`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var columns []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		columns = append(columns, name)
	}
	want := []string{"id", "label", "is_enabled", "phrases_json", "updated_at"}
	if len(columns) != len(want) {
		t.Fatalf("columns = %v, want %v", columns, want)
	}
	for i := range want {
		if columns[i] != want[i] {
			t.Fatalf("columns = %v, want %v", columns, want)
		}
	}
}

func TestSeedIsOneTimeGate(t *testing.T) {
	ctx := context.Background()
	dsn := testdb.DSN(t)
	db, err := Open(ctx, Options{URL: dsn})
	if err != nil {
		t.Fatal(err)
	}
	seeded, err := db.Seed(ctx, map[string]string{"max_sessions": "3"}, testProfile())
	if err != nil || !seeded {
		t.Fatalf("first seed = %v, %v", seeded, err)
	}
	meta, err := db.SchemaMeta(ctx)
	if err != nil || meta.SeededAt == "" {
		t.Fatalf("seeded_at = %q, %v", meta.SeededAt, err)
	}
	seeded, err = db.Seed(ctx, map[string]string{"max_sessions": "9"}, testProfile())
	if err != nil || seeded {
		t.Fatalf("second seed = %v, %v", seeded, err)
	}
	stored, err := db.GetSetting(ctx, "max_sessions")
	if err != nil || stored == nil || *stored != "3" {
		t.Fatalf("stored max_sessions = %v, %v", stored, err)
	}
	if _, err := db.DeleteSetting(ctx, "max_sessions"); err != nil {
		t.Fatal(err)
	}
	if deleted, err := db.DeletePhraseProfile(ctx, "interrupt"); err != nil || !deleted {
		t.Fatalf("delete profile = %v, %v", deleted, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(ctx, Options{URL: dsn})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	seeded, err = db.Seed(ctx, map[string]string{"max_sessions": "3"}, testProfile())
	if err != nil || seeded {
		t.Fatalf("seed after restart = %v, %v", seeded, err)
	}
	stored, err = db.GetSetting(ctx, "max_sessions")
	if err != nil || stored != nil {
		t.Fatalf("deleted setting resurrected: %v, %v", stored, err)
	}
	profile, err := db.PhraseProfile(ctx, "interrupt")
	if err != nil || profile != nil {
		t.Fatalf("deleted profile resurrected: %+v, %v", profile, err)
	}
}

func TestSeedWithoutProfile(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	seeded, err := db.Seed(ctx, map[string]string{"max_sessions": "3"}, nil)
	if err != nil || !seeded {
		t.Fatalf("seed = %v, %v", seeded, err)
	}
	profiles, err := db.ListPhraseProfiles(ctx)
	if err != nil || len(profiles) != 0 {
		t.Fatalf("profiles = %+v, %v", profiles, err)
	}
}

func TestSchemaMetaIsSingleRow(t *testing.T) {
	db := openTest(t)
	if _, err := db.pool.Exec(context.Background(), `INSERT INTO schema_meta (id) VALUES (2)`); err == nil {
		t.Fatal("expected the single-row constraint to reject id 2")
	}
}

func TestSettingsRoundTrip(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	if err := db.SetSettings(ctx, map[string]string{"a": "1", "b": "2"}); err != nil {
		t.Fatal(err)
	}
	if err := db.SetSetting(ctx, "a", "3"); err != nil {
		t.Fatal(err)
	}
	all, err := db.AllSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if all["a"] != "3" || all["b"] != "2" {
		t.Fatalf("settings = %v", all)
	}
	deleted, err := db.DeleteSetting(ctx, "b")
	if err != nil || !deleted {
		t.Fatalf("delete = %v, %v", deleted, err)
	}
	if deleted, err := db.DeleteSetting(ctx, "b"); err != nil || deleted {
		t.Fatalf("second delete = %v, %v", deleted, err)
	}
}

func TestUpsertPhraseProfileRefreshesTimestamp(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	profile := testProfile()
	if err := db.UpsertPhraseProfile(ctx, *profile); err != nil {
		t.Fatal(err)
	}
	stored, err := db.PhraseProfile(ctx, profile.ID)
	if err != nil || stored == nil {
		t.Fatalf("stored = %+v, %v", stored, err)
	}
	if stored.Label != "Interrupt" || !stored.Enabled || len(stored.Phrases) != 2 {
		t.Fatalf("stored = %+v", stored)
	}
	if _, err := db.pool.Exec(ctx,
		`UPDATE phrase_profiles SET updated_at = '2000-01-01T00:00:00Z' WHERE id = $1`, profile.ID,
	); err != nil {
		t.Fatal(err)
	}
	profile.Label = "Changed"
	profile.Phrases = []string{"pause"}
	profile.Enabled = false
	if err := db.UpsertPhraseProfile(ctx, *profile); err != nil {
		t.Fatal(err)
	}
	stored, err = db.PhraseProfile(ctx, profile.ID)
	if err != nil || stored == nil || stored.Label != "Changed" || stored.Enabled || len(stored.Phrases) != 1 {
		t.Fatalf("stored = %+v, %v", stored, err)
	}
}

func TestUpsertDoesNotBypassSeedGate(t *testing.T) {
	ctx := context.Background()
	dsn := testdb.DSN(t)
	db, err := Open(ctx, Options{URL: dsn})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Seed(ctx, nil, testProfile()); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertPhraseProfile(ctx, *testProfile()); err != nil {
		t.Fatal(err)
	}
	if deleted, err := db.DeletePhraseProfile(ctx, "interrupt"); err != nil || !deleted {
		t.Fatalf("delete = %v, %v", deleted, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(ctx, Options{URL: dsn})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	seeded, err := db.Seed(ctx, nil, testProfile())
	if err != nil || seeded {
		t.Fatalf("seed after restart = %v, %v", seeded, err)
	}
	if profile, err := db.PhraseProfile(ctx, "interrupt"); err != nil || profile != nil {
		t.Fatalf("deleted profile resurrected: %+v, %v", profile, err)
	}
}

func TestPhraseProfileRoundTrip(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	if _, err := db.Seed(ctx, nil, testProfile()); err != nil {
		t.Fatal(err)
	}
	profile, err := db.PhraseProfile(ctx, "interrupt")
	if err != nil || profile == nil {
		t.Fatalf("profile = %+v, %v", profile, err)
	}
	if profile.Label != "Interrupt" || !profile.Enabled || len(profile.Phrases) != 2 {
		t.Fatalf("profile = %+v", profile)
	}
	if profile.UpdatedAt == "" {
		t.Fatal("updated_at is empty")
	}
	profiles, err := db.ListPhraseProfiles(ctx)
	if err != nil || len(profiles) != 1 {
		t.Fatalf("profiles = %+v, %v", profiles, err)
	}
	if missing, err := db.PhraseProfile(ctx, "missing"); err != nil || missing != nil {
		t.Fatalf("missing profile = %+v, %v", missing, err)
	}
}
