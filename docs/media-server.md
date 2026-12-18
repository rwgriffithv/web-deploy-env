# Media Server

The shared media service for every site deployed with `web-deploy-env`. One container (`media`), built from `media-server/`, serving public and private media, generating image derivatives, producing durable video/audio derivatives, exposing plan-derived manifests, and accepting resumable uploads.

## Fresh data requirement

The media service owns a fresh current schema with no schema version tracking.
At startup it queries the user-table set
(`sqlite_master` excluding `sqlite_%`): an empty database is initialized, and a
database with exactly the current tables (`blobs`, `assets`, `asset_refs`,
`derivatives`, `settings`, `upload_sessions`, `file_deletions`) is accepted. Any
other shape — an old table such as `upload_grants`, a missing table, or an
unexpected extra user table — is rejected with an explicit "fresh media data
required" error. There is no migration, compatibility read, alias, or backfill.
Deploy against a fresh `HOST_MEDIA_DATA_DIR` (or restore a backup created in the
current shape) before starting a revision that changes the media schema.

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

The internal upload endpoint (`POST /media/api/v1/media`) takes the original filename in `X-Filename-B64`: the UTF-8 bytes encoded with base64url (RFC 4648 §5, no padding). This keeps non-Latin names intact because HTTP header values are byte-oriented and Fetch/undici rejects raw values above U+00FF. An absent or empty header stores `upload`. Invalid base64 returns `400 invalid_filename_encoding`. The request body is streamed as file bytes regardless of `Content-Type` (which is advisory); the service sniffs and probes the real type, so JSON and text files are ordinary documents.

It also accepts an optional `X-Allowed-Kinds` header (comma-separated `image,video,audio,document`). When present, the resolved media kind is checked before anything is written to storage, so callers can reject e.g. a mislabeled document without leaving an orphan behind.

`X-Visibility` sets the stored asset visibility: `public` (the default when absent) or `private`. Any other value returns `400 invalid_visibility`; the endpoint does not fall back to public.

## Exposure

**Classes:** `edge-anonymous` for public reads, `edge-capability` for private
reads and uploads, and `backend-only` for the management API (including
manifests) and health. See the [Service Exposure Model](service-exposure.md).

The split follows the data. Public media needs an immutable, cacheable URL and
browser-native `Range`/`HEAD` behavior, so the app must not proxy it. Private
media needs named access without a public URL, so auth issues a short-lived
capability and the service enforces its scope at the storage boundary.
Management, references, manifests, settings, and health stay on the backend
network. The trade-off is a deliberately public namespace and a larger edge
surface; visibility checks, capability TTL/scope, `no-store` on private
responses, and rate/upload limits bound it. Auth remains the only signer, and
the app stays out of the media byte path.

**Browser client:** none. Playback uses native media elements and uploads use
the official tus client; see [Browser Client Assets](client-assets.md).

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
- One process: Go (`net/http`) + libvips via govips (cgo) + one ffmpeg/ffprobe adapter (`internal/transcode`) + SQLite. No Redis; file deletion runs in an in-process background worker.
- `internal/derivatives` is the single owner of format/MIME/codec/filename tables, deterministic derivative plans, quality presets, and manifest projection. `ingest`, `variants`, `transcode`, `jobs`, `serve`, and `httpapi` consume that package rather than keeping duplicate format tables.
- Synchronous image sanitize, lazy image variants, poster encoding, and ingest validation share one bounded transform semaphore/queue (`transform_concurrency`/`transform_queue`). Slow video and audio transcodes run in separate durable worker classes with independent concurrency and queue caps.
- Capability handlers verify through a narrow verifier port (`internal/authcap`) backed by `go-authkit`: local JWKS verification is the default, and a purpose can opt into introspection for immediate session/revocation checks. Local verification does not check session liveness; TTL and the live capability lifetime caps are the revocation control.
- Runs as the `developer` user (UID 1000), like the other containers.

## Storage layout

Content-addressed by SHA-256 of the stored bytes, all under the media storage root (`HOST_MEDIA_DATA_DIR`, default `./data/media`, mounted at `/app/data/media`):

```
media/
  originals/ab/cd/<sha256>.<ext>
  derivatives/ab/cd/<sha256>/<file_name>
  tmp/                      # uploads in progress + transcode/encode temp files
  db/media.db               # metadata (WAL)
```

Derivative file names are fixed by `internal/derivatives`:

- Images: `<variant>.<format>` for configured variants (`thumb`, `sm`, `md`, `lg` by default) and formats `avif`, `webp`, `jpg`.
- Video posters: `poster.avif`, `poster.webp`, `poster.jpg` (one still width, generated synchronously at ingest).
- Video outputs: `av1.webm` (AV1 + Opus, primary) and `h264.mp4` (H.264 + AAC-LC, fallback, `+faststart`).
- Audio outputs: `opus.opus` (Ogg Opus, `audio/ogg`, primary) and `aac.m4a` (AAC-LC M4A, `audio/mp4`, fallback).

Only `ready` derivative rows own files; `pending`, `running`, and `failed` rows own none. Published outputs are validated with `ffprobe` before the ready row commits. Output names match the strict derivatives allowlist (no user-controlled paths). Maintenance reconciles derivative storage: invalid-path derivative files and unowned derivative files are removed regardless of mtime, missing ready files are marked `failed` with diagnostics, and temp leftovers past the temp grace are removed.

- Local-disk storage is the design. An S3-compatible backend behind the storage interface (Garage, SeaweedFS, R2, …) is a possible future option, deliberately not chosen today — neither promised nor planned; revisit only if a deployment needs off-host media storage (see `TODO.md`).
- Identical bytes deduplicate to one **blob** (`originals/<sha256>.<ext>`), and share one derivative set/rows, while every upload records its own **asset** row. Visibility and lifecycle belong to the asset, so the same bytes can be referenced both publicly and privately.
- Files are immutable once written, so public derivative reads are served with `Cache-Control: public, max-age=31536000, immutable`.
- Every service database (`prod.db`, `media.db`, `auth.db`, `speech.db`) is backed up consistently by `backup.sh` using `sqlite3 .backup`.

