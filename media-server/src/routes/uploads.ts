import type { FastifyInstance, FastifyReply, FastifyRequest } from "fastify";
import { Server as TusServer } from "@tus/server";
import { FileStore } from "@tus/file-store";
import { uploadGrantFromHeader, uploadGrantFromRequest } from "../auth.js";
import type { Config } from "../config.js";
import type { MediaDb } from "../db.js";
import { HttpError } from "../errors.js";
import type { IngestService } from "../ingest.js";
import { counters } from "../metrics.js";
import type { SettingsStore } from "../settings.js";

export interface UploadDeps {
  config: Config;
  db: MediaDb;
  ingest: IngestService;
  settings: SettingsStore;
}

export interface UploadRouteControls {
  cleanUpExpiredUploads: () => Promise<number>;
}

export function registerUploadRoutes(app: FastifyInstance, deps: UploadDeps): UploadRouteControls {
  const secret = deps.config.signingSecret;
  const store = new FileStore({ directory: deps.config.tusDir });
  // Mirror the runtime setting onto the store; tus enforces it per request and
  // the maintenance GC calls deleteExpired().
  const syncExpiration = (): void => {
    store.expirationPeriodInMilliseconds =
      deps.settings.get("tus_expiration_hours") * 60 * 60 * 1000;
  };
  syncExpiration();

  const tus = new TusServer({
    path: "/media/uploads",
    datastore: store,
    maxSize: () => deps.settings.get("max_upload_mb") * 1024 * 1024,
    relativeLocation: true,
    onUploadCreate: async (req, upload) => {
      syncExpiration();
      if (!secret) throw new HttpError(503, "signing_secret_not_configured");
      const grant = uploadGrantFromHeader(req.headers.get("authorization"), secret);
      const maxGb = deps.settings.get("max_total_gb");
      const size = upload.size ?? 0;
      if (maxGb > 0 && deps.db.usageBytes() + size > maxGb * 1024 ** 3) {
        throw Object.assign(new Error("storage quota exceeded"), {
          status_code: 507,
          body: "storage_quota_exceeded",
        });
      }
      if (!deps.db.claimUploadGrant(grant.jti, upload.id)) {
        throw Object.assign(new Error("upload grant already used"), {
          status_code: 403,
          body: "upload_grant_reused",
        });
      }
      return {};
    },
    onUploadFinish: async (_req, upload) => {
      const storagePath = upload.storage?.path;
      if (!storagePath) {
        throw new Error("tus upload has no storage path");
      }
      const filename = upload.metadata?.filename ?? upload.id;
      const visibility = upload.metadata?.visibility === "private" ? "private" : "public";
      try {
        await deps.ingest.ingestFile(storagePath, { originalName: filename, visibility });
      } catch (error) {
        // Surface ingest's HTTP status (415/422/507) instead of a generic 500.
        if (error instanceof HttpError) {
          throw Object.assign(new Error(error.message), {
            status_code: error.statusCode,
            body: error.message,
          });
        }
        throw error;
      } finally {
        // The bytes are ingested or gone; never leave completed tus metadata
        // behind (the expiration sweep only reaps incomplete uploads).
        await store.configstore.delete(upload.id).catch(() => undefined);
      }
      counters.uploadsCompleted += 1;
      return {};
    },
  });

  const handler = async (req: FastifyRequest, reply: FastifyReply): Promise<void> => {
    const grant = uploadGrantFromRequest(req, secret);
    const uploadId = (req.params as Record<string, string | undefined>)["*"];
    if (uploadId) {
      const bound = deps.db.getUploadGrant(grant.jti);
      if (!bound || bound.upload_id !== uploadId) {
        throw new HttpError(403, "upload_grant_mismatch");
      }
    } else {
      const length = Number(req.headers["upload-length"]);
      if (!Number.isFinite(length) || length <= 0) {
        throw new HttpError(411, "upload_length_required");
      }
      if (length > grant.maxBytes) {
        throw new HttpError(413, "upload_too_large");
      }
    }
    reply.hijack();
    await tus.handle(req.raw, reply.raw);
  };

  app.all("/media/uploads", handler);
  app.all("/media/uploads/*", handler);

  return {
    cleanUpExpiredUploads: async () => {
      syncExpiration();
      return tus.cleanUpExpiredUploads();
    },
  };
}
