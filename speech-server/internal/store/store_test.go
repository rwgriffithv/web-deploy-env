package store

import (
	"context"
	"path/filepath"
	"testing"
)

func openTest(t *testing.T) *Store {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "db", "speech.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func testProfile() *KeywordProfile {
	return &KeywordProfile{
		ID:       "interrupt",
		Label:    "Interrupt",
		Purpose:  "interrupt",
		Match:    "standalone",
		Confirm:  "asr",
		Enabled:  true,
		Keywords: []string{"stop", "cancel"},
		Revision: 1,
	}
}

func TestOpenSelfInitializes(t *testing.T) {
	db := openTest(t)
	ctx := context.Background()

	meta, err := db.SchemaMeta(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if meta.Version != SchemaVersion || meta.SeededAt != "" {
		t.Fatalf("schema meta = %+v", meta)
	}
	seeded, err := db.Seeded(ctx)
	if err != nil || seeded {
		t.Fatalf("seeded = %v, %v", seeded, err)
	}
	if !db.Ping(ctx) {
		t.Fatal("ping failed")
	}

	var journal string
	if err := db.db.QueryRow("PRAGMA journal_mode").Scan(&journal); err != nil {
		t.Fatal(err)
	}
	if journal != "wal" {
		t.Fatalf("journal mode = %q, want wal", journal)
	}
	var synchronous int
	if err := db.db.QueryRow("PRAGMA synchronous").Scan(&synchronous); err != nil {
		t.Fatal(err)
	}
	if synchronous != 1 {
		t.Fatalf("synchronous = %d, want 1 (NORMAL)", synchronous)
	}
	var busyTimeout int
	if err := db.db.QueryRow("PRAGMA busy_timeout").Scan(&busyTimeout); err != nil {
		t.Fatal(err)
	}
	if busyTimeout != 5000 {
		t.Fatalf("busy timeout = %d", busyTimeout)
	}
}

func TestSeedIsOneTimeGate(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "speech.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}

	seeded, err := db.Seed(ctx, map[string]string{"kws_score": "3"}, testProfile())
	if err != nil || !seeded {
		t.Fatalf("first seed = %v, %v", seeded, err)
	}
	meta, err := db.SchemaMeta(ctx)
	if err != nil || meta.SeededAt == "" {
		t.Fatalf("seeded_at = %q, %v", meta.SeededAt, err)
	}

	// A second seed with different values is a no-op.
	seeded, err = db.Seed(ctx, map[string]string{"kws_score": "9"}, testProfile())
	if err != nil || seeded {
		t.Fatalf("second seed = %v, %v", seeded, err)
	}
	stored, err := db.GetSetting(ctx, "kws_score")
	if err != nil || stored == nil || *stored != "3" {
		t.Fatalf("stored kws_score = %v, %v", stored, err)
	}

	// Deleting rows and restarting never resurrects them.
	if _, err := db.DeleteSetting(ctx, "kws_score"); err != nil {
		t.Fatal(err)
	}
	if deleted, err := db.DeleteKeywordProfile(ctx, "interrupt"); err != nil || !deleted {
		t.Fatalf("delete profile = %v, %v", deleted, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	seeded, err = db.Seed(ctx, map[string]string{"kws_score": "3"}, testProfile())
	if err != nil || seeded {
		t.Fatalf("seed after restart = %v, %v", seeded, err)
	}
	stored, err = db.GetSetting(ctx, "kws_score")
	if err != nil || stored != nil {
		t.Fatalf("deleted setting resurrected: %v, %v", stored, err)
	}
	profile, err := db.KeywordProfile(ctx, "interrupt")
	if err != nil || profile != nil {
		t.Fatalf("deleted profile resurrected: %+v, %v", profile, err)
	}
}

func TestSeedWithoutProfile(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	seeded, err := db.Seed(ctx, map[string]string{"kws_score": "3"}, nil)
	if err != nil || !seeded {
		t.Fatalf("seed = %v, %v", seeded, err)
	}
	profiles, err := db.ListKeywordProfiles(ctx)
	if err != nil || len(profiles) != 0 {
		t.Fatalf("profiles = %+v, %v", profiles, err)
	}
}

func TestSchemaMetaIsSingleRow(t *testing.T) {
	db := openTest(t)
	if _, err := db.db.Exec(`INSERT INTO schema_meta (id, version) VALUES (2, 1)`); err == nil {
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

func TestUpsertKeywordProfileIncrementsRevision(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)

	profile := testProfile()
	revision, err := db.UpsertKeywordProfile(ctx, *profile)
	if err != nil || revision != 1 {
		t.Fatalf("insert revision = %d, %v", revision, err)
	}
	stored, err := db.KeywordProfile(ctx, profile.ID)
	if err != nil || stored == nil || stored.Revision != 1 {
		t.Fatalf("stored = %+v, %v", stored, err)
	}
	// Force a distinguishable timestamp before the update.
	if _, err := db.db.ExecContext(ctx,
		`UPDATE keyword_profiles SET updated_at = '2000-01-01T00:00:00.000Z' WHERE id = ?`, profile.ID,
	); err != nil {
		t.Fatal(err)
	}

	profile.Label = "Changed"
	profile.Keywords = []string{"pause"}
	profile.Enabled = false
	revision, err = db.UpsertKeywordProfile(ctx, *profile)
	if err != nil || revision != 2 {
		t.Fatalf("update revision = %d, %v", revision, err)
	}
	stored, err = db.KeywordProfile(ctx, profile.ID)
	if err != nil || stored == nil {
		t.Fatalf("stored = %+v, %v", stored, err)
	}
	if stored.Revision != 2 || stored.Label != "Changed" || stored.Enabled ||
		len(stored.Keywords) != 1 || stored.Keywords[0] != "pause" {
		t.Fatalf("stored = %+v", stored)
	}
	if stored.UpdatedAt == "2000-01-01T00:00:00.000Z" {
		t.Fatalf("updated_at was not refreshed: %q", stored.UpdatedAt)
	}

	// A third upsert keeps counting from the stored revision.
	revision, err = db.UpsertKeywordProfile(ctx, *profile)
	if err != nil || revision != 3 {
		t.Fatalf("third revision = %d, %v", revision, err)
	}
}

func TestBumpKeywordProfileRevision(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	if _, err := db.UpsertKeywordProfile(ctx, *testProfile()); err != nil {
		t.Fatal(err)
	}
	revision, err := db.BumpKeywordProfileRevision(ctx, "interrupt")
	if err != nil || revision != 2 {
		t.Fatalf("bump = %d, %v", revision, err)
	}
	stored, err := db.KeywordProfile(ctx, "interrupt")
	if err != nil || stored == nil || stored.Revision != 2 {
		t.Fatalf("stored = %+v, %v", stored, err)
	}
	if stored.Label != "Interrupt" || len(stored.Keywords) != 2 {
		t.Fatalf("bump changed content: %+v", stored)
	}
	if _, err := db.BumpKeywordProfileRevision(ctx, "missing"); err == nil {
		t.Fatal("expected an error for a missing profile")
	}
}

func TestUpsertDoesNotBypassSeedGate(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "speech.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Seed(ctx, nil, testProfile()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.UpsertKeywordProfile(ctx, *testProfile()); err != nil {
		t.Fatal(err)
	}
	if deleted, err := db.DeleteKeywordProfile(ctx, "interrupt"); err != nil || !deleted {
		t.Fatalf("delete = %v, %v", deleted, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	seeded, err := db.Seed(ctx, nil, testProfile())
	if err != nil || seeded {
		t.Fatalf("seed after restart = %v, %v", seeded, err)
	}
	if profile, err := db.KeywordProfile(ctx, "interrupt"); err != nil || profile != nil {
		t.Fatalf("deleted profile resurrected: %+v, %v", profile, err)
	}
}

func TestKeywordProfileRoundTrip(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	if _, err := db.Seed(ctx, nil, testProfile()); err != nil {
		t.Fatal(err)
	}
	profile, err := db.KeywordProfile(ctx, "interrupt")
	if err != nil || profile == nil {
		t.Fatalf("profile = %+v, %v", profile, err)
	}
	if profile.Label != "Interrupt" || !profile.Enabled || profile.Revision != 1 ||
		len(profile.Keywords) != 2 || profile.Keywords[0] != "stop" {
		t.Fatalf("profile = %+v", profile)
	}
	if profile.UpdatedAt == "" {
		t.Fatal("updated_at is empty")
	}
	profiles, err := db.ListKeywordProfiles(ctx)
	if err != nil || len(profiles) != 1 {
		t.Fatalf("profiles = %+v, %v", profiles, err)
	}
	if missing, err := db.KeywordProfile(ctx, "missing"); err != nil || missing != nil {
		t.Fatalf("missing profile = %+v, %v", missing, err)
	}
}
