# Media Server

The shared media service for every site deployed with `web-deploy-env`. One container (`media`), built from `media-server/`, serving public and private media, generating image derivatives, and accepting resumable uploads.

## Quick start

1. Bootstrap creates the deployment symlinks and data directories, and generates `MEDIA_API_TOKEN` in `.env` and `MEDIA_SIGNING_SECRET` in `.env.media` if they are missing:

   ```bash
   ./web-deploy-env/scripts/bootstrap.sh
   ```

2. Set `DOMAIN` and `TUNNEL_TOKEN` in `.env`, then deploy:

   ```bash
   ./deploy.sh
   ```

3. From the web app (server-side), create an upload grant and upload with a tus client:

   ```bash
   curl -s -X POST http://media:${MEDIA_PORT:-8081}/media/api/v1/upload-grants \
     -H "Authorization: Bearer $MEDIA_API_TOKEN" \
     -H "Content-Type: application/json" \
     -d '{"maxBytes":104857600}'
   ```

The management API is only reachable from other containers on the `backend` network. It is deliberately not routed through Caddy.

The internal upload endpoint (`POST /media/api/v1/media`) takes the original filename in `X-Filename-B64`: the UTF-8 bytes encoded with base64url (RFC 4648 §5, no padding). This keeps non-Latin names intact because HTTP header values are byte-oriented and Fetch/undici rejects raw values above U+00FF. An absent or empty header stores `upload`. Invalid base64 returns `400 invalid_filename_encoding`.

It also accepts an optional `X-Allowed-Kinds` header (comma-separated `image,video,audio,document`). When present, the sniffed media kind is checked before anything is written to storage, so callers can reject e.g. a mislabeled document without leaving an orphan behind.

## Architecture

```
Caddy
  /media/public/*   -> media:${MEDIA_PORT:-8081}   (public reads, immutable cache)
  /media/private/*  -> media:${MEDIA_PORT:-8081}   (signed URLs)
  /media/uploads*   -> media:${MEDIA_PORT:-8081}   (tus, requires upload grant)
  /media/api/*      -> 404         (internal only)
  everything else   -> app:${APP_PORT:-3000}   (APP_PORT from PORT)
```

- `media` joins only the `backend` network (no internet access).
- One process: Go (`net/http`) + libvips via govips (cgo) + SQLite. No Redis, no worker.
- Runs as the `developer` user (UID 1000), like the other containers.

## Storage layout

Content-addressed by SHA-256 of the stored bytes, all under the media storage root (`HOST_MEDIA_DATA_DIR`, default `./data/media`, mounted at `/app/data/media`):

```
media/
  originals/ab/cd/<sha256>.<ext>
  derivatives/ab/cd/<sha256>/<variant>.<format>
  tmp/                      # uploads in progress + temp files
  db/media.db               # metadata (WAL)
```

- Local-disk storage is the design. An S3-compatible backend behind the storage interface (Garage, SeaweedFS, R2, …) is a possible future option, deliberately not chosen today — neither promised nor planned; revisit only if a deployment needs off-host media storage (see `TODO.md`).
- Identical bytes deduplicate to one **blob** (`originals/<sha256>.<ext>`), while every upload records its own **asset** row. Visibility and lifecycle belong to the asset, so the same bytes can be referenced both publicly and privately.
- Files are immutable once written, so public URLs are served with `Cache-Control: public, max-age=31536000, immutable`.
- Every service database (`prod.db`, `media.db`, `auth.db`) is backed up consistently by `backup.sh` using `sqlite3 .backup`.

## Configuration

The authoritative variable names, defaults, and comments are [`templates/.env.media.example`](../templates/.env.media.example) for service-only values and [`templates/.env.example`](../templates/.env.example) for shared values (the service token, port, and edge upload cap). Container-internal paths are fixed in [`templates/docker-compose.yml`](../templates/docker-compose.yml). This document describes behavior, not a second copy of that list.

The service reads only `.env.media` plus the shared values Compose forwards explicitly. Runtime limits are stored in SQLite and can be changed by an admin at any time (Admin → Media in the web app, or `PATCH /media/api/v1/settings`). Environment values only seed the defaults on first boot; after that the database is authoritative.

`MEDIA_MAX_UPLOAD_MB` and the `max_upload_mb` setting are deliberately separate mechanisms: Caddy enforces the edge cap on proxied request bodies, while the media service enforces its own configured cap for tus and the internal API. The effective limit is the more restrictive of the two. Changing the environment value does not rewrite a value already stored in the database; the settings API reports the effective maximum.

Two body limits apply inside the media service: JSON and form bodies are capped at 1 MiB, while file bytes stream through the upload routes and are bounded by the upload cap (`MEDIA_MAX_UPLOAD_MB` / `max_upload_mb`) and the Caddy edge cap. File bytes must go through the streamed/tus routes, never a JSON body.

### Blobs and assets

The database separates immutable content from mutable access:

