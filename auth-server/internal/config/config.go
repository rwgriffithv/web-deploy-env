// Package config loads deployment configuration from the environment.
// Runtime-tunable policy (TTLs, limits, password minimum) lives in the
// database-backed settings store, seeded from these values on first boot.
package config

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
)

// JSONBodyLimit is the only body type this service accepts.
const JSONBodyLimit = 1024 * 1024

type Config struct {
	Host          string
	Port          int
	DataDir       string
	DBPath        string
	APIToken      string
	SigningSecret string
	LogLevel      string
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

// trimmedEnv normalizes a raw setting seed at the environment boundary, so the
// settings store can parse `AUTH_ACCESS_TTL_SECONDS=" 3600 "` like `3600`.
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

func Load(getenv Getenv) (Config, error) {
	port, err := intEnv(getenv, "AUTH_PORT", 8082)
	if err != nil {
		return Config{}, err
	}
	dataDir, err := filepath.Abs(stringEnv(getenv, "AUTH_DATA_DIR", "./data/auth"))
	if err != nil {
		return Config{}, err
	}
	dbPath, err := filepath.Abs(stringEnv(getenv, "AUTH_DB_PATH", "./data/auth/db/auth.db"))
	if err != nil {
		return Config{}, err
	}
	return Config{
		Host:          stringEnv(getenv, "AUTH_HOST", "0.0.0.0"),
		Port:          port,
		DataDir:       dataDir,
		DBPath:        dbPath,
		APIToken:      strings.TrimSpace(getenv("AUTH_API_TOKEN")),
		SigningSecret: strings.TrimSpace(getenv("AUTH_SIGNING_SECRET")),
		LogLevel:      stringEnv(getenv, "LOG_LEVEL", "info"),
		SettingsSeeds: map[string]string{
			"access_ttl_seconds":                         trimmedEnv(getenv, "AUTH_ACCESS_TTL_SECONDS"),
			"refresh_ttl_seconds":                        trimmedEnv(getenv, "AUTH_REFRESH_TTL_SECONDS"),
			"token_ttl_seconds":                          trimmedEnv(getenv, "AUTH_TOKEN_TTL_SECONDS"),
			"password_min_length":                        trimmedEnv(getenv, "AUTH_PASSWORD_MIN_LENGTH"),
			"login_rate_limit_per_ip":                    trimmedEnv(getenv, "AUTH_LOGIN_RATE_LIMIT_PER_IP"),
			"login_rate_limit_per_identifier":            trimmedEnv(getenv, "AUTH_LOGIN_RATE_LIMIT_PER_IDENTIFIER"),
			"refresh_rate_limit_per_ip":                  trimmedEnv(getenv, "AUTH_REFRESH_RATE_LIMIT_PER_IP"),
			"token_confirm_rate_limit_per_ip":            trimmedEnv(getenv, "AUTH_TOKEN_CONFIRM_RATE_LIMIT_PER_IP"),
			"change_password_rate_limit_per_ip":          trimmedEnv(getenv, "AUTH_CHANGE_PASSWORD_RATE_LIMIT_PER_IP"),
			"change_password_rate_limit_per_identifier":  trimmedEnv(getenv, "AUTH_CHANGE_PASSWORD_RATE_LIMIT_PER_IDENTIFIER"),
			"account_mutation_rate_limit_per_ip":         trimmedEnv(getenv, "AUTH_ACCOUNT_MUTATION_RATE_LIMIT_PER_IP"),
			"account_mutation_rate_limit_per_identifier": trimmedEnv(getenv, "AUTH_ACCOUNT_MUTATION_RATE_LIMIT_PER_IDENTIFIER"),
			"rate_limit_window_seconds":                  trimmedEnv(getenv, "AUTH_RATE_LIMIT_WINDOW_SECONDS"),
			"audit_retention_days":                       trimmedEnv(getenv, "AUTH_AUDIT_RETENTION_DAYS"),
		},
	}, nil
}
