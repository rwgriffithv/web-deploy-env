package config

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/settings"
)

func getenv(values map[string]string) func(string) string {
	return func(name string) string { return values[name] }
}

func TestEmptyValuesAreUnset(t *testing.T) {
	cfg, err := Load(getenv(map[string]string{
		"MEDIA_DATA_DIR": "", "MEDIA_DB_PATH": "", "MEDIA_TUS_DIR": "",
		"MEDIA_HOST": "", "LOG_LEVEL": "  ",
	}))
	if err != nil {
		t.Fatal(err)
	}
	wd, _ := filepath.Abs(".")
	if cfg.DataDir != filepath.Join(wd, "data", "media") {
		t.Fatalf("data dir = %q", cfg.DataDir)
	}
	if cfg.DBPath != filepath.Join(wd, "data", "media", "db", "media.db") {
		t.Fatalf("db path = %q", cfg.DBPath)
	}
	if cfg.TusDir != filepath.Join(wd, "data", "media", "tmp", "tus") {
		t.Fatalf("tus dir = %q", cfg.TusDir)
	}
	if cfg.Host != "0.0.0.0" || cfg.Port != 8081 || cfg.LogLevel != "info" {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
	if len(cfg.Variants) != 4 || cfg.Variants[3].Name != "lg" || cfg.Variants[3].Width != 1920 {
		t.Fatalf("variants = %+v", cfg.Variants)
	}
	if cfg.PosterWidth != 1280 || cfg.PosterSeek != 0 {
		t.Fatalf("poster defaults = width %d seek %v", cfg.PosterWidth, cfg.PosterSeek)
	}
	if cfg.AuthServiceURL != "http://auth:8082" ||
		cfg.AuthJWKSURL != "http://auth:8082/auth/api/v1/jwks.json" ||
		cfg.AuthClockSkewSeconds != 60 {
		t.Fatalf("auth defaults = %+v", cfg)
	}
}

func TestAuthConfig(t *testing.T) {
	cfg, err := Load(getenv(map[string]string{
		"AUTH_SERVICE_URL":              " https://auth.internal/ ",
		"AUTH_JWKS_URL":                 "https://auth.internal/auth/api/v1/jwks.json",
		"MEDIA_AUTH_CLOCK_SKEW_SECONDS": "0",
		"AUTH_VERIFIER_CLIENT_SECRET":   " verifier-secret ",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AuthServiceURL != "https://auth.internal" {
		t.Fatalf("auth service URL = %q", cfg.AuthServiceURL)
	}
	if cfg.AuthJWKSURL != "https://auth.internal/auth/api/v1/jwks.json" {
		t.Fatalf("jwks URL = %q", cfg.AuthJWKSURL)
	}
	if cfg.AuthClockSkewSeconds != 0 || cfg.AuthVerifierClientSecret != "verifier-secret" {
		t.Fatalf("auth settings = %+v", cfg)
	}

	cfg, err = Load(getenv(map[string]string{
		"AUTH_SERVICE_URL":              "http://auth:9000",
		"MEDIA_AUTH_CLOCK_SKEW_SECONDS": "300",
		"AUTH_JWKS_URL":                 "",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AuthJWKSURL != "http://auth:9000/auth/api/v1/jwks.json" || cfg.AuthClockSkewSeconds != 300 {
		t.Fatalf("derived auth settings = %+v", cfg)
	}
}

func TestExplicitValues(t *testing.T) {
	cfg, err := Load(getenv(map[string]string{
		"MEDIA_DATA_DIR":       "/data/media",
		"MEDIA_DB_PATH":        "/data/media.db",
		"MEDIA_TUS_DIR":        "/data/tus",
		"MEDIA_HOST":           "127.0.0.1",
		"MEDIA_PORT":           "9091",
		"LOG_LEVEL":            " DEBUG ",
		"MEDIA_VARIANTS":       "small:100,large:1000",
		"MEDIA_POSTER_WIDTH":   "960",
		"MEDIA_POSTER_SEEK_MS": "500",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DataDir != "/data/media" || cfg.DBPath != "/data/media.db" || cfg.TusDir != "/data/tus" {
		t.Fatalf("paths = %+v", cfg)
	}
	if cfg.Host != "127.0.0.1" || cfg.Port != 9091 || cfg.LogLevel != "debug" {
		t.Fatalf("host/port/log = %+v", cfg)
	}
	if len(cfg.Variants) != 2 || cfg.Variants[0].Name != "small" || cfg.Variants[1].Width != 1000 {
		t.Fatalf("variants = %+v", cfg.Variants)
	}
	if cfg.PosterWidth != 960 || cfg.PosterSeek != 500*time.Millisecond {
		t.Fatalf("poster config = width %d seek %v", cfg.PosterWidth, cfg.PosterSeek)
	}
}

func TestInvalidValues(t *testing.T) {
	for name, values := range map[string]map[string]string{
		"port":                  {"MEDIA_PORT": "abc"},
		"variants":              {"MEDIA_VARIANTS": "UPPER:100"},
		"width":                 {"MEDIA_VARIANTS": "sm:0"},
		"duplicate-name":        {"MEDIA_VARIANTS": "sm:100,sm:200"},
		"duplicate-width":       {"MEDIA_VARIANTS": "sm:100,md:100"},
		"reserved-poster":       {"MEDIA_VARIANTS": "poster:100"},
		"poster-width":          {"MEDIA_POSTER_WIDTH": "0"},
		"poster-seek-neg":       {"MEDIA_POSTER_SEEK_MS": "-1"},
		"poster-seek-max":       {"MEDIA_POSTER_SEEK_MS": "60001"},
		"auth-missing-scheme":   {"AUTH_SERVICE_URL": "auth:8082"},
		"auth-with-path":        {"AUTH_SERVICE_URL": "http://auth:8082/auth"},
		"auth-with-query":       {"AUTH_SERVICE_URL": "http://auth:8082?x=1"},
		"jwks-relative":         {"AUTH_JWKS_URL": "/jwks.json"},
		"jwks-with-query":       {"AUTH_JWKS_URL": "http://auth:8082/jwks.json?x=1"},
		"jwks-with-credentials": {"AUTH_JWKS_URL": "http://user:pass@auth:8082/jwks.json"},
		"skew-negative":         {"MEDIA_AUTH_CLOCK_SKEW_SECONDS": "-1"},
		"skew-too-large":        {"MEDIA_AUTH_CLOCK_SKEW_SECONDS": "301"},
		"strip-metadata":        {"MEDIA_STRIP_METADATA": "yes"},
		"log-level-invalid":     {"LOG_LEVEL": "verbose"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Load(getenv(values)); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestWhitespaceVariants(t *testing.T) {
	// Whitespace-only means unset: keep the default variants.
	cfg, err := Load(getenv(map[string]string{"MEDIA_VARIANTS": "   "}))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Variants) != len(defaultVariants) {
		t.Fatalf("variants = %+v", cfg.Variants)
	}

	// Spaces around the name and width are normalization, not an error.
	cfg, err = Load(getenv(map[string]string{"MEDIA_VARIANTS": " small : 100 "}))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Variants) != 1 || cfg.Variants[0].Name != "small" || cfg.Variants[0].Width != 100 {
		t.Fatalf("variants = %+v", cfg.Variants)
	}
}

func TestAllowedMimeList(t *testing.T) {
	cfg, err := Load(getenv(map[string]string{"MEDIA_ALLOWED_MIME": "image/png, application/pdf ,"}))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.AllowedMime) != 2 || cfg.AllowedMime[0] != "image/png" || cfg.AllowedMime[1] != "application/pdf" {
		t.Fatalf("allowed mime = %v", cfg.AllowedMime)
	}
}

func TestWhitespaceAndBoolNormalization(t *testing.T) {
	cfg, err := Load(getenv(map[string]string{
		"MEDIA_PORT":              " 9091 ",
		"MEDIA_STRIP_METADATA":    " TRUE ",
		"MEDIA_RATE_LIMIT_PUBLIC": " 10 ",
		"MEDIA_RATE_LIMIT_API":    " 1000 ",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Port != 9091 {
		t.Fatalf("port = %d", cfg.Port)
	}
	if !cfg.StripMetadata {
		t.Fatal("expected strip metadata to be true")
	}
	if got := cfg.SettingsSeeds["rate_limit_public"]; got != "10" {
		t.Fatalf("settings seed = %q, want %q", got, "10")
	}
	if got := cfg.SettingsSeeds["rate_limit_api"]; got != "1000" {
		t.Fatalf("api rate settings seed = %q, want %q", got, "1000")
	}

	cfg, err = Load(getenv(map[string]string{"MEDIA_STRIP_METADATA": " false "}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.StripMetadata {
		t.Fatal("expected strip metadata to be false")
	}
}

func TestSettingsSeedCoverage(t *testing.T) {
	cfg, err := Load(getenv(map[string]string{
		"MEDIA_RATE_LIMIT_GC":             "5",
		"MEDIA_RATE_LIMIT_SETTINGS_WRITE": "7",
		"MEDIA_RATE_LIMIT_WINDOW_SECONDS": "90",
		"MEDIA_RATE_LIMIT_MAX_ENTRIES":    "2000",
	}))
	if err != nil {
		t.Fatal(err)
	}
	for _, def := range (&settings.Store{}).Definitions() {
		if _, ok := cfg.SettingsSeeds[def.Key]; !ok {
			t.Fatalf("missing settings seed %q", def.Key)
		}
	}
	for key, want := range map[string]string{
		"rate_limit_gc":             "5",
		"rate_limit_settings_write": "7",
		"rate_limit_window_seconds": "90",
		"rate_limit_max_entries":    "2000",
	} {
		if got := cfg.SettingsSeeds[key]; got != want {
			t.Fatalf("seed %s = %q, want %q", key, got, want)
		}
	}
}

func TestUploadSessionSeedEnvNames(t *testing.T) {
	cfg, err := Load(getenv(map[string]string{
		"MEDIA_DATA_DIR":                       "/data/media",
		"MEDIA_DB_PATH":                        "/data/media.db",
		"MEDIA_TUS_DIR":                        "/data/tus",
		"MEDIA_TUS_EXPIRATION_HOURS":           "2",
		"MEDIA_UPLOAD_SESSIONS_PER_SUBJECT":    "5",
		"MEDIA_UPLOAD_SESSIONS_TOTAL":          "200",
		"MEDIA_UPLOAD_STREAM_CONCURRENCY":      "4",
		"MEDIA_UPLOAD_RATE_MB_PER_MIN":         "90",
		"MEDIA_UPLOAD_RATE_BURST_MB":           "10",
		"MEDIA_UPLOAD_SERVICE_SESSIONS":        "6",
		"MEDIA_UPLOAD_SERVICE_RATE_MB_PER_MIN": "180",
		"MEDIA_UPLOAD_SERVICE_RATE_BURST_MB":   "20",
		"MEDIA_UPLOAD_SESSION_RETENTION_HOURS": "24",
		"MEDIA_UPLOAD_GRANT_GRACE_HOURS":       "60",
	}))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"tus_expiration_hours":           "2",
		"upload_sessions_per_subject":    "5",
		"upload_sessions_total":          "200",
		"upload_stream_concurrency":      "4",
		"upload_rate_mb_per_min":         "90",
		"upload_rate_burst_mb":           "10",
		"upload_service_sessions":        "6",
		"upload_service_rate_mb_per_min": "180",
		"upload_service_rate_burst_mb":   "20",
		"upload_session_retention_hours": "24",
	}
	for key, value := range want {
		if cfg.SettingsSeeds[key] != value {
			t.Fatalf("seed %s = %q, want %q", key, cfg.SettingsSeeds[key], value)
		}
	}
	if _, ok := cfg.SettingsSeeds["upload_grant_grace_hours"]; ok {
		t.Fatal("removed grant grace env must not be seeded")
	}
}