- **`blobs`** — one row per unique byte sequence, keyed by the SHA-256 of the stored bytes. Immutable content facts only (MIME, extension, size, dimensions, kind).
- **`assets`** — one row per upload/reference, with a random 64-hex `id`, a `blob_id`, the cleaned original name, `visibility` (`public`/`private`), and `deleted_at`.
- **`variants`** — content-derived derivatives, keyed by `blob_id`.

Reads and mutations address the **asset id**. A public read requires that asset's `visibility=public`; a private read uses the asset id plus a signature. Deleting an asset never deletes a blob another asset still references. GC reclaims a blob (and its variants and bytes) only when no asset rows remain.

## API

### Public reads

```
GET /media/public/:mediaId/:file
```

`:file` is `original.<ext>` or `<variant>.<format>` (`thumb`, `sm`, `md`, `lg`; `avif`, `webp`, `jpg`). Supports `Range`, `If-None-Match`, and `HEAD`. An asset with `visibility=private` returns 404 here, even with the correct id.

### Private reads

```
GET /media/private/:mediaId/:file?exp=<unix>&sig=<hex>
```

The signature is HMAC-SHA256 over `<path>\n<exp>` and is minted by the management API after the web app has authorized the user. Responses are `Cache-Control: private, no-store`.

> **Design decision:** private media uses signed URLs rather than Caddy `forward_auth`. Signed URLs keep the web app out of the data path, work for server-to-server fetches, and bound exposure with a short TTL (10 minutes by default, 60 s minimum). Immediate revocation is not a requirement of the projects using this toolkit; forward-auth can be added later if that changes.

### Uploads (tus 1.0)

```
POST   /media/uploads        create      (Authorization: Upload <grant>)
PATCH  /media/uploads/:id    append      (Authorization: Upload <grant>)
HEAD   /media/uploads/:id    offset
DELETE /media/uploads/:id    abort
```

Upload metadata (`Upload-Metadata`): `filename`, `visibility` (`public`/`private`). Chunked uploads stay under Cloudflare's 100 MB per-request limit. On completion the file is validated, sanitized, hashed, and stored; the upload grant is verified on every request and is **bound to one upload**: it is claimed by the first upload it creates (and reused across that upload's PATCH/HEAD requests), then rejected for any other upload. A failed ingest removes both the source bytes and its `.info` metadata; there is no inspect/retry path, so the client must upload again. Abandoned uploads expire after `tus_expiration_hours` (default 24) and are removed by the maintenance GC.

### Management API (Bearer token, backend network only)

```
GET    /media/api/v1/media              list (?limit=&offset=&kind=&visibility=)
GET    /media/api/v1/media/:mediaId     metadata (asset fields plus blobId)
DELETE /media/api/v1/media/:mediaId     soft delete (?purge=true removes this reference; orphaned blobs are reclaimed later)
POST   /media/api/v1/media/:mediaId/sign  mint a private URL: { "file": "original.png", "ttl": 600 }
POST   /media/api/v1/upload-grants      mint an upload grant: { "maxBytes": ..., "ttl": ... }
GET    /media/api/v1/settings           effective settings + definitions + configured variants
PATCH  /media/api/v1/settings           update limits (validated per definition)
GET    /media/api/v1/stats              counters, storage usage, settings
POST   /media/api/v1/maintenance/gc     purge soft-deleted assets, orphaned blobs, stale grants and temp files
```

### Health

```
GET /healthz -> { "status": "ok" }
```

### Scheduled maintenance

The media service runs GC in the background shortly after boot and then every `gc_interval_hours` (default 24, `0` disables). It hard-deletes soft-deleted assets past `deleted_retention_days`, then reclaims blobs no asset references (with their variants and bytes), plus tus uploads abandoned for `tus_expiration_hours`, stale upload grants, and temp files. It also reconciles content-addressed files with no blob row older than `orphan_file_grace_hours` (default 24), which retries unlink failures after a blob row is gone while keeping in-flight uploads safe. The result reports `failedFiles` and `removedOrphanFiles`; failed unlinks are retried on the next run. No host cron is required; `POST /media/api/v1/maintenance/gc` remains available on the internal API for manual runs.

## Authentication Model

Three credentials, each with a different holder and lifetime:

| Credential | Header / parameter | Holder | Lifetime | Reusable? |
|---|---|---|---|---|
| Service token | `Authorization: Bearer <MEDIA_API_TOKEN>` | Your app's server process | Deployment | Yes |
| Upload grant | `Authorization: Upload <token>` | The uploading client | Minutes | No — bound to one upload |
| Signed read URL | `?exp=<unix>&sig=<hmac>` | The viewing client | Minutes | Yes, until expiry |

- The **service token** authenticates your application to the management API. It is a deployment secret, not a user credential.
- An **upload grant** is minted by your app after it has authorized a user. It is HMAC-signed, carries an expiry and a byte cap, and is consumed by the first upload it creates.
- A **signed read URL** is minted by your app for a specific private file path. The media server validates the signature and expiry; it does not know which user requested it.

## Recommended Web App Integration

