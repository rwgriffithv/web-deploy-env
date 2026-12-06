import path from "node:path";

// JSON and form bodies are buffered by Fastify; file bytes are streamed on the
// upload routes and bounded there by the upload settings and Caddy.
export const JSON_BODY_LIMIT = 1024 * 1024;

export interface VariantConfig {
  name: string;
  width: number;
}

export interface Config {
  host: string;
  port: number;
  dataDir: string;
  dbPath: string;
  tusDir: string;
  apiToken: string | null;
  signingSecret: string | null;
  maxUploadBytes: number;
  maxPixels: number;
  variants: VariantConfig[];
  allowedMime: string[] | null;
  stripMetadata: boolean;
  logLevel: string;
  /** Raw env values for first-boot settings seeding (same env map passed to loadConfig). */
  settingsSeeds: Record<string, string | undefined>;
}

const DEFAULT_VARIANTS: VariantConfig[] = [
  { name: "thumb", width: 256 },
  { name: "sm", width: 640 },
  { name: "md", width: 1280 },
  { name: "lg", width: 1920 },
];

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

function boolEnv(env: NodeJS.ProcessEnv, name: string, fallback: boolean): boolean {
  const raw = env[name];
  if (raw === undefined || raw === "") {
    return fallback;
  }
  return raw === "true" || raw === "1";
}

function parseVariants(env: NodeJS.ProcessEnv): VariantConfig[] {
  const raw = env.MEDIA_VARIANTS;
  if (!raw) {
    return DEFAULT_VARIANTS;
  }
  const variants = raw.split(",").map((entry) => {
    const [name, width] = entry.trim().split(":");
    if (!name || !width || !/^[a-z][a-z0-9_-]*$/.test(name)) {
      throw new Error(`Invalid MEDIA_VARIANTS entry: ${entry}`);
    }
    const parsed = Number(width);
    if (!Number.isInteger(parsed) || parsed <= 0) {
      throw new Error(`Invalid MEDIA_VARIANTS width: ${entry}`);
    }
    return { name, width: parsed };
  });
  if (variants.length === 0) {
    throw new Error("MEDIA_VARIANTS must contain at least one entry");
  }
  return variants;
}

export function loadConfig(env: NodeJS.ProcessEnv = process.env): Config {
  const dataDir = path.resolve(stringEnv(env, "MEDIA_DATA_DIR", "./data/media"));
  return {
    host: stringEnv(env, "MEDIA_HOST", "0.0.0.0"),
    port: intEnv(env, "MEDIA_PORT", 8081),
    dataDir,
    dbPath: path.resolve(stringEnv(env, "MEDIA_DB_PATH", "./data/media/db/media.db")),
    tusDir: path.resolve(stringEnv(env, "MEDIA_TUS_DIR", path.join(dataDir, "tmp", "tus"))),
    apiToken: env.MEDIA_API_TOKEN?.trim() || null,
    signingSecret: env.MEDIA_SIGNING_SECRET?.trim() || null,
    maxUploadBytes: intEnv(env, "MEDIA_MAX_UPLOAD_MB", 100) * 1024 * 1024,
    maxPixels: intEnv(env, "MEDIA_MAX_PIXELS", 50_000_000),
    variants: parseVariants(env),
    allowedMime: env.MEDIA_ALLOWED_MIME
      ? env.MEDIA_ALLOWED_MIME.split(",").map((value) => value.trim()).filter(Boolean)
      : null,
    stripMetadata: boolEnv(env, "MEDIA_STRIP_METADATA", true),
    logLevel: stringEnv(env, "LOG_LEVEL", "info"),
    settingsSeeds: {
      rate_limit_public: env.MEDIA_RATE_LIMIT_PUBLIC,
      rate_limit_private: env.MEDIA_RATE_LIMIT_PRIVATE,
      rate_limit_upload: env.MEDIA_RATE_LIMIT_UPLOAD,
      max_upload_mb: env.MEDIA_MAX_UPLOAD_MB,
      max_total_gb: env.MEDIA_MAX_TOTAL_GB,
      private_url_ttl: env.MEDIA_PRIVATE_URL_TTL,
      transform_concurrency: env.MEDIA_TRANSFORM_CONCURRENCY,
      transform_queue: env.MEDIA_TRANSFORM_QUEUE,
      tus_expiration_hours: env.MEDIA_TUS_EXPIRATION_HOURS,
      gc_interval_hours: env.MEDIA_GC_INTERVAL_HOURS,
    },
  };
}
