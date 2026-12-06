import path from "node:path";
import os from "node:os";
import fsp from "node:fs/promises";
import { afterAll, beforeAll, describe, expect, it } from "vitest";
import { MediaDb } from "./db.js";
import { SETTING_DEFS, SettingsStore } from "./settings.js";

describe("SettingsStore", () => {
  let dir: string;
  let db: MediaDb;
  let settings: SettingsStore;

  beforeAll(async () => {
    dir = await fsp.mkdtemp(path.join(os.tmpdir(), "media-settings-"));
    db = new MediaDb(path.join(dir, "media.db"));
    settings = new SettingsStore(db);
  });

  afterAll(async () => {
    db.close();
    await fsp.rm(dir, { recursive: true, force: true });
  });

  it("seeds every definition", () => {
    expect(Object.keys(settings.all()).sort()).toEqual(SETTING_DEFS.map((def) => def.key).sort());
    expect(settings.get("max_total_gb")).toBe(20);
  });

  it("updates valid settings and rejects invalid ones", () => {
    expect(settings.update({ rate_limit_public: 99 }).rate_limit_public).toBe(99);
    expect(settings.get("rate_limit_public")).toBe(99);
    expect(() => settings.update({ rate_limit_public: 0 })).toThrow("invalid_setting");
    expect(() => settings.update({ not_a_setting: 1 })).toThrow("unknown_setting");
    expect(() => settings.update({})).toThrow("no_settings_provided");
    expect(settings.get("rate_limit_public")).toBe(99);
  });

  it("persists across instances", () => {
    settings.update({ private_url_ttl: 120 });
    const reloaded = new SettingsStore(db);
    expect(reloaded.get("private_url_ttl")).toBe(120);
  });

  it("enforces runtime caps", () => {
    const capped = new SettingsStore(db, { max_upload_mb: 150 });
    expect(capped.definitions().find((def) => def.key === "max_upload_mb")?.max).toBe(150);
    expect(() => capped.update({ max_upload_mb: 151 })).toThrow("invalid_setting");
    expect(capped.update({ max_upload_mb: 150 }).max_upload_mb).toBe(150);
  });
});
