import fsp from "node:fs/promises";
import sharp from "sharp";
import type { MediaDb, MediaRow, VariantRow } from "./db.js";
import { HttpError } from "./errors.js";
import { counters } from "./metrics.js";
import { Semaphore } from "./semaphore.js";
import type { SettingsStore } from "./settings.js";
import type { FileStorage } from "./storage.js";

export const VARIANT_FORMATS = ["avif", "webp", "jpg"] as const;
export type VariantFormat = (typeof VARIANT_FORMATS)[number];

export interface VariantResult {
  row: VariantRow;
  path: string;
}

const SANITIZABLE = new Set(["image/jpeg", "image/png", "image/webp", "image/avif"]);

export function isVariantFormat(value: string): value is VariantFormat {
  return (VARIANT_FORMATS as readonly string[]).includes(value);
}

export async function readImageDimensions(
  filePath: string,
  maxPixels: number,
): Promise<{ width: number; height: number }> {
  const metadata = await sharp(filePath, { limitInputPixels: false }).metadata();
  const width = metadata.width ?? 0;
  const height = metadata.height ?? 0;
  if (width <= 0 || height <= 0) {
    throw new HttpError(415, "invalid_image");
  }
  if (width * height > maxPixels) {
    throw new HttpError(422, "image_too_large");
  }
  return { width, height };
}

export function canSanitize(mime: string): boolean {
  return SANITIZABLE.has(mime);
}

export async function sanitizeImage(
  inputPath: string,
  outputPath: string,
  mime: string,
  maxPixels: number,
): Promise<{ width: number; height: number; ext: string }> {
  let pipeline = sharp(inputPath, { limitInputPixels: maxPixels, failOn: "none" })
    .timeout({ seconds: 20 })
    .rotate();

  let ext: string;
  switch (mime) {
    case "image/jpeg":
      pipeline = pipeline.jpeg({ quality: 90, mozjpeg: true });
      ext = "jpg";
      break;
    case "image/png":
      pipeline = pipeline.png({ compressionLevel: 9 });
      ext = "png";
      break;
    case "image/webp":
      pipeline = pipeline.webp({ quality: 90 });
      ext = "webp";
      break;
    case "image/avif":
      pipeline = pipeline.avif({ quality: 60 });
      ext = "avif";
      break;
    default:
      throw new HttpError(415, "unsupported_image");
  }

  const info = await pipeline.toFile(outputPath);
  return { width: info.width, height: info.height, ext };
}

export async function rasterizeSvg(
  inputPath: string,
  outputPath: string,
  maxPixels: number,
): Promise<{ width: number; height: number }> {
  const info = await sharp(inputPath, { limitInputPixels: maxPixels, failOn: "none" })
    .timeout({ seconds: 20 })
    .resize({ width: 2048, height: 2048, fit: "inside", withoutEnlargement: true })
    .png()
    .toFile(outputPath);
  return { width: info.width, height: info.height };
}

export async function generateVariant(
  sourcePath: string,
  outputPath: string,
  width: number,
  format: VariantFormat,
  maxPixels: number,
): Promise<{ width: number; height: number; size: number }> {
  let pipeline = sharp(sourcePath, { limitInputPixels: maxPixels, failOn: "none" })
    .timeout({ seconds: 30 })
    .rotate()
    .resize({ width, withoutEnlargement: true });

  switch (format) {
    case "avif":
      pipeline = pipeline.avif({ quality: 55 });
      break;
    case "webp":
      pipeline = pipeline.webp({ quality: 80 });
      break;
    case "jpg":
      pipeline = pipeline.flatten({ background: "#ffffff" }).jpeg({ quality: 82, mozjpeg: true });
      break;
  }

  const info = await pipeline.toFile(outputPath);
  const stat = await fsp.stat(outputPath);
  return { width: info.width, height: info.height, size: stat.size };
}

export class VariantGenerator {
  private readonly inflight = new Map<string, Promise<VariantResult>>();

  constructor(
    private readonly storage: FileStorage,
    private readonly db: MediaDb,
    private readonly maxPixels: number,
    private readonly settings: SettingsStore,
    private readonly semaphore: Semaphore = new Semaphore(),
  ) {}

  async get(media: MediaRow, variant: string, width: number, format: VariantFormat): Promise<VariantResult> {
    const existing = this.db.getVariant(media.id, variant, format);
    const filePath = this.storage.variantPath(media.id, variant, format);
    if (existing && (await this.storage.exists(filePath))) {
      return { row: existing, path: filePath };
    }

    const key = `${media.id}:${variant}:${format}`;
    const running = this.inflight.get(key);
    if (running) {
      return running;
    }

    const promise = this.generate(media, variant, width, format, filePath)
      .finally(() => this.inflight.delete(key));
    this.inflight.set(key, promise);
    return promise;
  }

  private async generate(
    media: MediaRow,
    variant: string,
    width: number,
    format: VariantFormat,
    filePath: string,
  ): Promise<VariantResult> {
    const release = await this.semaphore.acquire(
      this.settings.get("transform_concurrency"),
      this.settings.get("transform_queue"),
    );
    const source = this.storage.originalPath(media.id, media.ext);
    const temp = this.storage.createTempPath(`.${format}`);
    try {
      const generated = await generateVariant(source, temp, width, format, this.maxPixels);
      await this.storage.putFromTemp(temp, filePath);
      counters.transforms += 1;
      this.db.upsertVariant({
        media_id: media.id,
        variant,
        format,
        width: generated.width,
        height: generated.height,
        size: generated.size,
      });
      const row = this.db.getVariant(media.id, variant, format);
      if (!row) {
        throw new Error("variant row missing after generation");
      }
      return { row, path: filePath };
    } catch (error) {
      await this.storage.remove(temp);
      throw error;
    } finally {
      release();
    }
  }
}
