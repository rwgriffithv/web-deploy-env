// Package config loads deployment configuration from the environment.
// Runtime-tunable policy lives in the database-backed settings store, seeded
// from these values on first boot.
package config

import (
	"fmt"
	"net"
	"net/mail"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// JSONBodyLimit bounds JSON request bodies (1 MiB).
const JSONBodyLimit = 1024 * 1024

type SMTPConfig struct {
	Host     string
	Port     int
	Username string
	Password string
	From     string
	TLSMode  string
}

func (s SMTPConfig) Enabled() bool { return s.Host != "" }

type Config struct {
	Host                      string
	Port                      int
	PublicOrigin              string
	DatabaseURL               string
	DatabaseMaxOpenConns      int
	DatabaseMaxIdleConns      int
	DatabaseLockMaxConns      int
	DatabaseConnMaxLifetime   time.Duration
	DatabaseConnMaxIdleTime   time.Duration
	DatabaseHealthCheckPeriod time.Duration
	APIToken                  string
	CursorKey                 string
	AuthServiceURL            string
	AuthJWKSURL               string
	AuthClockSkewSeconds      int
	SMTP                      SMTPConfig
	LogLevel                  string
	SettingsSeeds             map[string]string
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

func durationEnv(getenv func(string) string, name string, fallback time.Duration) (time.Duration, error) {
	raw := strings.TrimSpace(getenv(name))
	if raw == "" {
		return fallback, nil
	}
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

// trimmedEnv normalizes a raw setting seed at the environment boundary.
func trimmedEnv(getenv func(string) string, name string) string {
	return strings.TrimSpace(getenv(name))
}

func canonicalOrigin(scheme, host string) string {
	scheme = strings.ToLower(scheme)
	host = strings.ToLower(host)
	if (scheme == "http" && strings.HasSuffix(host, ":80")) ||
		(scheme == "https" && strings.HasSuffix(host, ":443")) {
		host = host[:strings.LastIndex(host, ":")]
	}
	return scheme + "://" + host
}

func originEnv(name, raw string) (string, error) {
	raw = strings.TrimRight(strings.TrimSpace(raw), "/")
	if raw == "" {
		return "", fmt.Errorf("%s is required", name)
	}
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") ||
		parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" ||
		parsed.Fragment != "" || (parsed.Path != "" && parsed.Path != "/") {
		return "", fmt.Errorf("%s must be an absolute http(s) origin with no path, query, or fragment", name)
	}
	// Canonicalize like the app's PUBLIC_ORIGIN: lowercase scheme/host and omit an
	// explicit default port so equivalent operator spellings compare equal.
	return canonicalOrigin(parsed.Scheme, parsed.Host), nil
}

// URLOrigin returns the canonical origin for an absolute HTTP(S) URL.
func URLOrigin(parsed *url.URL) string {
	if parsed == nil {
		return ""
	}
	return canonicalOrigin(parsed.Scheme, parsed.Host)
}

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

const (
	defaultSMTPHost = "smtp.gmail.com"
	defaultSMTPPort = 587
)

func validFrom(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("MESSAGE_SMTP_FROM is required when SMTP is configured")
	}
	if strings.ContainsAny(raw, "\r\n") {
		return "", fmt.Errorf("MESSAGE_SMTP_FROM must not contain CR or LF")
	}
	parsed, err := mail.ParseAddress(raw)
	if err != nil || parsed.Address != raw || parsed.Name != "" {
		return "", fmt.Errorf("MESSAGE_SMTP_FROM must be a bare email address")
	}
	return raw, nil
}

func privateRelayHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast()
}

func loadSMTP(getenv func(string) string) (SMTPConfig, error) {
	host := strings.TrimSpace(getenv("MESSAGE_SMTP_HOST"))
	from := strings.TrimSpace(getenv("MESSAGE_SMTP_FROM"))
	username := strings.TrimSpace(getenv("MESSAGE_SMTP_USERNAME"))
	password := getenv("MESSAGE_SMTP_PASSWORD")
	if host == "" && from == "" && username == "" && password == "" {
		return SMTPConfig{}, nil
	}
	gmailDefaults := host == ""
	if gmailDefaults {
		host = defaultSMTPHost
	}
	if strings.ContainsAny(host, "/ \t\r\n") {
		return SMTPConfig{}, fmt.Errorf("MESSAGE_SMTP_HOST must be a hostname or IP address")
	}
	if strings.Contains(host, ":") && net.ParseIP(host) == nil {
		return SMTPConfig{}, fmt.Errorf("MESSAGE_SMTP_HOST must not include a port")
	}
	port, err := intRangeEnv(getenv, "MESSAGE_SMTP_PORT", defaultSMTPPort, 1, 65535)
	if err != nil {
		return SMTPConfig{}, err
	}
	gmail := gmailDefaults || strings.EqualFold(host, defaultSMTPHost)
	if gmail {
		if from == "" {
			return SMTPConfig{}, fmt.Errorf("MESSAGE_SMTP_FROM is required for Gmail SMTP")
		}
		if username == "" {
			return SMTPConfig{}, fmt.Errorf("MESSAGE_SMTP_USERNAME is required for Gmail SMTP")
		}
		if password == "" {
			return SMTPConfig{}, fmt.Errorf("MESSAGE_SMTP_PASSWORD is required for Gmail SMTP")
		}
	}
	from, err = validFrom(from)
	if err != nil {
		return SMTPConfig{}, err
	}
	tlsMode := strings.ToLower(stringEnv(getenv, "MESSAGE_SMTP_TLS", "starttls"))
	switch tlsMode {
	case "starttls", "implicit", "none":
	default:
		return SMTPConfig{}, fmt.Errorf("MESSAGE_SMTP_TLS must be starttls, implicit, or none")
	}
	if (username == "") != (password == "") {
		return SMTPConfig{}, fmt.Errorf("MESSAGE_SMTP_USERNAME and MESSAGE_SMTP_PASSWORD must be set together")
	}
	if tlsMode == "none" {
		if username != "" || password != "" {
			return SMTPConfig{}, fmt.Errorf("MESSAGE_SMTP_TLS=none requires SMTP authentication to be disabled")
		}
		if !privateRelayHost(host) {
			return SMTPConfig{}, fmt.Errorf("MESSAGE_SMTP_TLS=none is allowed only for a loopback or private relay")
		}
	}
	return SMTPConfig{
		Host:     host,
		Port:     port,
		Username: username,
		Password: password,
		From:     from,
		TLSMode:  tlsMode,
	}, nil
}

func Load(getenv func(string) string) (Config, error) {
	port, err := intRangeEnv(getenv, "MESSAGE_PORT", 8084, 1, 65535)
	if err != nil {
		return Config{}, err
	}
	publicOrigin, err := originEnv("PUBLIC_ORIGIN", stringEnv(getenv, "PUBLIC_ORIGIN", ""))
	if err != nil {
		return Config{}, err
	}
	databaseURL := strings.TrimSpace(getenv("DATABASE_URL"))
	if databaseURL == "" {
		return Config{}, fmt.Errorf("DATABASE_URL is required")
	}
	dbMaxOpen, err := intRangeEnv(getenv, "DATABASE_MAX_OPEN_CONNS", 8, 1, 1000)
	if err != nil {
		return Config{}, err
	}
	dbMaxIdle, err := intRangeEnv(getenv, "DATABASE_MAX_IDLE_CONNS", 2, 1, 1000)
	if err != nil {
		return Config{}, err
	}
	if dbMaxIdle > dbMaxOpen {
		return Config{}, fmt.Errorf("DATABASE_MAX_IDLE_CONNS must not exceed DATABASE_MAX_OPEN_CONNS")
	}
	dbLockMax, err := intRangeEnv(getenv, "DATABASE_LOCK_MAX_CONNS", 8, 2, 8)
	if err != nil {
		return Config{}, err
	}
	dbMaxLifetime, err := durationEnv(getenv, "DATABASE_CONN_MAX_LIFETIME", 5*time.Minute)
	if err != nil {
		return Config{}, err
	}
	dbMaxIdleTime, err := durationEnv(getenv, "DATABASE_CONN_MAX_IDLE_TIME", 30*time.Second)
	if err != nil {
		return Config{}, err
	}
	dbHealthPeriod, err := durationEnv(getenv, "DATABASE_HEALTH_CHECK_PERIOD", 15*time.Second)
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
	clockSkew, err := intRangeEnv(getenv, "MESSAGE_AUTH_CLOCK_SKEW_SECONDS", 60, 0, 300)
	if err != nil {
		return Config{}, err
	}
	smtp, err := loadSMTP(getenv)
	if err != nil {
		return Config{}, err
	}
	apiToken := strings.TrimSpace(getenv("MESSAGE_API_TOKEN"))
	if apiToken == "" {
		return Config{}, fmt.Errorf("MESSAGE_API_TOKEN is required for service authentication")
	}
	cursorKey := strings.TrimSpace(getenv("MESSAGE_CURSOR_KEY"))
	if cursorKey == "" {
		return Config{}, fmt.Errorf("MESSAGE_CURSOR_KEY is required for cursor sealing")
	}
	if len(cursorKey) < 32 {
		return Config{}, fmt.Errorf("MESSAGE_CURSOR_KEY must be at least 32 bytes")
	}
	logLevel, err := logLevelEnv(getenv)
	if err != nil {
		return Config{}, err
	}
	return Config{
		Host:                      stringEnv(getenv, "MESSAGE_HOST", "0.0.0.0"),
		Port:                      port,
		PublicOrigin:              publicOrigin,
		DatabaseURL:               databaseURL,
		DatabaseMaxOpenConns:      dbMaxOpen,
		DatabaseMaxIdleConns:      dbMaxIdle,
		DatabaseLockMaxConns:      dbLockMax,
		DatabaseConnMaxLifetime:   dbMaxLifetime,
		DatabaseConnMaxIdleTime:   dbMaxIdleTime,
		DatabaseHealthCheckPeriod: dbHealthPeriod,
		APIToken:                  apiToken,
		CursorKey:                 cursorKey,
		AuthServiceURL:            authServiceURL,
		AuthJWKSURL:               authJWKSURL,
		AuthClockSkewSeconds:      clockSkew,
		SMTP:                      smtp,
		LogLevel:                  logLevel,
		SettingsSeeds: map[string]string{
			"rate_limit_send":                       trimmedEnv(getenv, "MESSAGE_RATE_LIMIT_SEND"),
			"rate_limit_send_global":                trimmedEnv(getenv, "MESSAGE_RATE_LIMIT_SEND_GLOBAL"),
			"rate_limit_read":                       trimmedEnv(getenv, "MESSAGE_RATE_LIMIT_READ"),
			"rate_limit_address":                    trimmedEnv(getenv, "MESSAGE_RATE_LIMIT_ADDRESS"),
			"rate_limit_gc":                         trimmedEnv(getenv, "MESSAGE_RATE_LIMIT_GC"),
			"rate_limit_settings_write":             trimmedEnv(getenv, "MESSAGE_RATE_LIMIT_SETTINGS_WRITE"),
			"rate_limit_window_seconds":             trimmedEnv(getenv, "MESSAGE_RATE_LIMIT_WINDOW_SECONDS"),
			"rate_limit_max_entries":                trimmedEnv(getenv, "MESSAGE_RATE_LIMIT_MAX_ENTRIES"),
			"soft_delete_retention_days":            trimmedEnv(getenv, "MESSAGE_SOFT_DELETE_RETENTION_DAYS"),
			"delivery_max_age_days":                 trimmedEnv(getenv, "MESSAGE_DELIVERY_MAX_AGE_DAYS"),
			"idempotency_tombstone_days":            trimmedEnv(getenv, "MESSAGE_IDEMPOTENCY_TOMBSTONE_DAYS"),
			"email_job_retention_days":              trimmedEnv(getenv, "MESSAGE_EMAIL_JOB_RETENTION_DAYS"),
			"gc_interval_hours":                     trimmedEnv(getenv, "MESSAGE_GC_INTERVAL_HOURS"),
			"verification_resend_cooldown_seconds":  trimmedEnv(getenv, "MESSAGE_VERIFICATION_RESEND_COOLDOWN_SECONDS"),
			"email_max_attempts":                    trimmedEnv(getenv, "MESSAGE_EMAIL_MAX_ATTEMPTS"),
			"email_backoff_base_seconds":            trimmedEnv(getenv, "MESSAGE_EMAIL_BACKOFF_BASE_SECONDS"),
			"email_backoff_max_seconds":             trimmedEnv(getenv, "MESSAGE_EMAIL_BACKOFF_MAX_SECONDS"),
			"email_global_per_minute":               trimmedEnv(getenv, "MESSAGE_EMAIL_GLOBAL_PER_MINUTE"),
			"email_per_recipient_per_hour":          trimmedEnv(getenv, "MESSAGE_EMAIL_PER_RECIPIENT_PER_HOUR"),
			"max_group_members":                     trimmedEnv(getenv, "MESSAGE_MAX_GROUP_MEMBERS"),
			"max_group_recipients":                  trimmedEnv(getenv, "MESSAGE_MAX_GROUP_RECIPIENTS"),
			"max_group_batch_recipients":            trimmedEnv(getenv, "MESSAGE_MAX_GROUP_BATCH_RECIPIENTS"),
			"max_sync_recipients":                   trimmedEnv(getenv, "MESSAGE_MAX_SYNC_RECIPIENTS"),
			"fanout_batch_size":                     trimmedEnv(getenv, "MESSAGE_FANOUT_BATCH_SIZE"),
			"fanout_max_attempts":                   trimmedEnv(getenv, "MESSAGE_FANOUT_MAX_ATTEMPTS"),
			"fanout_retry_base_seconds":             trimmedEnv(getenv, "MESSAGE_FANOUT_RETRY_BASE_SECONDS"),
			"fanout_retry_max_seconds":              trimmedEnv(getenv, "MESSAGE_FANOUT_RETRY_MAX_SECONDS"),
			"fanout_failed_retention_days":          trimmedEnv(getenv, "MESSAGE_FANOUT_FAILED_RETENTION_DAYS"),
			"fanout_max_pending_deliveries":         trimmedEnv(getenv, "MESSAGE_FANOUT_MAX_PENDING_DELIVERIES"),
			"fanout_max_pending_jobs_per_principal": trimmedEnv(getenv, "MESSAGE_FANOUT_MAX_PENDING_JOBS_PER_PRINCIPAL"),
			"max_open_audiences_per_principal":      trimmedEnv(getenv, "MESSAGE_MAX_OPEN_AUDIENCES_PER_PRINCIPAL"),
			"group_membership_retention_days":       trimmedEnv(getenv, "MESSAGE_GROUP_MEMBERSHIP_RETENTION_DAYS"),
			"audience_retention_days":               trimmedEnv(getenv, "MESSAGE_AUDIENCE_RETENTION_DAYS"),
			"rate_limit_group_manage":               trimmedEnv(getenv, "MESSAGE_RATE_LIMIT_GROUP_MANAGE"),
			"rate_limit_group_send":                 trimmedEnv(getenv, "MESSAGE_RATE_LIMIT_GROUP_SEND"),
			"rate_limit_group_send_global":          trimmedEnv(getenv, "MESSAGE_RATE_LIMIT_GROUP_SEND_GLOBAL"),
			"rate_limit_moderation_write":           trimmedEnv(getenv, "MESSAGE_RATE_LIMIT_MODERATION_WRITE"),
			"moderation_history_retention_days":     trimmedEnv(getenv, "MESSAGE_MODERATION_HISTORY_RETENTION_DAYS"),
		},
	}, nil
}
