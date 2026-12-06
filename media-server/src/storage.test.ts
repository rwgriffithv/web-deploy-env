import path from "node:path";
import os from "node:os";
import fsp from "node:fs/promises";
import { afterAll, beforeAll, describe, expect, it } from "vitest";
import { FileStorage, hashFile, isValidHash } from "./storage.js";

const HASH = "a".repeat(64);

describe("storage", () => {
  let dir: string;
  let storage: FileStorage;

  beforeAll(async () => {
    dir = await fsp.mkdtemp(path.join(os.tmpdir(), "media-storage-"));
    storage = new FileStorage(dir);
    await storage.init();
  });

  afterAll(async () => {
    await fsp.rm(dir, { recursive: true, force: true });
  });

  it("validates hashes", () => {
    expect(isValidHash(HASH)).toBe(true);
    expect(isValidHash("not-a-hash")).toBe(false);
    expect(isValidHash("../" + HASH)).toBe(false);
  });

  it("builds sharded content-addressed paths", () => {
    expect(storage.originalPath(HASH, "png")).toBe(
      path.join(dir, "originals", "aa", "aa", `${HASH}.png`),
    );
    expect(storage.variantPath(HASH, "thumb", "avif")).toBe(
      path.join(dir, "derivatives", "aa", "aa", HASH, "thumb.avif"),
    );
    expect(() => storage.originalPath("../../etc/passwd", "png")).toThrow();
  });

  it("hashes file contents", async () => {
    const file = path.join(dir, "sample.txt");
    await fsp.writeFile(file, "hello");
    const hash = await hashFile(file);
    expect(hash).toMatch(/^[a-f0-9]{64}$/);
    expect(hash).toBe(await hashFile(file));
  });
});