## Configuration

The authoritative variable names, defaults, and comments are [`templates/.env.media.example`](../templates/.env.media.example) for service-only values and [`templates/.env.example`](../templates/.env.example) for shared values (the service token, port, and edge upload cap). Container-internal paths are fixed in [`templates/docker-compose.yml`](../templates/docker-compose.yml). This document describes behavior, not a second copy of that list.

The service reads only `.env.media` plus the shared values Compose forwards explicitly. Runtime limits are stored in SQLite and can be changed by an admin at any time (Admin → Media in the web app, or `PATCH /media/api/v1/settings`). Environment values seed the defaults on first boot; after that the database is authoritative, except deployment-enforced caps such as `MEDIA_MAX_UPLOAD_MB`, which continue to bound stored values. Changing concurrency settings applies to subsequent claims; lowering a value does not interrupt in-flight jobs. Queue caps apply to subsequent admissions.

Runtime image/video/audio configuration:

- `MEDIA_VARIANTS` defines responsive image width targets. Duplicate names, duplicate widths, malformed entries, and the reserved name `poster` are rejected. Manifests cap each target at the source width, drop collapsed duplicates (first configured target wins), and order files by ascending effective width.
- `MEDIA_MAX_PIXELS` bounds image decode size; `MEDIA_STRIP_METADATA` controls sanitize re-encoding; `MEDIA_ALLOWED_MIME` overrides the built-in MIME allowlist but can never allow `image/svg+xml` or `image/gif`.
- `MEDIA_POSTER_WIDTH` and `MEDIA_POSTER_SEEK_MS` configure video poster extraction. Poster quality is not configurable: image sanitize, lazy variants, and posters share one fixed code-owned quality preset table (AVIF 55, poster AVIF 60, WebP 80, JPEG 82). `MEDIA_POSTER_QUALITY` was removed; keep it out of `.env.media` and docs. The `poster` variant name stays reserved from `MEDIA_VARIANTS`.

New or changed first-boot settings seeds:

| Env seed | Setting | Default | Range | Unit | Meaning |
|---|---|---|---|---|---|
| `MEDIA_TRANSFORM_CONCURRENCY` | `transform_concurrency` | 2 | 1–32 | slots | Shared image/poster/ingest validation transforms |
| `MEDIA_TRANSFORM_QUEUE` | `transform_queue` | 32 | 0–1024 | waiters | Queue for the shared transform gate |
| `MEDIA_VIDEO_TRANSCODE_CONCURRENCY` | `video_transcode_concurrency` | 1 | 1–8 | workers | Async video output workers |
| `MEDIA_VIDEO_TRANSCODE_QUEUE` | `video_transcode_queue` | 8 | 2–256 | output rows | Max pending+running video outputs (each video plans 2) |
| `MEDIA_AUDIO_TRANSCODE_CONCURRENCY` | `audio_transcode_concurrency` | 1 | 1–8 | workers | Async audio output workers |
| `MEDIA_AUDIO_TRANSCODE_QUEUE` | `audio_transcode_queue` | 16 | 2–512 | output rows | Max pending+running audio outputs (each audio plans 2) |
| `MEDIA_VIDEO_MAX_DURATION_SECONDS` | `video_max_duration_seconds` | 120 | 1–3600 | seconds | Input video duration cap |
| `MEDIA_VIDEO_MAX_LONG_EDGE` | `video_max_long_edge` | 3840 | 320–7680 | pixels | Max input video display long edge (post-rotation) |
| `MEDIA_VIDEO_MAX_SHORT_EDGE` | `video_max_short_edge` | 2160 | 240–4320 | pixels | Max input video display short edge (post-rotation) |
| `MEDIA_AUDIO_MAX_DURATION_SECONDS` | `audio_max_duration_seconds` | 600 | 1–3600 | seconds | Input audio duration cap |
| `MEDIA_TUS_EXPIRATION_HOURS` | `tus_expiration_hours` | 1 | 1–720 | hours | Upload-session lifetime from creation |
| `MEDIA_UPLOAD_SESSIONS_PER_SUBJECT` | `upload_sessions_per_subject` | 3 | 1–64 | sessions | Active capability uploads per `grant.Subject` |
| `MEDIA_UPLOAD_SESSIONS_TOTAL` | `upload_sessions_total` | 128 | 1–100000 | sessions | Active upload sessions across all principals |
| `MEDIA_UPLOAD_STREAM_CONCURRENCY` | `upload_stream_concurrency` | 8 | 1–256 | streams | Concurrent byte-transfer bodies |
| `MEDIA_UPLOAD_RATE_MB_PER_MIN` | `upload_rate_mb_per_min` | 120 | 1–10240 | MB/min | Sustained capability byte rate per subject |
| `MEDIA_UPLOAD_RATE_BURST_MB` | `upload_rate_burst_mb` | 32 | 1–10240 | MB | Capability burst allowance |
| `MEDIA_UPLOAD_SERVICE_SESSIONS` | `upload_service_sessions` | 4 | 1–64 | sessions | Active internal service uploads |
| `MEDIA_UPLOAD_SERVICE_RATE_MB_PER_MIN` | `upload_service_rate_mb_per_min` | 240 | 1–10240 | MB/min | Sustained internal service byte rate |
| `MEDIA_UPLOAD_SERVICE_RATE_BURST_MB` | `upload_service_rate_burst_mb` | 64 | 1–10240 | MB | Internal service burst allowance |
| `MEDIA_UPLOAD_SESSION_RETENTION_HOURS` | `upload_session_retention_hours` | 168 | 1–8760 | hours | Terminal session/binding retention |

