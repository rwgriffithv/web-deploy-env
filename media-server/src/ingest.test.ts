import path from "node:path";
import os from "node:os";
import fsp from "node:fs/promises";
import sharp from "sharp";
import { afterAll, beforeAll, describe, expect, it } from "vitest";
import { loadConfig } from "./config.js";
import { MediaDb } from "./db.js";
import { IngestService } from "./ingest.js";
import { SettingsStore } from "./settings.js";
import { FileStorage } from "./storage.js";

describe("IngestService quota", () => {
  let dir: string;
  let db: MediaDb;
  let storage: FileStorage;
  let settings: SettingsStore;
  let ingest: IngestService;

  beforeAll(async () => {
    dir = await fsp.mkdtemp(path.join(os.tmpdir(), "media-ingest-"));
    storage = new FileStorage(path.join(dir, "media"));
    await storage.init();
    db = new MediaDb(path.join(dir, "media.db"));
    settings = new SettingsStore(db);
    const config = loadConfig({
      MEDIA_DATA_DIR: path.join(dir, "media"),
      MEDIA_DB_PATH: path.join(dir, "media.db"),
    });
    ingest = new IngestService(storage, db, config, settings);

    db.insertMedia({
      id: "d".repeat(64),
      originalName: "huge.bin",
      mime: "application/pdf",
      ext: "pdf",
      size: 21 * 1024 ** 3,
      width: null,
      height: null,
      kind: "document",
      visibility: "public",
    });
  });

  afterAll(async () => {
    db.close();
    await fsp.rm(dir, { recursive: true, force: true });
  });

  it("rejects uploads that exceed the storage quota", async () => {
    const png = await sharp({
      create: { width: 8, height: 8, channels: 3, background: { r: 1, g: 1, b: 1 } },
    })
      .png()
      .toBuffer();
    const file = path.join(dir, "over-quota.png");
    await fsp.writeFile(file, png);
    await expect(
      ingest.ingestFile(file, { originalName: "over-quota.png", visibility: "public" }),
    ).rejects.toMatchObject({ statusCode: 507 });
  });

  it("accepts uploads within the quota", async () => {
    settings.update({ max_total_gb: 100 });
    const png = await sharp({
      create: { width: 8, height: 8, channels: 3, background: { r: 2, g: 2, b: 2 } },
    })
      .png()
      .toBuffer();
    const file = path.join(dir, "within-quota.png");
    await fsp.writeFile(file, png);
    const media = await ingest.ingestFile(file, {
      originalName: "within-quota.png",
      visibility: "public",
    });
    expect(media.kind).toBe("image");
  });

  async function writeUpload(name: string, png: Buffer): Promise<string> {
    const file = path.join(dir, name);
    await fsp.writeFile(file, png);
    return file;
  }

  it("deduplicates identical bytes and promotes visibility to public", async () => {
    const png = await sharp({
      create: { width: 10, height: 10, channels: 3, background: { r: 9, g: 9, b: 9 } },
    })
      .png()
      .toBuffer();

    const first = await ingest.ingestFile(await writeUpload("dedupe-a.png", png), {
      originalName: "dedupe-a.png",
      visibility: "private",
    });
    expect(first.visibility).toBe("private");

    // Public request promotes the shared row; the private endpoint can still serve it.
    const second = await ingest.ingestFile(await writeUpload("dedupe-b.png", png), {
      originalName: "dedupe-b.png",
      visibility: "public",
    });
    expect(second.id).toBe(first.id);
    expect(second.visibility).toBe("public");

    // A later private request never demotes a public row.
    const third = await ingest.ingestFile(await writeUpload("dedupe-c.png", png), {
      originalName: "dedupe-c.png",
      visibility: "private",
    });
    expect(third.visibility).toBe("public");
  });

  it("revives soft-deleted media instead of returning a deleted row", async () => {
    const png = await sharp({
      create: { width: 9, height: 9, channels: 3, background: { r: 8, g: 8, b: 8 } },
    })
      .png()
      .toBuffer();

    const first = await ingest.ingestFile(await writeUpload("revive-a.png", png), {
      originalName: "revive-a.png",
      visibility: "public",
    });
    db.softDelete(first.id);
    expect(db.getActiveMedia(first.id)).toBeUndefined();

    const revived = await ingest.ingestFile(await writeUpload("revive-b.png", png), {
      originalName: "revive-b.png",
      visibility: "public",
    });
    expect(revived.id).toBe(first.id);
    expect(revived.deletedAt).toBeNull();
    expect(db.getActiveMedia(first.id)).toBeTruthy();
  });

  it("rejects uploads whose kind is not allowed", async () => {
    const png = await sharp({
      create: { width: 7, height: 7, channels: 3, background: { r: 7, g: 7, b: 7 } },
    })
      .png()
      .toBuffer();
    await expect(
      ingest.ingestFile(await writeUpload("kind.png", png), {
        originalName: "kind.png",
        visibility: "public",
        allowedKinds: ["video"],
      }),
    ).rejects.toMatchObject({ statusCode: 415 });
  });
});
