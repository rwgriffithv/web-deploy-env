package config_test

import (
	"path/filepath"
	"testing"

	"github.com/rwgriffithv/web-deploy-env/message-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/message-server/internal/settings"
)

func loadEnv(values map[string]string) (config.Config, error) {
	return config.Load(func(name string) string { return values[name] })
}

func TestLoadDefaults(t *testing.T) {
	cfg, err := loadEnv(nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Port != 8084 || cfg.Host != "0.0.0.0" || cfg.APIToken != "" {
		t.Fatalf("defaults = %+v", cfg)
	}
	wantData, _ := filepath.Abs("./data/message")
	wantDB, _ := filepath.Abs("./data/message/db/message.db")
	if cfg.DataDir != wantData || cfg.DBPath != wantDB {
		t.Fatalf("default paths = %q %q", cfg.DataDir, cfg.DBPath)
	}
	if cfg.AuthServiceURL != "http://auth:8082" ||
		cfg.AuthJWKSURL != "http://auth:8082/auth/api/v1/jwks.json" ||
		cfg.AuthClockSkewSeconds != 60 {
		t.Fatalf("default auth = %q %q %d", cfg.AuthServiceURL, cfg.AuthJWKSURL, cfg.AuthClockSkewSeconds)
	}
	if cfg.SMTP.Enabled() || cfg.SMTP.TLSMode != "" {
		t.Fatalf("default SMTP = %+v", cfg.SMTP)
	}
	if cfg.LogLevel != "info" {
		t.Fatalf("default log level = %q", cfg.LogLevel)
	}
	defs := (&settings.Store{}).Definitions()
	if len(cfg.SettingsSeeds) != len(defs) {
		t.Fatalf("setting seeds = %d, definitions = %d", len(cfg.SettingsSeeds), len(defs))
	}
	for _, def := range defs {
		if _, ok := cfg.SettingsSeeds[def.Key]; !ok {
			t.Fatalf("missing settings seed %q", def.Key)
		}
	}
}

func validSMTPEnv() map[string]string {
	return map[string]string{
		"MESSAGE_SMTP_HOST":             "smtp.example.com",
		"MESSAGE_SMTP_PORT":             "2525",
		"MESSAGE_SMTP_USERNAME":         "user",
		"MESSAGE_SMTP_PASSWORD":         "pass",
		"MESSAGE_SMTP_FROM":             "noreply@example.com",
		"MESSAGE_SMTP_TLS":              "implicit",
		"MESSAGE_EMAIL_ALLOWED_ORIGINS": "https://app.example/,https://app.example,http://localhost:3000",
	}
}

func TestLoadCustomEnv(t *testing.T) {
	values := map[string]string{
		"MESSAGE_HOST":                       "127.0.0.1",
		"MESSAGE_PORT":                       "9000",
		"MESSAGE_DATA_DIR":                   "/tmp/message-data",
		"MESSAGE_DB_PATH":                    "/tmp/message-db/message.db",
		"MESSAGE_API_TOKEN":                  "  service-token  ",
		"AUTH_SERVICE_URL":                   "http://auth:8082/",
		"AUTH_JWKS_URL":                      "https://auth.example/auth/api/v1/jwks.json",
		"MESSAGE_AUTH_CLOCK_SKEW_SECONDS":    "30",
		"LOG_LEVEL":                          "debug",
		"MESSAGE_RATE_LIMIT_SEND":            " 42 ",
		"MESSAGE_EMAIL_BACKOFF_BASE_SECONDS": " 15 ",
		"MESSAGE_DELIVERY_MAX_AGE_DAYS":      "7",
		"MESSAGE_GC_INTERVAL_HOURS":          "0",
	}
	for key, value := range validSMTPEnv() {
		values[key] = value
	}
	cfg, err := loadEnv(values)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Host != "127.0.0.1" || cfg.Port != 9000 || cfg.DataDir != "/tmp/message-data" ||
		cfg.DBPath != "/tmp/message-db/message.db" || cfg.APIToken != "service-token" ||
		cfg.AuthServiceURL != "http://auth:8082" ||
		cfg.AuthJWKSURL != "https://auth.example/auth/api/v1/jwks.json" ||
		cfg.AuthClockSkewSeconds != 30 || cfg.LogLevel != "debug" {
		t.Fatalf("custom config = %+v", cfg)
	}
	if !cfg.SMTP.Enabled() || cfg.SMTP.Host != "smtp.example.com" || cfg.SMTP.Port != 2525 ||
		cfg.SMTP.Username != "user" || cfg.SMTP.Password != "pass" ||
		cfg.SMTP.From != "noreply@example.com" || cfg.SMTP.TLSMode != "implicit" {
		t.Fatalf("custom SMTP = %+v", cfg.SMTP)
	}
	if len(cfg.SMTP.AllowedOrigins) != 2 || cfg.SMTP.AllowedOrigins[0] != "https://app.example" ||
		cfg.SMTP.AllowedOrigins[1] != "http://localhost:3000" {
		t.Fatalf("allowed origins = %+v", cfg.SMTP.AllowedOrigins)
	}
	if cfg.SettingsSeeds["rate_limit_send"] != "42" ||
		cfg.SettingsSeeds["email_backoff_base_seconds"] != "15" ||
		cfg.SettingsSeeds["delivery_max_age_days"] != "7" ||
		cfg.SettingsSeeds["gc_interval_hours"] != "0" {
		t.Fatalf("seeds = %+v", cfg.SettingsSeeds)
	}
}

func TestLoadCanonicalizesAllowedOrigins(t *testing.T) {
	values := validSMTPEnv()
	values["MESSAGE_EMAIL_ALLOWED_ORIGINS"] =
		"https://App.Example.com:443/,http://localhost:80,https://app.example.com"
	cfg, err := loadEnv(values)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"https://app.example.com", "http://localhost"}
	if len(cfg.SMTP.AllowedOrigins) != len(want) {
		t.Fatalf("allowed origins = %+v, want %+v", cfg.SMTP.AllowedOrigins, want)
	}
	for i := range want {
		if cfg.SMTP.AllowedOrigins[i] != want[i] {
			t.Fatalf("allowed origins = %+v, want %+v", cfg.SMTP.AllowedOrigins, want)
		}
	}
}

