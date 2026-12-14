package settings

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/keywords"
	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/store"
)

func testConfig(t *testing.T, overrides map[string]string) config.Config {
	t.Helper()
	values := map[string]string{"SPEECH_PUBLIC_ORIGIN": "https://example.test"}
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
	db, err := store.Open(filepath.Join(t.TempDir(), "speech.db"))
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
	return policy
}

func raw(value string) json.RawMessage { return json.RawMessage(value) }

func TestSeedsEveryDefinition(t *testing.T) {
	policy := newSettings(t, openDB(t), nil)
	if got, want := len(policy.All()), len(definitions); got != want {
		t.Fatalf("settings = %d, definitions = %d", got, want)
	}
	if policy.Float("kws_score") != 3.0 || policy.Int("max_sessions") != 4 {
		t.Fatalf("defaults = %v", policy.All())
	}
}

func TestSeedsFromEnv(t *testing.T) {
	policy := newSettings(t, openDB(t), map[string]string{
		"SPEECH_KWS_SCORE":                "4.5",
		"SPEECH_MAX_SESSIONS":             "8",
		"SPEECH_MAX_SESSIONS_PER_SUBJECT": "3",
		"SPEECH_TTS_SPEED":                "1.25",
	})
	if policy.Float("kws_score") != 4.5 || policy.Int("max_sessions") != 8 ||
		policy.Int("max_sessions_per_subject") != 3 || policy.Float("tts_speed") != 1.25 {
		t.Fatalf("seeded = %v", policy.All())
	}
}

func TestOnlyFirstBootSeeds(t *testing.T) {
	db := openDB(t)
	first := newSettings(t, db, map[string]string{"SPEECH_KWS_SCORE": "4.5"})
	if first.Float("kws_score") != 4.5 {
		t.Fatalf("first boot = %v", first.All())
	}
	second := newSettings(t, db, map[string]string{"SPEECH_KWS_SCORE": "9"})
	if second.Float("kws_score") != 4.5 {
		t.Fatalf("second boot overwrote the seed: %v", second.All())
	}
}

func TestDeletedRowStaysDeleted(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	newSettings(t, db, nil)
	if _, err := db.DeleteSetting(ctx, "kws_score"); err != nil {
		t.Fatal(err)
	}
	policy := newSettings(t, db, map[string]string{"SPEECH_KWS_SCORE": "9"})
	// The missing row is the definition default in memory and is never
	// re-inserted.
	if policy.Float("kws_score") != 3.0 {
		t.Fatalf("kws_score = %v, want the default", policy.Float("kws_score"))
	}
	stored, err := db.GetSetting(ctx, "kws_score")
	if err != nil || stored != nil {
		t.Fatalf("deleted row resurrected: %v, %v", stored, err)
	}
}

