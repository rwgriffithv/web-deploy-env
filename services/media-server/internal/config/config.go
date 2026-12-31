// Package config loads deployment configuration from the environment.
// Runtime-tunable policy lives in the database-backed settings store, seeded
// from these values on first boot.
package config

import (
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// JSONBodyLimit bounds buffered JSON/form bodies; file bytes stream.
const JSONBodyLimit = 1024 * 1024

type VariantConfig struct {
	Name  string `json:"name"`
	Width int    `json:"width"`
}

type Config struct {
	Host     string
	Port     int
	DataDir  string
	TmpDir   string
	APIToken string
	// DatabaseURL is the only PostgreSQL connection configuration. TLS/SSL and
	// endpoint differences are deployment values carried in the DSN, never
	// service branches.
	DatabaseURL               string
	DatabaseMaxOpenConns      int
	DatabaseMaxIdleConns      int
	DatabaseLockMaxConns      int
	DatabaseConnMaxLifetime   time.Duration
	DatabaseConnMaxIdleTime   time.Duration
	DatabaseHealthCheckPeriod time.Duration
	AuthServiceURL            string
	AuthJWKSURL               string
	AuthClockSkewSeconds      int
	AuthVerifierClientSecret  string
	MaxUploadBytes            int64
	MaxPixels                 int
	Variants                  []VariantConfig
	// Poster* control the single still frame extracted from every video at
	// ingest. Posters are not image variants; the name is reserved.
	PosterWidth   int
	PosterSeek    time.Duration
	AllowedMime   []string
	StripMetadata bool
	LogLevel      string
	SettingsSeeds map[string]string
	// Upload protocol bounds and coordination settings (MEDIA_UPLOAD_*).
	UploadChunkBytes         int64
	UploadStallTimeout       time.Duration
	UploadRequestMaxDuration time.Duration
	UploadFinishMaxDuration  time.Duration
	UploadLeaseTTL           time.Duration
	UploadSessionTTL         time.Duration
	UploadTerminalRetention  time.Duration
}

var defaultVariants = []VariantConfig{
	{Name: "thumb", Width: 256},
	{Name: "sm", Width: 640},
	{Name: "md", Width: 1280},
	{Name: "lg", Width: 1920},
}

var variantName = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)

// isReservedVariantName reports names the media service serves from its own
// fixed namespace and that must never appear in MEDIA_VARIANTS.
func isReservedVariantName(name string) bool {
	return name == "poster"
}

func stringEnv(getenv func(string) string, name, fallback string) string {
	if raw := strings.TrimSpace(getenv(name)); raw != "" {
		return raw
	}
	return fallback
}

func logLevelEnv(getenv func(string) string) (string, error) {
	level := strings.ToLower(stringEnv(getenv, "LOG_LEVEL", "info"))
	switch level {
	case "debug", "info", "warn", "error":
		return level, nil
	default:
		return "", fmt.Errorf("LOG_LEVEL must be one of debug, info, warn, error")
	}
}

func intEnv(getenv func(string) string, name string, fallback int) (int, error) {
	raw := strings.TrimSpace(getenv(name))
	if raw == "" {
		return fallback, nil
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value <= 0 {
		return 0, fmt.Errorf("%s must be a positive integer", name)
	}
	return value, nil
}

// intRangeEnv parses an optional integer and rejects values outside an explicit
// inclusive range. Unlike intEnv it allows zero when minValue is zero.
func intRangeEnv(getenv func(string) string, name string, fallback, minValue, maxValue int) (int, error) {
	raw := strings.TrimSpace(getenv(name))
	if raw == "" {
		return fallback, nil
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value < minValue || value > maxValue {
		return 0, fmt.Errorf("%s must be an integer between %d and %d", name, minValue, maxValue)
	}
	return value, nil
}

func boolEnv(getenv func(string) string, name string, fallback bool) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(getenv(name))) {
	case "":
		return fallback, nil
	case "true", "1":
		return true, nil
	case "false", "0":
		return false, nil
	default:
		return false, fmt.Errorf("%s must be true, false, 1, or 0", name)
	}
}

