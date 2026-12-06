import path from "node:path";
import os from "node:os";
import fsp from "node:fs/promises";
import { afterAll, beforeAll, describe, expect, it } from "vitest";
import { MediaDb } from "./db.js";
import { runGc, startMaintenance } from "./maintenance.js";
import { SettingsStore } from "./settings.js";
import { FileStorage } from "./storage.js";

const HASH = "e".repeat(64);

describe("maintenance", () => {
  let dir: string;
  let db: MediaDb;
  let storage: FileStorage;
  let settings: SettingsStore;

  beforeAll(async () => {
    dir = await fsp.mkdtemp(path.join(os.tmpdir(), "media-maintenance-"));
    storage = new FileStorage(path.join(dir, "media"));
    await storage.init();
    db = new MediaDb(path.join(dir, "media.db"));
    settings = new SettingsStore(db);
  });

  afterAll(async () => {
    db.close();
    await fsp.rm(dir, { recursive: true, force: true });
  });

  it("purges soft-deleted media past retention", async () => {
    db.insertMedia({
      id: HASH,
      originalName: "old.png",
      mime: "image/png",
      ext: "png",
      size: 1,
      width: 1,
      height: 1,
      kind: "image",
      visibility: "public",
    });
    const originalPath = storage.originalPath(HASH, "png");
    await fsp.mkdir(path.dirname(originalPath), { recursive: true });
    await fsp.writeFile(originalPath, "x");
    db.softDelete(HASH);
    settings.update({ deleted_retention_days: 0 });

    const result = await runGc({ db, storage, settings });

    expect(result.purgedMedia).toBe(1);
    expect(db.getMedia(HASH)).toBeUndefined();
    expect(await storage.exists(storage.originalPath(HASH, "png"))).toBe(false);
  });

  it("starts and stops the background scheduler", () => {
    const stop = startMaintenance(
      { db, storage, settings },
      { info: () => {}, warn: () => {} },
    );
    expect(() => stop()).not.toThrow();
  });

  it("runs the tus expiration sweep during GC", async () => {
    let calls = 0;
    const result = await runGc({
      db,
      storage,
      settings,
      cleanUpExpiredUploads: async () => {
        calls += 1;
        return 3;
      },
    });
    expect(calls).toBe(1);
    expect(result.removedUploads).toBe(3);
  });

  it("keeps tus files out of the generic temp sweep", async () => {
    const tusFile = path.join(storage.tmpDir, "tus", "active-upload");
    await fsp.mkdir(path.dirname(tusFile), { recursive: true });
    await fsp.writeFile(tusFile, "in progress");
    const old = new Date(Date.now() - 48 * 60 * 60 * 1000);
    await fsp.utimes(tusFile, old, old);

    const result = await runGc({ db, storage, settings });

    expect(result.removedTmp).toBe(0);
    expect(await storage.exists(tusFile)).toBe(true);
  });
});
