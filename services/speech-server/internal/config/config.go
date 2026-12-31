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

// Env is an environment lookup. The boolean reports whether the variable is
// present, so an explicitly empty value can differ from an unset one where the
// plan gives that meaning (the phrase-profile seed).
type Env func(string) (string, bool)

// Config is the process-level configuration. These values belong to the
// process or deployment and cannot change without a restart or rebuild; live
// policy lives in the settings store.
type Config struct {
	Host         string
	Port         int
	PublicOrigin string

	AuthServiceURL string
	AuthJWKSURL    string
	AuthAudience   string

	APIToken string

	DatabaseURL               string
	DatabaseMaxOpenConns      int
	DatabaseMaxIdleConns      int
	DatabaseLockMaxConns      int
	DatabaseConnMaxLifetime   time.Duration
	DatabaseConnMaxIdleTime   time.Duration
	DatabaseHealthCheckPeriod time.Duration

	ASRModelDir string
	TTSModelDir string

	TTSVoiceID          string
	TTSThreads          int
	TTSMaxConcurrency   int
	TTSQueueDepth       int
	TTSSentenceMaxChars int
	TTSRequestTimeout   time.Duration
	TTSWriteIdleTimeout time.Duration
	TTSMaxBodyBytes     int
	ASREndpointRule1    time.Duration
	ASREndpointRule2    time.Duration
	ASREndpointRule3    time.Duration
	ModelThreads        int
	LogLevel            string
	SettingsSeeds       map[string]string
	ProfileSeed         ProfileSeed
}

// ProfileSeed is the raw first-boot phrase-profile configuration. The settings
// package validates it and creates the profile only when Phrases is non-empty.
type ProfileSeed struct {
	ID      string
	Label   string
	Phrases string
}

var audiencePattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)

func envValue(env Env, name string) string {
	if v, ok := env(name); ok {
		return v
	}
	return ""
}

