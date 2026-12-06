import path from "node:path";
import os from "node:os";
import fsp from "node:fs/promises";
import sharp from "sharp";
import { afterAll, beforeAll, describe, expect, it } from "vitest";
import { MediaDb } from "./db.js";
import { VariantGenerator, generateVariant } from "./images.js";
import { SettingsStore } from "./settings.js";
import { FileStorage } from "./storage.js";

const HASH = "a".repeat(64);

describe("image variants", () => {
  let dir: string;
  let db: MediaDb;
  let storage: FileStorage;
  let generator: VariantGenerator;
  let sourcePath: string;

  beforeAll(async () => {
    dir = await fsp.mkdtemp(path.join(os.tmpdir(), "media-images-"));
    storage = new FileStorage(path.join(dir, "media"));
    await storage.init();
    db = new MediaDb(path.join(dir, "media.db"));
    const settings = new SettingsStore(db);
    generator = new VariantGenerator(storage, db, 50_000_000, settings);

    const png = await sharp({
      create: { width: 800, height: 600, channels: 3, background: { r: 10, g: 20, b: 30 } },
    })
      .png()
      .toBuffer();
    sourcePath = storage.originalPath(HASH, "png");
    await fsp.mkdir(path.dirname(sourcePath), { recursive: true });
    await fsp.writeFile(sourcePath, png);
    db.insertMedia({
      id: HASH,
      originalName: "source.png",
      mime: "image/png",
      ext: "png",
      size: png.length,
      width: 800,
      height: 600,
      kind: "image",
      visibility: "public",
    });
  });

  afterAll(async () => {
    db.close();
    await fsp.rm(dir, { recursive: true, force: true });
  });

  it("generates a variant on demand and records it", async () => {
    const media = db.getMedia(HASH);
    expect(media).toBeTruthy();
    const result = await generator.get(media!, "sm", 640, "webp");
    expect(result.row.width).toBe(640);
    expect(await storage.exists(result.path)).toBe(true);
    expect(db.getVariant(HASH, "sm", "webp")).toBeTruthy();
  });

  it("returns consistent results for concurrent requests", async () => {
    const media = db.getMedia(HASH);
    expect(media).toBeTruthy();
    const [a, b] = await Promise.all([
      generator.get(media!, "md", 400, "jpg"),
      generator.get(media!, "md", 400, "jpg"),
    ]);
    expect(a.path).toBe(b.path);
    expect(a.row.size).toBe(b.row.size);
  });

  it("never enlarges beyond the source width", async () => {
    const out = path.join(dir, "big.webp");
    const info = await generateVariant(sourcePath, out, 4000, "webp", 50_000_000);
    expect(info.width).toBe(800);
  });
});
