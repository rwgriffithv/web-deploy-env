import path from "node:path";

// JSON bodies are the only bodies this service accepts; the media server's
// streamed upload path does not apply here.
export const JSON_BODY_LIMIT = 1024 * 1024;

// Deployment config only. Runtime-tunable policy (TTLs, password minimum,
// rate limits, audit retention) lives in the DB-backed SettingsStore
// (settings.ts), seeded from AUTH_* env vars on first boot.
export interface Config {
  host: string;
  port: number;
  dataDir: string;
  dbPath: string;
  apiToken: string | null;
  signingSecret: string | null;
  logLevel: string;
  /** Raw env values for first-boot settings seeding (same env map passed to loadConfig). */
  settingsSeeds: Record<string, string | undefined>;
}

function stringEnv(env: NodeJS.ProcessEnv, name: string, fallback: string): string {
  const raw = env[name]?.trim();
  return raw ? raw : fallback;
}

function intEnv(env: NodeJS.ProcessEnv, name: string, fallback: number): number {
  const raw = env[name];
  if (raw === undefined || raw === "") {
    return fallback;
  }
  const value = Number(raw);
  if (!Number.isInteger(value) || value <= 0) {
    throw new Error(`${name} must be a positive integer`);
  }
  return value;
}

export function loadConfig(env: NodeJS.ProcessEnv = process.env): Config {
  const dataDir = path.resolve(stringEnv(env, "AUTH_DATA_DIR", "./data/auth"));
  return {
    host: stringEnv(env, "AUTH_HOST", "0.0.0.0"),
    port: intEnv(env, "AUTH_PORT", 8082),
    dataDir,
    dbPath: path.resolve(stringEnv(env, "AUTH_DB_PATH", "./data/auth/db/auth.db")),
    apiToken: env.AUTH_API_TOKEN?.trim() || null,
    signingSecret: env.AUTH_SIGNING_SECRET?.trim() || null,
    logLevel: stringEnv(env, "LOG_LEVEL", "info"),
    settingsSeeds: {
      access_ttl_seconds: env.AUTH_ACCESS_TTL_SECONDS,
      refresh_ttl_seconds: env.AUTH_REFRESH_TTL_SECONDS,
      token_ttl_seconds: env.AUTH_TOKEN_TTL_SECONDS,
      password_min_length: env.AUTH_PASSWORD_MIN_LENGTH,
      login_rate_limit_per_ip: env.AUTH_LOGIN_RATE_LIMIT_PER_IP,
      login_rate_limit_per_identifier: env.AUTH_LOGIN_RATE_LIMIT_PER_IDENTIFIER,
      refresh_rate_limit_per_ip: env.AUTH_REFRESH_RATE_LIMIT_PER_IP,
      token_confirm_rate_limit_per_ip: env.AUTH_TOKEN_CONFIRM_RATE_LIMIT_PER_IP,
      rate_limit_window_seconds: env.AUTH_RATE_LIMIT_WINDOW_SECONDS,
      audit_retention_days: env.AUTH_AUDIT_RETENTION_DAYS,
    },
  };
}
