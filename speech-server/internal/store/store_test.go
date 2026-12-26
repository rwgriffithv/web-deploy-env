package store

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestDatabaseDirectoryModeHasNoWorldBits(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nested", "db")
	db, err := Open(filepath.Join(dir, "speech.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm&0o007 != 0 {
		t.Fatalf("database directory mode = %o has world bits", perm)
	}
}

func TestDatabaseFilesHaveNoWorldBitsWithUmask007(t *testing.T) {
	if os.Getenv("SPEECH_UMASK_HELPER") != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestDatabaseFilesHaveNoWorldBitsWithUmask007$")
		cmd.Env = append(os.Environ(), "SPEECH_UMASK_HELPER=1")
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("umask helper failed: %v\n%s", err, output)
		}
		return
	}
	syscall.Umask(0o007)
	dir := filepath.Join(t.TempDir(), "db")
	db, err := Open(filepath.Join(dir, "speech.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.SetSetting(context.Background(), "umask_mode_check", "1"); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o770 {
		t.Fatalf("database directory mode = %o, want 0770", perm)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm()&0o007 != 0 {
			t.Fatalf("sqlite file %s mode = %o has world bits", entry.Name(), info.Mode().Perm())
		}
		seen[entry.Name()] = true
	}
	for _, name := range []string{"speech.db", "speech.db-wal", "speech.db-shm"} {
		if !seen[name] {
			t.Fatalf("missing sqlite file %s in %v", name, entries)
		}
	}
}

func openTest(t *testing.T) *Store {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "db", "speech.db"))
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

func TestSchemaIsCurrentPhraseProfileShape(t *testing.T) {
	db := openTest(t)
	rows, err := db.db.Query(`SELECT name FROM pragma_table_info('phrase_profiles') ORDER BY cid`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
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
	for index := range want {
		if columns[index] != want[index] {
			t.Fatalf("columns = %v, want %v", columns, want)
		}
	}
	var sql string
	if err := db.db.QueryRow(
		`SELECT sql FROM sqlite_master WHERE type = 'table' AND name = 'phrase_profiles'`,
	).Scan(&sql); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sql, "STRICT") {
		t.Fatalf("phrase_profiles is not STRICT: %s", sql)
	}
}

func TestSeedIsOneTimeGate(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "speech.db")
	db, err := Open(path)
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

	// A second seed with different values is a no-op.
	seeded, err = db.Seed(ctx, map[string]string{"max_sessions": "9"}, testProfile())
	if err != nil || seeded {
		t.Fatalf("second seed = %v, %v", seeded, err)
	}
	stored, err := db.GetSetting(ctx, "max_sessions")
	if err != nil || stored == nil || *stored != "3" {
		t.Fatalf("stored max_sessions = %v, %v", stored, err)
	}

	// Deleting rows and restarting never resurrects them.
	if _, err := db.DeleteSetting(ctx, "max_sessions"); err != nil {
		t.Fatal(err)
	}
	if deleted, err := db.DeletePhraseProfile(ctx, "interrupt"); err != nil || !deleted {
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
	if _, err := db.db.Exec(`INSERT INTO schema_meta (id) VALUES (2)`); err == nil {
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
	if stored.Label != "Interrupt" || !stored.Enabled ||
		len(stored.Phrases) != 2 || stored.Phrases[0] != "stop" {
		t.Fatalf("stored = %+v", stored)
	}
	// Force a distinguishable timestamp before the update.
	if _, err := db.db.ExecContext(ctx,
		`UPDATE phrase_profiles SET updated_at = '2000-01-01T00:00:00.000Z' WHERE id = ?`, profile.ID,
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
	if err != nil || stored == nil {
		t.Fatalf("stored = %+v, %v", stored, err)
	}
	if stored.Label != "Changed" || stored.Enabled ||
		len(stored.Phrases) != 1 || stored.Phrases[0] != "pause" {
		t.Fatalf("stored = %+v", stored)
	}
	if stored.UpdatedAt == "2000-01-01T00:00:00.000Z" {
		t.Fatalf("updated_at was not refreshed: %q", stored.UpdatedAt)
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
	if err := db.UpsertPhraseProfile(ctx, *testProfile()); err != nil {
		t.Fatal(err)
	}
	if deleted, err := db.DeletePhraseProfile(ctx, "interrupt"); err != nil || !deleted {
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
	if profile.Label != "Interrupt" || !profile.Enabled ||
		len(profile.Phrases) != 2 || profile.Phrases[0] != "stop" {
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