1. **Keep the service token server-side.** Never ship `MEDIA_API_TOKEN` to the browser (no `NEXT_PUBLIC_`-style exposure, no client bundles, no logs). Treat it like a database password.
2. **Authorize in your app first.** Every media mutation and every private read must pass your own session/role check before you call the media API or mint a credential. The media server enforces the credential, not your user model.
3. **Never expose the management API publicly.** Route only `/media/public/*`, `/media/private/*`, and (if needed) `/media/uploads*` through your reverse proxy; keep `/media/api/*` internal.
4. **Choose visibility at ingest.** Upload public media for anything every visitor may see (logos, hero images) and private media for user-owned or restricted content. Visibility belongs to the asset/reference and is enforced on read; identical bytes can have both public and private references.
5. **Serve public media by URL, private media by signed URL.** Public URLs are immutable and cacheable; private responses are `no-store`, so sign them just in time and keep the TTL short.
6. **Do not proxy media bytes through your app** unless you need per-request authorization. Signed URLs keep large transfers out of your application server.
7. **Use tus for uploads that may exceed the edge limit.** Request a grant, then let the client send chunks; this survives the common 100 MB request cap and network interruptions.
8. **Store metadata, not copies.** Persist the returned asset `id`, MIME type, dimensions, and your own ownership/ACL fields. Re-fetch or re-sign rather than duplicating bytes into your app database or filesystem.
9. **Handle backpressure explicitly.** `429` (rate limit), `503` (transform queue full), `507` (storage quota), and `413` (too large) are expected states; show a clear error and retry later rather than crashing the request.
10. **Rate-limit per user, not only per IP.** The media server sees every request from your app as one IP, so per-IP limits there are a backstop. Apply per-user/per-account limits in your app before minting upload grants or signed URLs.

A minimal server-side flow:

```ts
// 1. Your app has already checked the session/role.
const media = await uploadMedia(stream, { filename, contentType, visibility: "private" });

// 2. Persist the reference with your own ownership metadata.
await db.insertMediaOwner({ mediaId: media.id, ownerId: user.id });

// 3. When that user asks to view it, re-check ownership and sign.
const { url } = await signMediaUrl(media.id, `original.${media.ext}`, 600);
return redirect(url);
```

## Abuse Resistance and Limits

| Layer | Control |
|---|---|
| Edge | Cloudflare cache for `/media/public/*`, one rate-limit rule for `/media/private/*`, free WAF (configure in the dashboard; see `cloudflare-setup.md`) |
| Proxy | Tunnel-only ingress (no published ports); Caddy body-size cap; no public route to the management API |
| App | Per-IP fixed-window limits per route class (public/private/upload/api), keyed on the real client IP; tighter cost-based limits for settings writes and maintenance GC |
| CPU/memory | Transform semaphore with a bounded queue; excess returns 503; decode pixel cap and timeout |
| Disk | Configurable storage quota checked at upload creation and ingest; soft-delete retention GC (single-flight: a concurrent run returns 409) |
| Uploads | Short-lived single-upload grants bound to one tus upload; declared length required |

Rate limiting keys on the client IP resolved as documented in [client-ip.md](client-ip.md); this service is edge-facing and never trusts `X-Client-IP`. Internal management calls from the app therefore share the app container's bucket, which is why the per-user grant limit in the app remains the meaningful per-user control (see Recommended integration).

Tune against a load test representative of your deployment (recommended for
parent projects) and watch `GET /media/api/v1/stats`. The toolkit does not ship
a load-test script.

## Security model

- **Uploads are authenticated only.** The web app verifies its user session, then mints a short-lived upload grant. The media service never accepts anonymous writes.
- **Private media is enforced at the storage boundary**, not only by app routing: the private namespace requires a valid HMAC signature, and the public namespace checks the resolved asset's visibility.
- **Untrusted content**: magic-byte sniffing, MIME allowlist, decode pixel cap and timeout, EXIF stripping, `X-Content-Type-Options: nosniff`, `Content-Disposition: attachment` for documents, CSP sandbox for documents. SVG uploads are rejected (`415 unsupported_media_type`) because SVG can carry script; no SVG is ever stored or served. GIF uploads are likewise rejected as a legacy format with no advantage over modern image/video formats.
- Paths are derived from validated ids only; there are no user-controlled path segments.

## Cloudflare limits

- Request bodies: 100 MB (Free/Pro), 200 MB (Business), up to 5 GB (Enterprise). Use tus chunks below the limit.
- Cacheable responses: 512 MB on Free/Pro/Business.
- Video and disproportionate large-file delivery are restricted by Cloudflare's terms for tunnel public hostnames; use a DNS-only hostname or private network route for large media.

## Development

```bash
cd media-server
go run ./cmd/server   # or: go build -o server ./cmd/server && ./server
go vet ./...
go test -race ./...
```

The image pipeline needs libvips headers at build time (`pkg-config --modversion vips`) and the libvips shared library at runtime.

Before tuning limits, parent projects should run a load test that matches their
expected concurrency and file sizes. This repository does not ship a load-test
script; the service's counters and `GET /media/api/v1/stats` are the
observability inputs.