func TestLoadSMTPTLSModes(t *testing.T) {
	// starttls without auth and no explicit port defaults to 587.
	values := map[string]string{
		"MESSAGE_SMTP_HOST":             "smtp.example.com",
		"MESSAGE_SMTP_FROM":             "noreply@example.com",
		"MESSAGE_EMAIL_ALLOWED_ORIGINS": "https://app.example",
	}
	cfg, err := loadEnv(values)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SMTP.TLSMode != "starttls" || cfg.SMTP.Port != 587 || cfg.SMTP.Username != "" {
		t.Fatalf("starttls defaults = %+v", cfg.SMTP)
	}
	// tls=none is accepted for loopback/private relays without auth.
	for _, host := range []string{"localhost", "127.0.0.1", "10.0.0.5"} {
		local := map[string]string{
			"MESSAGE_SMTP_HOST":             host,
			"MESSAGE_SMTP_PORT":             "25",
			"MESSAGE_SMTP_FROM":             "noreply@example.com",
			"MESSAGE_SMTP_TLS":              "none",
			"MESSAGE_EMAIL_ALLOWED_ORIGINS": "https://app.example",
		}
		if _, err := loadEnv(local); err != nil {
			t.Fatalf("tls=none %s rejected: %v", host, err)
		}
	}
}

func TestLoadInvalidEnv(t *testing.T) {
	base := validSMTPEnv()
	mutate := func(changes map[string]string) map[string]string {
		values := map[string]string{}
		for key, value := range base {
			values[key] = value
		}
		for key, value := range changes {
			if value == "<unset>" {
				delete(values, key)
			} else {
				values[key] = value
			}
		}
		return values
	}
	cases := []struct {
		name   string
		values map[string]string
	}{
		{"port high", map[string]string{"MESSAGE_PORT": "70000"}},
		{"port text", map[string]string{"MESSAGE_PORT": "abc"}},
		{"clock skew high", map[string]string{"MESSAGE_AUTH_CLOCK_SKEW_SECONDS": "500"}},
		{"auth url path", map[string]string{"AUTH_SERVICE_URL": "http://auth:8082/auth"}},
		{"auth jwks relative", map[string]string{"AUTH_JWKS_URL": "/jwks.json"}},
		{"smtp port zero", mutate(map[string]string{"MESSAGE_SMTP_PORT": "0"})},
		{"smtp host with port", mutate(map[string]string{"MESSAGE_SMTP_HOST": "smtp.example.com:587"})},
		{"smtp from missing", mutate(map[string]string{"MESSAGE_SMTP_FROM": "<unset>"})},
		{"smtp from display name", mutate(map[string]string{"MESSAGE_SMTP_FROM": "Name <noreply@example.com>"})},
		{"smtp tls invalid", mutate(map[string]string{"MESSAGE_SMTP_TLS": "ssl"})},
		{"smtp username only", mutate(map[string]string{"MESSAGE_SMTP_PASSWORD": "<unset>"})},
		{"smtp tls none public", mutate(map[string]string{
			"MESSAGE_SMTP_HOST": "smtp.example.com", "MESSAGE_SMTP_TLS": "none",
			"MESSAGE_SMTP_USERNAME": "<unset>", "MESSAGE_SMTP_PASSWORD": "<unset>",
		})},
		{"smtp tls none with auth", mutate(map[string]string{
			"MESSAGE_SMTP_HOST": "127.0.0.1", "MESSAGE_SMTP_TLS": "none",
		})},
		{"origins missing", mutate(map[string]string{"MESSAGE_EMAIL_ALLOWED_ORIGINS": "<unset>"})},
		{"origin with path", mutate(map[string]string{"MESSAGE_EMAIL_ALLOWED_ORIGINS": "https://app.example/path"})},
		{"origin with query", mutate(map[string]string{"MESSAGE_EMAIL_ALLOWED_ORIGINS": "https://app.example?x=1"})},
		{"origin invalid scheme", mutate(map[string]string{"MESSAGE_EMAIL_ALLOWED_ORIGINS": "ftp://app.example"})},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := loadEnv(tc.values); err == nil {
				t.Fatalf("invalid env accepted: %+v", tc.values)
			}
		})
	}
}
