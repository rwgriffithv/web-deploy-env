package config

import (
	"path/filepath"
	"testing"
)

func getenv(values map[string]string) func(string) string {
	return func(name string) string { return values[name] }
}

func baseAuthEnv() map[string]string {
	return map[string]string{
		"DATABASE_URL": "postgres://auth_app:pass@postgres:5432/auth?sslmode=disable",
		"AUTH_KEY_DIR": "./keys",
		"AUTH_ISSUER":  "https://auth.test",
	}
}

func TestLoadDefaults(t *testing.T) {
	cfg, err := Load(getenv(baseAuthEnv()))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Host != "0.0.0.0" || cfg.Port != 8082 || cfg.LogLevel != "info" {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
	if cfg.DatabaseURL == "" || cfg.DatabaseMaxOpenConns != 8 || cfg.DatabaseMaxIdleConns != 2 || cfg.DatabaseLockMaxConns != 8 {
		t.Fatalf("database defaults = %+v", cfg)
	}
	if cfg.Issuer != "https://auth.test" || !filepath.IsAbs(cfg.KeyDir) {
		t.Fatalf("issuer/keydir = %q %q", cfg.Issuer, cfg.KeyDir)
	}
}

func TestDatabaseURLRequired(t *testing.T) {
	env := baseAuthEnv()
	delete(env, "DATABASE_URL")
	if _, err := Load(getenv(env)); err == nil {
		t.Fatal("expected DATABASE_URL error")
	}
}

func TestIssuerRequired(t *testing.T) {
	for _, value := range []string{"", "   "} {
		env := baseAuthEnv()
		env["AUTH_ISSUER"] = value
		if _, err := Load(getenv(env)); err == nil {
			t.Fatalf("expected AUTH_ISSUER error for %q", value)
		}
	}
	env := baseAuthEnv()
	delete(env, "AUTH_ISSUER")
	if _, err := Load(getenv(env)); err == nil {
		t.Fatal("expected AUTH_ISSUER error when unset")
	}
}

func TestIssuerCanonicalOrigin(t *testing.T) {
	for _, value := range []string{
		"HTTPS://Example.TEST/",
		"https://example.test:443",
		"https://example.test",
	} {
		env := baseAuthEnv()
		env["AUTH_ISSUER"] = value
		cfg, err := Load(getenv(env))
		if err != nil {
			t.Fatalf("AUTH_ISSUER=%q: %v", value, err)
		}
		if cfg.Issuer != "https://example.test" {
			t.Fatalf("AUTH_ISSUER=%q normalized to %q", value, cfg.Issuer)
		}
	}
}

func TestLoadValues(t *testing.T) {
	env := baseAuthEnv()
	env["AUTH_PORT"] = " 9091 "
	env["AUTH_HOST"] = " 127.0.0.1 "
	env["LOG_LEVEL"] = " DEBUG "
	env["AUTH_ACCESS_TTL_SECONDS"] = " 3600 "
	env["AUTH_RATE_LIMIT_MAX_ENTRIES"] = " 250 "
	env["DATABASE_MAX_OPEN_CONNS"] = "12"
	cfg, err := Load(getenv(env))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Port != 9091 || cfg.Host != "127.0.0.1" || cfg.LogLevel != "debug" || cfg.DatabaseMaxOpenConns != 12 {
		t.Fatalf("unexpected values: %+v", cfg)
	}
	if cfg.SettingsSeeds["access_ttl_seconds"] != "3600" || cfg.SettingsSeeds["rate_limit_max_entries"] != "250" {
		t.Fatalf("settings seeds = %+v", cfg.SettingsSeeds)
	}
}

func TestInvalidValues(t *testing.T) {
	cases := []map[string]string{
		{"AUTH_PORT": "not-a-port"},
		{"LOG_LEVEL": "verbose"},
		{"DATABASE_MAX_OPEN_CONNS": "0"},
		{"AUTH_ISSUER": ""},
		{"AUTH_ISSUER": "/auth"},
		{"AUTH_ISSUER": "https://example.com/auth"},
		{"AUTH_ISSUER": "ftp://example.com"},
		{"AUTH_ISSUER": "https://example.com?query"},
		{"AUTH_ISSUER": "https://user:pass@example.com"},
	}
	for _, overrides := range cases {
		env := baseAuthEnv()
		for k, v := range overrides {
			env[k] = v
		}
		if _, err := Load(getenv(env)); err == nil {
			t.Fatalf("expected error for %v", overrides)
		}
	}
}
