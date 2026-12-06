import type { MediaDb } from "./db.js";
import { HttpError } from "./errors.js";

export interface SettingDef {
  key: string;
  label: string;
  default: number;
  min: number;
  max: number;
  unit?: string;
}

export const SETTING_DEFS: SettingDef[] = [
  { key: "rate_limit_public", label: "Public read requests per IP", default: 240, min: 1, max: 100000, unit: "req/window" },
  { key: "rate_limit_private", label: "Private read requests per IP", default: 60, min: 1, max: 100000, unit: "req/window" },
  { key: "rate_limit_upload", label: "Upload requests per IP", default: 20, min: 1, max: 100000, unit: "req/window" },
  { key: "rate_limit_api", label: "Internal API requests per IP", default: 120, min: 1, max: 100000, unit: "req/window" },
  { key: "rate_limit_gc", label: "Maintenance GC runs per IP", default: 2, min: 1, max: 1000, unit: "req/window" },
  { key: "rate_limit_settings_write", label: "Settings updates per IP", default: 10, min: 1, max: 1000, unit: "req/window" },
  { key: "rate_limit_window_seconds", label: "Rate limit window", default: 60, min: 1, max: 3600, unit: "seconds" },
  { key: "rate_limit_max_entries", label: "Rate limit tracked IPs", default: 10000, min: 100, max: 1000000 },
  { key: "max_upload_mb", label: "Maximum upload size", default: 100, min: 1, max: 10240, unit: "MB" },
  { key: "max_total_gb", label: "Total storage quota (0 = unlimited)", default: 20, min: 0, max: 102400, unit: "GB" },
  { key: "private_url_ttl", label: "Signed URL lifetime", default: 600, min: 60, max: 3600, unit: "seconds" },
  { key: "transform_concurrency", label: "Concurrent image transforms", default: 2, min: 1, max: 32 },
  { key: "transform_queue", label: "Queued image transforms", default: 32, min: 0, max: 1024 },
  { key: "deleted_retention_days", label: "Soft-deleted retention", default: 30, min: 0, max: 3650, unit: "days" },
  { key: "tus_expiration_hours", label: "Abandoned upload expiration", default: 24, min: 1, max: 720, unit: "hours" },
  { key: "gc_interval_hours", label: "Maintenance GC interval (0 = off)", default: 24, min: 0, max: 720, unit: "hours" },
];

const DEFS = new Map(SETTING_DEFS.map((def) => [def.key, def]));

const ENV_SEEDS: Record<string, string | undefined> = {
  rate_limit_public: process.env.MEDIA_RATE_LIMIT_PUBLIC,
  rate_limit_private: process.env.MEDIA_RATE_LIMIT_PRIVATE,
  rate_limit_upload: process.env.MEDIA_RATE_LIMIT_UPLOAD,
  max_upload_mb: process.env.MEDIA_MAX_UPLOAD_MB,
  max_total_gb: process.env.MEDIA_MAX_TOTAL_GB,
  private_url_ttl: process.env.MEDIA_PRIVATE_URL_TTL,
  transform_concurrency: process.env.MEDIA_TRANSFORM_CONCURRENCY,
  transform_queue: process.env.MEDIA_TRANSFORM_QUEUE,
  tus_expiration_hours: process.env.MEDIA_TUS_EXPIRATION_HOURS,
  gc_interval_hours: process.env.MEDIA_GC_INTERVAL_HOURS,
};

export class SettingsStore {
  private readonly values = new Map<string, number>();

  constructor(
    private readonly db: MediaDb,
    private readonly caps: Record<string, number> = {},
  ) {
    this.seed();
    this.load();
  }

  effectiveMax(key: string): number {
    const def = DEFS.get(key);
    if (!def) throw new Error(`unknown setting: ${key}`);
    return Math.min(def.max, this.caps[key] ?? Number.POSITIVE_INFINITY);
  }

  definitions(): Array<SettingDef & { max: number }> {
    return SETTING_DEFS.map((def) => ({ ...def, max: this.effectiveMax(def.key) }));
  }

  private seed(): void {
    for (const def of SETTING_DEFS) {
      if (this.db.getSetting(def.key) !== undefined) continue;
      const raw = ENV_SEEDS[def.key];
      const parsed = raw === undefined || raw === "" ? def.default : Number(raw);
      this.db.setSetting(def.key, String(clampSetting(def, parsed)));
    }
  }

  private load(): void {
    for (const def of SETTING_DEFS) {
      const raw = this.db.getSetting(def.key);
      this.values.set(def.key, clampSetting(def, Number(raw ?? def.default)));
    }
  }

  get(key: string): number {
    const value = this.values.get(key);
    if (value === undefined) throw new Error(`unknown setting: ${key}`);
    return value;
  }

  all(): Record<string, number> {
    return Object.fromEntries(this.values);
  }

  update(patch: Record<string, unknown>): Record<string, number> {
    const updates = new Map<string, number>();
    for (const [key, raw] of Object.entries(patch)) {
      const def = DEFS.get(key);
      if (!def) throw new HttpError(400, `unknown_setting: ${key}`);
      const value = Number(raw);
      const max = this.effectiveMax(key);
      if (!Number.isFinite(value) || value < def.min || value > max) {
        throw new HttpError(400, `invalid_setting: ${key} (${def.min}-${max})`);
      }
      updates.set(key, Math.round(value));
    }
    if (updates.size === 0) throw new HttpError(400, "no_settings_provided");
    for (const [key, value] of updates) {
      this.db.setSetting(key, String(value));
      this.values.set(key, value);
    }
    return this.all();
  }
}

function clampSetting(def: SettingDef, value: number): number {
  if (!Number.isFinite(value)) return def.default;
  return Math.min(Math.max(Math.round(value), def.min), def.max);
}
