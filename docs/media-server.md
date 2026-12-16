# Media Server

The shared media service for every site deployed with `web-deploy-env`. One container (`media`), built from `media-server/`, serving public and private media, generating image derivatives, and accepting resumable uploads.

## Quick start

1. Bootstrap creates the deployment symlinks and data directories, and generates `MEDIA_API_TOKEN` in `.env` if it is missing:

   ```bash
   ./web-deploy-env/scripts/bootstrap.sh
   ```

2. Set `DOMAIN` and `TUNNEL_TOKEN` in `.env`, then deploy:

   ```bash
   ./deploy.sh
   ```

3. From the web app (server-side), ask auth for a capability, then use it directly:

   ```bash
   curl -s -X POST http://auth:${AUTH_PORT:-8082}/auth/api/v1/capabilities \
     -H "Authorization: Bearer ${APP_SESSION_TOKEN}" \
     -H "Content-Type: application/json" \
     -d '{"purpose":"media_read_asset","claims":{"asset_id":"<64-hex>"}}'
   ```

   The response `token` is a short-lived `cap+jwt` capability. Send it to media as `?cap=<token>` for a private read or as `Authorization: Upload <token>` for tus. The app never signs tokens and never stores media signing keys.

The management API is only reachable from other containers on the `backend` network. It is deliberately not routed through Caddy.

The internal upload endpoint (`POST /media/api/v1/media`) takes the original filename in `X-Filename-B64`: the UTF-8 bytes encoded with base64url (RFC 4648 §5, no padding). This keeps non-Latin names intact because HTTP header values are byte-oriented and Fetch/undici rejects raw values above U+00FF. An absent or empty header stores `upload`. Invalid base64 returns `400 invalid_filename_encoding`. The request body is streamed as file bytes regardless of `Content-Type` (which is advisory); the service sniffs the real type, so JSON and text files are ordinary documents.

It also accepts an optional `X-Allowed-Kinds` header (comma-separated `image,video,audio,document`). When present, the sniffed media kind is checked before anything is written to storage, so callers can reject e.g. a mislabeled document without leaving an orphan behind.

`X-Visibility` sets the stored asset visibility: `public` (the default when absent) or `private`. Any other value returns `400 invalid_visibility`; the endpoint does not fall back to public.

## Exposure

**Classes:** `edge-anonymous` for public reads, `edge-capability` for private
reads and uploads, and `backend-only` for the management API and health. See
the [Service Exposure Model](service-exposure.md).

The split follows the data. Public media needs an immutable, cacheable URL and
browser-native `Range`/`HEAD` behavior, so the app must not proxy it. Private
media needs named access without a public URL, so auth issues a short-lived
capability and the service enforces its scope at the storage boundary.
Management, references, settings, and health stay on the backend network.
The trade-off is a deliberately public namespace and a larger edge surface;
visibility checks, capability TTL/scope, `no-store` on private responses, and
rate/upload limits bound it. Auth remains the only signer, and the app stays
out of the media byte path.

## Architecture

The service lives in this repository rather than a separate submodule because it is coupled to the deployment assets (Compose mounts, Caddyfile routes, backup script, base images) and ships on the same bootstrap/update cycle.

```
Caddy
  /media/public/*   -> media:${MEDIA_PORT:-8081}   (public reads, immutable cache)
  /media/private/*  -> media:${MEDIA_PORT:-8081}   (capability-gated reads)
  /media/uploads*   -> media:${MEDIA_PORT:-8081}   (tus, requires upload capability)
  /media/api/*      -> 404         (internal only)
  everything else   -> app:${APP_PORT:-3000}   (APP_PORT from PORT)
```

- `media` joins only the `backend` network (no internet access).
- One process: Go (`net/http`) + libvips via govips (cgo) + ffmpeg/ffprobe for video posters + SQLite. No Redis; file deletion runs in an in-process background worker.
- Capability handlers verify through a narrow verifier port (`internal/authcap`) backed by `go-authkit`: local JWKS verification is the default, and a purpose can opt into introspection for immediate session/revocation checks. Local verification does not check session liveness; TTL and the live capability lifetime caps are the revocation control.
- Runs as the `developer` user (UID 1000), like the other containers.