func durationEnv(env Env, name string, fallback time.Duration) (time.Duration, error) {
	raw := strings.TrimSpace(envValue(env, name))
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

func stringEnv(env Env, name, fallback string) string {
	if raw, ok := env(name); ok {
		if trimmed := strings.TrimSpace(raw); trimmed != "" {
			return trimmed
		}
	}
	return fallback
}

func logLevelEnv(env Env) (string, error) {
	level := strings.ToLower(stringEnv(env, "LOG_LEVEL", "info"))
	switch level {
	case "debug", "info", "warn", "error":
		return level, nil
	default:
		return "", fmt.Errorf("LOG_LEVEL must be one of debug, info, warn, error")
	}
}

func intEnv(env Env, name string, fallback int) (int, error) {
	raw, ok := env(name)
	raw = strings.TrimSpace(raw)
	if !ok || raw == "" {
		return fallback, nil
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value <= 0 {
		return 0, fmt.Errorf("%s must be a positive integer", name)
	}
	return value, nil
}

// intRangeEnv parses an optional integer and rejects values outside an
// explicit inclusive range.
func intRangeEnv(env Env, name string, fallback, minValue, maxValue int) (int, error) {
	raw, ok := env(name)
	raw = strings.TrimSpace(raw)
	if !ok || raw == "" {
		return fallback, nil
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value < minValue || value > maxValue {
		return 0, fmt.Errorf("%s must be an integer between %d and %d", name, minValue, maxValue)
	}
	return value, nil
}

// secondsEnv parses an optional positive duration expressed in seconds.
func secondsEnv(env Env, name string, fallback, minValue, maxValue int) (time.Duration, error) {
	value, err := intRangeEnv(env, name, fallback, minValue, maxValue)
	if err != nil {
		return 0, err
	}
	return time.Duration(value) * time.Second, nil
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

// originEnv validates an absolute HTTP(S) origin with no path, query, or
// fragment and returns its canonical URL.origin form.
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
	return canonicalOrigin(parsed.Scheme, parsed.Host), nil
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

// insideDir reports whether path is strictly inside dir. The backup volume and
// the no-persistence assertion cover dir, so the database must live under it.
func insideDir(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	if err != nil || rel == "." || rel == ".." || filepath.IsAbs(rel) ||
		strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	return true
}

// trimmedEnv normalizes a raw setting seed at the environment boundary, so the
// settings store can parse `SPEECH_INTERRUPT_CONFIRM_TIMEOUT_MS=" 500 "` like
// `500`.
func trimmedEnv(env Env, name string) string {
	raw, _ := env(name)
	return strings.TrimSpace(raw)
}

func Load(env Env) (Config, error) {
	port, err := intRangeEnv(env, "SPEECH_PORT", 8083, 1, 65535)
	if err != nil {
		return Config{}, err
	}
	publicOrigin, err := originEnv("PUBLIC_ORIGIN", stringEnv(env, "PUBLIC_ORIGIN", ""))
	if err != nil {
		return Config{}, err
	}
	authServiceURL, err := originEnv("SPEECH_AUTH_SERVICE_URL", stringEnv(env, "SPEECH_AUTH_SERVICE_URL", "http://auth:8082"))
	if err != nil {
		return Config{}, err
	}
	authJWKSURL, err := absoluteURLEnv(
		"SPEECH_AUTH_JWKS_URL",
		stringEnv(env, "SPEECH_AUTH_JWKS_URL", authServiceURL+"/auth/api/v1/jwks.json"),
	)
	if err != nil {
		return Config{}, err
	}
	authAudience := stringEnv(env, "SPEECH_AUTH_AUDIENCE", "speech")
	if !audiencePattern.MatchString(authAudience) {
		return Config{}, fmt.Errorf("SPEECH_AUTH_AUDIENCE must match %s", audiencePattern)
	}

	databaseURL := strings.TrimSpace(envValue(env, "DATABASE_URL"))
	if databaseURL == "" {
		return Config{}, fmt.Errorf("DATABASE_URL is required")
	}
	dbMaxOpen, err := intRangeEnv(env, "DATABASE_MAX_OPEN_CONNS", 8, 1, 1000)
	if err != nil {
		return Config{}, err
	}
	dbMaxIdle, err := intRangeEnv(env, "DATABASE_MAX_IDLE_CONNS", 2, 1, 1000)
	if err != nil {
		return Config{}, err
	}
	if dbMaxIdle > dbMaxOpen {
		return Config{}, fmt.Errorf("DATABASE_MAX_IDLE_CONNS must not exceed DATABASE_MAX_OPEN_CONNS")
	}
	dbLockMax, err := intRangeEnv(env, "DATABASE_LOCK_MAX_CONNS", 8, 2, 8)
	if err != nil {
		return Config{}, err
	}
	dbMaxLifetime, err := durationEnv(env, "DATABASE_CONN_MAX_LIFETIME", 5*time.Minute)
	if err != nil {
		return Config{}, err
	}
	dbMaxIdleTime, err := durationEnv(env, "DATABASE_CONN_MAX_IDLE_TIME", 30*time.Second)
	if err != nil {
		return Config{}, err
	}
	dbHealthPeriod, err := durationEnv(env, "DATABASE_HEALTH_CHECK_PERIOD", 15*time.Second)
	if err != nil {
		return Config{}, err
	}

	ttsMaxConcurrency, err := intEnv(env, "SPEECH_TTS_MAX_CONCURRENCY", 1)
	if err != nil {
		return Config{}, err
	}
	if ttsMaxConcurrency != 1 {
		return Config{}, fmt.Errorf("SPEECH_TTS_MAX_CONCURRENCY must be 1 in v1")
	}
	ttsThreads, err := intRangeEnv(env, "SPEECH_TTS_THREADS", 1, 1, 64)
	if err != nil {
		return Config{}, err
	}
	ttsQueueDepth, err := intRangeEnv(env, "SPEECH_TTS_QUEUE_DEPTH", 2, 0, 16)
	if err != nil {
		return Config{}, err
	}
	ttsSentenceMaxChars, err := intRangeEnv(env, "SPEECH_TTS_SENTENCE_MAX_CHARS", 300, 1, 4000)
	if err != nil {
		return Config{}, err
	}
	ttsRequestTimeout, err := secondsEnv(env, "SPEECH_TTS_REQUEST_TIMEOUT_SECONDS", 120, 1, 600)
	if err != nil {
		return Config{}, err
	}
	ttsWriteIdleTimeout, err := secondsEnv(env, "SPEECH_TTS_WRITE_IDLE_TIMEOUT_SECONDS", 30, 1, 300)
	if err != nil {
		return Config{}, err
	}
	ttsMaxBodyBytes, err := intRangeEnv(env, "SPEECH_TTS_MAX_BODY_BYTES", 32768, 1024, 1024*1024)
	if err != nil {
		return Config{}, err
	}
	asrRule1, err := intRangeEnv(env, "SPEECH_ASR_ENDPOINT_RULE1_MS", 2400, 0, 60000)
	if err != nil {
		return Config{}, err
	}
	asrRule2, err := intRangeEnv(env, "SPEECH_ASR_ENDPOINT_RULE2_MS", 1200, 0, 60000)
	if err != nil {
		return Config{}, err
	}
	asrRule3, err := intRangeEnv(env, "SPEECH_ASR_ENDPOINT_RULE3_S", 20, 0, 600)
	if err != nil {
		return Config{}, err
	}
	modelThreads, err := intRangeEnv(env, "SPEECH_MODEL_THREADS", 1, 1, 64)
	if err != nil {
		return Config{}, err
	}
	logLevel, err := logLevelEnv(env)
	if err != nil {
		return Config{}, err
	}

	// The documented default profile is used only when the variable is
	// absent. An explicitly empty value ships no profile.
	profilePhrases := "stop,cancel"
	if raw, ok := env("SPEECH_INTERRUPT_SEED_PHRASES"); ok {
		profilePhrases = strings.TrimSpace(raw)
	}
	apiToken, _ := env("SPEECH_API_TOKEN")

	return Config{
		Host:                      stringEnv(env, "SPEECH_HOST", "0.0.0.0"),
		Port:                      port,
		PublicOrigin:              publicOrigin,
		AuthServiceURL:            authServiceURL,
		AuthJWKSURL:               authJWKSURL,
		AuthAudience:              authAudience,
		APIToken:                  strings.TrimSpace(apiToken),
		DatabaseURL:               databaseURL,
		DatabaseMaxOpenConns:      dbMaxOpen,
		DatabaseMaxIdleConns:      dbMaxIdle,
		DatabaseLockMaxConns:      dbLockMax,
		DatabaseConnMaxLifetime:   dbMaxLifetime,
		DatabaseConnMaxIdleTime:   dbMaxIdleTime,
		DatabaseHealthCheckPeriod: dbHealthPeriod,
		ASRModelDir:               filepath.Clean(stringEnv(env, "SPEECH_ASR_MODEL_DIR", "/app/models/asr")),
		TTSModelDir:               filepath.Clean(stringEnv(env, "SPEECH_TTS_MODEL_DIR", "/app/models/tts")),
		TTSVoiceID:                stringEnv(env, "SPEECH_TTS_VOICE_ID", "en_US-ljspeech-medium"),
		TTSThreads:                ttsThreads,
		TTSMaxConcurrency:         ttsMaxConcurrency,
		TTSQueueDepth:             ttsQueueDepth,
		TTSSentenceMaxChars:       ttsSentenceMaxChars,
		TTSRequestTimeout:         ttsRequestTimeout,
		TTSWriteIdleTimeout:       ttsWriteIdleTimeout,
		TTSMaxBodyBytes:           ttsMaxBodyBytes,
		ASREndpointRule1:          time.Duration(asrRule1) * time.Millisecond,
		ASREndpointRule2:          time.Duration(asrRule2) * time.Millisecond,
		ASREndpointRule3:          time.Duration(asrRule3) * time.Second,
		ModelThreads:              modelThreads,
		LogLevel:                  logLevel,
		SettingsSeeds: map[string]string{
			"interrupt_confirm_timeout_ms":        trimmedEnv(env, "SPEECH_INTERRUPT_CONFIRM_TIMEOUT_MS"),
			"interrupt_confirm_window_ms":         trimmedEnv(env, "SPEECH_INTERRUPT_CONFIRM_WINDOW_MS"),
			"interrupt_confirm_silence_ms":        trimmedEnv(env, "SPEECH_INTERRUPT_CONFIRM_SILENCE_MS"),
			"interrupt_confirm_budget_per_10s":    trimmedEnv(env, "SPEECH_INTERRUPT_CONFIRM_BUDGET_PER_10S"),
			"interrupt_ring_buffer_ms":            trimmedEnv(env, "SPEECH_INTERRUPT_RING_BUFFER_MS"),
			"asr_partial_interval_ms":             trimmedEnv(env, "SPEECH_ASR_PARTIAL_INTERVAL_MS"),
			"max_sessions":                        trimmedEnv(env, "SPEECH_MAX_SESSIONS"),
			"max_sessions_per_subject":            trimmedEnv(env, "SPEECH_MAX_SESSIONS_PER_SUBJECT"),
			"max_session_seconds":                 trimmedEnv(env, "SPEECH_MAX_SESSION_SECONDS"),
			"max_frame_bytes":                     trimmedEnv(env, "SPEECH_MAX_FRAME_BYTES"),
			"max_queued_audio_ms":                 trimmedEnv(env, "SPEECH_MAX_QUEUED_AUDIO_MS"),
			"idle_timeout_seconds":                trimmedEnv(env, "SPEECH_IDLE_TIMEOUT_SECONDS"),
			"mode_switches_per_minute":            trimmedEnv(env, "SPEECH_MODE_SWITCHES_PER_MINUTE"),
			"tts_speed":                           trimmedEnv(env, "SPEECH_TTS_SPEED"),
			"tts_max_chars":                       trimmedEnv(env, "SPEECH_TTS_MAX_CHARS"),
			"tts_max_requests":                    trimmedEnv(env, "SPEECH_TTS_MAX_REQUESTS"),
			"tts_requests_per_minute_per_subject": trimmedEnv(env, "SPEECH_TTS_REQUESTS_PER_MINUTE_PER_SUBJECT"),
			"rate_limit_assets_per_ip":            trimmedEnv(env, "SPEECH_RATE_LIMIT_ASSETS_PER_IP"),
			"rate_limit_recognition_per_ip":       trimmedEnv(env, "SPEECH_RATE_LIMIT_RECOGNITION_PER_IP"),
			"rate_limit_synthesis_per_ip":         trimmedEnv(env, "SPEECH_RATE_LIMIT_SYNTHESIS_PER_IP"),
			"rate_limit_window_seconds":           trimmedEnv(env, "SPEECH_RATE_LIMIT_WINDOW_SECONDS"),
			"rate_limit_max_entries":              trimmedEnv(env, "SPEECH_RATE_LIMIT_MAX_ENTRIES"),
		},
		ProfileSeed: ProfileSeed{
			ID:      stringEnv(env, "SPEECH_INTERRUPT_SEED_PROFILE_ID", "interrupt"),
			Label:   stringEnv(env, "SPEECH_INTERRUPT_SEED_PROFILE_LABEL", "Interrupt"),
			Phrases: profilePhrases,
		},
	}, nil
}