The settings API reports each setting's effective default/range and unit, and seeds remain documented in `.env.media.example`. Upload limits use two fixed, code-owned profiles: capability subjects (keyed by the verified `grant.Subject`) and the fixed internal principal `service:management`. There is no configurable principal-pattern matching or per-principal override; service-profile values never alter capability limits, and buckets are independent.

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
- The read lifetime cap is the live `private_url_ttl` setting. The upload lifetime cap is `upload_grant_max_ttl`. Terminal upload-session rows (including consumed capability `jti` bindings) are retained for `max(upload_session_retention_hours, upload_grant_max_ttl + MEDIA_AUTH_CLOCK_SKEW_SECONDS) + 1 s`; active rows are never removed by retention. Environment values seed these settings on first boot; the database wins afterwards. Lowering either TTL cap immediately invalidates already-issued tokens whose original lifetime exceeds the new cap, even before their `exp`.

Media starts and serves public reads even when auth is down. Capability-protected operations fail closed with `503 auth_unavailable` until issuer/JWKS discovery succeeds; a warm JWKS cache continues to verify until it expires.

### Tool capability checks

Startup checks the available `ffmpeg`/`ffprobe`, encoders, muxers, and filters.
Video ingest and workers require `libsvtav1`, `libx264`, `aac`, `libopus`,
muxers `mp4`/`webm`, and filters `scale`/`fps`/`yadif`. Audio ingest and workers
require `aac`, `libopus`, and muxers `ipod`/`ogg`. Missing video requirements
disable video handling with `503 video_pipeline_unavailable`; missing audio
requirements disable audio with `503 audio_pipeline_unavailable`; images
remain available independently if libvips works (`503
image_pipeline_unavailable` otherwise). Optional HDR tone-map filters
`zscale`/`tonemap` are detected: when absent, HDR inputs are rejected with
`422 video_hdr_unsupported` instead of producing broken output.

### Schema

`blobs` hold immutable content facts (canonical MIME/extension, size, kind,
nullable width/height/duration_ms). `assets` hold upload instances and
visibility/lifecycle timestamps. `asset_refs` holds app-owned references and an
opaque JSON payload. `derivatives` replaces the old table and is the only owner
of derivative plans/rows/file names/statuses; each row carries blob id,
variant, format, role (`image`, `poster`, `video`, `audio`), status
(`pending`, `running`, `ready`, `failed`), MIME, video/audio codecs, nullable
dimensions/duration/size, attempts, last error, claim token/timestamp, and
timestamps. `upload_sessions` is the durable upload ledger: `upload_id`, nullable unique
`grant_jti` (internal service uploads store `NULL`), principal, declared and
received bytes, state (`active`, `completed`, `failed`, `aborted`, `expired`),
and timestamps. `file_deletions` is the durable unlink outbox with kinds
`original` and `derivative`; only ready rows enqueue derivative deletions.
Startup validates the exact current user-table set before any schema access; no
schema version number is read or written.

### Blobs, assets, and references

The database separates immutable content from mutable usage:

- **`blobs`** — one row per unique byte sequence, keyed by the SHA-256 of the stored bytes. Immutable content facts only (canonical MIME, extension, size, dimensions, duration, kind).
- **`assets`** — one row per upload instance, with a random 64-hex `id`, a `blob_id`, the cleaned original name, `visibility` (`public`/`private`), and lifecycle timestamps `referenced_at` / `unreferenced_at`.
- **`asset_refs`** — app-owned keys that keep assets live: `(namespace, key) -> asset_id` plus an opaque JSON `payload`.
- **`derivatives`** — content-derived derivative plan/job/publication rows, keyed by `(blob_id, variant, format)`.
- **`file_deletions`** — the durable unlink outbox used by maintenance.

The lifecycle invariant is **an asset is live only while at least one reference points at it**. An upload starts unreferenced; the app creates a reference to publish or use it. Removing the last reference makes the asset unreadable immediately while keeping its bytes for a configurable retention window. There is no app-facing soft-delete flag: references are the logical lifecycle.

References are generic, not background-specific. The service validates the namespace/key shape, that the target asset exists, and that the payload is valid JSON under 4 KiB. It never parses `file`, `kind`, `mime`, or any other application field. Multiple references may point at one asset (the asset stays live until the last one is removed), and moving a reference from asset A to asset B is one transaction: readers never see the key missing, and A becomes unreferenced only if nothing else uses it.

Reads and mutations address the **asset id**. A public read requires a live reference and that asset's `visibility=public`; a private read requires a live reference and a valid media capability whose scope covers the requested asset. Deleting an unreferenced asset never deletes a blob another asset still uses. GC reclaims a blob (and its derivative rows and files) only when no asset rows remain.

## Processing model

### Ingest (synchronous, before storage commit)

1. Sniff magic bytes and check the allowlist; SVG and GIF are always rejected (`415`). **Images** (JPEG/PNG/WebP/AVIF) must decode within `max_pixels` and are sanitized (auto-rotate, metadata strip) into canonical bytes. Media/container inputs are probed through the ffmpeg/ffprobe adapter; kind is resolved by stream probe: audio-only MP4/M4A and WebM containers become `audio`, cover-art attached pictures are ignored, and audio-only QuickTime (`.mov`) is rejected.
2. **Video** validation enforces a finite positive duration, orientation-aware display dimensions within `video_max_long_edge`/`video_max_short_edge`, and HDR policy. It extracts one frame to a lossless temp image (seek `MEDIA_POSTER_SEEK_MS` clamped to duration, retry at 0 if no frame), then encodes AVIF, WebP, and JPEG posters through the libvips raw processor under the transform gate before taking the blob hash lock. Poster width is `MEDIA_POSTER_WIDTH` capped at the frame width. Missing tools return `503 video_pipeline_unavailable`; extraction/encode failure returns `422 video_decode_failed`.
3. **Audio** validation enforces a finite positive duration and runs full decode validation to null under the transform gate; corrupt audio returns `422 audio_decode_failed`, missing tools `503 audio_pipeline_unavailable`.
4. Under the blob hash lock and one `BEGIN IMMEDIATE` transaction, the service deduplicates identical bytes to one blob/derivative set, checks per-class queue caps against pending+running output rows, checks storage quota, publishes originals/posters atomically, creates the asset, and plans derivative rows. Video plans `av1.webm` + `h264.mp4`; audio plans `opus.opus` + `aac.m4a`, both initially `pending`. Identical-byte re-upload creates a new asset and resets `failed` derivative rows to `pending` (attempts reset) subject to admission; there is no retry API. Queue-full admission returns `503 video_transcode_queue_full` or `audio_transcode_queue_full` before blob/poster commit; quota returns `507 storage_quota_exceeded`.

