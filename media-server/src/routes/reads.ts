import path from "node:path";
import type { FastifyInstance, FastifyReply, FastifyRequest } from "fastify";
import { verifySignedUrl } from "../auth.js";
import type { Config } from "../config.js";
import type { MediaDb, MediaRow } from "../db.js";
import { HttpError } from "../errors.js";
import { isVariantFormat, type VariantFormat, type VariantGenerator } from "../images.js";
import { serveStoredFile } from "../serve.js";
import { isValidHash, type FileStorage } from "../storage.js";

export interface ReadDeps {
  config: Config;
  db: MediaDb;
  storage: FileStorage;
  variants: VariantGenerator;
}

interface ParsedFile {
  variant: string;
  format?: VariantFormat;
  ext?: string;
}

function parseFileParam(file: string, config: Config): ParsedFile {
  const original = file.match(/^original\.([a-z0-9]+)$/);
  if (original) {
    return { variant: "original", ext: original[1] };
  }
  const match = file.match(/^([a-z][a-z0-9_-]*)\.([a-z0-9]+)$/);
  if (!match) {
    throw new HttpError(404, "not_found");
  }
  const [, variant, format] = match;
  if (!variant || !format || !isVariantFormat(format)) {
    throw new HttpError(404, "not_found");
  }
  if (!config.variants.some((entry) => entry.name === variant)) {
    throw new HttpError(404, "not_found");
  }
  return { variant, format };
}

function authorizePrivate(
  req: FastifyRequest,
  config: Config,
  hash: string,
  file: string,
): void {
  const exp = Number(req.query && (req.query as Record<string, unknown>).exp);
  const sig = String((req.query as Record<string, unknown> | undefined)?.sig ?? "");
  if (!config.signingSecret || !Number.isInteger(exp) || !sig) {
    throw new HttpError(401, "invalid_signature");
  }
  if (!verifySignedUrl(config.signingSecret, `/media/private/${hash}/${file}`, exp, sig)) {
    throw new HttpError(401, "invalid_signature");
  }
}

async function handleRead(
  req: FastifyRequest<{ Params: { hash: string; file: string } }>,
  reply: FastifyReply,
  deps: ReadDeps,
  isPrivate: boolean,
): Promise<void> {
  const { hash, file } = req.params;
  if (!isValidHash(hash)) {
    throw new HttpError(404, "not_found");
  }
  const media: MediaRow | undefined = deps.db.getActiveMedia(hash);
  if (!media) {
    throw new HttpError(404, "not_found");
  }
  if (!isPrivate && media.visibility !== "public") {
    throw new HttpError(404, "not_found");
  }
  if (isPrivate) {
    authorizePrivate(req, deps.config, hash, file);
  }

  const parsed = parseFileParam(file, deps.config);

  if (parsed.variant === "original") {
    if (parsed.ext !== media.ext) {
      throw new HttpError(404, "not_found");
    }
    const relative = path.relative(deps.storage.baseDir, deps.storage.originalPath(hash, media.ext));
    serveStoredFile(req, reply, deps.storage, relative, {
      private: isPrivate,
      downloadName: media.kind === "document" ? media.originalName : undefined,
      sandbox: media.kind === "document",
    });
    return;
  }

  if (media.kind !== "image") {
    throw new HttpError(404, "not_found");
  }
  const variantConfig = deps.config.variants.find((entry) => entry.name === parsed.variant);
  if (!variantConfig || !parsed.format) {
    throw new HttpError(404, "not_found");
  }
  const generated = await deps.variants.get(media, parsed.variant, variantConfig.width, parsed.format);
  const relative = path.relative(deps.storage.baseDir, generated.path);
  serveStoredFile(req, reply, deps.storage, relative, { private: isPrivate });
}

export function registerReadRoutes(app: FastifyInstance, deps: ReadDeps): void {
  app.get<{ Params: { hash: string; file: string } }>("/media/public/:hash/:file", async (req, reply) =>
    handleRead(req, reply, deps, false),
  );
  app.get<{ Params: { hash: string; file: string } }>("/media/private/:hash/:file", async (req, reply) =>
    handleRead(req, reply, deps, true),
  );
}
