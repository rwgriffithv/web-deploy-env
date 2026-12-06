import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { afterEach, describe, expect, it } from "vitest";
import { AuthDb } from "./db.js";
import { HttpError } from "./errors.js";
import { SettingsStore } from "./settings.js";

const dirs: string[] = [];

afterEach(() => {
  for (const dir of dirs.splice(0)) {
    fs.rmSync(dir, { recursive: true, force: true });
  }
});

function makeDb(): AuthDb {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "auth-settings-"));
  dirs.push(dir);
  return new AuthDb(path.join(dir, "auth.db"));
}

describe("SettingsStore", () => {
  it("seeds first boot from env-like values, clamped to definition ranges", () => {
    const db = makeDb();
    const store = new SettingsStore(db, {
      access_ttl_seconds: "120",
      token_ttl_seconds: "99999",
      password_min_length: "not-a-number",
    });
    expect(store.get("access_ttl_seconds")).toBe(120);
    expect(store.get("token_ttl_seconds")).toBe(3600);
    expect(store.get("password_min_length")).toBe(8);
    expect(store.get("refresh_ttl_seconds")).toBe(2592000);
    db.close();
  });

  it("treats the database as authoritative after first boot", () => {
    const db = makeDb();
    const first = new SettingsStore(db, { access_ttl_seconds: "120" });
    first.update({ access_ttl_seconds: 300 });

    const second = new SettingsStore(db, { access_ttl_seconds: "999" });
    expect(second.get("access_ttl_seconds")).toBe(300);
    db.close();
  });

  it("updates validated values and persists them", () => {
    const db = makeDb();
    const store = new SettingsStore(db, {});
    const updated = store.update({ login_rate_limit_per_ip: 42, audit_retention_days: 0 });
    expect(updated.login_rate_limit_per_ip).toBe(42);
    expect(updated.audit_retention_days).toBe(0);
    expect(new SettingsStore(db, {}).get("login_rate_limit_per_ip")).toBe(42);
    db.close();
  });

  it("rejects unknown keys, out-of-range values, and empty patches", () => {
    const db = makeDb();
    const store = new SettingsStore(db, {});
    expect(() => store.update({ nope: 1 })).toThrowError(
      expect.objectContaining({ statusCode: 400, message: "unknown_setting: nope" }),
    );
    expect(() => store.update({ token_ttl_seconds: 7200 })).toThrowError(
      expect.objectContaining({ statusCode: 400 }),
    );
    expect(() => store.update({})).toThrowError(HttpError);
    expect(() => store.get("nope")).toThrow("unknown setting: nope");
    db.close();
  });
});
