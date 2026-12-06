import { pathToFileURL } from "node:url";
import Fastify, { type FastifyInstance } from "fastify";
import { JSON_BODY_LIMIT, loadConfig, type Config } from "./config.js";
import { AuthDb } from "./db.js";
import { HttpError } from "./errors.js";
import { counters } from "./metrics.js";
import { RateLimiter, trustProxy } from "./rate-limit.js";
import { registerApiRoutes } from "./routes/api.js";
import { SettingsStore } from "./settings.js";
import { registerSessionRoutes } from "./routes/sessions.js";

export async function buildServer(config: Config): Promise<FastifyInstance> {
  const app = Fastify({
    logger: { level: config.logLevel },
    bodyLimit: JSON_BODY_LIMIT,
    trustProxy,
  });

  app.server.requestTimeout = 30_000;
  app.server.headersTimeout = 10_000;
  app.server.keepAliveTimeout = 5_000;

  const db = new AuthDb(config.dbPath);
  const settings = new SettingsStore(db, config.settingsSeeds);
  const limiter = new RateLimiter();

  app.addHook("onRequest", async () => {
    counters.requests += 1;
  });

  app.get("/healthz", async (_req, reply) => {
    if (!db.ping()) {
      return reply.code(503).send({ status: "error" });
    }
    return { status: "ok" };
  });

  registerSessionRoutes(app, { config, db, settings, limiter });
  await registerApiRoutes(app, { config, db, settings, limiter });

  app.setErrorHandler((error, req, reply) => {
    if (error instanceof HttpError) {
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
    db.close();
  });

  return app;
}

async function main(): Promise<void> {
  const config = loadConfig();
  if (!config.apiToken) {
    process.stderr.write("auth-server: AUTH_API_TOKEN is not set; management API is disabled\n");
  }
  if (!config.signingSecret) {
    process.stderr.write("auth-server: AUTH_SIGNING_SECRET is not set; login and token issuance are disabled\n");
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