func TestInvalidSeedFailsAtomically(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	cases := map[string]map[string]string{
		"not-a-number":   {"SPEECH_KWS_SCORE": "nope"},
		"out-of-range":   {"SPEECH_MAX_SESSIONS": "0"},
		"fractional-int": {"SPEECH_MAX_SESSIONS": "2.5"},
		"cross-field": {
			"SPEECH_KWS_CONFIRM_WINDOW_MS":  "200",
			"SPEECH_KWS_CONFIRM_SILENCE_MS": "300",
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

	updated, err := policy.Update(ctx, Patch{"kws_score": raw("5.5"), "max_sessions": raw("6")})
	if err != nil || updated["kws_score"] != 5.5 || updated["max_sessions"] != int64(6) {
		t.Fatalf("update = %v, %v", updated, err)
	}
	reloaded := newSettings(t, db, nil)
	if reloaded.Float("kws_score") != 5.5 || reloaded.Int("max_sessions") != 6 {
		t.Fatalf("reloaded = %v", reloaded.All())
	}

	for name, patch := range map[string]Patch{
		"unknown":        {"not_a_setting": raw("1")},
		"empty":          {},
		"wrong-type":     {"kws_score": raw(`"loud"`)},
		"out-of-range":   {"kws_score": raw("11")},
		"fractional-int": {"max_sessions": raw("2.5")},
		"cross-field":    {"max_sessions": raw("1"), "max_sessions_per_subject": raw("2")},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := policy.Update(ctx, patch); err == nil {
				t.Fatalf("expected rejection for %v", patch)
			}
		})
	}
	if policy.Float("kws_score") != 5.5 || policy.Int("max_sessions") != 6 {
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
		Key: "kws_threshold", Label: "KWS detection threshold",
		Type: KindFloat, Default: 0.1, Min: 0, Max: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"type":"float"`) ||
		!strings.Contains(string(encoded), `"default":0.1`) {
		t.Fatalf("float definition JSON = %s", encoded)
	}
}

func TestProfileFromSeed(t *testing.T) {
	profile, err := ProfileFromSeed(config.ProfileSeed{
		ID: "interrupt", Label: "Interrupt", Purpose: "interrupt",
		Keywords: "stop, cancel", Match: "standalone", Confirm: "asr",
	})
	if err != nil || profile == nil {
		t.Fatalf("profile = %+v, %v", profile, err)
	}
	if profile.ID != "interrupt" || !profile.Enabled || profile.Revision != 1 ||
		len(profile.Keywords) != 2 || profile.Keywords[1] != "cancel" {
		t.Fatalf("profile = %+v", profile)
	}

	empty, err := ProfileFromSeed(config.ProfileSeed{Keywords: " , "})
	if err != nil || empty != nil {
		t.Fatalf("empty seed = %+v, %v", empty, err)
	}

	valid := config.ProfileSeed{
		ID: "interrupt", Label: "Interrupt", Purpose: "interrupt",
		Keywords: "stop", Match: "standalone", Confirm: "asr",
	}
	for name, mutate := range map[string]func(*config.ProfileSeed){
		"bad-id":       func(s *config.ProfileSeed) { s.ID = "Interrupt!" },
		"empty-label":  func(s *config.ProfileSeed) { s.Label = " " },
		"bad-purpose":  func(s *config.ProfileSeed) { s.Purpose = "routing" },
		"bad-match":    func(s *config.ProfileSeed) { s.Match = "fuzzy" },
		"bad-confirm":  func(s *config.ProfileSeed) { s.Confirm = "always" },
		"bad-char":     func(s *config.ProfileSeed) { s.Keywords = "stop!" },
		"too-long":     func(s *config.ProfileSeed) { s.Keywords = strings.Repeat("a", 65) },
		"duplicate":    func(s *config.ProfileSeed) { s.Keywords = "stop,STOP" },
		"duplicate-id": func(s *config.ProfileSeed) { s.Keywords = "stop watch,stop-watch" },
		"too-many":     func(s *config.ProfileSeed) { s.Keywords = strings.TrimSuffix(strings.Repeat("a,", 33), ",") },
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
		ID: "interrupt", Label: "Interrupt", Purpose: "interrupt",
		Keywords: "stop, the music", Match: "standalone", Confirm: "asr",
	})
	if err != nil || profile == nil {
		t.Fatalf("profile = %+v, %v", profile, err)
	}
	if len(profile.Keywords) != 2 || profile.Keywords[0] != "stop" || profile.Keywords[1] != "the music" {
		t.Fatalf("keywords = %q", profile.Keywords)
	}
	for _, phrase := range profile.Keywords {
		if strings.Contains(phrase, ",") {
			t.Fatalf("seeded phrase %q contains the list separator", phrase)
		}
	}
}

func TestProfileFromSeedWrapsValidationError(t *testing.T) {
	_, err := ProfileFromSeed(config.ProfileSeed{
		ID: "interrupt", Label: "Interrupt", Purpose: "interrupt",
		Keywords: "stop watch,stop-watch", Match: "standalone", Confirm: "asr",
	})
	if !errors.Is(err, keywords.ErrInvalidProfile) {
		t.Fatalf("err = %v, want ErrInvalidProfile", err)
	}
	if !strings.Contains(err.Error(), `keyword profile seed "interrupt"`) {
		t.Fatalf("err = %v, want seed context", err)
	}
}