### Async video/audio workers

- Separate ticker/wake worker classes run for `video` and `audio`; each class caps active jobs at its live concurrency setting (bounded by 8) and claims rows with short `BEGIN IMMEDIATE` transactions. Work runs outside database transactions.
- Generation priority claims fast fallback first (`h264` before `av1`; `aac` before `opus`) so a playable fallback appears first. Manifest delivery order is intentionally independent and modern-first (`av1` then `h264`; `opus` then `aac`).
- `attempts` increments on claim and stops at 3. Deterministic failures are terminal `failed`; interrupted `running` rows are reset to `pending` on graceful shutdown or startup crash recovery (or marked `failed` at the attempt cap). A panic is recovered and marks the row failed.
- **Video transcodes:** input autorotates (ffmpeg default), deinterlaces interlaced inputs with `yadif`, tone-maps HDR to SDR via `zscale`+`tonemap` when available (otherwise rejects `video_hdr_unsupported`), fits display aspect inside an orientation-aware 1920×1080 box (long edge ≤1920, short edge ≤1080, no upscale), rounds both axes down to even values, squares pixels with `setsar=1`, caps frame rate at 30 only when the source exceeds 30 fps, and outputs `yuv420p`. H.264 MP4 uses libx264 `veryfast` CRF 23 with optional AAC-LC 128k stereo 48 kHz and `+faststart`; AV1 WebM uses libsvtav1 preset 8 CRF 32 with optional Opus 96k stereo 48 kHz. Streams are mapped explicitly; attached pictures/subtitles/data, metadata, and chapters are stripped.
- **Audio transcodes:** map the selected audio stream, strip video/metadata/chapters, and encode Ogg Opus 96k stereo 48 kHz or AAC-LC M4A 128k stereo 48 kHz with `+faststart`.
- Every output is `ffprobe`-validated (codec, container, dimensions, audio channel/rate, finite duration, non-empty) before publishing. Outputs are written to a temp file, fsynced/renamed into content-addressed derivative storage under the blob hash lock, quota-checked, and committed as `ready` with a claim-token/row-identity ABA check. Over-quota output marks the row `failed` without publishing a file.
- All ffmpeg/ffprobe calls use argv arrays (no shell), minimal environment (`PATH`, `LC_ALL=C`, `HOME=/tmp`, `TMPDIR=/tmp`), local-file protocol whitelist, fixed thread caps, capped stderr, and context timeouts: probe ≤15 s, poster extraction ≤15 s, ingest/audio validation ≤30 s, audio job ≤5 min, video job ≤30 min. Duration caps are media-content limits enforced at ingest; wall-clock caps bound every subprocess.
- Ordered shutdown stops new HTTP acceptance, cancels workers/ffmpeg children, waits for workers, resets interrupted rows on a fresh short context, drains/force-closes HTTP and waits for handlers, and closes SQLite only when safe; if handlers cannot drain it skips DB close and exits non-zero.

## API

### Public reads

```
GET /media/public/:mediaId/:file
```

`:file` is one of the plan-allowlisted derivative names (`<variant>.<format>` for configured image variants, `poster.avif|webp|jpg`, `av1.webm`, `h264.mp4`, `opus.opus`, `aac.m4a`) or `original.<ext>` for download/document behavior. Only ready derivatives are served; pending, running, failed, or missing derivative files return `404 not_found` with `Cache-Control: no-store`. A wrong `original.<ext>` request with a mismatched extension also returns `404 not_found` with `Cache-Control: no-store`. Image variants are generated lazily on first read (single-flight + hash lock + transform gate) and published with quota awareness; video/audio derivatives are only produced by async workers, never generated on read. Reads support `Range`, `If-Range` (strong ETag), `If-None-Match`, and `HEAD`, and serve the stored MIME via `serve.Options.ContentType`. An asset that has no references, or has `visibility=private`, returns 404 here, even with the correct id. Documents use attachment/sandbox serving via their original.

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
- One capability covers all descendants/files of the scoped asset/reference/namespace. No new capability purposes were added for manifests or derivatives.
- Reads use the same file-name allowlist, ready-state checks, `Range`/`If-Range`/`If-None-Match` handling, and `no-store` semantics as public reads. Responses are `Cache-Control: private, no-store`.
- **Capability TTL limitation (accepted):** the app mints private URLs at page render and its requested lifetime is capped at 600 s (and by the live `private_url_ttl` setting). Default duration limits (120 s video, 600 s audio) fit within one playback window; a page left open beyond the TTL needs a reload to mint fresh URLs. Browser clients do not call the media management API or mint capabilities.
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
- `visibility` must be present and must equal the claim; `kind`, when claimed, must be present and match. A mismatch returns `403 upload_claim_mismatch` before ingest. The claimed kind is also enforced against the resolved sniffed/probed kind during ingest (`415 unsupported_media_kind`).
- The capability is verified on every create/PATCH/HEAD/DELETE request. Its `jti` is claimed by the first upload it creates and bound to that upload; reuse returns `403 upload_grant_reused`, and a different/absent binding on an existing upload returns `403 upload_grant_mismatch`.
- A capability must cover the whole upload session. Resuming after expiry requires a fresh upload, not a silently extended token. An active session at or past `tus_expiration_hours` (measured from `created_at`), or a session already marked `expired`, returns `410 upload_expired`; terminal `completed`/`failed`/`aborted` rows return `404 not_found`.
- Admission enforces three durable caps before the tus resource is created: `upload_sessions_per_subject` per capability `grant.Subject` (`429 too_many_active_uploads`, bounded `Retry-After`), `upload_sessions_total` (`503 upload_capacity_exhausted`), and storage quota including other active reservations (`507 storage_quota_exceeded`). The internal route uses the fixed `service:management` profile (`upload_service_sessions`; `429` with `Retry-After: 1`). Expired-by-time rows stop counting immediately even while a deferred transition or in-flight request keeps their state `active`.
- Byte transfers share `upload_stream_concurrency` nonblocking slots; a full slot returns `503 upload_capacity_exhausted` with `Retry-After: 1` before any session row is inserted for creation-with-upload. Body reads are capped at 32 KiB and paced by a per-profile FIFO token bucket (`upload_rate_mb_per_min`/`upload_rate_burst_mb` for capability subjects, service values for internal uploads) with read-deadline refresh. HEAD, DELETE, and metadata-only POSTs take no stream slot and no tokens. The slot is released at body EOF/error before synchronous ingest.
- Only `creation`, `creation-with-upload`, and `termination` are advertised. Any POST carrying `Upload-Concat` is rejected as `400 concatenation_unsupported`; concatenation and deferred length are not registered.
- tusd uses a completion-safe in-memory locker: a competing same-upload request can interrupt an in-progress PATCH (`400 ERR_UPLOAD_INTERRUPTED`, resumable from the reported offset), but `requestRelease` is suppressed once the finish/ingest hook starts, so completion cannot be canceled mid-ingest. Lock acquisition waits up to 60 s (`500 ERR_LOCK_TIMEOUT` after that).
- Failed creates burn the capability: if tusd cannot create the resource after the session row is inserted, the row is CASed `active -> failed`; retrying the same `jti` returns `403 upload_grant_reused`. Ingest failure CASes the session `failed`; successful ingest CASes `active -> completed` and releases its reservation atomically. DELETE transitions `active -> aborted` only after tusd returns `204`.
- **Quota-squatting risk (accepted):** a capability client can create sessions declaring up to `max_upload_mb` and send zero bytes. The worst case is bounded by `upload_sessions_total × max_upload_mb` (12.8 GB at defaults) for at most `tus_expiration_hours` (1 h at defaults). No extra mitigation is implemented; expiry and the global session cap bound it.
- Chunked uploads stay under Cloudflare's 100 MB per-request limit. On completion the file is validated, sanitized/probed, hashed, and stored; video posters are generated synchronously. Slow video/audio derivatives are enqueued behind the bounded worker classes.
- Successful completion returns the created asset metadata as `X-Media-Asset-Id`, `X-Media-Kind`, `X-Media-Mime`, and `X-Media-Ext`. The asset is still unreferenced; the app publishes it by creating a reference through the management API.
- A failed ingest removes both the source bytes and its `.info` metadata; there is no inspect/retry path, so the client must upload again. Abandoned uploads expire after `tus_expiration_hours` (default 1), measured from upload-session creation (`created_at`), not from the last chunk; an upload paused or resumed across that window can be reaped. Expiry and file removal require an exclusive per-upload claim, so an in-flight request is never expired or unlinked underneath; a request admitted before expiry may finish and complete. The maintenance sweep also removes terminal session files and orphan tus files (binaries or `.info` metadata without a session row) past the expiry window.

