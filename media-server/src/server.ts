import { pathToFileURL } from "node:url";
import Fastify, { type FastifyInstance } from "fastify";
import { JSON_BODY_LIMIT, loadConfig, type Config } from "./config.js";
import { MediaDb } from "./db.js";
import { HttpError } from "./errors.js";
import { VariantGenerator } from "./images.js";
import { IngestService } from "./ingest.js";
import { counters } from "./metrics.js";
import { startMaintenance } from "./maintenance.js";
import { clientIp, limitClass, RateLimiter, trustProxy } from "./rate-limit.js";
import { registerApiRoutes } from "./routes/api.js";
import { registerReadRoutes } from "./routes/reads.js";
import { registerUploadRoutes } from "./routes/uploads.js";
import { Semaphore } from "./semaphore.js";
import { SettingsStore } from "./settings.js";
import { FileStorage } from "./storage.js";

export async function buildServer(config: Config): Promise<FastifyInstance> {
  const app = Fastify({
    logger: { level: config.logLevel },
    bodyLimit: JSON_BODY_LIMIT,
    trustProxy,
  });

  // Uploads stream their whole body, so the deadline must cover the upload cap
  // at a conservative throughput; headers still time out quickly.
  const MIN_UPLOAD_BYTES_PER_SECOND = 256 * 1024;
  app.server.requestTimeout = Math.max(
    30_000,
    Math.ceil((config.maxUploadBytes / MIN_UPLOAD_BYTES_PER_SECOND) * 1000),
  );
  app.server.headersTimeout = 10_000;
  app.server.keepAliveTimeout = 5_000;

  const storage = new FileStorage(config.dataDir);
  await storage.init();
  const db = new MediaDb(config.dbPath);
  const settings = new SettingsStore(
    db,
    { max_upload_mb: Math.floor(config.maxUploadBytes / 1024 ** 2) },
    config.settingsSeeds,
  );
  const semaphore = new Semaphore();
  const variants = new VariantGenerator(storage, db, config.maxPixels, settings, semaphore);
  const ingest = new IngestService(storage, db, config, settings, semaphore);
  const limiter = new RateLimiter();

  app.addHook("onRequest", async (req, reply) => {
    counters.requests += 1;
    const klass = limitClass(req.url, req.method);
    if (!klass) return;

    const limit = settings.get(`rate_limit_${klass}`);
    const windowMs = settings.get("rate_limit_window_seconds") * 1000;
    const result = limiter.hit(
      `${klass}:${clientIp(req)}`,
      limit,
      windowMs,
      settings.get("rate_limit_max_entries"),
    );
    reply.header("RateLimit-Limit", result.limit);
    reply.header("RateLimit-Remaining", result.remaining);
    reply.header("RateLimit-Reset", Math.max(Math.ceil((result.resetAt - Date.now()) / 1000), 0));
    if (!result.allowed) {
      counters.rateLimited += 1;
      reply.header("Retry-After", Math.max(Math.ceil((result.resetAt - Date.now()) / 1000), 1));
      return reply.code(429).send({ error: "rate_limited" });
    }
  });

  app.addContentTypeParser(
    "application/offset+octet-stream",
    (_req, payload, done) => done(null, payload),
  );
  app.addContentTypeParser("*", (_req, payload, done) => done(null, payload));

  app.get("/healthz", async (_req, reply) => {
    if (!db.ping()) {
      return reply.code(503).send({ status: "error" });
    }
    return { status: "ok" };
  });

  registerReadRoutes(app, { config, db, storage, variants });
  const uploads = registerUploadRoutes(app, { config, db, ingest, settings });
  await registerApiRoutes(app, {
    config,
    db,
    storage,
    ingest,
    settings,
    cleanUpExpiredUploads: uploads.cleanUpExpiredUploads,
  });

  const stopMaintenance = startMaintenance(
    { db, storage, settings, cleanUpExpiredUploads: uploads.cleanUpExpiredUploads },
    app.log,
  );

  app.setErrorHandler((error, req, reply) => {
    if (error instanceof HttpError) {
      if (error.statusCode === 503) counters.overloaded += 1;
      return reply.code(error.statusCode).send({ error: error.message });
    }
    const statusCode = (error as { statusCode?: number }).statusCode;
    if (statusCode === 413) {
      return reply.code(413).send({ error: "payload_too_large" });
    }
    if (statusCode && statusCode < 500) {
      return reply.code(statusCode).send({ error: error instanceof Error ? error.message : "request_failed" });
    }
    req.log.error({ err: error }, "request failed");
    return reply.code(500).send({ error: "internal_error" });
  });

  app.addHook("onClose", async () => {
    stopMaintenance();
    db.close();
  });

  return app;
}

async function main(): Promise<void> {
  const config = loadConfig();
  if (!config.apiToken) {
    process.stderr.write("media-server: MEDIA_API_TOKEN is not set; management API is disabled\n");
  }
  if (!config.signingSecret) {
    process.stderr.write(
      "media-server: MEDIA_SIGNING_SECRET is not set; private media and uploads are disabled\n",
    );
  }

  const app = await buildServer(config);
  await app.listen({ host: config.host, port: config.port });

  const shutdown = async (signal: string): Promise<void> => {
    app.log.info({ signal }, "shutting down");
    await app.close();
    process.exit(0);
  };
  process.on("SIGTERM", () => void shutdown("SIGTERM"));
  process.on("SIGINT", () => void shutdown("SIGINT"));
}

const entry = process.argv[1];
if (entry && import.meta.url === pathToFileURL(entry).href) {
  await main();
}
