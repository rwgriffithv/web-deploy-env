import path from "node:path";
import os from "node:os";
import fsp from "node:fs/promises";
import http from "node:http";
import type { FastifyInstance } from "fastify";
import sharp from "sharp";
import { afterAll, beforeAll, describe, expect, it } from "vitest";
import { createUploadGrant } from "./auth.js";
import { loadConfig, type Config } from "./config.js";
import { buildServer } from "./server.js";

const API_TOKEN = "test-api-token";
const SIGNING_SECRET = "test-signing-secret";

let dir: string;
let app: FastifyInstance;
let baseUrl: string;
let config: Config;

function apiHeaders(): Record<string, string> {
  return { authorization: `Bearer ${API_TOKEN}` };
}

// fetch() injects Cache-Control: no-cache, which correctly suppresses 304s.
function rawRequest(
  url: string,
  headers: Record<string, string> = {},
  method = "GET",
): Promise<{ status: number; headers: http.IncomingHttpHeaders }> {
  return new Promise((resolve, reject) => {
    const req = http.request(url, { method, headers }, (res) => {
      res.resume();
      res.on("end", () => resolve({ status: res.statusCode ?? 0, headers: res.headers }));
    });
    req.on("error", reject);
    req.end();
  });
}

async function upload(
  buffer: Buffer,
  metadata: Record<string, string>,
  grantMaxBytes = 1024 * 1024,
): Promise<void> {
  const grant = createUploadGrant(SIGNING_SECRET, grantMaxBytes, 300);
  const uploadMetadata = Object.entries(metadata)
    .map(([key, value]) => `${key} ${Buffer.from(value).toString("base64")}`)
    .join(",");

  const create = await fetch(`${baseUrl}/media/uploads`, {
    method: "POST",
    headers: {
      "Tus-Resumable": "1.0.0",
      "Upload-Length": String(buffer.length),
      "Upload-Metadata": uploadMetadata,
      Authorization: `Upload ${grant}`,
    },
  });
  expect(create.status).toBe(201);
  const location = create.headers.get("location");
  expect(location).toBeTruthy();

  const patch = await fetch(new URL(location ?? "", baseUrl), {
    method: "PATCH",
    headers: {
      "Tus-Resumable": "1.0.0",
      "Upload-Offset": "0",
      "Content-Type": "application/offset+octet-stream",
      Authorization: `Upload ${grant}`,
    },
    body: buffer,
  });
  expect(patch.status).toBe(204);
}

async function listMedia(query = ""): Promise<Array<Record<string, unknown>>> {
  const response = await fetch(`${baseUrl}/media/api/v1/media${query}`, {
    headers: apiHeaders(),
  });
  expect(response.status).toBe(200);
  const body = (await response.json()) as { items: Array<Record<string, unknown>> };
  return body.items;
}

beforeAll(async () => {
  dir = await fsp.mkdtemp(path.join(os.tmpdir(), "media-server-"));
  config = loadConfig({
    MEDIA_DATA_DIR: path.join(dir, "media"),
    MEDIA_DB_PATH: path.join(dir, "sqlite", "media.db"),
    MEDIA_TUS_DIR: path.join(dir, "tus"),
    MEDIA_API_TOKEN: API_TOKEN,
    MEDIA_SIGNING_SECRET: SIGNING_SECRET,
    MEDIA_MAX_UPLOAD_MB: "1",
    LOG_LEVEL: "silent",
  });
  app = await buildServer(config);
  await app.listen({ host: "127.0.0.1", port: 0 });
  const address = app.server.address();
  if (!address || typeof address === "string") {
    throw new Error("server did not bind to a TCP port");
  }
  baseUrl = `http://127.0.0.1:${address.port}`;
});

afterAll(async () => {
  await app.close();
  await fsp.rm(dir, { recursive: true, force: true });
});

