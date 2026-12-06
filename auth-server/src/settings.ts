import type { AuthDb } from "./db.js";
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
  { key: "access_ttl_seconds", label: "Access token lifetime", default: 28800, min: 60, max: 604800, unit: "seconds" },
  { key: "refresh_ttl_seconds", label: "Refresh token lifetime", default: 2592000, min: 3600, max: 7776000, unit: "seconds" },
  { key: "token_ttl_seconds", label: "Default account-token lifetime", default: 3600, min: 60, max: 3600, unit: "seconds" },
  { key: "password_min_length", label: "Minimum password length", default: 8, min: 1, max: 128 },
  { key: "login_rate_limit_per_ip", label: "Login attempts per IP", default: 10, min: 1, max: 100000, unit: "req/window" },
  { key: "login_rate_limit_per_identifier", label: "Login attempts per username", default: 10, min: 1, max: 100000, unit: "req/window" },
  { key: "refresh_rate_limit_per_ip", label: "Refresh attempts per IP", default: 30, min: 1, max: 100000, unit: "req/window" },
  { key: "token_confirm_rate_limit_per_ip", label: "Token confirm attempts per IP", default: 30, min: 1, max: 100000, unit: "req/window" },
  { key: "rate_limit_window_seconds", label: "Rate limit window", default: 60, min: 1, max: 3600, unit: "seconds" },
  { key: "audit_retention_days", label: "Audit event retention (0 = keep forever)", default: 365, min: 0, max: 3650, unit: "days" },
];

const DEFS = new Map(SETTING_DEFS.map((def) => [def.key, def]));

// Environment values only seed first boot (exactly like the media server);
// afterwards the settings table is authoritative and env changes do nothing.
// The env→setting map lives in config.ts (settingsSeeds); tests pass seeds
// explicitly so this module has no second mapping to drift.
export class SettingsStore {
  private readonly values = new Map<string, number>();

  constructor(
    private readonly db: AuthDb,
    private readonly seeds: Record<string, string | undefined> = {},
  ) {
    this.seed();
    this.load();
  }

  definitions(): SettingDef[] {
    return SETTING_DEFS.map((def) => ({ ...def }));
  }

  private seed(): void {
    for (const def of SETTING_DEFS) {
      if (this.db.getSetting(def.key) !== undefined) continue;
      const raw = this.seeds[def.key];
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
      if (!Number.isFinite(value) || value < def.min || value > def.max) {
        throw new HttpError(400, `invalid_setting: ${key} (${def.min}-${def.max})`);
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
