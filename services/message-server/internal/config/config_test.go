package config_test

import (
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/settings"
)

func loadEnv(values map[string]string) (config.Config, error) {
	return config.Load(func(name string) string { return values[name] })
}

const testCursorKey = "0123456789abcdef0123456789abcdef"

func TestLoadDefaults(t *testing.T) {
	cfg, err := loadEnv(map[string]string{
		"PUBLIC_ORIGIN":      "https://app.example.com",
		"MESSAGE_API_TOKEN":  "default-token",
		"MESSAGE_CURSOR_KEY": testCursorKey,
	})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Port != 8084 || cfg.Host != "0.0.0.0" || cfg.PublicOrigin != "https://app.example.com" ||
		cfg.APIToken != "default-token" || cfg.CursorKey != testCursorKey {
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

func TestLoadRequiresAPIToken(t *testing.T) {
	for name, values := range map[string]map[string]string{
		"missing": {"PUBLIC_ORIGIN": "https://app.example.com", "MESSAGE_CURSOR_KEY": testCursorKey},
		"blank": {
			"PUBLIC_ORIGIN": "https://app.example.com", "MESSAGE_API_TOKEN": "",
			"MESSAGE_CURSOR_KEY": testCursorKey,
		},
		"spaces": {
			"PUBLIC_ORIGIN": "https://app.example.com", "MESSAGE_API_TOKEN": "   \t\n",
			"MESSAGE_CURSOR_KEY": testCursorKey,
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := loadEnv(values)
			if err == nil || !strings.Contains(err.Error(), "MESSAGE_API_TOKEN") {
				t.Fatalf("load with %s token error = %v", name, err)
			}
		})
	}
}

func TestLoadRequiresCursorKey(t *testing.T) {
	for name, values := range map[string]map[string]string{
		"missing": {"PUBLIC_ORIGIN": "https://app.example.com", "MESSAGE_API_TOKEN": "test-token"},
		"blank": {
			"PUBLIC_ORIGIN": "https://app.example.com", "MESSAGE_API_TOKEN": "test-token",
			"MESSAGE_CURSOR_KEY": "",
		},
		"spaces": {
			"PUBLIC_ORIGIN": "https://app.example.com", "MESSAGE_API_TOKEN": "test-token",
			"MESSAGE_CURSOR_KEY": "   \t\n",
		},
		"short": {
			"PUBLIC_ORIGIN": "https://app.example.com", "MESSAGE_API_TOKEN": "test-token",
			"MESSAGE_CURSOR_KEY": "too-short",
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := loadEnv(values)
			if err == nil || !strings.Contains(err.Error(), "MESSAGE_CURSOR_KEY") {
				t.Fatalf("load with %s cursor key error = %v", name, err)
			}
		})
	}
}

func TestLoadRequiresPublicOrigin(t *testing.T) {
	for name, values := range map[string]map[string]string{
		"missing": {"MESSAGE_API_TOKEN": "test-token", "MESSAGE_CURSOR_KEY": testCursorKey},
		"blank": {
			"PUBLIC_ORIGIN": "   ", "MESSAGE_API_TOKEN": "test-token",
			"MESSAGE_CURSOR_KEY": testCursorKey,
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := loadEnv(values)
			if err == nil || !strings.Contains(err.Error(), "PUBLIC_ORIGIN") {
				t.Fatalf("load with %s public origin error = %v", name, err)
			}
		})
	}
}

func validSMTPEnv() map[string]string {
	return map[string]string{
		"PUBLIC_ORIGIN":         "https://app.example",
		"MESSAGE_SMTP_HOST":     "smtp.example.com",
		"MESSAGE_SMTP_PORT":     "2525",
		"MESSAGE_SMTP_USERNAME": "user",
		"MESSAGE_SMTP_PASSWORD": "pass",
		"MESSAGE_SMTP_FROM":     "noreply@example.com",
		"MESSAGE_SMTP_TLS":      "implicit",
	}
}

