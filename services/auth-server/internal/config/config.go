// Package config loads deployment configuration from the environment.
// Runtime-tunable policy (TTLs, limits, password minimum) lives in the
// database-backed settings store, seeded from these values on first boot.
package config

import (
	"fmt"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
)

// JSONBodyLimit is the only body type this service accepts.
const JSONBodyLimit = 1024 * 1024

type Config struct {
	Host     string
	Port     int
	KeyDir   string
	APIToken string
	Issuer   string
	LogLevel string

	DatabaseURL          string
	DatabaseMaxOpenConns int
	DatabaseMaxIdleConns int
	DatabaseLockMaxConns int
	// SettingsSeeds holds raw env values for first-boot settings seeding.
	SettingsSeeds map[string]string
}

// Getenv mirrors os.Getenv; tests inject a map-backed function.
type Getenv func(string) string

func stringEnv(getenv Getenv, name, fallback string) string {
	if raw := strings.TrimSpace(getenv(name)); raw != "" {
		return raw
	}
	return fallback
}

func logLevelEnv(getenv Getenv) (string, error) {
	level := strings.ToLower(stringEnv(getenv, "LOG_LEVEL", "info"))
	switch level {
	case "debug", "info", "warn", "error":
		return level, nil
	default:
		return "", fmt.Errorf("LOG_LEVEL must be one of debug, info, warn, error")
	}
}

func trimmedEnv(getenv func(string) string, name string) string {
	return strings.TrimSpace(getenv(name))
}

func intEnv(getenv Getenv, name string, fallback int) (int, error) {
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

func validateIssuer(raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") ||
		parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.ForceQuery ||
		parsed.Fragment != "" || (parsed.Path != "" && parsed.Path != "/") {
		return fmt.Errorf("AUTH_ISSUER must be an http(s) origin without path, query, or fragment")
	}
	return nil
}

func Load(getenv Getenv) (Config, error) {
	port, err := intEnv(getenv, "AUTH_PORT", 8082)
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
	maxIdle, err := intEnv(getenv, "DATABASE_MAX_IDLE_CONNS", 2)
	if err != nil {
		return Config{}, err
	}
	lockMax, err := intEnv(getenv, "DATABASE_LOCK_MAX_CONNS", 8)
	if err != nil {
		return Config{}, err
	}
	rawKeyDir := strings.TrimSpace(getenv("AUTH_KEY_DIR"))
	if rawKeyDir == "" {
		return Config{}, fmt.Errorf("AUTH_KEY_DIR is required")
	}
	keyDir, err := filepath.Abs(rawKeyDir)
	if err != nil {
		return Config{}, err
	}
	issuer := strings.TrimRight(stringEnv(getenv, "AUTH_ISSUER", "http://auth:8082"), "/")
	if issuer == "" {
		return Config{}, fmt.Errorf("AUTH_ISSUER must not be empty")
	}
	if err := validateIssuer(issuer); err != nil {
		return Config{}, err
	}
	logLevel, err := logLevelEnv(getenv)
	if err != nil {
		return Config{}, err
	}
	return Config{
		Host:                 stringEnv(getenv, "AUTH_HOST", "0.0.0.0"),
		Port:                 port,
		KeyDir:               keyDir,
		APIToken:             strings.TrimSpace(getenv("AUTH_API_TOKEN")),
		Issuer:               issuer,
		LogLevel:             logLevel,
		DatabaseURL:          databaseURL,
		DatabaseMaxOpenConns: maxOpen,
		DatabaseMaxIdleConns: maxIdle,
		DatabaseLockMaxConns: lockMax,
		SettingsSeeds: map[string]string{
			"session_idle_ttl_seconds":                    trimmedEnv(getenv, "AUTH_SESSION_IDLE_TTL_SECONDS"),
			"session_absolute_ttl_seconds":                trimmedEnv(getenv, "AUTH_SESSION_ABSOLUTE_TTL_SECONDS"),
			"session_touch_interval_seconds":              trimmedEnv(getenv, "AUTH_SESSION_TOUCH_INTERVAL_SECONDS"),
			"access_ttl_seconds":                          trimmedEnv(getenv, "AUTH_ACCESS_TTL_SECONDS"),
			"clock_skew_seconds":                          trimmedEnv(getenv, "AUTH_CLOCK_SKEW_SECONDS"),
			"token_ttl_seconds":                           trimmedEnv(getenv, "AUTH_TOKEN_TTL_SECONDS"),
			"capability_default_ttl_seconds":              trimmedEnv(getenv, "AUTH_CAPABILITY_DEFAULT_TTL_SECONDS"),
			"capability_max_ttl_seconds":                  trimmedEnv(getenv, "AUTH_CAPABILITY_MAX_TTL_SECONDS"),
			"capability_mint_rate_limit_per_client":       trimmedEnv(getenv, "AUTH_CAPABILITY_MINT_RATE_LIMIT_PER_CLIENT"),
			"capability_introspect_rate_limit_per_client": trimmedEnv(getenv, "AUTH_CAPABILITY_INTROSPECT_RATE_LIMIT_PER_CLIENT"),
			"access_introspect_rate_limit_per_client":     trimmedEnv(getenv, "AUTH_ACCESS_INTROSPECT_RATE_LIMIT_PER_CLIENT"),
			"access_token_mint_rate_limit_per_session":    trimmedEnv(getenv, "AUTH_ACCESS_TOKEN_MINT_RATE_LIMIT_PER_SESSION"),
			"password_min_length":                         trimmedEnv(getenv, "AUTH_PASSWORD_MIN_LENGTH"),
			"password_concurrency":                        trimmedEnv(getenv, "AUTH_PASSWORD_CONCURRENCY"),
			"password_queue":                              trimmedEnv(getenv, "AUTH_PASSWORD_QUEUE"),
			"login_rate_limit_per_ip":                     trimmedEnv(getenv, "AUTH_LOGIN_RATE_LIMIT_PER_IP"),
			"login_rate_limit_per_identifier":             trimmedEnv(getenv, "AUTH_LOGIN_RATE_LIMIT_PER_IDENTIFIER"),
			"token_confirm_rate_limit_per_ip":             trimmedEnv(getenv, "AUTH_TOKEN_CONFIRM_RATE_LIMIT_PER_IP"),
			"change_password_rate_limit_per_ip":           trimmedEnv(getenv, "AUTH_CHANGE_PASSWORD_RATE_LIMIT_PER_IP"),
			"change_password_rate_limit_per_identifier":   trimmedEnv(getenv, "AUTH_CHANGE_PASSWORD_RATE_LIMIT_PER_IDENTIFIER"),
			"account_mutation_rate_limit_per_ip":          trimmedEnv(getenv, "AUTH_ACCOUNT_MUTATION_RATE_LIMIT_PER_IP"),
			"account_mutation_rate_limit_per_identifier":  trimmedEnv(getenv, "AUTH_ACCOUNT_MUTATION_RATE_LIMIT_PER_IDENTIFIER"),
			"rate_limit_window_seconds":                   trimmedEnv(getenv, "AUTH_RATE_LIMIT_WINDOW_SECONDS"),
			"rate_limit_max_entries":                      trimmedEnv(getenv, "AUTH_RATE_LIMIT_MAX_ENTRIES"),
			"audit_retention_days":                        trimmedEnv(getenv, "AUTH_AUDIT_RETENTION_DAYS"),
			"gc_interval_hours":                           trimmedEnv(getenv, "AUTH_GC_INTERVAL_HOURS"),
		},
	}, nil
}
