package config

import (
	"path/filepath"
	"testing"
	"time"
)

func env(values map[string]string) Env {
	return func(name string) (string, bool) {
		value, ok := values[name]
		return value, ok
	}
}

func TestDefaults(t *testing.T) {
	cfg, err := Load(env(map[string]string{"SPEECH_PUBLIC_ORIGIN": "https://example.test"}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Host != "0.0.0.0" || cfg.Port != 8083 {
		t.Fatalf("listen = %s:%d", cfg.Host, cfg.Port)
	}
	if cfg.PublicOrigin != "https://example.test" {
		t.Fatalf("public origin = %q", cfg.PublicOrigin)
	}
	if cfg.AuthServiceURL != "http://auth:8082" ||
		cfg.AuthJWKSURL != "http://auth:8082/auth/api/v1/jwks.json" ||
		cfg.AuthAudience != "speech" {
		t.Fatalf("auth = %+v", cfg)
	}
	if cfg.DataDir != "/app/data/speech" || cfg.DBPath != "/app/data/speech/db/speech.db" {
		t.Fatalf("paths = %q, %q", cfg.DataDir, cfg.DBPath)
	}
	if cfg.KWSModelDir != "/app/models/kws" || cfg.ASRModelDir != "/app/models/asr" ||
		cfg.TTSModelDir != "/app/models/tts" {
		t.Fatalf("model dirs = %q %q %q", cfg.KWSModelDir, cfg.ASRModelDir, cfg.TTSModelDir)
	}
	if cfg.TTSVoiceID != "en_US-ljspeech-medium" || cfg.TTSThreads != 1 ||
		cfg.TTSMaxConcurrency != 1 || cfg.TTSQueueDepth != 2 ||
		cfg.TTSSentenceMaxChars != 300 ||
		cfg.TTSRequestTimeout != 120*time.Second ||
		cfg.TTSWriteIdleTimeout != 30*time.Second || cfg.TTSMaxBodyBytes != 32768 {
		t.Fatalf("tts = %+v", cfg)
	}
	if cfg.KWSMaxActivePaths != 4 || cfg.ASREndpointRule1 != 2400*time.Millisecond ||
		cfg.ASREndpointRule2 != 1200*time.Millisecond || cfg.ASREndpointRule3 != 20*time.Second ||
		cfg.ModelThreads != 1 {
		t.Fatalf("engine = %+v", cfg)
	}
	if cfg.LogLevel != "info" {
		t.Fatalf("log level = %q", cfg.LogLevel)
	}
	if cfg.ProfileSeed.ID != "interrupt" || cfg.ProfileSeed.Label != "Interrupt" ||
		cfg.ProfileSeed.Purpose != "interrupt" || cfg.ProfileSeed.Keywords != "stop,cancel" ||
		cfg.ProfileSeed.Match != "standalone" || cfg.ProfileSeed.Confirm != "asr" {
		t.Fatalf("profile seed = %+v", cfg.ProfileSeed)
	}
	for key, value := range cfg.SettingsSeeds {
		if value != "" {
			t.Fatalf("settings seed %s = %q, want empty", key, value)
		}
	}
}

func TestPublicOriginRequired(t *testing.T) {
	for name, values := range map[string]map[string]string{
		"missing": {},
		"empty":   {"SPEECH_PUBLIC_ORIGIN": "   "},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Load(env(values)); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestOriginValidation(t *testing.T) {
	for name, value := range map[string]string{
		"no scheme":   "example.test",
		"bad scheme":  "ftp://example.test",
		"with path":   "https://example.test/app",
		"with query":  "https://example.test?x=1",
		"with hash":   "https://example.test#x",
		"credentials": "https://user:pass@example.test",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Load(env(map[string]string{"SPEECH_PUBLIC_ORIGIN": value})); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
	cfg, err := Load(env(map[string]string{"SPEECH_PUBLIC_ORIGIN": " https://example.test/ "}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PublicOrigin != "https://example.test" {
		t.Fatalf("origin = %q", cfg.PublicOrigin)
	}
}

func TestJWKSDerivationAndOverride(t *testing.T) {
	cfg, err := Load(env(map[string]string{
		"SPEECH_PUBLIC_ORIGIN":    "https://example.test",
		"SPEECH_AUTH_SERVICE_URL": "http://auth.internal:9000",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AuthJWKSURL != "http://auth.internal:9000/auth/api/v1/jwks.json" {
		t.Fatalf("derived JWKS = %q", cfg.AuthJWKSURL)
	}

	cfg, err = Load(env(map[string]string{
		"SPEECH_PUBLIC_ORIGIN":    "https://example.test",
		"SPEECH_AUTH_SERVICE_URL": "http://auth.internal:9000",
		"SPEECH_AUTH_JWKS_URL":    "https://keys.example.test/jwks.json",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AuthJWKSURL != "https://keys.example.test/jwks.json" {
		t.Fatalf("overridden JWKS = %q", cfg.AuthJWKSURL)
	}
}

func TestDBPathContainment(t *testing.T) {
	base := t.TempDir()
	dataDir := filepath.Join(base, "speech")

	cfg, err := Load(env(map[string]string{
		"SPEECH_PUBLIC_ORIGIN": "https://example.test",
		"SPEECH_DATA_DIR":      dataDir,
		"SPEECH_DB_PATH":       filepath.Join(dataDir, "db", "speech.db"),
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DBPath != filepath.Join(dataDir, "db", "speech.db") {
		t.Fatalf("db path = %q", cfg.DBPath)
	}

	for name, dbPath := range map[string]string{
		"outside":        filepath.Join(base, "elsewhere", "speech.db"),
		"equal to dir":   dataDir,
		"parent":         filepath.Join(base, "speech.db"),
		"sibling prefix": filepath.Join(base, "speech-evil", "speech.db"),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Load(env(map[string]string{
				"SPEECH_PUBLIC_ORIGIN": "https://example.test",
				"SPEECH_DATA_DIR":      dataDir,
				"SPEECH_DB_PATH":       dbPath,
			})); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestInvalidValues(t *testing.T) {
	base := map[string]string{"SPEECH_PUBLIC_ORIGIN": "https://example.test"}
	for name, values := range map[string]map[string]string{
		"port-zero":             {"SPEECH_PORT": "0"},
		"port-too-large":        {"SPEECH_PORT": "70000"},
		"port-not-a-number":     {"SPEECH_PORT": "abc"},
		"auth-with-path":        {"SPEECH_AUTH_SERVICE_URL": "http://auth:8082/auth"},
		"auth-with-query":       {"SPEECH_AUTH_SERVICE_URL": "http://auth:8082?x=1"},
		"jwks-relative":         {"SPEECH_AUTH_JWKS_URL": "/jwks.json"},
		"jwks-with-credentials": {"SPEECH_AUTH_JWKS_URL": "http://user:pass@auth:8082/jwks.json"},
		"audience-invalid":      {"SPEECH_AUTH_AUDIENCE": "Speech Audience"},
		"tts-concurrency-two":   {"SPEECH_TTS_MAX_CONCURRENCY": "2"},
		"tts-concurrency-zero":  {"SPEECH_TTS_MAX_CONCURRENCY": "0"},
		"tts-threads-zero":      {"SPEECH_TTS_THREADS": "0"},
		"tts-queue-negative":    {"SPEECH_TTS_QUEUE_DEPTH": "-1"},
		"tts-queue-too-large":   {"SPEECH_TTS_QUEUE_DEPTH": "17"},
		"tts-sentence-zero":     {"SPEECH_TTS_SENTENCE_MAX_CHARS": "0"},
		"tts-timeout-zero":      {"SPEECH_TTS_REQUEST_TIMEOUT_SECONDS": "0"},
		"tts-write-idle-zero":   {"SPEECH_TTS_WRITE_IDLE_TIMEOUT_SECONDS": "0"},
		"tts-body-too-small":    {"SPEECH_TTS_MAX_BODY_BYTES": "1"},
		"kws-paths-zero":        {"SPEECH_KWS_MAX_ACTIVE_PATHS": "0"},
		"asr-rule1-negative":    {"SPEECH_ASR_ENDPOINT_RULE1_MS": "-1"},
		"asr-rule2-negative":    {"SPEECH_ASR_ENDPOINT_RULE2_MS": "-1"},
		"asr-rule3-negative":    {"SPEECH_ASR_ENDPOINT_RULE3_S": "-1"},
		"model-threads-zero":    {"SPEECH_MODEL_THREADS": "0"},
		"log-level-invalid":     {"SPEECH_LOG_LEVEL": "verbose"},
	} {
		t.Run(name, func(t *testing.T) {
			merged := map[string]string{}
			for key, value := range base {
				merged[key] = value
			}
			for key, value := range values {
				merged[key] = value
			}
			if _, err := Load(env(merged)); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestSettingsSeeds(t *testing.T) {
	cfg, err := Load(env(map[string]string{
		"SPEECH_PUBLIC_ORIGIN":              "https://example.test",
		"SPEECH_KWS_SCORE":                  " 4.5 ",
		"SPEECH_KWS_THRESHOLD":              "0.2",
		"SPEECH_KWS_CONFIRM_WINDOW_MS":      "900",
		"SPEECH_KWS_CONFIRM_SILENCE_MS":     "250",
		"SPEECH_KWS_CONFIRM_BUDGET_PER_10S": "5",
		"SPEECH_MAX_SESSIONS":               "8",
		"SPEECH_TTS_SPEED":                  "1.25",
		"SPEECH_TTS_MAX_CHARS":              "1200",
	}))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"kws_score":                  "4.5",
		"kws_threshold":              "0.2",
		"kws_confirm_window_ms":      "900",
		"kws_confirm_silence_ms":     "250",
		"kws_confirm_budget_per_10s": "5",
		"max_sessions":               "8",
		"tts_speed":                  "1.25",
		"tts_max_chars":              "1200",
	}
	for key, value := range want {
		if got := cfg.SettingsSeeds[key]; got != value {
			t.Fatalf("seed %s = %q, want %q", key, got, value)
		}
	}
}

func TestProfileKeywordsUnsetVersusEmpty(t *testing.T) {
	cfg, err := Load(env(map[string]string{"SPEECH_PUBLIC_ORIGIN": "https://example.test"}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ProfileSeed.Keywords != "stop,cancel" {
		t.Fatalf("unset keywords = %q, want the documented default", cfg.ProfileSeed.Keywords)
	}

	cfg, err = Load(env(map[string]string{
		"SPEECH_PUBLIC_ORIGIN":     "https://example.test",
		"SPEECH_KWS_SEED_KEYWORDS": "",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ProfileSeed.Keywords != "" {
		t.Fatalf("explicitly empty keywords = %q, want no profile", cfg.ProfileSeed.Keywords)
	}

	cfg, err = Load(env(map[string]string{
		"SPEECH_PUBLIC_ORIGIN":     "https://example.test",
		"SPEECH_KWS_SEED_KEYWORDS": "hey assistant",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ProfileSeed.Keywords != "hey assistant" {
		t.Fatalf("keywords = %q", cfg.ProfileSeed.Keywords)
	}
}

func TestExplicitValues(t *testing.T) {
	base := t.TempDir()
	cfg, err := Load(env(map[string]string{
		"SPEECH_PUBLIC_ORIGIN":       "https://example.test",
		"SPEECH_HOST":                "127.0.0.1",
		"SPEECH_PORT":                " 9091 ",
		"SPEECH_DATA_DIR":            filepath.Join(base, "data"),
		"SPEECH_DB_PATH":             filepath.Join(base, "data", "speech.db"),
		"SPEECH_API_TOKEN":           " token ",
		"SPEECH_AUTH_AUDIENCE":       "speech-custom",
		"SPEECH_KWS_MODEL_DIR":       "/models/kws",
		"SPEECH_ASR_MODEL_DIR":       "/models/asr",
		"SPEECH_TTS_MODEL_DIR":       "/models/tts",
		"SPEECH_TTS_VOICE_ID":        "voice-x",
		"SPEECH_TTS_THREADS":         "2",
		"SPEECH_TTS_MAX_CONCURRENCY": "1",
		"SPEECH_TTS_QUEUE_DEPTH":     "0",
		"SPEECH_LOG_LEVEL":           "DEBUG",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Host != "127.0.0.1" || cfg.Port != 9091 || cfg.APIToken != "token" ||
		cfg.AuthAudience != "speech-custom" || cfg.TTSVoiceID != "voice-x" ||
		cfg.TTSThreads != 2 || cfg.TTSQueueDepth != 0 || cfg.LogLevel != "debug" {
		t.Fatalf("explicit config = %+v", cfg)
	}
}