func TestLoadCustomEnv(t *testing.T) {
	values := map[string]string{
		"MESSAGE_HOST":                       "127.0.0.1",
		"MESSAGE_PORT":                       "9000",
		"MESSAGE_DATA_DIR":                   "/tmp/message-data",
		"MESSAGE_DB_PATH":                    "/tmp/message-db/message.db",
		"MESSAGE_API_TOKEN":                  "  service-token  ",
		"MESSAGE_CURSOR_KEY":                 "  " + testCursorKey + "  ",
		"AUTH_SERVICE_URL":                   "http://auth:8082/",
		"AUTH_JWKS_URL":                      "https://auth.example/auth/api/v1/jwks.json",
		"MESSAGE_AUTH_CLOCK_SKEW_SECONDS":    "30",
		"LOG_LEVEL":                          " DEBUG ",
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
	if cfg.Host != "127.0.0.1" || cfg.Port != 9000 || cfg.PublicOrigin != "https://app.example" ||
		cfg.DataDir != "/tmp/message-data" ||
		cfg.DBPath != "/tmp/message-db/message.db" || cfg.APIToken != "service-token" ||
		cfg.CursorKey != testCursorKey ||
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
	if cfg.SettingsSeeds["rate_limit_send"] != "42" ||
		cfg.SettingsSeeds["email_backoff_base_seconds"] != "15" ||
		cfg.SettingsSeeds["delivery_max_age_days"] != "7" ||
		cfg.SettingsSeeds["gc_interval_hours"] != "0" {
		t.Fatalf("seeds = %+v", cfg.SettingsSeeds)
	}
}

func TestLoadRejectsInvalidLogLevel(t *testing.T) {
	_, err := loadEnv(map[string]string{
		"PUBLIC_ORIGIN":      "https://app.example",
		"MESSAGE_API_TOKEN":  "test-token",
		"MESSAGE_CURSOR_KEY": testCursorKey,
		"LOG_LEVEL":          "verbose",
	})
	if err == nil || !strings.Contains(err.Error(), "LOG_LEVEL") {
		t.Fatalf("invalid log level error = %v", err)
	}
}

func TestLoadCanonicalizesPublicOrigin(t *testing.T) {
	for input, want := range map[string]string{
		"https://App.Example.com:443/": "https://app.example.com",
		"http://localhost:80":          "http://localhost",
		" https://app.example.com/ ":   "https://app.example.com",
		"https://app.example.com:8443": "https://app.example.com:8443",
	} {
		t.Run(input, func(t *testing.T) {
			cfg, err := loadEnv(map[string]string{
				"PUBLIC_ORIGIN":      input,
				"MESSAGE_API_TOKEN":  "test-token",
				"MESSAGE_CURSOR_KEY": testCursorKey,
			})
			if err != nil {
				t.Fatal(err)
			}
			if cfg.PublicOrigin != want {
				t.Fatalf("public origin = %q, want %q", cfg.PublicOrigin, want)
			}
		})
	}
}

func TestURLOrigin(t *testing.T) {
	for raw, want := range map[string]string{
		"https://App.Example.com:443/confirm?source=qa": "https://app.example.com",
		"http://localhost:80/confirm":                   "http://localhost",
		"https://app.example.com:8443/confirm":          "https://app.example.com:8443",
	} {
		parsed, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if got := config.URLOrigin(parsed); got != want {
			t.Fatalf("URLOrigin(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestLoadGmailSMTPExplicitIdentity(t *testing.T) {
	cfg, err := loadEnv(map[string]string{
		"MESSAGE_API_TOKEN":     "test-token",
		"MESSAGE_CURSOR_KEY":    testCursorKey,
		"PUBLIC_ORIGIN":         "https://App.Example.com:443/",
		"MESSAGE_SMTP_FROM":     "sender@gmail.com",
		"MESSAGE_SMTP_USERNAME": "login@gmail.com",
		"MESSAGE_SMTP_PASSWORD": "app-password",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.SMTP.Enabled() || cfg.SMTP.Host != "smtp.gmail.com" || cfg.SMTP.Port != 587 ||
		cfg.SMTP.TLSMode != "starttls" || cfg.SMTP.From != "sender@gmail.com" ||
		cfg.SMTP.Username != "login@gmail.com" || cfg.SMTP.Password != "app-password" {
		t.Fatalf("Gmail explicit identity = %+v", cfg.SMTP)
	}
	if cfg.PublicOrigin != "https://app.example.com" {
		t.Fatalf("Gmail explicit identity public origin = %q", cfg.PublicOrigin)
	}

	// Explicit Gmail host and port/TLS overrides still apply.
	explicitHost, err := loadEnv(map[string]string{
		"MESSAGE_API_TOKEN":     "test-token",
		"MESSAGE_CURSOR_KEY":    testCursorKey,
		"PUBLIC_ORIGIN":         "https://app.example.com",
		"MESSAGE_SMTP_HOST":     "smtp.gmail.com",
		"MESSAGE_SMTP_PORT":     "465",
		"MESSAGE_SMTP_TLS":      "implicit",
		"MESSAGE_SMTP_FROM":     "sender@gmail.com",
		"MESSAGE_SMTP_USERNAME": "login@gmail.com",
		"MESSAGE_SMTP_PASSWORD": "secret",
	})
	if err != nil {
		t.Fatal(err)
	}
	if explicitHost.SMTP.Host != "smtp.gmail.com" || explicitHost.SMTP.Port != 465 ||
		explicitHost.SMTP.TLSMode != "implicit" || explicitHost.SMTP.From != "sender@gmail.com" ||
		explicitHost.SMTP.Username != "login@gmail.com" || explicitHost.SMTP.Password != "secret" {
		t.Fatalf("explicit Gmail host = %+v", explicitHost.SMTP)
	}

	// PUBLIC_ORIGIN does not derive or rewrite the SMTP sender identity.
	otherOrigin, err := loadEnv(map[string]string{
		"MESSAGE_API_TOKEN":     "test-token",
		"MESSAGE_CURSOR_KEY":    testCursorKey,
		"PUBLIC_ORIGIN":         "https://my-app.example.com",
		"MESSAGE_SMTP_FROM":     "custom@gmail.com",
		"MESSAGE_SMTP_USERNAME": "login@gmail.com",
		"MESSAGE_SMTP_PASSWORD": "secret",
	})
	if err != nil {
		t.Fatal(err)
	}
	if otherOrigin.SMTP.From != "custom@gmail.com" || otherOrigin.SMTP.Username != "login@gmail.com" ||
		otherOrigin.PublicOrigin != "https://my-app.example.com" {
		t.Fatalf("explicit identity with other origin = %+v public origin = %q", otherOrigin.SMTP, otherOrigin.PublicOrigin)
	}
}

func TestLoadGmailSMTPRequiresExplicitIdentity(t *testing.T) {
	base := map[string]string{
		"MESSAGE_API_TOKEN":  "test-token",
		"MESSAGE_CURSOR_KEY": testCursorKey,
		"PUBLIC_ORIGIN":      "https://app.example.com",
	}
	cases := []struct {
		name   string
		values map[string]string
		want   string
	}{
		{"missing from", map[string]string{
			"MESSAGE_SMTP_USERNAME": "login@gmail.com",
			"MESSAGE_SMTP_PASSWORD": "secret",
		}, "MESSAGE_SMTP_FROM"},
		{"missing username", map[string]string{
			"MESSAGE_SMTP_FROM":     "sender@gmail.com",
			"MESSAGE_SMTP_PASSWORD": "secret",
		}, "MESSAGE_SMTP_USERNAME"},
		{"missing password", map[string]string{
			"MESSAGE_SMTP_FROM":     "sender@gmail.com",
			"MESSAGE_SMTP_USERNAME": "login@gmail.com",
		}, "MESSAGE_SMTP_PASSWORD"},
		{"password only", map[string]string{
			"MESSAGE_SMTP_PASSWORD": "secret",
		}, "MESSAGE_SMTP_FROM"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			values := map[string]string{}
			for key, value := range base {
				values[key] = value
			}
			for key, value := range tc.values {
				values[key] = value
			}
			_, err := loadEnv(values)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Gmail load with %s error = %v, want %s", tc.name, err, tc.want)
			}
		})
	}
}

func TestLoadSMTPDisabledWithoutIdentity(t *testing.T) {
	cfg, err := loadEnv(map[string]string{
		"MESSAGE_API_TOKEN":  "test-token",
		"MESSAGE_CURSOR_KEY": testCursorKey,
		"PUBLIC_ORIGIN":      "https://app.example.com",
		"MESSAGE_SMTP_PORT":  "465",
		"MESSAGE_SMTP_TLS":   "implicit",
	})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SMTP.Enabled() || cfg.SMTP.TLSMode != "" {
		t.Fatalf("SMTP without identity/password must stay disabled: %+v", cfg.SMTP)
	}
}

func TestLoadSMTPTLSModes(t *testing.T) {
	// starttls without auth and no explicit port defaults to 587.
	values := map[string]string{
		"MESSAGE_API_TOKEN":  "test-token",
		"MESSAGE_CURSOR_KEY": testCursorKey,
		"PUBLIC_ORIGIN":      "https://app.example",
		"MESSAGE_SMTP_HOST":  "smtp.example.com",
		"MESSAGE_SMTP_FROM":  "noreply@example.com",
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
			"MESSAGE_API_TOKEN":  "test-token",
			"MESSAGE_CURSOR_KEY": testCursorKey,
			"PUBLIC_ORIGIN":      "https://app.example",
			"MESSAGE_SMTP_HOST":  host,
			"MESSAGE_SMTP_PORT":  "25",
			"MESSAGE_SMTP_FROM":  "noreply@example.com",
			"MESSAGE_SMTP_TLS":   "none",
		}
		if _, err := loadEnv(local); err != nil {
			t.Fatalf("tls=none %s rejected: %v", host, err)
		}
	}
}

func TestLoadInvalidEnv(t *testing.T) {
	base := validSMTPEnv()
	base["MESSAGE_API_TOKEN"] = "test-token"
	base["MESSAGE_CURSOR_KEY"] = testCursorKey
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
		{"token missing", mutate(map[string]string{"MESSAGE_API_TOKEN": "<unset>"})},
		{"token blank", mutate(map[string]string{"MESSAGE_API_TOKEN": "   "})},
		{"cursor key missing", mutate(map[string]string{"MESSAGE_CURSOR_KEY": "<unset>"})},
		{"cursor key blank", mutate(map[string]string{"MESSAGE_CURSOR_KEY": "   "})},
		{"cursor key short", mutate(map[string]string{"MESSAGE_CURSOR_KEY": "too-short"})},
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
		{"smtp username without password", mutate(map[string]string{"MESSAGE_SMTP_PASSWORD": "<unset>"})},
		{"smtp password without username", mutate(map[string]string{"MESSAGE_SMTP_USERNAME": "<unset>"})},
		{"public origin missing", mutate(map[string]string{"PUBLIC_ORIGIN": "<unset>"})},
		{"public origin blank", mutate(map[string]string{"PUBLIC_ORIGIN": "   "})},
		{"public origin with path", mutate(map[string]string{"PUBLIC_ORIGIN": "https://app.example/path"})},
		{"public origin with query", mutate(map[string]string{"PUBLIC_ORIGIN": "https://app.example?x=1"})},
		{"public origin invalid scheme", mutate(map[string]string{"PUBLIC_ORIGIN": "ftp://app.example"})},
		{"gmail explicit host missing identity", map[string]string{
			"MESSAGE_API_TOKEN": "test-token", "MESSAGE_CURSOR_KEY": testCursorKey,
			"PUBLIC_ORIGIN":     "https://app.example.com",
			"MESSAGE_SMTP_HOST": "smtp.gmail.com",
		}},
		{"gmail missing username with from and password", map[string]string{
			"MESSAGE_API_TOKEN": "test-token", "MESSAGE_CURSOR_KEY": testCursorKey,
			"PUBLIC_ORIGIN":         "https://app.example.com",
			"MESSAGE_SMTP_FROM":     "sender@gmail.com",
			"MESSAGE_SMTP_PASSWORD": "secret",
		}},
		{"gmail missing password with from and username", map[string]string{
			"MESSAGE_API_TOKEN": "test-token", "MESSAGE_CURSOR_KEY": testCursorKey,
			"PUBLIC_ORIGIN":         "https://app.example.com",
			"MESSAGE_SMTP_FROM":     "sender@gmail.com",
			"MESSAGE_SMTP_USERNAME": "login@gmail.com",
		}},
		{"gmail explicit identity missing public origin", map[string]string{
			"MESSAGE_API_TOKEN": "test-token", "MESSAGE_CURSOR_KEY": testCursorKey,
			"MESSAGE_SMTP_PASSWORD": "secret",
			"MESSAGE_SMTP_FROM":     "custom@gmail.com",
			"MESSAGE_SMTP_USERNAME": "custom@gmail.com",
		}},
		{"custom host missing from", map[string]string{
			"MESSAGE_API_TOKEN": "test-token", "MESSAGE_CURSOR_KEY": testCursorKey,
			"PUBLIC_ORIGIN":     "https://app.example.com",
			"MESSAGE_SMTP_HOST": "smtp.example.com",
		}},
		{"smtp tls none public", mutate(map[string]string{
			"MESSAGE_SMTP_HOST": "smtp.example.com", "MESSAGE_SMTP_TLS": "none",
			"MESSAGE_SMTP_USERNAME": "<unset>", "MESSAGE_SMTP_PASSWORD": "<unset>",
		})},
		{"smtp tls none with auth", mutate(map[string]string{
			"MESSAGE_SMTP_HOST": "127.0.0.1", "MESSAGE_SMTP_TLS": "none",
		})},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := loadEnv(tc.values); err == nil {
				t.Fatalf("invalid env accepted: %+v", tc.values)
			}
		})
	}
}
