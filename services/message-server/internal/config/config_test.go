package config_test

import (
	"net/url"
	"strings"
	"testing"

	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/settings"
)

func loadEnv(values map[string]string) (config.Config, error) {
	return config.Load(func(name string) string { return values[name] })
}

const testCursorKey = "0123456789abcdef0123456789abcdef"

func baseMessageEnv() map[string]string {
	return map[string]string{
		"DATABASE_URL":       "postgres://message_app:pass@postgres:5432/message?sslmode=disable",
		"AUTH_SERVICE_URL":   "http://auth:8082",
		"PUBLIC_ORIGIN":      "https://app.example.com",
		"MESSAGE_API_TOKEN":  "default-token",
		"MESSAGE_CURSOR_KEY": testCursorKey,
	}
}

func TestLoadDefaults(t *testing.T) {
	cfg, err := loadEnv(baseMessageEnv())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Port != 8084 || cfg.Host != "0.0.0.0" || cfg.PublicOrigin != "https://app.example.com" ||
		cfg.APIToken != "default-token" || cfg.CursorKey != testCursorKey {
		t.Fatalf("defaults = %+v", cfg)
	}
	if cfg.AuthServiceURL != "http://auth:8082" || cfg.AuthClockSkewSeconds != 60 {
		t.Fatalf("default auth = %q %d", cfg.AuthServiceURL, cfg.AuthClockSkewSeconds)
	}
	if cfg.DatabaseMaxOpenConns != 8 || cfg.DatabaseMaxIdleConns != 2 || cfg.DatabaseLockMaxConns != 8 {
		t.Fatalf("db defaults = %+v", cfg)
	}
	defs := (&settings.Store{}).Definitions()
	if len(cfg.SettingsSeeds) != len(defs) {
		t.Fatalf("setting seeds = %d, definitions = %d", len(cfg.SettingsSeeds), len(defs))
	}
}

func TestURLOrigin(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{"https://app.example/verify?source=profile", "https://app.example"},
		{"HTTPS://App.Example:443/confirm", "https://app.example"},
		{"http://127.0.0.1:3100/messages/settings/confirm", "http://127.0.0.1:3100"},
		{"https://user@app.example/verify", ""},
		{"ftp://app.example/verify", ""},
	}
	for _, tc := range cases {
		parsed, err := url.Parse(tc.raw)
		if err != nil {
			t.Fatalf("parse %q: %v", tc.raw, err)
		}
		if got := config.URLOrigin(parsed); got != tc.want {
			t.Errorf("URLOrigin(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
	if got := config.URLOrigin(nil); got != "" {
		t.Errorf("URLOrigin(nil) = %q, want empty", got)
	}
}

func TestLoadRequirements(t *testing.T) {
	cases := []struct {
		key    string
		value  string
		expect string
	}{
		{"DATABASE_URL", "", "DATABASE_URL"},
		{"AUTH_SERVICE_URL", "", "AUTH_SERVICE_URL"},
		{"MESSAGE_API_TOKEN", "", "MESSAGE_API_TOKEN"},
		{"MESSAGE_CURSOR_KEY", "short", "MESSAGE_CURSOR_KEY"},
		{"PUBLIC_ORIGIN", "", "PUBLIC_ORIGIN"},
	}
	for _, tc := range cases {
		env := baseMessageEnv()
		if tc.value == "" {
			delete(env, tc.key)
		} else {
			env[tc.key] = tc.value
		}
		_, err := loadEnv(env)
		if err == nil || !strings.Contains(err.Error(), tc.expect) {
			t.Fatalf("%s: expected error mentioning %s, got %v", tc.key, tc.expect, err)
		}
	}
}