## Storage layout

Content-addressed by SHA-256 of the stored bytes, all under the media storage root (`HOST_MEDIA_DATA_DIR`, default `./data/media`, mounted at `/app/data/media`):

```
media/
  originals/ab/cd/<sha256>.<ext>
  derivatives/ab/cd/<sha256>/<variant>.<format>
  derivatives/ab/cd/<sha256>/poster.webp
  tmp/                      # uploads in progress + temp files
  db/media.db               # metadata (WAL)
```

- `poster.webp` is a video-only derivative extracted at ingest from one frame. It is stored as a `variants` row (`variant=poster`, `format=webp`) so the existing single-flight, quota, cleanup, and deletion paths apply unchanged.

- Local-disk storage is the design. An S3-compatible backend behind the storage interface (Garage, SeaweedFS, R2, …) is a possible future option, deliberately not chosen today — neither promised nor planned; revisit only if a deployment needs off-host media storage (see `TODO.md`).
- Identical bytes deduplicate to one **blob** (`originals/<sha256>.<ext>`), while every upload records its own **asset** row. Visibility and lifecycle belong to the asset, so the same bytes can be referenced both publicly and privately.
- Files are immutable once written, so public URLs are served with `Cache-Control: public, max-age=31536000, immutable`.
- Every service database (`prod.db`, `media.db`, `auth.db`, `speech.db`) is backed up consistently by `backup.sh` using `sqlite3 .backup`.

## Configuration

The authoritative variable names, defaults, and comments are [`templates/.env.media.example`](../templates/.env.media.example) for service-only values and [`templates/.env.example`](../templates/.env.example) for shared values (the service token, port, and edge upload cap). Container-internal paths are fixed in [`templates/docker-compose.yml`](../templates/docker-compose.yml). This document describes behavior, not a second copy of that list.

The service reads only `.env.media` plus the shared values Compose forwards explicitly. Runtime limits are stored in SQLite and can be changed by an admin at any time (Admin → Media in the web app, or `PATCH /media/api/v1/settings`). Environment values seed the defaults on first boot; after that the database is authoritative, except deployment-enforced caps such as `MEDIA_MAX_UPLOAD_MB`, which continue to bound stored values.

`MEDIA_MAX_UPLOAD_MB` appears in two files with two scopes:

- `.env` holds the **Caddy edge cap** for `/media/uploads*`. Compose forwards it to Caddy only.
- `.env.media` holds the **media service cap** and seeds the `max_upload_mb` setting. The media service enforces it for tus and the internal API.

The two settings are independent; the effective limit is the more restrictive of the two. Changing the `.env.media` value does not rewrite a value already stored in the database; the settings API reports the effective maximum. Change an initialized deployment through the settings API or the admin Media page, not the env file.

Two body limits apply inside the media service: JSON and form bodies are capped at 1 MiB, while file bytes stream through the upload routes and are bounded by the upload cap (`MEDIA_MAX_UPLOAD_MB` / `max_upload_mb`) and the Caddy edge cap. File bytes must go through the streamed/tus routes, never a JSON body.

Capability verification configuration:

- `AUTH_SERVICE_URL` is Compose-owned (default `http://auth:8082`). Media uses it to discover the issuer from `GET /config`; there is deliberately no `AUTH_ISSUER` override.
- `AUTH_JWKS_URL` optionally overrides the internal JWKS URL. The default is `${AUTH_SERVICE_URL}/auth/api/v1/jwks.json`, not the issuer-derived `jwksUrl`.
- `MEDIA_AUTH_CLOCK_SKEW_SECONDS` defaults to `60` (range 0–300).
- `AUTH_VERIFIER_CLIENT_SECRET` is optional and needed only if a purpose sets `requireIntrospection`. Set the same value in `.env.seed`; the deployment seed fails before registration when a purpose requires introspection and the verifier secret is absent. The current media contract verifies locally.
- The read lifetime cap is the live `private_url_ttl` setting. The upload lifetime cap is `upload_grant_max_ttl`. `upload_grant_grace_hours` controls binding-row cleanup. Environment values seed these settings on first boot; the database wins afterwards. Lowering either TTL cap immediately invalidates already-issued tokens whose original lifetime exceeds the new cap, even before their `exp`.

Media starts and serves public reads even when auth is down. Capability-protected operations fail closed with `503 auth_unavailable` until issuer/JWKS discovery succeeds; a warm JWKS cache continues to verify until it expires.

### Blobs, assets, and references

The database separates immutable content from mutable usage:

- **`blobs`** — one row per unique byte sequence, keyed by the SHA-256 of the stored bytes. Immutable content facts only (MIME, extension, size, dimensions, kind).
- **`assets`** — one row per upload instance, with a random 64-hex `id`, a `blob_id`, the cleaned original name, `visibility` (`public`/`private`), and lifecycle timestamps `referenced_at` / `unreferenced_at`.
- **`asset_refs`** — app-owned keys that keep assets live: `(namespace, key) -> asset_id` plus an opaque JSON `payload`.
- **`variants`** — content-derived derivatives, keyed by `blob_id`.
- **`file_deletions`** — the durable unlink outbox used by maintenance.

The lifecycle invariant is **an asset is live only while at least one reference points at it**. An upload starts unreferenced; the app creates a reference to publish or use it. Removing the last reference makes the asset unreadable immediately while keeping its bytes for a configurable retention window. There is no app-facing soft-delete flag: references are the logical lifecycle.

References are generic, not background-specific. The service validates the namespace/key shape, that the target asset exists, and that the payload is valid JSON under 4 KiB. It never parses `file`, `kind`, `mime`, or any other application field. Multiple references may point at one asset (the asset stays live until the last one is removed), and moving a reference from asset A to asset B is one transaction: readers never see the key missing, and A becomes unreferenced only if nothing else uses it.

Reads and mutations address the **asset id**. A public read requires a live reference and that asset's `visibility=public`; a private read requires a live reference and a valid media capability whose scope covers the requested asset. Deleting an unreferenced asset never deletes a blob another asset still uses. GC reclaims a blob (and its variants and bytes) only when no asset rows remain.

## API

### Public reads

```
GET /media/public/:mediaId/:file
```

`:file` is `original.<ext>`, `<variant>.<format>` (`thumb`, `sm`, `md`, `lg`; `avif`, `webp`, `jpg`), or `poster.webp` for a video asset. Supports `Range`, `If-Range` (strong ETag), `If-None-Match`, and `HEAD`. An asset that has no references, or has `visibility=private`, returns 404 here, even with the correct id. `poster.webp` is never generated on read: videos ingested before posters existed return 404 until the same bytes are uploaded again.

### Private reads

```
GET /media/private/:mediaId/:file?cap=<capability JWT>
```

A private read requires a `cap+jwt` capability issued by auth for the `media` audience. The media service verifies the signature with the auth JWKS (or introspection, when the purpose requires it), checks the lifetime against the live `private_url_ttl` setting, and enforces the grant's scope:

| Purpose | Claims | Scope check |
|---|---|---|
| `media_read_asset` | `asset_id`, optional `file` | The path asset equals `asset_id`. |
| `media_read_reference` | `namespace`, `key`, optional `file` | `(namespace, key)` resolves to the path asset; a moved reference fails. |
| `media_read_namespace` | `namespace`, optional `prefix`, optional `file` | The path asset has a live reference in `namespace` whose key starts with `prefix` (exact prefix, not a SQL pattern). |