Accepted input formats are images (JPEG, PNG, WebP, AVIF), video containers (MP4, WebM, QuickTime), audio (MP3, Ogg, WAV, audio-only WebM, MP4/M4A, FLAC), and documents on the built-in allowlist (PDF, plain text). `MEDIA_ALLOWED_MIME` overrides the allowlist but never permits SVG or GIF. Ingest errors are typed:

| Status | Error codes (examples) |
|---|---|
| `415` | `unsupported_media_type`, `unsupported_media_kind`, `invalid_image`, `unsupported_image` |
| `422` | `image_too_large`, `video_too_long`, `video_too_large`, `video_hdr_unsupported`, `video_decode_failed`, `audio_too_long`, `audio_decode_failed` |
| `503` | `image_pipeline_unavailable`, `video_pipeline_unavailable`, `audio_pipeline_unavailable`, `transform_queue_full`, `video_transcode_queue_full`, `audio_transcode_queue_full` |
| `507` | `storage_quota_exceeded` |

### Manifests (management API, service token)

```
GET  /media/api/v1/manifests/:assetId          -> MediaManifest
POST /media/api/v1/manifests                   -> { "items": [MediaManifest, ...] }
     body: { "assetIds": ["<64-hex>", ...] }
```

Manifests are **plan-derived typed metadata with no URLs, tokens, or absolute
paths** and always return `Cache-Control: no-store`. `GET` returns `404
not_found` when the asset is missing. The batch body accepts a raw list of
1–256 asset ids: every element must be a valid 64-hex id or the whole request
returns `400 invalid_request_body`; duplicates are removed preserving first
occurrence, and missing assets are omitted. Response items preserve requested
deduped order.

The fixed-shape `MediaManifest` contains:

- Common fields: `assetId`, `blobId`, `originalName`, `kind`, `mime`, `ext`, `size`, `width|null`, `height|null`, `durationMs|null`.
- `image` (image assets): `{ formats: [{ format: "avif"|"webp"|"jpg", mime, files: [{ file, width, height, size|null }] }] }` in AVIF → WebP → JPEG order, files ordered by ascending effective width from the shared resolver; `size` is null until materialized.
- `poster` (video assets): the same image-set shape with one planned width per format (`poster.avif|webp|jpg`), `size` only when ready.
- `video` (video assets): two entries in delivery order (`av1`/`webm`/`video/webm` with `videoCodec: "av1"` and `audioCodec: "opus"|null`, then `h264`/`mp4`/`video/mp4` with `videoCodec: "h264"` and `audioCodec: "aac"|null`), each with `file`, dimensions/duration/size null until ready, and `status`.
- `audio` (audio assets): two entries in delivery order (`opus`/`opus`/`audio/ogg`, then `aac`/`m4a`/`audio/mp4`), each with `codec`, nullable duration/size, and `status`.
- Documents have none of those branch fields and remain original downloads.

