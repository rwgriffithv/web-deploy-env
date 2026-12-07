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
}

func TestWhitespaceValues(t *testing.T) {
	cfg, err := Load(getenv(map[string]string{
		"AUTH_PORT":               " 9091 ",
		"AUTH_HOST":               " 127.0.0.1 ",
		"LOG_LEVEL":               " DEBUG ",
		"AUTH_ACCESS_TTL_SECONDS": " 3600 ",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Port != 9091 || cfg.Host != "127.0.0.1" || cfg.LogLevel != "DEBUG" {
		t.Fatalf("unexpected values: %+v", cfg)
	}
	if got := cfg.SettingsSeeds["access_ttl_seconds"]; got != "3600" {
		t.Fatalf("settings seed = %q, want %q", got, "3600")
	}
}

func TestInvalidPort(t *testing.T) {
	if _, err := Load(getenv(map[string]string{"AUTH_PORT": "not-a-port"})); err == nil {
		t.Fatal("expected an error")
	}
}
