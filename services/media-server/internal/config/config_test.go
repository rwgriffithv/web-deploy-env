package config

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func getenv(values map[string]string) func(string) string {
	return func(name string) string { return values[name] }
}

func baseMediaEnv() map[string]string {
	return map[string]string{
		"DATABASE_URL":     "postgres://media_app:pass@postgres:5432/media?sslmode=disable",
		"AUTH_SERVICE_URL": "http://auth:8082",
	}
}

func TestDefaults(t *testing.T) {
	cfg, err := Load(getenv(baseMediaEnv()))
	if err != nil {
		t.Fatal(err)
	}
	wd, _ := filepath.Abs(".")
	if cfg.DataDir != filepath.Join(wd, "data", "media", "data") {
		t.Fatalf("data dir = %q", cfg.DataDir)
	}
	if cfg.TmpDir != filepath.Join(wd, "data", "media", "tmp") {
		t.Fatalf("tmp = %q", cfg.TmpDir)
	}
	if cfg.UploadChunkBytes != 8*1024*1024 || cfg.UploadStallTimeout != 30*time.Second ||
		cfg.UploadRequestMaxDuration != 5*time.Minute || cfg.UploadFinishMaxDuration != 30*time.Minute ||
		cfg.UploadLeaseTTL != 60*time.Second || cfg.UploadSessionTTL != 24*time.Hour ||
		cfg.UploadTerminalRetention != 24*time.Hour {
		t.Fatalf("upload defaults = %+v", cfg)
	}
	if cfg.Host != "0.0.0.0" || cfg.Port != 8081 || cfg.LogLevel != "info" {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
	if len(cfg.Variants) != 4 || cfg.Variants[3].Name != "lg" || cfg.Variants[3].Width != 1920 {
		t.Fatalf("variants = %+v", cfg.Variants)
	}
	if cfg.AuthServiceURL != "http://auth:8082" || cfg.AuthClockSkewSeconds != 60 {
		t.Fatalf("auth defaults = %+v", cfg)
	}
	if cfg.DatabaseMaxOpenConns != 8 || cfg.DatabaseMaxIdleConns != 2 || cfg.DatabaseLockMaxConns != 8 {
		t.Fatalf("db defaults = %+v", cfg)
	}
}

func TestDatabaseURLAndAuthServiceURLRequired(t *testing.T) {
	if _, err := Load(getenv(map[string]string{})); err == nil || !strings.Contains(err.Error(), "DATABASE_URL") {
		t.Fatalf("expected DATABASE_URL error, got %v", err)
	}
	if _, err := Load(getenv(map[string]string{"DATABASE_URL": "postgres://u:p@db:5432/media"})); err == nil || !strings.Contains(err.Error(), "AUTH_SERVICE_URL") {
		t.Fatalf("expected AUTH_SERVICE_URL error, got %v", err)
	}
}

func TestExplicitValues(t *testing.T) {
	cfg, err := Load(getenv(map[string]string{
		"DATABASE_URL":               "postgres://u:p@db:5432/media",
		"AUTH_SERVICE_URL":           "http://auth:8082",
		"MEDIA_DATA_DIR":             "/data/media/data",
		"MEDIA_TMP_DIR":              "/data/media/tmp",
		"MEDIA_UPLOAD_CHUNK_BYTES":   "1048576",
		"MEDIA_UPLOAD_STALL_TIMEOUT": "45s",
		"MEDIA_HOST":                 "127.0.0.1",
		"MEDIA_PORT":                 "9091",
		"LOG_LEVEL":                  " DEBUG ",
		"MEDIA_VARIANTS":             "small:100,large:1000",
		"MEDIA_POSTER_WIDTH":         "960",
		"MEDIA_POSTER_SEEK_MS":       "500",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DataDir != "/data/media/data" || cfg.TmpDir != "/data/media/tmp" {
		t.Fatalf("paths = %+v", cfg)
	}
	if cfg.UploadChunkBytes != 1048576 || cfg.UploadStallTimeout != 45*time.Second {
		t.Fatalf("upload config = %+v", cfg)
	}
	if cfg.Host != "127.0.0.1" || cfg.Port != 9091 || cfg.LogLevel != "debug" {
		t.Fatalf("host/port/log = %+v", cfg)
	}
	if len(cfg.Variants) != 2 || cfg.Variants[0].Name != "small" || cfg.Variants[1].Width != 1000 {
		t.Fatalf("variants = %+v", cfg.Variants)
	}
	if cfg.PosterWidth != 960 || cfg.PosterSeek != 500*time.Millisecond {
		t.Fatalf("poster = %d %v", cfg.PosterWidth, cfg.PosterSeek)
	}
}

func TestInvalidValues(t *testing.T) {
	cases := []map[string]string{
		{"MEDIA_PORT": "abc"},
		{"MEDIA_VARIANTS": "UPPER:100"},
		{"MEDIA_VARIANTS": "sm:0"},
		{"MEDIA_VARIANTS": "sm:100,sm:200"},
		{"MEDIA_VARIANTS": "poster:100"},
		{"MEDIA_POSTER_WIDTH": "0"},
		{"DATABASE_MAX_OPEN_CONNS": "0"},
		{"DATABASE_LOCK_MAX_CONNS": "7"},
	}
	for _, overrides := range cases {
		env := baseMediaEnv()
		for k, v := range overrides {
			env[k] = v
		}
		if _, err := Load(getenv(env)); err == nil {
			t.Fatalf("expected error for %v", overrides)
		}
	}
}