func durationEnv(getenv func(string) string, name string, fallback time.Duration) (time.Duration, error) {
	raw := strings.TrimSpace(getenv(name))
	if raw == "" {
		return fallback, nil
	}
	// Accept Go durations ("30s", "5m") and bare integer seconds.
	if seconds, err := strconv.Atoi(raw); err == nil {
		if seconds <= 0 {
			return 0, fmt.Errorf("%s must be a positive duration", name)
		}
		return time.Duration(seconds) * time.Second, nil
	}
	value, err := time.ParseDuration(raw)
	if err != nil || value <= 0 {
		return 0, fmt.Errorf("%s must be a positive duration such as 30s or 5m", name)
	}
	return value, nil
}

// trimmedEnv normalizes a raw setting seed at the environment boundary, so the
// settings store can parse `MEDIA_RATE_LIMIT_PUBLIC=" 10 "` like `10`.
func trimmedEnv(getenv func(string) string, name string) string {
	return strings.TrimSpace(getenv(name))
}

// originEnv validates an absolute HTTP(S) origin with no path, query, or
// fragment. Trailing slashes are removed so derived URLs stay canonical.
func originEnv(name, raw string) (string, error) {
	raw = strings.TrimRight(strings.TrimSpace(raw), "/")
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") ||
		parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" ||
		parsed.Fragment != "" || (parsed.Path != "" && parsed.Path != "/") {
		return "", fmt.Errorf("%s must be an absolute http(s) origin with no path, query, or fragment", name)
	}
	return raw, nil
}

// absoluteURLEnv validates an absolute HTTP(S) URL with no query, fragment, or
// embedded credentials. Paths are allowed for JWKS endpoints.
func absoluteURLEnv(name, raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") ||
		parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" ||
		parsed.Fragment != "" {
		return "", fmt.Errorf("%s must be an absolute http(s) URL with no query, fragment, or credentials", name)
	}
	return raw, nil
}

func parseVariants(getenv func(string) string) ([]VariantConfig, error) {
	raw := strings.TrimSpace(getenv("MEDIA_VARIANTS"))
	if raw == "" {
		return defaultVariants, nil
	}
	variants := []VariantConfig{}
	names := map[string]bool{}
	widths := map[int]bool{}
	for _, entry := range strings.Split(raw, ",") {
		parts := strings.Split(strings.TrimSpace(entry), ":")
		if len(parts) != 2 || !variantName.MatchString(strings.TrimSpace(parts[0])) {
			return nil, fmt.Errorf("invalid MEDIA_VARIANTS entry: %s", entry)
		}
		name := strings.TrimSpace(parts[0])
		if isReservedVariantName(name) {
			return nil, fmt.Errorf("MEDIA_VARIANTS name %q is reserved for video posters", name)
		}
		if names[name] {
			return nil, fmt.Errorf("duplicate MEDIA_VARIANTS name: %s", name)
		}
		width, err := strconv.Atoi(strings.TrimSpace(parts[1]))
		if err != nil || width <= 0 {
			return nil, fmt.Errorf("invalid MEDIA_VARIANTS width: %s", entry)
		}
		if widths[width] {
			return nil, fmt.Errorf("duplicate MEDIA_VARIANTS width: %d", width)
		}
		names[name] = true
		widths[width] = true
		variants = append(variants, VariantConfig{Name: name, Width: width})
	}
	if len(variants) == 0 {
		return nil, fmt.Errorf("MEDIA_VARIANTS must contain at least one entry")
	}
	return variants, nil
}