All expected derivative entries are present even when rows are missing or lazy
image files are not yet materialized. The Go response structs and TypeScript
runtime guards in `src/lib/media-manifest.ts` (shared with status polling;
`src/lib/media-client.ts` re-exports the single-manifest guard and manifest
types) validate every field, enum, nullable value, and status.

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
- `payload` is optional opaque JSON up to 4 KiB; it defaults to `{}`. App reference payloads store no file/kind/MIME selection; manifests carry delivery facts.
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
    "payload": {},
    "createdAt": "2026-12-08T00:00:00.000Z",
    "updatedAt": "2026-12-08T00:00:00.000Z"
  },
  "asset": { "id": "<64-hex>", "referenced": true, "width": 1200, "height": 800, "durationMs": null, "...": "asset metadata" }
}
```

### Management API (Bearer token, backend network only)

```
GET    /media/api/v1/media                 list live (referenced) assets (?limit=&offset=&kind=&visibility=)
GET    /media/api/v1/media/:mediaId        metadata for any non-purged asset, including referenced/unreferencedAt
DELETE /media/api/v1/media/:mediaId        hard-delete an unreferenced asset (409 asset_referenced otherwise)
GET    /media/api/v1/manifests/:assetId    plan-derived manifest for one asset
POST   /media/api/v1/manifests             plan-derived manifests for a bounded asset id batch
GET    /media/api/v1/capability-contract   versioned media capability contract (no-store)
GET    /media/api/v1/refs                  list references by namespace/prefix
GET    /media/api/v1/refs/:namespace/:key  read a reference and its live asset
PUT    /media/api/v1/refs/:namespace/:key  atomically create or move a reference
DELETE /media/api/v1/refs/:namespace/:key  remove a reference (idempotent)
GET    /media/api/v1/settings              effective settings + definitions + configured variants
PATCH  /media/api/v1/settings              update limits (validated per definition)
GET    /media/api/v1/stats                 counters, storage usage, derivative status counts/bytes, maintenance, pending deletions, references
POST   /media/api/v1/maintenance/gc        run all maintenance tasks; partial failures are reported
```

`GET /media/api/v1/stats` keeps `storage.bytes`, `storage.media`,
`storage.assets`, and exposes `storage.derivatives:
{pending, running, ready, failed, bytes}` instead of the old variants count.
`GET /media/api/v1/settings` still includes the configured `variants` array
used by the manifest planner.

The old `POST /media/api/v1/media/:mediaId/sign` and
`POST /media/api/v1/upload-grants` endpoints are removed; there is no alias or
compatibility mode. Capabilities come from auth.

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
| Purge unreferenced assets | Never-referenced uploads after their grace; previously referenced assets after retention; blob metadata, derivative rows, and outbox rows (kinds `original`/`derivative`) commit in one transaction; only ready rows enqueue derivative deletions | `orphan_grace_hours`, `unreferenced_retention_days` |
| Reclaim orphan blobs | Crash leftovers with no asset rows | `orphan_grace_hours` |
| Drain file deletions | Retry durable unlinks with bounded backoff; cancel the unlink if the hash was re-ingested | outbox backoff |
| Reconcile files | Walk originals and derivatives; remove invalid-path derivative files immediately and unowned derivative files regardless of mtime; remove original files with no blob row older than the grace | `orphan_grace_hours` |
| Sweep uploads | Expire abandoned sessions, reconcile missing `.info` past a 60 s grace, and remove terminal/expired tus files under exclusive per-upload claims; orphan tus binaries or `.info` metadata without a session row are removed after the expiry window | `tus_expiration_hours` |
| Sweep sessions | Delete terminal `upload_sessions` rows past `max(upload_session_retention_hours, upload_grant_max_ttl + clock skew) + 1 s`; active rows are never deleted | `upload_session_retention_hours` |
| Sweep temp files | Abandoned non-tus temporary files | `temp_file_grace_hours` |
| Diagnose missing files | Report live assets whose original is absent; mark ready derivative rows whose file is missing as `failed` with diagnostics; never deletes metadata | — |

The result reports `failedFiles`, `removedOrphanFiles`, `removedSessions`, `removedUploads`, and `missingFiles` (plus purged counts and removed files/temp). The upload sweep also runs on the deletion worker's 45 s cadence (immediately at startup and on each tick), so abandoned uploads do not wait for `gc_interval_hours`. `GET /media/api/v1/stats` exposes the last run, last success, failure count, derivative status counts/bytes, pending file deletions, and reference count. `POST /media/api/v1/maintenance/gc` remains available on the internal API for manual runs and returns partial results with errors.

### Durability

Files are written and fsynced before metadata commits; metadata deletes commit before unlinks, which are recorded in the durable outbox. SQLite keeps `synchronous=NORMAL`. A host power loss can still lose the most recent commits that the OS had not flushed; the missing-file diagnostic reports such live assets without deleting their rows, so an operator can restore from backup instead of losing data silently. Derivative outputs publish through temp write + fsync + rename under the blob hash lock, with row-identity and quota checks inside the transaction.

## Authentication Model

Three credential classes, each with a different holder and lifetime:

| Credential | Header / parameter | Holder | Lifetime | Reusable? |
|---|---|---|---|---|
| Service token | `Authorization: Bearer <MEDIA_API_TOKEN>` | A trusted app/server process | Deployment | Yes |
| Read capability | `?cap=<cap+jwt>` | The viewing client | Minutes | Yes, until expiry |
| Upload capability | `Authorization: Upload <cap+jwt>` | The uploading client | Minutes | No — bound to one upload |

- The **service token** authenticates a trusted backend to the management API, including contract registration, manifests, and reference writes. It is a deployment secret, not a user credential, and must never reach a browser.
- A **read capability** is issued by auth after the app authorizes the user. It is scoped to an asset, a reference, or a namespace/prefix, and media enforces that scope on every read.
- An **upload capability** is issued by auth after the app authorizes an upload. It carries a byte cap, required visibility, and optional kind; media compares those claims with the tus metadata and binds its `jti` to one upload.

Only auth holds signing keys. Media verifies JWTs through the auth JWKS (local
mode) or auth capability introspection (per-purpose mode). The shared Go
library [`web-deploy-env/go-authkit`](go-authkit.md) owns the
JWT/JWKS/capability/contract primitives used by the Go services.

## Recommended Web App Integration

1. **Keep the service token server-side.** Never ship `MEDIA_API_TOKEN` to the browser (no `NEXT_PUBLIC_`-style exposure, no client bundles, no logs). Treat it like a database password.
2. **Authorize in your app first.** Every capability request, manifest read, and media mutation must pass your own session/role check. The media server enforces the capability, not your user model.
3. **Never expose the management API publicly.** Route only `/media/public/*`, `/media/private/*`, and (if needed) `/media/uploads*` through your reverse proxy; keep `/media/api/*` internal.
4. **Choose visibility at ingest.** Upload public media for anything every visitor may see and private media for user-owned or restricted content. Visibility belongs to the asset and is enforced on the public read; the private route is capability-gated.
5. **Serve public media by URL, private media by capability.** Public URLs are immutable and cacheable; private responses are `no-store`, so mint a short-lived capability just in time and share one grant per page/scope.
6. **Do not proxy media bytes through your app** unless you need per-request authorization. Capabilities keep large transfers out of your application server.
7. **Use tus for uploads that may exceed the edge limit.** Ask auth for a `media_upload` capability with the byte cap, visibility, and optional kind, then let the client send chunks.
8. **Reference assets explicitly.** Persist an `asset_refs` key for every place the asset is used, with your own ownership/ACL fields in the opaque payload if useful. An upload without a reference is unpublished and expires. Replacing a reference is atomic; removing the last reference starts retention instead of deleting bytes immediately.
9. **Fetch manifests server-side and validate them.** Use `GET /media/api/v1/manifests/:id` or the bounded batch endpoint, map the plan to `<picture>`, `<video>`, `<audio>`, or download UI, and pass private URL-builder callbacks that share one capability. Do not call the media management API from browser components.
10. **Handle backpressure explicitly.** `429` (rate limit or `too_many_active_uploads`), `503` (transform/transcode queue full, `upload_capacity_exhausted`, pipeline unavailable, or auth unavailable), `507` (storage quota), `422` (validation/limits/HDR/decode), and `413` (too large) are expected states; show a clear error and respect `Retry-After` on 429/503 capacity errors rather than crashing the request.
11. **Rate-limit per user, not only per IP.** The media server enforces fixed-profile upload session and byte-rate limits keyed by the verified capability `Subject` (plus the fixed `service:management` internal profile), with no configurable per-principal patterns. Your app still authorizes uploads and applies its own per-user/per-account quotas; the media per-IP request limiter remains a flood backstop.

A minimal server-side flow:

```ts
// 1. Your app has already checked the session/role.
const media = await uploadMedia(stream, { filename, contentType, visibility: "private" });

// 2. Make it live by creating a reference with an opaque payload.
await putMediaReference("my-app", `avatar/${user.id}`, media.id, {});

// 3. Display metadata comes from the manifest, not the reference payload.
const manifest = await getMediaManifest(media.id);

// 4. When that user asks to view it, re-check ownership and request a
//    reference-scoped capability from auth.
const cap = await mintMediaReadCapability(sessionToken, {
  kind: "reference",
  namespace: "my-app",
  key: `avatar/${user.id}`,
});
const url = `/media/private/${manifest.assetId}/${manifest.image.formats[0].files[0].file}?cap=${encodeURIComponent(cap.token)}`;

// 5. Removing the usage is a reference delete, not an asset delete.
await deleteMediaReference("my-app", `avatar/${user.id}`);
```

Browser delivery notes:

- `<source type>` uses container MIME only (`image/avif`, `image/webp`,
  `video/webm`, `video/mp4`, `audio/ogg`, `audio/mp4`); logical codec labels
  never enter HTML codec parameters. Browsers fall back to the next ready
  `<source>` when a container/codec cannot be played.
- Modern devices select AVIF images and AV1/Opus WebM video first; WebP/JPEG
  and H.264/AAC MP4 are explicit fallbacks. Images use `width` descriptors and
  `sizes`; posters use a sibling AVIF/WebP/JPEG `<picture>` overlay plus a native
  JPEG `poster` baseline for no-JS/pre-hydration; audio renders `controls` with
  Opus then AAC sources. Pending/failed states show poster/status text outside
  media elements; pending/running derivatives use bounded status polling that
  pauses while user playback is active (decorative autoplaying background
  videos keep polling so they adopt the ready source set).
- Derivative-status polling must not churn capability URLs. Poll status or
  manifest data separately from delivery URLs, keep one capability per rendered
  media scope, and rebuild delivery views against the existing capability scope
  so pending/ready updates do not re-mint grants or reload unchanged media.
- Video/audio are not encoded into HLS/DASH/DRM/adaptive ladders; each asset has
  one video resolution and one audio profile per container plus fallback. The
  original video/audio is never a UI playback source.

## Abuse Resistance and Limits

| Layer | Control |
|---|---|
| Edge | Cloudflare cache for `/media/public/*`, one rate-limit rule for `/media/private/*`, free WAF (configure in the dashboard; see `cloudflare-setup.md`) |
| Proxy | Tunnel-only ingress (no published ports); Caddy body-size cap; no public route to the management API |
| App | Per-IP fixed-window limits per route class (public/private/upload/api), keyed on the real client IP; tighter cost-based limits for settings writes and maintenance GC |
| CPU/memory | Shared transform semaphore/queue for image/poster/ingest validation; isolated video/audio worker classes with live concurrency and queue caps; decode pixel cap; fixed thread caps; wall-clock subprocess timeouts |
| Disk | Configurable storage quota checked at ingest admission and derivative publish; unreferenced-asset retention GC (single-flight: a concurrent run returns 409) |
| Uploads | Short-lived single-upload capabilities bound to one tus upload; declared length required |

Rate limiting keys on the client IP resolved as documented in [client-ip.md](client-ip.md); this service is edge-facing and never trusts `X-Client-IP`. Internal management calls from the app therefore share the app container's bucket, which is why the per-user capability-request limit in the app remains the meaningful per-user control (see Recommended integration).

Tune against a load test representative of your deployment (recommended for
parent projects) and watch `GET /media/api/v1/stats`. The toolkit does not ship
a load-test script.

## Security model

- **Uploads and private reads are capability-authenticated.** The app authorizes its user, then asks auth for a scoped capability. The media service never accepts anonymous writes and never signs or mints a credential.
- **Private media is enforced at the storage boundary**, not only by app routing: the private namespace requires a valid capability whose scope covers the asset/reference/namespace, and the public namespace checks the resolved asset's visibility.
- **Untrusted content**: magic-byte sniffing plus stream probe for media containers, MIME allowlist, decode pixel cap and timeout, metadata stripping/EXIF orientation, `X-Content-Type-Options: nosniff`, `Content-Disposition: attachment` for documents, CSP sandbox for documents. SVG uploads are rejected (`415 unsupported_media_type`) because SVG can carry script; no SVG is ever stored or served. GIF uploads are likewise rejected as a legacy format with no advantage over modern image/video formats. Both are hard-blocked even when listed in `MEDIA_ALLOWED_MIME`.
- **ffmpeg/ffprobe work** runs through one adapter with argv arrays (no shell), a minimal subprocess environment (no service tokens or capability secrets), local-file protocol whitelist, selected stream indices, fixed thread caps, capped stderr tails, and context timeouts; timeouts/cancellation kill and wait for the child. The container already runs non-root with `cap_drop: ALL`, `no-new-privileges`, and a read-only root filesystem; transcode/poster work writes only to the media data directory.
- **No media signing secret exists.** Media holds only public JWKS material (and an optional introspection client secret). Private keys stay in auth.
- Paths are derived from validated ids only; derivative file names come from the fixed allowlist; there are no user-controlled path segments.

## Cloudflare limits

- Request bodies: 100 MB (Free/Pro), 200 MB (Business), up to 5 GB (Enterprise). Use tus chunks below the limit.
- Cacheable responses: 512 MB on Free/Pro/Business.
- Video and disproportionate large-file delivery are restricted by Cloudflare's terms for tunnel public hostnames; use a DNS-only hostname or private network route for large media.

## Breaking changes

This revision replaces the media delivery pipeline with durable typed
derivatives, a manifest API, and modern image/video/audio standards. It
requires **fresh media data**; there is no migration, fallback schema, alias,
or dual-read mode.

- **Schema:** `variants` is replaced by `derivatives` (row identity, role,
  status, MIME/codecs, metadata, attempts, claim identity), blobs carry
  canonical MIME/ext/dimensions/duration/kind, outbox deletion kinds are
  `original`/`derivative`, and `upload_grants` is replaced by
  `upload_sessions`. Startup validates the exact current user-table set (no
  schema version number or version tracking) and rejects old/unknown databases
  with a fresh-data message. Wipe `HOST_MEDIA_DATA_DIR` or restore a matching
  backup before deploying.
- **Media formats:** image/posters are AVIF → WebP → JPEG (responsive variants
  for images; single-width poster chain plus native JPEG baseline for video).
  Video is delivered as AV1+Opus WebM primary with H.264+AAC-LC MP4 fallback;
  audio as Ogg Opus `.opus` primary with AAC-LC `.m4a` fallback. Originals are
  download/document only and never primary UI playback. SVG/GIF stay rejected
  even via `MEDIA_ALLOWED_MIME`.
- **Processing:** slow video/audio transcodes are durable SQLite jobs with
  bounded worker classes, per-class queue caps, attempts cap 3, ordered
  shutdown/reset, and re-upload reset for failed rows; there is no retry
  endpoint. Ingest validates probes/limits/decode and writes video posters
  (AVIF/WebP/JPEG) synchronously.
- **API:** new `GET /media/api/v1/manifests/:assetId` and `POST
  /media/api/v1/manifests` endpoints return plan-derived manifests (`no-store`,
  no URLs/tokens/paths). Pending/running/failed/missing derivative reads return
  `404 not_found` with `no-store`. Stats expose derivative status counts/bytes.
  Reference payloads remain opaque and app-owned; the demo stores `{}`.
- **Config:** `MEDIA_POSTER_QUALITY` and `MEDIA_UPLOAD_GRANT_GRACE_HOURS` are
  removed; quality comes from a fixed code-owned profile table and session
  retention uses `MEDIA_UPLOAD_SESSION_RETENTION_HOURS`. New first-boot seeds
  configure video/audio workers, queue caps, duration/edge limits, transform
  labels, upload session/stream limits, and capability/service byte pacing.
  Old settings keys from prior schemas are not migrated.
- **Client:** manifests + strict runtime guards replace reference payload file
  selection; server-first `<picture>`/`<video>`/`<audio>` components render
  responsive/fallback sources, poster chains, statuses, and bounded status
  polling. Private capabilities are reused per scope; the 600 s app capability
  ceiling requires a page reload for media left open beyond the TTL.

The capability cutover from HMAC credentials also still applies:
`MEDIA_SIGNING_SECRET` is gone, media verifies auth-issued capabilities via
JWKS or optional introspection, private reads use `?cap=<capability JWT>`, tus
uses `Authorization: Upload <capability JWT>`, upload metadata must include
`visibility` and a claimed `kind` must match, and references may include `:` in
keys so library keys such as `library:<id>` work.

## Development

```bash
cd media-server
go run ./cmd/server   # or: go build -o server ./cmd/server && ./server
gofmt -l .
go vet ./...
go test -race ./...
```

The image pipeline needs libvips headers at build time (`pkg-config --modversion vips`) and the libvips shared library plus the libheif AV1 encoder plugin (`libheif-plugin-aomenc`) at runtime for AVIF output. Video and audio need `ffmpeg` and `ffprobe` on `PATH` (Debian 13 ffmpeg 7.1.6 provides the required encoders/muxers/filters); the media runtime image installs them, and the shared development base includes them so local `go test -race ./...` runs the real transcode integration tests. When tools are absent, affected ingest/transforms return typed `503 *_pipeline_unavailable` errors and the corresponding worker class stays disabled.

Before tuning limits, parent projects should run a load test that matches their expected concurrency and file sizes. This repository does not ship a load-test script; the service's counters and `GET /media/api/v1/stats` are the observability inputs.
