import fs from "node:fs";
import { Transform } from "node:stream";
import { pipeline } from "node:stream/promises";
import type { FastifyInstance } from "fastify";
import { createUploadGrant, requireApiToken, signUrlPath } from "../auth.js";
import type { Config } from "../config.js";
import { JSON_BODY_LIMIT } from "../config.js";
import type { MediaDb, MediaKind, Visibility } from "../db.js";
import { HttpError } from "../errors.js";
import { isVariantFormat } from "../images.js";
import type { IngestService } from "../ingest.js";
import { counters } from "../metrics.js";
import { gcFlight, runGc } from "../maintenance.js";
import type { SettingsStore } from "../settings.js";
import { isValidHash, type FileStorage } from "../storage.js";

export interface ApiDeps {
  config: Config;
  db: MediaDb;
  storage: FileStorage;
  ingest: IngestService;
  settings: SettingsStore;
  cleanUpExpiredUploads?: () => Promise<number>;
}

function byteLimit(maxBytes: number): Transform {
  let total = 0;
  return new Transform({
    transform(chunk: Buffer, _encoding, callback) {
      total += chunk.length;
      if (total > maxBytes) {
        callback(new HttpError(413, "payload_too_large"));
        return;
      }
      callback(null, chunk);
    },
  });
}

function clamp(value: number, min: number, max: number): number {
  return Math.min(Math.max(value, min), max);
}

/**
 * Coerce a query value to a finite integer within [min, max]. Absent, empty,
 * non-numeric, infinite, and fractional inputs all resolve safely instead of
 * reaching SQLite as a REAL (which fails with `datatype mismatch`).
 */
function intQuery(value: unknown, fallback: number, min: number, max: number): number {
  if (value === undefined || value === null || value === "") return fallback;
  const parsed = Number(value);
  if (!Number.isFinite(parsed)) return fallback;
  return clamp(Math.floor(parsed), min, max);
}

function parseTtl(value: unknown, fallback: number): number {
  const parsed = Number(value);
  return Number.isFinite(parsed) && parsed > 0 ? clamp(Math.floor(parsed), 60, 3600) : fallback;
}

// JSON API bodies are small; file bytes arrive on the streamed upload routes.
// The global Fastify limit is JSON_BODY_LIMIT; routes that accept JSON keep it
// explicit so the intent is visible next to the handler.

function parseAllowedKinds(value: unknown): MediaKind[] | undefined {
  if (typeof value !== "string" || value.trim() === "") return undefined;
  const kinds = value
    .split(",")
    .map((entry) => entry.trim())
    .filter((entry): entry is MediaKind =>
      ["image", "video", "audio", "document"].includes(entry),
    );
  return kinds.length > 0 ? kinds : undefined;
}

function parseFileParam(file: unknown, config: Config): string {
  if (typeof file !== "string") {
    throw new HttpError(400, "file_required");
  }
  const original = file.match(/^original\.([a-z0-9]+)$/);
  if (original) {
    return file;
  }
  const match = file.match(/^([a-z][a-z0-9_-]*)\.([a-z0-9]+)$/);
  if (
    !match ||
    !match[1] ||
    !match[2] ||
    !isVariantFormat(match[2]) ||
    !config.variants.some((entry) => entry.name === match[1])
  ) {
    throw new HttpError(400, "invalid_file");
  }
  return file;
}