describe("media server", () => {
  it("reports health", async () => {
    const response = await fetch(`${baseUrl}/healthz`);
    expect(response.status).toBe(200);
    expect(await response.json()).toEqual({ status: "ok" });
  });

  it("protects the management API", async () => {
    expect((await fetch(`${baseUrl}/media/api/v1/media`)).status).toBe(401);
    expect((await fetch(`${baseUrl}/media/api/v1/media`, { headers: apiHeaders() })).status).toBe(200);
  });

  it("normalizes malformed pagination parameters", async () => {
    const response = await fetch(`${baseUrl}/media/api/v1/media?limit=1.5&offset=Infinity`, {
      headers: apiHeaders(),
    });
    expect(response.status).toBe(200);
    expect(await response.json()).toMatchObject({ limit: 1, offset: 0 });
  });

  it("exposes and updates admin settings", async () => {
    expect((await fetch(`${baseUrl}/media/api/v1/settings`)).status).toBe(401);

    const get = await fetch(`${baseUrl}/media/api/v1/settings`, { headers: apiHeaders() });
    expect(get.status).toBe(200);
    expect(get.headers.get("ratelimit-limit")).toBeTruthy();
    const body = (await get.json()) as {
      settings: Record<string, number>;
      definitions: unknown[];
      variants: Array<{ name: string; width: number }>;
    };
    expect(body.definitions.length).toBeGreaterThan(0);
    expect(body.variants).toContainEqual({ name: "lg", width: 1920 });

    const patch = await fetch(`${baseUrl}/media/api/v1/settings`, {
      method: "PATCH",
      headers: { ...apiHeaders(), "content-type": "application/json" },
      body: JSON.stringify({ rate_limit_public: 500, transform_queue: 8 }),
    });
    expect(patch.status).toBe(200);
    const updated = (await patch.json()) as { settings: Record<string, number> };
    expect(updated.settings.rate_limit_public).toBe(500);
    expect(updated.settings.transform_queue).toBe(8);

    const invalid = await fetch(`${baseUrl}/media/api/v1/settings`, {
      method: "PATCH",
      headers: { ...apiHeaders(), "content-type": "application/json" },
      body: JSON.stringify({ rate_limit_public: 0 }),
    });
    expect(invalid.status).toBe(400);

    const oversized = await fetch(`${baseUrl}/media/api/v1/settings`, {
      method: "PATCH",
      headers: { ...apiHeaders(), "content-type": "application/json" },
      body: JSON.stringify({ padding: "x".repeat(1024 * 1024 + 1) }),
    });
    expect(oversized.status).toBe(413);
  });

  it("binds an upload grant to a single upload", async () => {
    const grant = createUploadGrant(SIGNING_SECRET, 1024, 300);
    const headers = {
      "Tus-Resumable": "1.0.0",
      "Upload-Length": "4",
      Authorization: `Upload ${grant}`,
    };
    const create = await fetch(`${baseUrl}/media/uploads`, { method: "POST", headers });
    expect(create.status).toBe(201);
    const location = create.headers.get("location") ?? "";

    const reuse = await fetch(`${baseUrl}/media/uploads`, { method: "POST", headers });
    expect(reuse.status).toBe(403);

    const otherGrant = createUploadGrant(SIGNING_SECRET, 1024, 300);
    const mismatch = await fetch(new URL(location, baseUrl), {
      method: "PATCH",
      headers: {
        "Tus-Resumable": "1.0.0",
        "Upload-Offset": "0",
        "Content-Type": "application/offset+octet-stream",
        Authorization: `Upload ${otherGrant}`,
      },
      body: Buffer.from("abcd"),
    });
    expect(mismatch.status).toBe(403);
  });

  it("reports stats and runs maintenance GC", async () => {
    const stats = await fetch(`${baseUrl}/media/api/v1/stats`, { headers: apiHeaders() });
    expect(stats.status).toBe(200);
    const statsBody = (await stats.json()) as {
      counters: Record<string, number>;
      storage: Record<string, number>;
    };
    expect(statsBody.counters.requests).toBeGreaterThan(0);
    expect(statsBody.storage).toHaveProperty("bytes");
    expect(statsBody.storage).toHaveProperty("media");

    const gc = await fetch(`${baseUrl}/media/api/v1/maintenance/gc`, {
      method: "POST",
      headers: apiHeaders(),
    });
    expect(gc.status).toBe(200);
    const gcBody = (await gc.json()) as Record<string, number>;
    expect(gcBody).toHaveProperty("purgedMedia");
    expect(gcBody).toHaveProperty("removedTmp");
  });

  it("rejects uploads without a grant", async () => {
    const response = await fetch(`${baseUrl}/media/uploads`, {
      method: "POST",
      headers: { "Tus-Resumable": "1.0.0", "Upload-Length": "10" },
    });
    expect(response.status).toBe(401);
  });

  it("rejects uploads larger than the grant", async () => {
    const grant = createUploadGrant(SIGNING_SECRET, 10, 300);
    const response = await fetch(`${baseUrl}/media/uploads`, {
      method: "POST",
      headers: {
        "Tus-Resumable": "1.0.0",
        "Upload-Length": "100",
        Authorization: `Upload ${grant}`,
      },
    });
    expect(response.status).toBe(413);
  });

  it("caps buffered JSON bodies on the streamed upload route", async () => {
    const response = await fetch(`${baseUrl}/media/api/v1/media`, {
      method: "POST",
      headers: { ...apiHeaders(), "content-type": "application/json" },
      body: JSON.stringify({ padding: "x".repeat(1024 * 1024 + 1) }),
    });
    expect(response.status).toBe(413);
  });

  it("uploads, serves and transforms a public image", async () => {
    const png = await sharp({
      create: { width: 64, height: 48, channels: 3, background: { r: 200, g: 30, b: 30 } },
    })
      .png()
      .toBuffer();

    await upload(png, { filename: "red.png", visibility: "public" });
    const items = await listMedia("?visibility=public");
    const media = items.find((item) => item.originalName === "red.png");
    expect(media).toBeTruthy();
    const hash = String(media?.id);

    const original = await fetch(`${baseUrl}/media/public/${hash}/original.png`);
    expect(original.status).toBe(200);
    expect(original.headers.get("content-type")).toBe("image/png");
    expect(original.headers.get("cache-control")).toContain("immutable");
    expect(original.headers.get("accept-ranges")).toBe("bytes");

    const ranged = await fetch(`${baseUrl}/media/public/${hash}/original.png`, {
      headers: { range: "bytes=0-9" },
    });
    expect(ranged.status).toBe(206);
    expect((await ranged.arrayBuffer()).byteLength).toBe(10);

    const head = await fetch(`${baseUrl}/media/public/${hash}/original.png`, { method: "HEAD" });
    expect(head.status).toBe(200);
    expect(head.headers.get("content-length")).toBe(String(original.headers.get("content-length")));

    const etag = original.headers.get("etag");
    expect(etag).toBeTruthy();
    const conditional = await rawRequest(`${baseUrl}/media/public/${hash}/original.png`, {
      "if-none-match": etag ?? "",
    });
    expect(conditional.status).toBe(304);

    const variant = await fetch(`${baseUrl}/media/public/${hash}/thumb.avif`);
    expect(variant.status).toBe(200);
    expect(variant.headers.get("content-type")).toBe("image/avif");
  });

  it("rasterizes SVG uploads and never serves the raw SVG", async () => {
    const svg = Buffer.from(
      '<svg xmlns="http://www.w3.org/2000/svg" width="32" height="32"><rect width="32" height="32" fill="blue"/></svg>',
    );
    await upload(svg, { filename: "logo.svg", visibility: "public" });
    const items = await listMedia("?visibility=public");
    const media = items.find((item) => item.originalName === "logo.svg");
    expect(media?.mime).toBe("image/png");
    const hash = String(media?.id);
    const original = await fetch(`${baseUrl}/media/public/${hash}/original.png`);
    expect(original.status).toBe(200);
    expect(original.headers.get("content-type")).toBe("image/png");
    expect((await fetch(`${baseUrl}/media/public/${hash}/original.svg`)).status).toBe(404);
  });

  it("keeps private media out of the public API and gates signed URLs", async () => {
    const jpeg = await sharp({
      create: { width: 40, height: 30, channels: 3, background: { r: 10, g: 120, b: 200 } },
    })
      .jpeg()
      .toBuffer();

    await upload(jpeg, { filename: "secret.jpg", visibility: "private" });
    const items = await listMedia("?visibility=private");
    const media = items.find((item) => item.originalName === "secret.jpg");
    expect(media).toBeTruthy();
    const hash = String(media?.id);

    expect((await fetch(`${baseUrl}/media/public/${hash}/original.jpg`)).status).toBe(404);

    const sign = await fetch(`${baseUrl}/media/api/v1/media/${hash}/sign`, {
      method: "POST",
      headers: { ...apiHeaders(), "content-type": "application/json" },
      body: JSON.stringify({ file: "original.jpg", ttl: 300 }),
    });
    expect(sign.status).toBe(200);
    const signed = (await sign.json()) as { url: string; exp: number };

    const allowed = await fetch(`${baseUrl}${signed.url}`);
    expect(allowed.status).toBe(200);
    expect(allowed.headers.get("cache-control")).toContain("no-store");

    const tampered = await fetch(`${baseUrl}${signed.url.replace(/sig=([a-f0-9]{8})/, "sig=00000000")}`);
    expect(tampered.status).toBe(401);

    const expiredPath = signed.url.replace(/exp=\d+/, `exp=${signed.exp - 600}`);
    expect((await fetch(`${baseUrl}${expiredPath}`)).status).toBe(401);
  });

  it("uploads through the internal media API", async () => {
    const png = await sharp({
      create: { width: 16, height: 16, channels: 3, background: { r: 1, g: 2, b: 3 } },
    })
      .png()
      .toBuffer();

    const unauthorized = await fetch(`${baseUrl}/media/api/v1/media`, {
      method: "POST",
      headers: { "content-type": "image/png" },
      body: png,
    });
    expect(unauthorized.status).toBe(401);

    const response = await fetch(`${baseUrl}/media/api/v1/media`, {
      method: "POST",
      headers: {
        authorization: `Bearer ${API_TOKEN}`,
        "content-type": "image/png",
        "x-filename": "api-upload.png",
        "x-visibility": "public",
      },
      body: png,
    });
    expect(response.status).toBe(200);
    const media = (await response.json()) as { id: string; originalName: string; kind: string };
    expect(media.originalName).toBe("api-upload.png");
    expect(media.kind).toBe("image");
    expect((await fetch(`${baseUrl}/media/public/${media.id}/original.png`)).status).toBe(200);
  });

  it("enforces allowed media kinds before storing", async () => {
    const png = await sharp({
      create: { width: 6, height: 6, channels: 3, background: { r: 4, g: 5, b: 6 } },
    })
      .png()
      .toBuffer();
    const response = await fetch(`${baseUrl}/media/api/v1/media`, {
      method: "POST",
      headers: {
        ...apiHeaders(),
        "content-type": "image/png",
        "x-filename": "kind-check.png",
        "x-allowed-kinds": "video",
      },
      body: png,
    });
    expect(response.status).toBe(415);
    expect((await listMedia()).some((item) => item.originalName === "kind-check.png")).toBe(false);
  });

  it("expires abandoned tus uploads during GC", async () => {
    const grant = createUploadGrant(SIGNING_SECRET, 1024, 300);
    const create = await fetch(`${baseUrl}/media/uploads`, {
      method: "POST",
      headers: {
        "Tus-Resumable": "1.0.0",
        "Upload-Length": "4",
        Authorization: `Upload ${grant}`,
      },
    });
    expect(create.status).toBe(201);
    const id = (create.headers.get("location") ?? "").split("/").filter(Boolean).pop();
    expect(id).toBeTruthy();

    const metaPath = path.join(config.tusDir, `${id}.json`);
    const meta = JSON.parse(await fsp.readFile(metaPath, "utf8")) as Record<string, unknown>;
    meta.creation_date = new Date(Date.now() - 48 * 60 * 60 * 1000).toISOString();
    await fsp.writeFile(metaPath, JSON.stringify(meta));

    const gc = await fetch(`${baseUrl}/media/api/v1/maintenance/gc`, {
      method: "POST",
      headers: apiHeaders(),
    });
    expect(gc.status).toBe(200);
    const body = (await gc.json()) as { removedUploads: number };
    expect(body.removedUploads).toBeGreaterThanOrEqual(1);
    expect(
      await fsp.access(path.join(config.tusDir, id as string)).then(
        () => true,
        () => false,
      ),
    ).toBe(false);
  });

  it("cleans tus metadata after a completed upload", async () => {
    const png = await sharp({
      create: { width: 5, height: 5, channels: 3, background: { r: 3, g: 3, b: 3 } },
    })
      .png()
      .toBuffer();
    const grant = createUploadGrant(SIGNING_SECRET, 1024 * 1024, 300);
    const create = await fetch(`${baseUrl}/media/uploads`, {
      method: "POST",
      headers: {
        "Tus-Resumable": "1.0.0",
        "Upload-Length": String(png.length),
        Authorization: `Upload ${grant}`,
      },
    });
    expect(create.status).toBe(201);
    const location = create.headers.get("location") ?? "";
    const id = location.split("/").filter(Boolean).pop() as string;

    const patch = await fetch(new URL(location, baseUrl), {
      method: "PATCH",
      headers: {
        "Tus-Resumable": "1.0.0",
        "Upload-Offset": "0",
        "Content-Type": "application/offset+octet-stream",
        Authorization: `Upload ${grant}`,
      },
      body: png,
    });
    expect(patch.status).toBe(204);
    const metaExists = await fsp
      .access(path.join(config.tusDir, `${id}.json`))
      .then(() => true, () => false);
    expect(metaExists).toBe(false);
  });

  it("maps ingest rejections to their HTTP status and cleans up", async () => {
    const payload = Buffer.from("hello");
    const grant = createUploadGrant(SIGNING_SECRET, 1024, 300);
    const create = await fetch(`${baseUrl}/media/uploads`, {
      method: "POST",
      headers: {
        "Tus-Resumable": "1.0.0",
        "Upload-Length": String(payload.length),
        Authorization: `Upload ${grant}`,
      },
    });
    expect(create.status).toBe(201);
    const location = create.headers.get("location") ?? "";
    const id = location.split("/").filter(Boolean).pop() as string;

    const patch = await fetch(new URL(location, baseUrl), {
      method: "PATCH",
      headers: {
        "Tus-Resumable": "1.0.0",
        "Upload-Offset": "0",
        "Content-Type": "application/offset+octet-stream",
        Authorization: `Upload ${grant}`,
      },
      body: payload,
    });
    expect(patch.status).toBe(415);
    const metaExists = await fsp
      .access(path.join(config.tusDir, `${id}.json`))
      .then(() => true, () => false);
    expect(metaExists).toBe(false);
  });

  it("soft-deletes and purges media", async () => {
    const png = await sharp({
      create: { width: 8, height: 8, channels: 3, background: { r: 0, g: 200, b: 0 } },
    })
      .png()
      .toBuffer();
    await upload(png, { filename: "temp.png", visibility: "public" });
    const items = await listMedia("?visibility=public");
    const media = items.find((item) => item.originalName === "temp.png");
    const hash = String(media?.id);

    const del = await fetch(`${baseUrl}/media/api/v1/media/${hash}?purge=true`, {
      method: "DELETE",
      headers: apiHeaders(),
    });
    expect(del.status).toBe(200);
    expect((await fetch(`${baseUrl}/media/public/${hash}/original.png`)).status).toBe(404);
    expect((await listMedia()).some((item) => item.id === hash)).toBe(false);
  });
});
