package config

import (
	"path/filepath"
	"testing"
)

func getenv(values map[string]string) func(string) string {
	return func(name string) string { return values[name] }
}

func TestLoadDefaults(t *testing.T) {
	cfg, err := Load(getenv(map[string]string{}))
	if err != nil {
		t.Fatal(err)
	}
	wd, _ := filepath.Abs(".")
	if cfg.Host != "0.0.0.0" || cfg.Port != 8082 || cfg.LogLevel != "info" {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
	if cfg.DataDir != filepath.Join(wd, "data", "auth") {
		t.Fatalf("data dir = %q", cfg.DataDir)
	}
	if cfg.DBPath != filepath.Join(wd, "data", "auth", "db", "auth.db") {
		t.Fatalf("db path = %q", cfg.DBPath)
	}
	if cfg.KeyDir != filepath.Join(wd, "data", "auth", "keys") {
		t.Fatalf("key dir = %q", cfg.KeyDir)
	}
	if cfg.Issuer != "http://auth:8082" {
		t.Fatalf("issuer = %q", cfg.Issuer)
	}
}

func TestIssuerAndKeyDir(t *testing.T) {
	cfg, err := Load(getenv(map[string]string{
		"AUTH_DATA_DIR": "/srv/auth",
		"AUTH_ISSUER":   " https://example.com/ ",
		"AUTH_KEY_DIR":  " /srv/auth/keys ",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Issuer != "https://example.com" {
		t.Fatalf("issuer = %q", cfg.Issuer)
	}
	if cfg.KeyDir != "/srv/auth/keys" {
		t.Fatalf("key dir = %q", cfg.KeyDir)
	}
}

func TestWhitespaceValues(t *testing.T) {
	cfg, err := Load(getenv(map[string]string{
		"AUTH_PORT":                   " 9091 ",
		"AUTH_HOST":                   " 127.0.0.1 ",
		"LOG_LEVEL":                   " DEBUG ",
		"AUTH_ACCESS_TTL_SECONDS":     " 3600 ",
		"AUTH_RATE_LIMIT_MAX_ENTRIES": " 250 ",
		"AUTH_PASSWORD_CONCURRENCY":   " 4 ",
		"AUTH_PASSWORD_QUEUE":         " 0 ",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Port != 9091 || cfg.Host != "127.0.0.1" || cfg.LogLevel != "debug" {
		t.Fatalf("unexpected values: %+v", cfg)
	}
	if got := cfg.SettingsSeeds["access_ttl_seconds"]; got != "3600" {
		t.Fatalf("settings seed = %q, want %q", got, "3600")
	}
	if got := cfg.SettingsSeeds["rate_limit_max_entries"]; got != "250" {
		t.Fatalf("rate-limit capacity seed = %q, want %q", got, "250")
	}
	if got := cfg.SettingsSeeds["password_concurrency"]; got != "4" {
		t.Fatalf("password concurrency seed = %q, want %q", got, "4")
	}
	if got := cfg.SettingsSeeds["password_queue"]; got != "0" {
		t.Fatalf("password queue seed = %q, want %q", got, "0")
	}
}

func TestInvalidPort(t *testing.T) {
	if _, err := Load(getenv(map[string]string{"AUTH_PORT": "not-a-port"})); err == nil {
		t.Fatal("expected an error")
	}
}

func TestInvalidLogLevel(t *testing.T) {
	if _, err := Load(getenv(map[string]string{"LOG_LEVEL": "verbose"})); err == nil {
		t.Fatal("expected an error")
	}
}

func TestInvalidIssuer(t *testing.T) {
	for name, issuer := range map[string]string{
		"relative":    "/auth",
		"path":        "https://example.com/auth",
		"query":       "https://example.com?x=1",
		"empty query": "https://example.com?",
		"fragment":    "https://example.com#x",
		"bad scheme":  "ftp://example.com",
		"userinfo":    "https://user:pass@example.com",
		"no host":     "https://",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Load(getenv(map[string]string{"AUTH_ISSUER": issuer})); err == nil {
				t.Fatalf("AUTH_ISSUER %q: expected an error", issuer)
			}
		})
	}
}