- An absent, empty, or duplicated `cap` is rejected; malformed or expired tokens return `401 invalid_capability`; a valid token that does not cover the resource returns `403 capability_scope`.
- Visibility is not re-checked on the private route. A capability for a public asset can read it through `/media/private/*`; visibility controls anonymous access, while the capability controls named access.
- Reads use the same `Range`/`If-Range`/`If-None-Match` handling as public reads. Responses are `Cache-Control: private, no-store`.
- The app mints a capability only after its own authorization check. Media never uses app roles; it enforces the purpose contract and the live resource policy.

> **Design decision:** private media uses short-lived bearer capabilities rather than Caddy `forward_auth` or media-signed URLs. The app stays out of the data path, auth remains the only signer, and exposure is bounded by TTL plus scope. Local JWKS verification is the default; a purpose can opt into introspection when immediate session/revocation checks matter.

> **Expected log noise:** video clients routinely open a request and cancel it once they have enough data (preload, seeking, or navigation to another page). Reverse proxies then log `aborting with incomplete response` and `connection reset by peer`, and a tunnel logs `stream … canceled by remote with error code 0` (`error code 0` is a normal cancellation). These are client-side cancellations, not media failures. A genuine range problem looks different: the request completes with `200` and the full file is transferred again — which is why responses carry a strong ETag that `If-Range` can match.

### Uploads (tus 1.0)

```
POST   /media/uploads        create      (Authorization: Upload <capability>)
PATCH  /media/uploads/:id    append      (Authorization: Upload <capability>)
HEAD   /media/uploads/:id    offset
DELETE /media/uploads/:id    abort
```

The `Upload` scheme is unchanged for tus clients; its value is now a `media_upload` capability from auth. The capability carries `max_bytes`, a required `visibility` (`public`/`private`), and an optional `kind` (`image`, `video`, `audio`, `document`).

Upload metadata (`Upload-Metadata`): `filename`, required `visibility`, and optional `kind`.

