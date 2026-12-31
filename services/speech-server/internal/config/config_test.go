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
	cfg, err := Load(env(map[string]string{"PUBLIC_ORIGIN": "https://example.test"}))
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
	if cfg.ASRModelDir != "/app/models/asr" || cfg.TTSModelDir != "/app/models/tts" {
		t.Fatalf("model dirs = %q %q", cfg.ASRModelDir, cfg.TTSModelDir)
	}
	if cfg.TTSVoiceID != "en_US-ljspeech-medium" || cfg.TTSThreads != 1 ||
		cfg.TTSMaxConcurrency != 1 || cfg.TTSQueueDepth != 2 ||
		cfg.TTSSentenceMaxChars != 300 ||
		cfg.TTSRequestTimeout != 120*time.Second ||
		cfg.TTSWriteIdleTimeout != 30*time.Second || cfg.TTSMaxBodyBytes != 32768 {
		t.Fatalf("tts = %+v", cfg)
	}
	if cfg.ASREndpointRule1 != 2400*time.Millisecond ||
		cfg.ASREndpointRule2 != 1200*time.Millisecond || cfg.ASREndpointRule3 != 20*time.Second ||
		cfg.ModelThreads != 1 {
		t.Fatalf("engine = %+v", cfg)
	}
	if cfg.LogLevel != "info" {
		t.Fatalf("log level = %q", cfg.LogLevel)
	}
	if cfg.ProfileSeed.ID != "interrupt" || cfg.ProfileSeed.Label != "Interrupt" ||
		cfg.ProfileSeed.Phrases != "stop,cancel" {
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
		"empty":   {"PUBLIC_ORIGIN": "   "},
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
			if _, err := Load(env(map[string]string{"PUBLIC_ORIGIN": value})); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
	cfg, err := Load(env(map[string]string{"PUBLIC_ORIGIN": " https://example.test/ "}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PublicOrigin != "https://example.test" {
		t.Fatalf("origin = %q", cfg.PublicOrigin)
	}

	for name, testCase := range map[string]struct {
		input string
		want  string
	}{
		"uppercase host and scheme": {"HTTPS://Example.TEST:443/", "https://example.test"},
		"default http port":         {"http://Example.TEST:80", "http://example.test"},
		"non-default port kept":     {"HTTPS://Example.TEST:8443/", "https://example.test:8443"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, err := Load(env(map[string]string{"PUBLIC_ORIGIN": testCase.input}))
			if err != nil {
				t.Fatal(err)
			}
			if cfg.PublicOrigin != testCase.want {
				t.Fatalf("origin = %q, want %q", cfg.PublicOrigin, testCase.want)
			}
		})
	}
}

func TestJWKSDerivationAndOverride(t *testing.T) {
	cfg, err := Load(env(map[string]string{
		"PUBLIC_ORIGIN":           "https://example.test",
		"SPEECH_AUTH_SERVICE_URL": "http://auth.internal:9000",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AuthJWKSURL != "http://auth.internal:9000/auth/api/v1/jwks.json" {
		t.Fatalf("derived JWKS = %q", cfg.AuthJWKSURL)
	}

	cfg, err = Load(env(map[string]string{
		"PUBLIC_ORIGIN":           "https://example.test",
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
		"PUBLIC_ORIGIN":   "https://example.test",
		"SPEECH_DATA_DIR": dataDir,
		"SPEECH_DB_PATH":  filepath.Join(dataDir, "db", "speech.db"),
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
				"PUBLIC_ORIGIN":   "https://example.test",
				"SPEECH_DATA_DIR": dataDir,
				"SPEECH_DB_PATH":  dbPath,
			})); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestInvalidValues(t *testing.T) {
	base := map[string]string{"PUBLIC_ORIGIN": "https://example.test"}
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
		"asr-rule1-negative":    {"SPEECH_ASR_ENDPOINT_RULE1_MS": "-1"},
		"asr-rule2-negative":    {"SPEECH_ASR_ENDPOINT_RULE2_MS": "-1"},
		"asr-rule3-negative":    {"SPEECH_ASR_ENDPOINT_RULE3_S": "-1"},
		"model-threads-zero":    {"SPEECH_MODEL_THREADS": "0"},
		"log-level-invalid":     {"LOG_LEVEL": "verbose"},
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
		"PUBLIC_ORIGIN":                              "https://example.test",
		"SPEECH_INTERRUPT_CONFIRM_WINDOW_MS":         " 900 ",
		"SPEECH_INTERRUPT_CONFIRM_SILENCE_MS":        "250",
		"SPEECH_INTERRUPT_CONFIRM_BUDGET_PER_10S":    "5",
		"SPEECH_INTERRUPT_RING_BUFFER_MS":            "3000",
		"SPEECH_MAX_SESSIONS":                        "8",
		"SPEECH_TTS_SPEED":                           "1.25",
		"SPEECH_TTS_MAX_CHARS":                       "1200",
		"SPEECH_TTS_MAX_REQUESTS":                    "80",
		"SPEECH_TTS_REQUESTS_PER_MINUTE_PER_SUBJECT": "20",
		"SPEECH_RATE_LIMIT_ASSETS_PER_IP":            "200",
		"SPEECH_RATE_LIMIT_RECOGNITION_PER_IP":       "25",
		"SPEECH_RATE_LIMIT_SYNTHESIS_PER_IP":         "50",
		"SPEECH_RATE_LIMIT_WINDOW_SECONDS":           "90",
		"SPEECH_RATE_LIMIT_MAX_ENTRIES":              "500",
		"SPEECH_TTS_REQUESTS_PER_MINUTE":             "999",
	}))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"interrupt_confirm_window_ms":         "900",
		"interrupt_confirm_silence_ms":        "250",
		"interrupt_confirm_budget_per_10s":    "5",
		"interrupt_ring_buffer_ms":            "3000",
		"max_sessions":                        "8",
		"tts_speed":                           "1.25",
		"tts_max_chars":                       "1200",
		"tts_max_requests":                    "80",
		"tts_requests_per_minute_per_subject": "20",
		"rate_limit_assets_per_ip":            "200",
		"rate_limit_recognition_per_ip":       "25",
		"rate_limit_synthesis_per_ip":         "50",
		"rate_limit_window_seconds":           "90",
		"rate_limit_max_entries":              "500",
	}
	for key, value := range want {
		if got := cfg.SettingsSeeds[key]; got != value {
			t.Fatalf("seed %s = %q, want %q", key, got, value)
		}
	}
	if _, ok := cfg.SettingsSeeds["tts_requests_per_minute"]; ok {
		t.Fatal("retired tts_requests_per_minute seed is still mapped")
	}
	if len(cfg.SettingsSeeds) != 22 {
		t.Fatalf("settings seeds = %d, want 22", len(cfg.SettingsSeeds))
	}
}

func TestProfilePhrasesUnsetVersusEmpty(t *testing.T) {
	cfg, err := Load(env(map[string]string{"PUBLIC_ORIGIN": "https://example.test"}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ProfileSeed.Phrases != "stop,cancel" {
		t.Fatalf("unset phrases = %q, want the documented default", cfg.ProfileSeed.Phrases)
	}

	cfg, err = Load(env(map[string]string{
		"PUBLIC_ORIGIN":                 "https://example.test",
		"SPEECH_INTERRUPT_SEED_PHRASES": "",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ProfileSeed.Phrases != "" {
		t.Fatalf("explicitly empty phrases = %q, want no profile", cfg.ProfileSeed.Phrases)
	}

	cfg, err = Load(env(map[string]string{
		"PUBLIC_ORIGIN":                 "https://example.test",
		"SPEECH_INTERRUPT_SEED_PHRASES": "hey assistant",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ProfileSeed.Phrases != "hey assistant" {
		t.Fatalf("phrases = %q", cfg.ProfileSeed.Phrases)
	}
}

func TestExplicitValues(t *testing.T) {
	base := t.TempDir()
	cfg, err := Load(env(map[string]string{
		"PUBLIC_ORIGIN":              "https://example.test",
		"SPEECH_HOST":                "127.0.0.1",
		"SPEECH_PORT":                " 9091 ",
		"SPEECH_DATA_DIR":            filepath.Join(base, "data"),
		"SPEECH_DB_PATH":             filepath.Join(base, "data", "speech.db"),
		"SPEECH_API_TOKEN":           " token ",
		"SPEECH_AUTH_AUDIENCE":       "speech-custom",
		"SPEECH_ASR_MODEL_DIR":       "/models/asr",
		"SPEECH_TTS_MODEL_DIR":       "/models/tts",
		"SPEECH_TTS_VOICE_ID":        "voice-x",
		"SPEECH_TTS_THREADS":         "2",
		"SPEECH_TTS_MAX_CONCURRENCY": "1",
		"SPEECH_TTS_QUEUE_DEPTH":     "0",
		"LOG_LEVEL":                  "DEBUG",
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
