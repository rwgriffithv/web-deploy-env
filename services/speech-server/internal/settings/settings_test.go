package settings

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/phrases"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/store"

	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/testdb"
)

func testConfig(t *testing.T, overrides map[string]string) config.Config {
	t.Helper()
	values := map[string]string{
		"PUBLIC_ORIGIN":           "https://example.test",
		"DATABASE_URL":            "postgres://speech_app:pass@postgres:5432/speech?sslmode=disable",
		"SPEECH_AUTH_SERVICE_URL": "http://auth:8082",
	}
	for key, value := range overrides {
		values[key] = value
	}
	cfg, err := config.Load(func(name string) (string, bool) {
		value, ok := values[name]
		return value, ok
	})
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func openDB(t *testing.T) *store.Store {
	t.Helper()
	db, err := store.Open(context.Background(), store.Options{URL: testdb.DSN(t)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func newSettings(t *testing.T, db *store.Store, overrides map[string]string) *Store {
	t.Helper()
	policy, err := New(context.Background(), db, testConfig(t, overrides))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(policy.Close)
	return policy
}

func raw(value string) json.RawMessage { return json.RawMessage(value) }

func TestSeedsEveryDefinition(t *testing.T) {
	policy := newSettings(t, openDB(t), nil)
	if got, want := len(policy.All()), len(definitions); got != want {
		t.Fatalf("settings = %d, definitions = %d", got, want)
	}
	if len(definitions) != 22 {
		t.Fatalf("definitions = %d, want 22", len(definitions))
	}
	if policy.Int("interrupt_confirm_window_ms") != 800 || policy.Int("max_sessions") != 4 {
		t.Fatalf("defaults = %v", policy.All())
	}
	for key, want := range map[string]int{
		"tts_max_requests":                    100,
		"tts_requests_per_minute_per_subject": 30,
		"rate_limit_assets_per_ip":            240,
		"rate_limit_recognition_per_ip":       30,
		"rate_limit_synthesis_per_ip":         60,
		"rate_limit_window_seconds":           60,
		"rate_limit_max_entries":              10000,
	} {
		if got := policy.Int(key); got != want {
			t.Fatalf("%s default = %d, want %d", key, got, want)
		}
	}
}

func TestSeedWithoutPhrasesCreatesNoProfile(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	newSettings(t, db, nil)
	profiles, err := db.ListPhraseProfiles(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(profiles) != 0 {
		t.Fatalf("profiles = %+v, want none without an explicit seed", profiles)
	}
}

func TestSeedsFromEnv(t *testing.T) {
	policy := newSettings(t, openDB(t), map[string]string{
		"SPEECH_INTERRUPT_CONFIRM_WINDOW_MS":         "1200",
		"SPEECH_MAX_SESSIONS":                        "8",
		"SPEECH_MAX_SESSIONS_PER_SUBJECT":            "3",
		"SPEECH_TTS_SPEED":                           "1.25",
		"SPEECH_TTS_MAX_REQUESTS":                    "80",
		"SPEECH_TTS_REQUESTS_PER_MINUTE_PER_SUBJECT": "20",
		"SPEECH_RATE_LIMIT_ASSETS_PER_IP":            "200",
		"SPEECH_RATE_LIMIT_RECOGNITION_PER_IP":       "25",
		"SPEECH_RATE_LIMIT_SYNTHESIS_PER_IP":         "50",
		"SPEECH_RATE_LIMIT_WINDOW_SECONDS":           "90",
		"SPEECH_RATE_LIMIT_MAX_ENTRIES":              "500",
	})
	if policy.Int("interrupt_confirm_window_ms") != 1200 || policy.Int("max_sessions") != 8 ||
		policy.Int("max_sessions_per_subject") != 3 || policy.Float("tts_speed") != 1.25 ||
		policy.Int("tts_max_requests") != 80 || policy.Int("tts_requests_per_minute_per_subject") != 20 ||
		policy.Int("rate_limit_assets_per_ip") != 200 || policy.Int("rate_limit_recognition_per_ip") != 25 ||
		policy.Int("rate_limit_synthesis_per_ip") != 50 || policy.Int("rate_limit_window_seconds") != 90 ||
		policy.Int("rate_limit_max_entries") != 500 {
		t.Fatalf("seeded = %v", policy.All())
	}
}

func TestOnlyFirstBootSeeds(t *testing.T) {
	db := openDB(t)
	first := newSettings(t, db, map[string]string{"SPEECH_INTERRUPT_CONFIRM_WINDOW_MS": "1200"})
	if first.Int("interrupt_confirm_window_ms") != 1200 {
		t.Fatalf("first boot = %v", first.All())
	}
	second := newSettings(t, db, map[string]string{"SPEECH_INTERRUPT_CONFIRM_WINDOW_MS": "900"})
	if second.Int("interrupt_confirm_window_ms") != 1200 {
		t.Fatalf("second boot overwrote the seed: %v", second.All())
	}
}

func TestStaleTTSSettingRowIsIgnored(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	newSettings(t, db, nil)
	// Old databases may retain the retired row; it stays inert and is never
	// read as a current definition or treated as an error.
	if err := db.SetSetting(ctx, "tts_requests_per_minute", "7"); err != nil {
		t.Fatal(err)
	}
	policy := newSettings(t, db, nil)
	if _, ok := policy.All()["tts_requests_per_minute"]; ok {
		t.Fatal("stale tts_requests_per_minute exposed in effective settings")
	}
	if policy.Int("tts_requests_per_minute_per_subject") != 30 {
		t.Fatalf("current subject rate = %d", policy.Int("tts_requests_per_minute_per_subject"))
	}
}

func TestDeletedRowStaysDeleted(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	newSettings(t, db, nil)
	if _, err := db.DeleteSetting(ctx, "interrupt_confirm_window_ms"); err != nil {
		t.Fatal(err)
	}
	policy := newSettings(t, db, map[string]string{"SPEECH_INTERRUPT_CONFIRM_WINDOW_MS": "900"})
	// The missing row is the definition default in memory and is never
	// re-inserted.
	if got := policy.Int("interrupt_confirm_window_ms"); got != 800 {
		t.Fatalf("interrupt_confirm_window_ms = %d, want the default", got)
	}
	stored, err := db.GetSetting(ctx, "interrupt_confirm_window_ms")
	if err != nil || stored != nil {
		t.Fatalf("deleted row resurrected: %v, %v", stored, err)
	}
}

func TestInvalidSeedFailsAtomically(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	cases := map[string]map[string]string{
		"not-a-number":   {"SPEECH_INTERRUPT_CONFIRM_WINDOW_MS": "nope"},
		"out-of-range":   {"SPEECH_MAX_SESSIONS": "0"},
		"fractional-int": {"SPEECH_MAX_SESSIONS": "2.5"},
		"cross-field": {
			"SPEECH_INTERRUPT_CONFIRM_WINDOW_MS":  "200",
			"SPEECH_INTERRUPT_CONFIRM_SILENCE_MS": "300",
		},
		"subject-cap": {
			"SPEECH_MAX_SESSIONS":             "2",
			"SPEECH_MAX_SESSIONS_PER_SUBJECT": "3",
		},
		"idle-over-session": {
			"SPEECH_IDLE_TIMEOUT_SECONDS": "3600",
			"SPEECH_MAX_SESSION_SECONDS":  "60",
		},
	}
	for name, overrides := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := New(ctx, db, testConfig(t, overrides)); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
	seeded, err := db.Seeded(ctx)
	if err != nil || seeded {
		t.Fatalf("a failed seed must not mark the database seeded: %v, %v", seeded, err)
	}
	all, err := db.AllSettings(ctx)
	if err != nil || len(all) != 0 {
		t.Fatalf("a failed seed wrote rows: %v, %v", all, err)
	}
}

func TestInvalidStoredValueFails(t *testing.T) {
	ctx := context.Background()
	for name, value := range map[string]string{
		"not-a-number": "nope",
		"out-of-range": "999",
		"fractional":   "2.5",
	} {
		t.Run(name, func(t *testing.T) {
			db := openDB(t)
			newSettings(t, db, nil)
			if err := db.SetSetting(ctx, "max_sessions", value); err != nil {
				t.Fatal(err)
			}
			if _, err := New(ctx, db, testConfig(t, nil)); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestUpdateValidatesAndPersists(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	policy := newSettings(t, db, nil)

	updated, err := policy.Update(ctx, Patch{"interrupt_confirm_window_ms": raw("1200"), "max_sessions": raw("6")})
	if err != nil || updated["interrupt_confirm_window_ms"] != int64(1200) || updated["max_sessions"] != int64(6) {
		t.Fatalf("update = %v, %v", updated, err)
	}
	reloaded := newSettings(t, db, nil)
	if reloaded.Int("interrupt_confirm_window_ms") != 1200 || reloaded.Int("max_sessions") != 6 {
		t.Fatalf("reloaded = %v", reloaded.All())
	}

	for name, patch := range map[string]Patch{
		"unknown":        {"not_a_setting": raw("1")},
		"empty":          {},
		"wrong-type":     {"interrupt_confirm_window_ms": raw(`"loud"`)},
		"out-of-range":   {"interrupt_confirm_window_ms": raw("11")},
		"fractional-int": {"max_sessions": raw("2.5")},
		"cross-field":    {"max_sessions": raw("1"), "max_sessions_per_subject": raw("2")},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := policy.Update(ctx, patch); err == nil {
				t.Fatalf("expected rejection for %v", patch)
			}
		})
	}
	if policy.Int("interrupt_confirm_window_ms") != 1200 || policy.Int("max_sessions") != 6 {
		t.Fatal("a rejected update changed a value")
	}
}

func TestUpdateAcceptsNumericString(t *testing.T) {
	policy := newSettings(t, openDB(t), nil)
	updated, err := policy.Update(context.Background(), Patch{"max_sessions": raw(`"7"`)})
	if err != nil || updated["max_sessions"] != int64(7) {
		t.Fatalf("update = %v, %v", updated, err)
	}
}

func TestDefinitionsJSON(t *testing.T) {
	encoded, err := json.Marshal(Definition{
		Key: "max_sessions", Label: "Maximum recognition sessions",
		Type: KindInt, Default: 4, Min: 1, Max: 64,
	})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"key":"max_sessions","label":"Maximum recognition sessions","type":"int","default":4,"min":1,"max":64}`
	if string(encoded) != want {
		t.Fatalf("definition JSON = %s, want %s", encoded, want)
	}
	encoded, err = json.Marshal(Definition{
		Key: "tts_speed", Label: "TTS speaking speed",
		Type: KindFloat, Default: 1.0, Min: 0.5, Max: 2.0,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"type":"float"`) ||
		!strings.Contains(string(encoded), `"default":1`) {
		t.Fatalf("float definition JSON = %s", encoded)
	}
}

func TestProfileFromSeed(t *testing.T) {
	profile, err := ProfileFromSeed(config.ProfileSeed{
		ID: "interrupt", Label: "Interrupt",
		Phrases: "stop, cancel",
	})
	if err != nil || profile == nil {
		t.Fatalf("profile = %+v, %v", profile, err)
	}
	if profile.ID != "interrupt" || !profile.Enabled ||
		len(profile.Phrases) != 2 || profile.Phrases[1] != "cancel" {
		t.Fatalf("profile = %+v", profile)
	}

	empty, err := ProfileFromSeed(config.ProfileSeed{Phrases: " , "})
	if err != nil || empty != nil {
		t.Fatalf("empty seed = %+v, %v", empty, err)
	}

	valid := config.ProfileSeed{
		ID: "interrupt", Label: "Interrupt",
		Phrases: "stop",
	}
	for name, mutate := range map[string]func(*config.ProfileSeed){
		"bad-id":       func(s *config.ProfileSeed) { s.ID = "Interrupt!" },
		"empty-label":  func(s *config.ProfileSeed) { s.Label = " " },
		"bad-char":     func(s *config.ProfileSeed) { s.Phrases = "stop!" },
		"too-long":     func(s *config.ProfileSeed) { s.Phrases = strings.Repeat("a", 65) },
		"duplicate":    func(s *config.ProfileSeed) { s.Phrases = "stop,STOP" },
		"duplicate-id": func(s *config.ProfileSeed) { s.Phrases = "stop watch,stop-watch" },
		"too-many":     func(s *config.ProfileSeed) { s.Phrases = strings.TrimSuffix(strings.Repeat("a,", 33), ",") },
	} {
		t.Run(name, func(t *testing.T) {
			seed := valid
			mutate(&seed)
			if _, err := ProfileFromSeed(seed); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestProfileFromSeedCommaSeparatesPhrases(t *testing.T) {
	profile, err := ProfileFromSeed(config.ProfileSeed{
		ID: "interrupt", Label: "Interrupt",
		Phrases: "stop, the music",
	})
	if err != nil || profile == nil {
		t.Fatalf("profile = %+v, %v", profile, err)
	}
	if len(profile.Phrases) != 2 || profile.Phrases[0] != "stop" || profile.Phrases[1] != "the music" {
		t.Fatalf("phrases = %q", profile.Phrases)
	}
	for _, phrase := range profile.Phrases {
		if strings.Contains(phrase, ",") {
			t.Fatalf("seeded phrase %q contains the list separator", phrase)
		}
	}
}

func TestProfileFromSeedWrapsValidationError(t *testing.T) {
	_, err := ProfileFromSeed(config.ProfileSeed{
		ID: "interrupt", Label: "Interrupt",
		Phrases: "stop watch,stop-watch",
	})
	if !errors.Is(err, phrases.ErrInvalidProfile) {
		t.Fatalf("err = %v, want ErrInvalidProfile", err)
	}
	if !strings.Contains(err.Error(), `phrase profile seed "interrupt"`) {
		t.Fatalf("err = %v, want seed context", err)
	}
}