- Media rejects a length above the lower of the claim's `max_bytes` and the live `max_upload_mb` setting (`413 upload_too_large`).
- `visibility` must be present and must equal the claim; `kind`, when claimed, must be present and match. A mismatch returns `403 upload_claim_mismatch` before ingest. The claimed kind is also enforced against the sniffed type during ingest.
- The capability is verified on every create/PATCH/HEAD/DELETE request. Its `jti` is claimed by the first upload it creates and bound to that upload; reuse returns `403 upload_grant_reused`, and a different `jti` on an existing upload returns `403 upload_grant_mismatch`.
- A capability must cover the whole upload session. Resuming after expiry requires a fresh upload, not a silently extended token.
- Chunked uploads stay under Cloudflare's 100 MB per-request limit. On completion the file is validated, sanitized, hashed, and stored.
- Successful completion returns the created asset metadata as `X-Media-Asset-Id`, `X-Media-Kind`, `X-Media-Mime`, and `X-Media-Ext`. The asset is still unreferenced; the app publishes it by creating a reference through the management API.
- A failed ingest removes both the source bytes and its `.info` metadata; there is no inspect/retry path, so the client must upload again. Abandoned uploads expire after `tus_expiration_hours` (default 24), measured from upload creation (the tus `.info` file's mtime), not from the last chunk; an upload paused or resumed across that window can be reaped. The maintenance sweep also removes orphan tus binaries without `.info`.

Video uploads are also validated by frame extraction: ingest decodes one frame with ffmpeg and stores it as `poster.webp` in the same transaction as the asset. Extraction runs during ingest before the upload response returns, so the same step validates that a video frame is decodable and avoids moving decode work to the first read. `internal/poster` defines a narrow `Extractor` interface with an ffmpeg/ffprobe adapter, mirroring the variants processor and allowing tests to inject a fake extractor; the `poster` variant name is reserved from `MEDIA_VARIANTS`. A video whose frame cannot be decoded is rejected (`422 video_decode_failed`) and is not stored. If ffmpeg/ffprobe are missing, every video upload is rejected (`503 video_pipeline_unavailable`); audio, images, and documents are unaffected. Poster width, quality, and the preferred frame offset are configured by `MEDIA_POSTER_WIDTH`, `MEDIA_POSTER_QUALITY`, and `MEDIA_POSTER_SEEK_MS`. An offset at or past the video duration is clamped to the midpoint.

### References

```
GET    /media/api/v1/refs?namespace=...&prefix=...&limit=&offset=  -> { items, total, limit, offset }
GET    /media/api/v1/refs/:namespace/:key   -> { ref, asset }
PUT    /media/api/v1/refs/:namespace/:key   -> { ref, asset }   { "assetId": "...", "payload": {...} }
DELETE /media/api/v1/refs/:namespace/:key   -> { "success": true }
```

- `namespace` matches `^[a-z0-9][a-z0-9_-]{0,63}$`; `key` matches `^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`. The colon supports app-owned library keys such as `library:<assetId>`.
- `prefix` is optional and matches `^[A-Za-z0-9._:-]{0,127}$`; it is an exact string prefix, never a `LIKE` pattern. The list is ordered by key and returns live references only.
- `assetId` is required and must be an existing asset id.
- `payload` is optional opaque JSON up to 4 KiB; it defaults to `{}`.
- `PUT` is an atomic create-or-move. It never leaves the key absent mid-replacement, and the previous asset becomes unreferenced only when no other reference uses it.
- `GET` returns `404 reference_not_found` when the key is absent or its asset is no longer live.
- `DELETE` is idempotent.

A reference response looks like:

```json
{
  "ref": {
    "namespace": "web-starter-app",
    "key": "home_background",
    "assetId": "<64-hex>",
    "payload": { "file": "lg.webp", "kind": "image", "mime": "image/png" },
    "createdAt": "2026-12-08T00:00:00.000Z",
    "updatedAt": "2026-12-08T00:00:00.000Z"
  },
  "asset": { "id": "<64-hex>", "referenced": true, "...": "asset metadata" }
}
```

### Management API (Bearer token, backend network only)

```
GET    /media/api/v1/media                 list live (referenced) assets (?limit=&offset=&kind=&visibility=)
GET    /media/api/v1/media/:mediaId        metadata for any non-purged asset, including referenced/unreferencedAt
DELETE /media/api/v1/media/:mediaId        hard-delete an unreferenced asset (409 asset_referenced otherwise)
GET    /media/api/v1/capability-contract   versioned media capability contract (no-store)
GET    /media/api/v1/refs                  list references by namespace/prefix
GET    /media/api/v1/refs/:namespace/:key  read a reference and its live asset
PUT    /media/api/v1/refs/:namespace/:key  atomically create or move a reference
DELETE /media/api/v1/refs/:namespace/:key  remove a reference (idempotent)
GET    /media/api/v1/settings              effective settings + definitions + configured variants
PATCH  /media/api/v1/settings              update limits (validated per definition)
GET    /media/api/v1/stats                 counters, storage usage, maintenance status, pending deletions, references
POST   /media/api/v1/maintenance/gc        run all maintenance tasks; partial failures are reported
```

The old `POST /media/api/v1/media/:mediaId/sign` and `POST /media/api/v1/upload-grants` endpoints are removed; there is no alias or compatibility mode. Capabilities come from auth.

### Capability contract

`GET /media/api/v1/capability-contract` returns the media-owned, versioned
contract the deployment seed copies into auth:

```json
{
  "version": 1,
  "audience": "media",
  "purposes": [
    {
      "name": "media_read_asset",
      "description": "Read one referenced asset and its derivatives.",
      "audience": "media",
      "defaultTtlSeconds": 600,
      "maxTtlSeconds": 3600,
      "claimSchema": { "required": ["asset_id"], "properties": { "...": {} } },
      "revocable": false,
      "requireIntrospection": false,
      "maxMintsPerMinute": 6000
    }
  ]
}
```

The contract defines `media_read_asset`, `media_read_reference`,
`media_read_namespace`, and `media_upload`. Read purposes default to 600 s and
cap at 3600 s; upload defaults to 900 s and caps at 3600 s. All purposes verify
locally today; `requireIntrospection` is present so an operator can move a
purpose to auth introspection with the verifier client secret.

The seed registers the purposes through auth's management API, validates
media-owned fields exactly, adds app minter IDs by union, and fails closed on
drift. Media never reads the auth purpose registry at runtime and never knows
minter identities.

### Health

```
GET /healthz -> { "status": "ok" }
```

Every fixed-shape response envelope is a named Go type in
`media-server/internal/httpapi/responses.go`, pinned by contract tests. See
[`api-response-contracts.md`](api-response-contracts.md) for the inventory,
the `settings` map exception, and how to change a response safely.

### Scheduled maintenance

GC runs every `gc_interval_hours` (default 24, `0` disables the periodic loop) after a short boot delay, with jitter. The durable file-deletion worker always runs, even when periodic GC is disabled, because normal reference operations enqueue unlink intents.

The maintenance tasks are independent; one failure does not stop the others:

| Task | Behavior | Policy |
|---|---|---|
| Purge unreferenced assets | Never-referenced uploads after their grace; previously referenced assets after retention; blob metadata and outbox rows commit in one transaction | `orphan_grace_hours`, `unreferenced_retention_days` |
| Reclaim orphan blobs | Crash leftovers with no asset rows | `orphan_grace_hours` |
| Drain file deletions | Retry durable unlinks with bounded backoff; cancel the unlink if the hash was re-ingested | outbox backoff |
| Reconcile files | Walk originals and derivatives; remove files with no blob row older than the grace | `orphan_grace_hours` |
| Sweep uploads | Expired tus uploads (measured from creation) and orphan tus binaries without `.info` | `tus_expiration_hours` |
| Sweep grants | Stale single-upload capability bindings | `upload_grant_grace_hours` |
| Sweep temp files | Abandoned non-tus temporary files | `temp_file_grace_hours` |
| Diagnose missing files | Report live assets whose original is absent; never deletes metadata | — |

The result reports `failedFiles`, `removedOrphanFiles`, and `missingFiles`. `GET /media/api/v1/stats` exposes the last run, last success, failure count, pending file deletions, and reference count. `POST /media/api/v1/maintenance/gc` remains available on the internal API for manual runs and returns partial results with errors.

### Durability

Files are written and fsynced before metadata commits; metadata deletes commit before unlinks, which are recorded in the durable outbox. SQLite keeps `synchronous=NORMAL`. A host power loss can still lose the most recent commits that the OS had not flushed; the missing-file diagnostic reports such live assets without deleting their rows, so an operator can restore from backup instead of losing data silently.

## Authentication Model

Three credential classes, each with a different holder and lifetime:

| Credential | Header / parameter | Holder | Lifetime | Reusable? |
|---|---|---|---|---|
| Service token | `Authorization: Bearer <MEDIA_API_TOKEN>` | A trusted app/server process | Deployment | Yes |
| Read capability | `?cap=<cap+jwt>` | The viewing client | Minutes | Yes, until expiry |
| Upload capability | `Authorization: Upload <cap+jwt>` | The uploading client | Minutes | No — bound to one upload |

- The **service token** authenticates a trusted backend to the management API, including contract registration and reference writes. It is a deployment secret, not a user credential, and must never reach a browser.
- A **read capability** is issued by auth after the app authorizes the user. It is scoped to an asset, a reference, or a namespace/prefix, and media enforces that scope on every read.
- An **upload capability** is issued by auth after the app authorizes an upload. It carries a byte cap, required visibility, and optional kind; media compares those claims with the tus metadata and binds its `jti` to one upload.

Only auth holds signing keys. Media verifies JWTs through the auth JWKS (local
mode) or auth capability introspection (per-purpose mode). The shared Go
library [`web-deploy-env/go-authkit`](go-authkit.md) owns the
JWT/JWKS/capability/contract primitives used by the Go services.

## Recommended Web App Integration

1. **Keep the service token server-side.** Never ship `MEDIA_API_TOKEN` to the browser (no `NEXT_PUBLIC_`-style exposure, no client bundles, no logs). Treat it like a database password.
2. **Authorize in your app first.** Every capability request and every media mutation must pass your own session/role check. The media server enforces the capability, not your user model.
3. **Never expose the management API publicly.** Route only `/media/public/*`, `/media/private/*`, and (if needed) `/media/uploads*` through your reverse proxy; keep `/media/api/*` internal.
4. **Choose visibility at ingest.** Upload public media for anything every visitor may see and private media for user-owned or restricted content. Visibility belongs to the asset and is enforced on the public read; the private route is capability-gated.
5. **Serve public media by URL, private media by capability.** Public URLs are immutable and cacheable; private responses are `no-store`, so mint a short-lived capability just in time.
6. **Do not proxy media bytes through your app** unless you need per-request authorization. Capabilities keep large transfers out of your application server.
7. **Use tus for uploads that may exceed the edge limit.** Ask auth for a `media_upload` capability with the byte cap, visibility, and optional kind, then let the client send chunks.
8. **Reference assets explicitly.** Persist an `asset_refs` key for every place the asset is used, with your own ownership/ACL fields in the opaque payload if useful. An upload without a reference is unpublished and expires. Replacing a reference is atomic; removing the last reference starts retention instead of deleting bytes immediately.
9. **Handle backpressure explicitly.** `429` (rate limit), `503` (transform queue full or auth unavailable), `507` (storage quota), and `413` (too large) are expected states; show a clear error and retry later rather than crashing the request.
10. **Rate-limit per user, not only per IP.** The media server sees every request from your app as one IP, so per-IP limits there are a backstop. Apply per-user/per-account limits in your app before requesting capabilities.

A minimal server-side flow:

```ts
// 1. Your app has already checked the session/role.
const media = await uploadMedia(stream, { filename, contentType, visibility: "private" });

// 2. Make it live by creating a reference. Display metadata is opaque to the
//    media service; your app owns its shape.
await putMediaReference("my-app", `avatar/${user.id}`, media.id, { alt: user.name });

// 3. When that user asks to view it, re-check ownership and request a
//    reference-scoped capability from auth.
const cap = await mintMediaReadCapability(sessionToken, {
  kind: "reference",
  namespace: "my-app",
  key: `avatar/${user.id}`,
});
return `/media/private/${media.id}/original.${media.ext}?cap=${encodeURIComponent(cap.token)}`;

// 4. Removing the usage is a reference delete, not an asset delete.
await deleteMediaReference("my-app", `avatar/${user.id}`);
```

## Abuse Resistance and Limits

| Layer | Control |
|---|---|
| Edge | Cloudflare cache for `/media/public/*`, one rate-limit rule for `/media/private/*`, free WAF (configure in the dashboard; see `cloudflare-setup.md`) |
| Proxy | Tunnel-only ingress (no published ports); Caddy body-size cap; no public route to the management API |
| App | Per-IP fixed-window limits per route class (public/private/upload/api), keyed on the real client IP; tighter cost-based limits for settings writes and maintenance GC |
| CPU/memory | Transform semaphore with a bounded queue; excess returns 503; decode pixel cap and timeout |
| Disk | Configurable storage quota checked at upload creation and ingest; unreferenced-asset retention GC (single-flight: a concurrent run returns 409) |
| Uploads | Short-lived single-upload capabilities bound to one tus upload; declared length required |

Rate limiting keys on the client IP resolved as documented in [client-ip.md](client-ip.md); this service is edge-facing and never trusts `X-Client-IP`. Internal management calls from the app therefore share the app container's bucket, which is why the per-user capability-request limit in the app remains the meaningful per-user control (see Recommended integration).

Tune against a load test representative of your deployment (recommended for
parent projects) and watch `GET /media/api/v1/stats`. The toolkit does not ship
a load-test script.

## Security model

- **Uploads and private reads are capability-authenticated.** The app authorizes its user, then asks auth for a scoped capability. The media service never accepts anonymous writes and never signs or mints a credential.
- **Private media is enforced at the storage boundary**, not only by app routing: the private namespace requires a valid capability whose scope covers the asset/reference/namespace, and the public namespace checks the resolved asset's visibility.
- **Untrusted content**: magic-byte sniffing, MIME allowlist, decode pixel cap and timeout, EXIF stripping, `X-Content-Type-Options: nosniff`, `Content-Disposition: attachment` for documents, CSP sandbox for documents. SVG uploads are rejected (`415 unsupported_media_type`) because SVG can carry script; no SVG is ever stored or served. GIF uploads are likewise rejected as a legacy format with no advantage over modern image/video formats.
- **Video decoding** runs ffmpeg under the same concurrency/queue semaphore as image transforms, with a hard timeout, a single thread, a minimal subprocess environment (no service tokens or capability secrets), and a bounded stderr tail. The container already runs non-root with `cap_drop: ALL`, `no-new-privileges`, and a read-only root filesystem; extraction writes only to the media data directory.
- **No media signing secret exists.** Media holds only public JWKS material (and an optional introspection client secret). Private keys stay in auth.
- Paths are derived from validated ids only; there are no user-controlled path segments.

## Cloudflare limits

- Request bodies: 100 MB (Free/Pro), 200 MB (Business), up to 5 GB (Enterprise). Use tus chunks below the limit.
- Cacheable responses: 512 MB on Free/Pro/Business.
- Video and disproportionate large-file delivery are restricted by Cloudflare's terms for tunnel public hostnames; use a DNS-only hostname or private network route for large media.

## Breaking changes

This revision replaces HMAC credentials with auth-issued capabilities, and the
media capability contract is deployed with fresh data. There is no HMAC
fallback, alias, dual-read mode, or migration: media, auth, and app databases
may be recreated and every client must deploy the new contract.

- `MEDIA_SIGNING_SECRET` is gone. Media no longer signs private URLs or upload
  grants; remove the key from existing `.env.media` files.
- `POST /media/api/v1/media/:mediaId/sign` and
  `POST /media/api/v1/upload-grants` are removed.
- Private reads use `?cap=<capability JWT>`; tus uses
  `Authorization: Upload <capability JWT>`.
- Upload metadata must include `visibility`, and a claimed `kind` must match.
- The capability `jti` binding replaces the HMAC grant identity; the table
  shape is unchanged internally but starts empty.
- `private_url_ttl` is now **Max private capability lifetime**;
  `upload_grant_max_ttl` is new; `upload_grant_grace_hours` is now **Upload
  capability binding grace**.
- References may include `:` in keys so library keys such as `library:<id>`
  work; the reference list endpoint supports exact-prefix enumeration.

The previous references cutover still applies: this service does not migrate
older media schemas or data. Deploy the new media/auth/app release against
fresh data, and treat rollback as restoring a pre-cutover backup plus the
previous images.

## Development

```bash
cd media-server
go run ./cmd/server   # or: go build -o server ./cmd/server && ./server
go vet ./...
go test -race ./...
```

The image pipeline needs libvips headers at build time (`pkg-config --modversion vips`) and the libvips shared library at runtime. Video posters need `ffmpeg` and `ffprobe` on `PATH`; the media runtime image installs them, and the shared development base includes them so local `go test -race ./...` runs the real extraction test. When the tools are absent, poster tests skip and video uploads return `503`.

Before tuning limits, parent projects should run a load test that matches their
expected concurrency and file sizes. This repository does not ship a load-test
script; the service's counters and `GET /media/api/v1/stats` are the
observability inputs.
