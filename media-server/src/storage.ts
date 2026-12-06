import crypto from "node:crypto";
import fs from "node:fs";
import fsp from "node:fs/promises";
import path from "node:path";

const HASH_PATTERN = /^[a-f0-9]{64}$/;

export function isValidHash(hash: string): boolean {
  return HASH_PATTERN.test(hash);
}

export function assertValidHash(hash: string): void {
  if (!isValidHash(hash)) {
    throw new Error("invalid hash");
  }
}

export class FileStorage {
  readonly originalsDir: string;
  readonly derivativesDir: string;
  readonly tmpDir: string;

  constructor(readonly baseDir: string) {
    this.originalsDir = path.join(baseDir, "originals");
    this.derivativesDir = path.join(baseDir, "derivatives");
    this.tmpDir = path.join(baseDir, "tmp");
  }

  async init(): Promise<void> {
    await Promise.all([
      fsp.mkdir(this.originalsDir, { recursive: true }),
      fsp.mkdir(this.derivativesDir, { recursive: true }),
      fsp.mkdir(this.tmpDir, { recursive: true }),
    ]);
  }

  originalPath(hash: string, ext: string): string {
    assertValidHash(hash);
    return path.join(this.originalsDir, hash.slice(0, 2), hash.slice(2, 4), `${hash}.${ext}`);
  }

  variantPath(hash: string, variant: string, format: string): string {
    assertValidHash(hash);
    return path.join(this.derivativesDir, hash.slice(0, 2), hash.slice(2, 4), hash, `${variant}.${format}`);
  }

  async exists(filePath: string): Promise<boolean> {
    try {
      await fsp.access(filePath, fs.constants.F_OK);
      return true;
    } catch {
      return false;
    }
  }

  async putFromTemp(tempPath: string, destPath: string): Promise<void> {
    await fsp.mkdir(path.dirname(destPath), { recursive: true });
    try {
      await fsp.rename(tempPath, destPath);
    } catch (error) {
      if ((error as NodeJS.ErrnoException).code !== "EXDEV") {
        throw error;
      }
      await fsp.copyFile(tempPath, destPath);
      await fsp.unlink(tempPath);
    }
  }

  async remove(filePath: string): Promise<void> {
    await fsp.rm(filePath, { force: true });
  }

  createTempPath(suffix: string): string {
    return path.join(this.tmpDir, `${crypto.randomBytes(16).toString("hex")}${suffix}`);
  }

  async removeStaleTempFiles(maxAgeMs: number): Promise<number> {
    const cutoff = Date.now() - maxAgeMs;
    const entries = await fsp.readdir(this.tmpDir, { withFileTypes: true });
    let removed = 0;
    for (const entry of entries) {
      if (entry.name === "tus") continue;
      const fullPath = path.join(this.tmpDir, entry.name);
      const stat = await fsp.stat(fullPath).catch(() => undefined);
      if (stat && stat.mtimeMs < cutoff) {
        await fsp.rm(fullPath, { recursive: true, force: true });
        removed += 1;
      }
    }
    return removed;
  }
}

export async function hashFile(filePath: string): Promise<string> {
  const hash = crypto.createHash("sha256");
  await new Promise<void>((resolve, reject) => {
    const stream = fs.createReadStream(filePath);
    stream.on("data", (chunk) => hash.update(chunk));
    stream.on("error", reject);
    stream.on("end", resolve);
  });
  return hash.digest("hex");
}
