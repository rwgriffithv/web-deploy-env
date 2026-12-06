import path from "node:path";
import os from "node:os";
import fsp from "node:fs/promises";
import { afterAll, beforeAll, describe, expect, it } from "vitest";
import { MediaDb } from "./db.js";

const HASH = "b".repeat(64);

describe("MediaDb", () => {
  let dir: string;
  let db: MediaDb;

  beforeAll(async () => {
    dir = await fsp.mkdtemp(path.join(os.tmpdir(), "media-db-"));
    db = new MediaDb(path.join(dir, "media.db"));
  });

  afterAll(async () => {
    db.close();
    await fsp.rm(dir, { recursive: true, force: true });
  });

  it("inserts, reads, and lists media", () => {
    const row = db.insertMedia({
      id: HASH,
      originalName: "photo.png",
      mime: "image/png",
      ext: "png",
      size: 123,
      width: 10,
      height: 20,
      kind: "image",
      visibility: "public",
    });
    expect(row.id).toBe(HASH);
    expect(db.getActiveMedia(HASH)?.originalName).toBe("photo.png");
    expect(db.listMedia({ limit: 10, offset: 0 })).toHaveLength(1);
    expect(db.listMedia({ limit: 10, offset: 0, visibility: "private" })).toHaveLength(0);
  });

  it("is idempotent on duplicate inserts", () => {
    const row = db.insertMedia({
      id: HASH,
      originalName: "other.png",
      mime: "image/png",
      ext: "png",
      size: 999,
      width: 1,
      height: 1,
      kind: "image",
      visibility: "private",
    });
    expect(row.originalName).toBe("photo.png");
    expect(row.visibility).toBe("public");
  });

  it("stores variants", () => {
    db.upsertVariant({ media_id: HASH, variant: "thumb", format: "webp", width: 32, height: 16, size: 42 });
    expect(db.getVariant(HASH, "thumb", "webp")?.size).toBe(42);
    expect(db.deleteVariants(HASH)).toHaveLength(1);
  });

  it("soft-deletes and purges", () => {
    expect(db.softDelete(HASH)).toBe(true);
    expect(db.getActiveMedia(HASH)).toBeUndefined();
    expect(db.getMedia(HASH)?.deletedAt).toBeTruthy();
    db.deleteMedia(HASH);
    expect(db.getMedia(HASH)).toBeUndefined();
  });
});
