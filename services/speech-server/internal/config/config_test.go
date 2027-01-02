package config

import (
	"strings"
	"testing"
	"time"
)

func env(values map[string]string) Env {
	return func(name string) (string, bool) {
		value, ok := values[name]
		return value, ok
	}
}

func baseSpeechEnv() map[string]string {
	return map[string]string{
		"DATABASE_URL":            "postgres://speech_app:pass@postgres:5432/speech?sslmode=disable",
		"PUBLIC_ORIGIN":           "https://example.test",
		"SPEECH_AUTH_SERVICE_URL": "http://auth:8082",
	}
}

func TestDefaults(t *testing.T) {
	cfg, err := Load(env(baseSpeechEnv()))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Host != "0.0.0.0" || cfg.Port != 8083 || cfg.PublicOrigin != "https://example.test" {
		t.Fatalf("base = %+v", cfg)
	}
	if cfg.AuthServiceURL != "http://auth:8082" || cfg.AuthAudience != "speech" {
		t.Fatalf("auth = %+v", cfg)
	}
	if cfg.ASRModelDir != "/app/models/asr" || cfg.TTSModelDir != "/app/models/tts" {
		t.Fatalf("models = %q %q", cfg.ASRModelDir, cfg.TTSModelDir)
	}
	if cfg.TTSRequestTimeout != 120*time.Second || cfg.TTSMaxBodyBytes != 32768 {
		t.Fatalf("tts = %+v", cfg)
	}
	if cfg.DatabaseMaxOpenConns != 8 || cfg.DatabaseMaxIdleConns != 2 || cfg.DatabaseLockMaxConns != 8 {
		t.Fatalf("db = %+v", cfg)
	}
}

func TestPhraseProfileSeedIsOptIn(t *testing.T) {
	cfg, err := Load(env(baseSpeechEnv()))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ProfileSeed.Phrases != "" {
		t.Fatalf("default phrase seed = %q, want empty", cfg.ProfileSeed.Phrases)
	}

	envs := baseSpeechEnv()
	envs["SPEECH_INTERRUPT_SEED_PHRASES"] = " stop, cancel "
	envs["SPEECH_INTERRUPT_SEED_PROFILE_ID"] = "custom"
	envs["SPEECH_INTERRUPT_SEED_PROFILE_LABEL"] = "Custom"
	cfg, err = Load(env(envs))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ProfileSeed.Phrases != "stop, cancel" ||
		cfg.ProfileSeed.ID != "custom" || cfg.ProfileSeed.Label != "Custom" {
		t.Fatalf("explicit phrase seed = %+v", cfg.ProfileSeed)
	}

	envs["SPEECH_INTERRUPT_SEED_PHRASES"] = "   "
	cfg, err = Load(env(envs))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ProfileSeed.Phrases != "" {
		t.Fatalf("blank phrase seed = %q, want empty", cfg.ProfileSeed.Phrases)
	}
}

func TestDatabaseURLRequired(t *testing.T) {
	envs := baseSpeechEnv()
	delete(envs, "DATABASE_URL")
	if _, err := Load(env(envs)); err == nil {
		t.Fatal("expected DATABASE_URL error")
	}
}

func TestAuthServiceURLRequired(t *testing.T) {
	envs := baseSpeechEnv()
	delete(envs, "SPEECH_AUTH_SERVICE_URL")
	if _, err := Load(env(envs)); err == nil || !strings.Contains(err.Error(), "SPEECH_AUTH_SERVICE_URL") {
		t.Fatalf("expected SPEECH_AUTH_SERVICE_URL error, got %v", err)
	}
}

func TestPublicOriginRequiredAndValidated(t *testing.T) {
	for _, value := range []string{"", "   ", "example.test", "ftp://example.test", "https://example.test/app"} {
		envs := baseSpeechEnv()
		if value == "" {
			delete(envs, "PUBLIC_ORIGIN")
		} else {
			envs["PUBLIC_ORIGIN"] = value
		}
		if _, err := Load(env(envs)); err == nil {
			t.Fatalf("expected error for PUBLIC_ORIGIN=%q", value)
		}
	}
}