export function registerApiRoutes(app: FastifyInstance, deps: ApiDeps): Promise<void> {
  return (async () => {
    app.register(
      async (scope) => {
        scope.addHook("preHandler", async (req) => {
          requireApiToken(req, deps.config.apiToken);
        });

        scope.post("/media", async (req) => {
          const filename = String(req.headers["x-filename"] ?? "upload");
          const visibility: Visibility =
            req.headers["x-visibility"] === "private" ? "private" : "public";
          const temp = deps.storage.createTempPath(".upload");
          try {
            await pipeline(
              req.raw,
              byteLimit(deps.settings.get("max_upload_mb") * 1024 * 1024),
              fs.createWriteStream(temp),
            );
          } catch (error) {
            await deps.storage.remove(temp);
            throw error;
          }
          return deps.ingest.ingestFile(temp, {
            originalName: filename,
            visibility,
            allowedKinds: parseAllowedKinds(req.headers["x-allowed-kinds"]),
          });
        });

        scope.get("/media", async (req) => {
          const query = req.query as Record<string, unknown>;
          const limit = intQuery(query.limit, 50, 1, 200);
          const offset = intQuery(query.offset, 0, 0, Number.MAX_SAFE_INTEGER);
          const kind = ["image", "video", "audio", "document"].includes(String(query.kind))
            ? (query.kind as "image" | "video" | "audio" | "document")
            : undefined;
          const visibility = ["public", "private"].includes(String(query.visibility))
            ? (query.visibility as Visibility)
            : undefined;
          const items = deps.db.listMedia({ limit, offset, kind, visibility });
          return { items, limit, offset };
        });

        scope.get<{ Params: { hash: string } }>("/media/:hash", async (req) => {
          const { hash } = req.params;
          if (!isValidHash(hash)) {
            throw new HttpError(404, "not_found");
          }
          const media = deps.db.getActiveMedia(hash);
          if (!media) {
            throw new HttpError(404, "not_found");
          }
          return media;
        });

        scope.delete<{ Params: { hash: string }; Querystring: { purge?: string } }>(
          "/media/:hash",
          async (req) => {
            const { hash } = req.params;
            if (!isValidHash(hash)) {
              throw new HttpError(404, "not_found");
            }
            const media = deps.db.getActiveMedia(hash);
            if (!media) {
              throw new HttpError(404, "not_found");
            }
            const purge = req.query.purge === "true";
            if (!purge) {
              deps.db.softDelete(hash);
              return { success: true, purged: false };
            }
            for (const variant of deps.db.deleteVariants(hash)) {
              await deps.storage.remove(deps.storage.variantPath(hash, variant.variant, variant.format));
            }
            await deps.storage.remove(deps.storage.originalPath(hash, media.ext));
            deps.db.deleteMedia(hash);
            return { success: true, purged: true };
          },
        );

        scope.post<{ Params: { hash: string } }>(
          "/media/:hash/sign",
          { bodyLimit: JSON_BODY_LIMIT },
          async (req) => {
            const { hash } = req.params;
            if (!isValidHash(hash) || !deps.db.getActiveMedia(hash)) {
              throw new HttpError(404, "not_found");
            }
            if (!deps.config.signingSecret) {
              throw new HttpError(503, "signing_secret_not_configured");
            }
            const body = (req.body ?? {}) as Record<string, unknown>;
            const file = parseFileParam(body.file, deps.config);
            const ttl = parseTtl(body.ttl, deps.settings.get("private_url_ttl"));
            const exp = Math.floor(Date.now() / 1000) + ttl;
            const urlPath = `/media/private/${hash}/${file}`;
            const sig = signUrlPath(deps.config.signingSecret, urlPath, exp);
            return { url: `${urlPath}?exp=${exp}&sig=${sig}`, exp, ttl };
          },
        );

        scope.post("/upload-grants", { bodyLimit: JSON_BODY_LIMIT }, async (req) => {
          if (!deps.config.signingSecret) {
            throw new HttpError(503, "signing_secret_not_configured");
          }
          const body = (req.body ?? {}) as Record<string, unknown>;
          const maxAllowed = deps.settings.get("max_upload_mb") * 1024 * 1024;
          const maxBytes = clamp(Number(body.maxBytes) || maxAllowed, 1, maxAllowed);
          const ttl = parseTtl(body.ttl, 900);
          const token = createUploadGrant(deps.config.signingSecret, maxBytes, ttl);
          return {
            token,
            maxBytes,
            exp: Math.floor(Date.now() / 1000) + ttl,
            uploadUrl: "/media/uploads",
          };
        });

        scope.get("/settings", async () => ({
          settings: deps.settings.all(),
          definitions: deps.settings.definitions(),
          variants: deps.config.variants,
        }));

        scope.patch("/settings", { bodyLimit: JSON_BODY_LIMIT }, async (req) => ({
          settings: deps.settings.update((req.body ?? {}) as Record<string, unknown>),
        }));

        scope.get("/stats", async () => ({
          uptimeSeconds: Math.round(process.uptime()),
          counters,
          storage: { bytes: deps.db.usageBytes(), ...deps.db.countMedia() },
          settings: deps.settings.all(),
        }));

        scope.post("/maintenance/gc", async () =>
          gcFlight.run(() =>
            runGc({
              db: deps.db,
              storage: deps.storage,
              settings: deps.settings,
              cleanUpExpiredUploads: deps.cleanUpExpiredUploads,
            }),
          ),
        );
      },
      { prefix: "/media/api/v1" },
    );
  })();
}
