import fsp from "node:fs/promises";
import path from "node:path";
import { fileTypeFromFile } from "file-type";
import type { Config } from "./config.js";
import type { MediaDb, MediaKind, MediaRow, Visibility } from "./db.js";
import { HttpError } from "./errors.js";
import {
  canSanitize,
  rasterizeSvg,
  readImageDimensions,
  sanitizeImage,
} from "./images.js";
import { Semaphore } from "./semaphore.js";
import type { SettingsStore } from "./settings.js";
import { hashFile, type FileStorage } from "./storage.js";

const DEFAULT_ALLOWED_MIME = new Set([
  "image/jpeg",
  "image/png",
  "image/webp",
  "image/avif",
  "image/gif",
  "image/svg+xml",
  "application/pdf",
  "video/mp4",
  "video/webm",
  "video/quicktime",
  "audio/mpeg",
  "audio/ogg",
  "audio/wav",
  "audio/webm",
  "text/plain",
]);

const EXT_BY_MIME: Record<string, string> = {
  "image/jpeg": "jpg",
  "image/png": "png",
  "image/webp": "webp",
  "image/avif": "avif",
  "image/gif": "gif",
  "image/svg+xml": "png",
  "application/pdf": "pdf",
  "video/mp4": "mp4",
  "video/webm": "webm",
  "video/quicktime": "mov",
  "audio/mpeg": "mp3",
  "audio/ogg": "ogg",
  "audio/wav": "wav",
  "audio/webm": "weba",
  "text/plain": "txt",
};

export interface IngestOptions {
  originalName: string;
  visibility: Visibility;
  allowedKinds?: MediaKind[];
}

function kindFor(mime: string): MediaKind {
  if (mime.startsWith("image/")) return "image";
  if (mime.startsWith("video/")) return "video";
  if (mime.startsWith("audio/")) return "audio";
  return "document";
}

function cleanName(name: string): string {
  const base = path.basename(name);
  const printable = Array.from(base)
    .filter((char) => char.charCodeAt(0) >= 32)
    .join("")
    .trim();
  return (printable || "upload").slice(0, 255);
}

async function detectMime(filePath: string): Promise<{ mime: string; ext: string } | undefined> {
  const detected = await fileTypeFromFile(filePath).catch(() => undefined);
  if (detected) {
    return { mime: detected.mime, ext: detected.ext };
  }
  const handle = await fsp.open(filePath, "r");
  try {
    const buffer = Buffer.alloc(4096);
    const { bytesRead } = await handle.read(buffer, 0, buffer.length, 0);
    const head = buffer.subarray(0, bytesRead).toString("utf8").trimStart().toLowerCase();
    if (head.includes("<svg")) {
      return { mime: "image/svg+xml", ext: "svg" };
    }
    if (head.startsWith("%pdf")) {
      return { mime: "application/pdf", ext: "pdf" };
    }
  } finally {
    await handle.close();
  }
  return undefined;
}

export class IngestService {
  constructor(
    private readonly storage: FileStorage,
    private readonly db: MediaDb,
    private readonly config: Config,
    private readonly settings: SettingsStore,
    private readonly semaphore: Semaphore = new Semaphore(),
  ) {}

  private async withTransformSlot<T>(task: () => Promise<T>): Promise<T> {
    const release = await this.semaphore.acquire(
      this.settings.get("transform_concurrency"),
      this.settings.get("transform_queue"),
    );
    try {
      return await task();
    } finally {
      release();
    }
  }

  private assertQuota(incomingBytes: number): void {
    const maxGb = this.settings.get("max_total_gb");
    if (maxGb === 0) return;
    const maxBytes = maxGb * 1024 ** 3;
    if (this.db.usageBytes() + incomingBytes > maxBytes) {
      throw new HttpError(507, "storage_quota_exceeded");
    }
  }

  async ingestFile(sourcePath: string, options: IngestOptions): Promise<MediaRow> {
    let workingPath = sourcePath;
    let cleanupPath: string | null = null;

    try {
      const detected = await detectMime(sourcePath);
      let mime = detected?.mime ?? "application/octet-stream";
      let ext = detected?.ext ?? "bin";
      let width: number | null = null;
      let height: number | null = null;

      const allowed = this.config.allowedMime
        ? new Set(this.config.allowedMime)
        : DEFAULT_ALLOWED_MIME;
      if (!allowed.has(mime)) {
        throw new HttpError(415, `unsupported_media_type: ${mime}`);
      }

      const kind = kindFor(mime);
      if (options.allowedKinds && !options.allowedKinds.includes(kind)) {
        throw new HttpError(415, `unsupported_media_kind: ${kind}`);
      }

      if (mime === "image/svg+xml") {
        const out = this.storage.createTempPath(".png");
        cleanupPath = out;
        const info = await this.withTransformSlot(() => rasterizeSvg(workingPath, out, this.config.maxPixels));
        workingPath = out;
        mime = "image/png";
        ext = "png";
        width = info.width;
        height = info.height;
      } else if (this.config.stripMetadata && canSanitize(mime)) {
        const out = this.storage.createTempPath(`.${EXT_BY_MIME[mime] ?? ext}`);
        cleanupPath = out;
        const info = await this.withTransformSlot(() =>
          sanitizeImage(workingPath, out, mime, this.config.maxPixels),
        );
        workingPath = out;
        ext = info.ext;
        width = info.width;
        height = info.height;
      } else if (mime.startsWith("image/")) {
        const info = await readImageDimensions(workingPath, this.config.maxPixels);
        width = info.width;
        height = info.height;
        ext = EXT_BY_MIME[mime] ?? ext;
      }

      const hash = await hashFile(workingPath);
      const existing = this.db.getMedia(hash);
      if (existing) {
        const storedPath = this.storage.originalPath(hash, existing.ext);
        if (await this.storage.exists(storedPath)) {
          const revived = this.db.reviveMedia(hash, options.visibility);
          if (revived) {
            return revived;
          }
        }
        // Metadata without matching bytes (or an inconsistent row): discard
        // the row and its variants, then store the upload fresh below.
        for (const variant of this.db.deleteVariants(hash)) {
          await this.storage.remove(
            this.storage.variantPath(hash, variant.variant, variant.format),
          );
        }
        this.db.deleteMedia(hash);
      }
      const destination = this.storage.originalPath(hash, ext);

      const incoming = (await fsp.stat(workingPath)).size;
      this.assertQuota(incoming);

      await this.storage.putFromTemp(workingPath, destination);
      if (cleanupPath === workingPath) {
        cleanupPath = null;
      }

      const stat = await fsp.stat(destination);
      return this.db.insertMedia({
        id: hash,
        originalName: cleanName(options.originalName),
        mime,
        ext,
        size: stat.size,
        width,
        height,
        kind: kindFor(mime),
        visibility: options.visibility,
      });
    } finally {
      if (cleanupPath) {
        await this.storage.remove(cleanupPath);
      }
      await this.storage.remove(sourcePath);
    }
  }
}