func Load(getenv func(string) string) (Config, error) {
	port, err := intEnv(getenv, "MEDIA_PORT", 8081)
	if err != nil {
		return Config{}, err
	}
	maxUploadMB, err := intEnv(getenv, "MEDIA_MAX_UPLOAD_MB", 100)
	if err != nil {
		return Config{}, err
	}
	maxPixels, err := intEnv(getenv, "MEDIA_MAX_PIXELS", 50_000_000)
	if err != nil {
		return Config{}, err
	}
	variants, err := parseVariants(getenv)
	if err != nil {
		return Config{}, err
	}
	posterWidth, err := intRangeEnv(getenv, "MEDIA_POSTER_WIDTH", 1280, 1, 8192)
	if err != nil {
		return Config{}, err
	}
	posterSeekMS, err := intRangeEnv(getenv, "MEDIA_POSTER_SEEK_MS", 0, 0, 60_000)
	if err != nil {
		return Config{}, err
	}
	dataDir, err := filepath.Abs(stringEnv(getenv, "MEDIA_DATA_DIR", "./data/media/data"))
	if err != nil {
		return Config{}, err
	}
	tmpDir, err := filepath.Abs(stringEnv(getenv, "MEDIA_TMP_DIR", "./data/media/tmp"))
	if err != nil {
		return Config{}, err
	}
	databaseURL := strings.TrimSpace(getenv("DATABASE_URL"))
	if databaseURL == "" {
		return Config{}, fmt.Errorf("DATABASE_URL is required")
	}
	maxOpen, err := intEnv(getenv, "DATABASE_MAX_OPEN_CONNS", 8)
	if err != nil {
		return Config{}, err
	}
	maxIdle, err := intRangeEnv(getenv, "DATABASE_MAX_IDLE_CONNS", 2, 0, 1000)
	if err != nil {
		return Config{}, err
	}
	lockMax, err := intEnv(getenv, "DATABASE_LOCK_MAX_CONNS", 8)
	if err != nil {
		return Config{}, err
	}
	if lockMax < 8 {
		return Config{}, fmt.Errorf("DATABASE_LOCK_MAX_CONNS must be at least 8 (2 maintenance + 6 request reserve slots)")
	}
	connMaxLifetime, err := durationEnv(getenv, "DATABASE_CONN_MAX_LIFETIME", 5*time.Minute)
	if err != nil {
		return Config{}, err
	}
	connMaxIdle, err := durationEnv(getenv, "DATABASE_CONN_MAX_IDLE_TIME", 30*time.Second)
	if err != nil {
		return Config{}, err
	}
	healthCheckPeriod, err := durationEnv(getenv, "DATABASE_HEALTH_CHECK_PERIOD", 15*time.Second)
	if err != nil {
		return Config{}, err
	}
	chunkBytes, err := intEnv(getenv, "MEDIA_UPLOAD_CHUNK_BYTES", 8*1024*1024)
	if err != nil {
		return Config{}, err
	}
	if chunkBytes > 32*1024*1024 {
		return Config{}, fmt.Errorf("MEDIA_UPLOAD_CHUNK_BYTES must be at most %d", 32*1024*1024)
	}
	stallTimeout, err := durationEnv(getenv, "MEDIA_UPLOAD_STALL_TIMEOUT", 30*time.Second)
	if err != nil {
		return Config{}, err
	}
	requestMaxDuration, err := durationEnv(getenv, "MEDIA_UPLOAD_REQUEST_MAX_DURATION", 5*time.Minute)
	if err != nil {
		return Config{}, err
	}
	finishMaxDuration, err := durationEnv(getenv, "MEDIA_UPLOAD_FINISH_MAX_DURATION", 30*time.Minute)
	if err != nil {
		return Config{}, err
	}
	leaseTTL, err := durationEnv(getenv, "MEDIA_UPLOAD_LEASE_TTL", 60*time.Second)
	if err != nil {
		return Config{}, err
	}
	sessionTTL, err := durationEnv(getenv, "MEDIA_UPLOAD_SESSION_TTL", 24*time.Hour)
	if err != nil {
		return Config{}, err
	}
	terminalRetention, err := durationEnv(getenv, "MEDIA_UPLOAD_TERMINAL_RETENTION", 24*time.Hour)
	if err != nil {
		return Config{}, err
	}
	authServiceURL, err := originEnv("AUTH_SERVICE_URL", stringEnv(getenv, "AUTH_SERVICE_URL", "http://auth:8082"))
	if err != nil {
		return Config{}, err
	}
	authJWKSURL, err := absoluteURLEnv(
		"AUTH_JWKS_URL",
		stringEnv(getenv, "AUTH_JWKS_URL", authServiceURL+"/auth/api/v1/jwks.json"),
	)
	if err != nil {
		return Config{}, err
	}
	authClockSkew, err := intRangeEnv(getenv, "MEDIA_AUTH_CLOCK_SKEW_SECONDS", 60, 0, 300)
	if err != nil {
		return Config{}, err
	}
	allowed := []string{}
	if raw := getenv("MEDIA_ALLOWED_MIME"); raw != "" {
		for _, value := range strings.Split(raw, ",") {
			if trimmed := strings.TrimSpace(value); trimmed != "" {
				allowed = append(allowed, trimmed)
			}
		}
	}
	logLevel, err := logLevelEnv(getenv)
	if err != nil {
		return Config{}, err
	}
	stripMetadata, err := boolEnv(getenv, "MEDIA_STRIP_METADATA", true)
	if err != nil {
		return Config{}, err
	}
	return Config{
		Host:                      stringEnv(getenv, "MEDIA_HOST", "0.0.0.0"),
		Port:                      port,
		DataDir:                   dataDir,
		TmpDir:                    tmpDir,
		APIToken:                  strings.TrimSpace(getenv("MEDIA_API_TOKEN")),
		DatabaseURL:               databaseURL,
		DatabaseMaxOpenConns:      maxOpen,
		DatabaseMaxIdleConns:      maxIdle,
		DatabaseLockMaxConns:      lockMax,
		DatabaseConnMaxLifetime:   connMaxLifetime,
		DatabaseConnMaxIdleTime:   connMaxIdle,
		DatabaseHealthCheckPeriod: healthCheckPeriod,
		AuthServiceURL:            authServiceURL,
		AuthJWKSURL:               authJWKSURL,
		AuthClockSkewSeconds:      authClockSkew,
		AuthVerifierClientSecret:  strings.TrimSpace(getenv("AUTH_VERIFIER_CLIENT_SECRET")),
		MaxUploadBytes:            int64(maxUploadMB) * 1024 * 1024,
		MaxPixels:                 maxPixels,
		Variants:                  variants,
		PosterWidth:               posterWidth,
		PosterSeek:                time.Duration(posterSeekMS) * time.Millisecond,
		AllowedMime:               allowed,
		StripMetadata:             stripMetadata,
		LogLevel:                  logLevel,
		UploadChunkBytes:          int64(chunkBytes),
		UploadStallTimeout:        stallTimeout,
		UploadRequestMaxDuration:  requestMaxDuration,
		UploadFinishMaxDuration:   finishMaxDuration,
		UploadLeaseTTL:            leaseTTL,
		UploadSessionTTL:          sessionTTL,
		UploadTerminalRetention:   terminalRetention,
		SettingsSeeds: map[string]string{
			"rate_limit_public":              trimmedEnv(getenv, "MEDIA_RATE_LIMIT_PUBLIC"),
			"rate_limit_private":             trimmedEnv(getenv, "MEDIA_RATE_LIMIT_PRIVATE"),
			"rate_limit_upload":              trimmedEnv(getenv, "MEDIA_RATE_LIMIT_UPLOAD"),
			"rate_limit_api":                 trimmedEnv(getenv, "MEDIA_RATE_LIMIT_API"),
			"rate_limit_gc":                  trimmedEnv(getenv, "MEDIA_RATE_LIMIT_GC"),
			"rate_limit_settings_write":      trimmedEnv(getenv, "MEDIA_RATE_LIMIT_SETTINGS_WRITE"),
			"rate_limit_window_seconds":      trimmedEnv(getenv, "MEDIA_RATE_LIMIT_WINDOW_SECONDS"),
			"rate_limit_max_entries":         trimmedEnv(getenv, "MEDIA_RATE_LIMIT_MAX_ENTRIES"),
			"max_upload_mb":                  trimmedEnv(getenv, "MEDIA_MAX_UPLOAD_MB"),
			"max_total_gb":                   trimmedEnv(getenv, "MEDIA_MAX_TOTAL_GB"),
			"private_url_ttl":                trimmedEnv(getenv, "MEDIA_PRIVATE_URL_TTL"),
			"transform_concurrency":          trimmedEnv(getenv, "MEDIA_TRANSFORM_CONCURRENCY"),
			"transform_queue":                trimmedEnv(getenv, "MEDIA_TRANSFORM_QUEUE"),
			"video_transcode_concurrency":    trimmedEnv(getenv, "MEDIA_VIDEO_TRANSCODE_CONCURRENCY"),
			"video_transcode_queue":          trimmedEnv(getenv, "MEDIA_VIDEO_TRANSCODE_QUEUE"),
			"audio_transcode_concurrency":    trimmedEnv(getenv, "MEDIA_AUDIO_TRANSCODE_CONCURRENCY"),
			"audio_transcode_queue":          trimmedEnv(getenv, "MEDIA_AUDIO_TRANSCODE_QUEUE"),
			"video_max_duration_seconds":     trimmedEnv(getenv, "MEDIA_VIDEO_MAX_DURATION_SECONDS"),
			"video_max_long_edge":            trimmedEnv(getenv, "MEDIA_VIDEO_MAX_LONG_EDGE"),
			"video_max_short_edge":           trimmedEnv(getenv, "MEDIA_VIDEO_MAX_SHORT_EDGE"),
			"audio_max_duration_seconds":     trimmedEnv(getenv, "MEDIA_AUDIO_MAX_DURATION_SECONDS"),
			"unreferenced_retention_days":    trimmedEnv(getenv, "MEDIA_UNREFERENCED_RETENTION_DAYS"),
			"orphan_grace_hours":             trimmedEnv(getenv, "MEDIA_ORPHAN_GRACE_HOURS"),
			"upload_sessions_per_subject":    trimmedEnv(getenv, "MEDIA_UPLOAD_SESSIONS_PER_SUBJECT"),
			"upload_sessions_total":          trimmedEnv(getenv, "MEDIA_UPLOAD_SESSIONS_TOTAL"),
			"upload_stream_concurrency":      trimmedEnv(getenv, "MEDIA_UPLOAD_STREAM_CONCURRENCY"),
			"upload_finish_concurrency":      trimmedEnv(getenv, "MEDIA_UPLOAD_FINISH_CONCURRENCY"),
			"upload_rate_mb_per_min":         trimmedEnv(getenv, "MEDIA_UPLOAD_RATE_MB_PER_MIN"),
			"upload_rate_burst_mb":           trimmedEnv(getenv, "MEDIA_UPLOAD_RATE_BURST_MB"),
			"upload_service_sessions":        trimmedEnv(getenv, "MEDIA_UPLOAD_SERVICE_SESSIONS"),
			"upload_service_rate_mb_per_min": trimmedEnv(getenv, "MEDIA_UPLOAD_SERVICE_RATE_MB_PER_MIN"),
			"upload_service_rate_burst_mb":   trimmedEnv(getenv, "MEDIA_UPLOAD_SERVICE_RATE_BURST_MB"),
			"gc_interval_hours":              trimmedEnv(getenv, "MEDIA_GC_INTERVAL_HOURS"),
		},
	}, nil
}
