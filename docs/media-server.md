# Media Server

The shared media service for every site deployed with `web-deploy-env`. One container (`media`), built from `services/media-server/`, serving public and private media, generating image derivatives, producing durable video/audio derivatives, exposing plan-derived manifests, and accepting resumable uploads.

## Data initialization

The media service initializes its current PostgreSQL schema itself at startup
under a fixed advisory lock (current-shape DDL with `IF NOT EXISTS`). Schema,
storage, and startup shape details live in the
[media storage layout](#storage-layout). If a breaking schema change makes
existing data unsupported, use the guarded operator reset owner
(`deploy.sh --reset-schemas media` or `k3s/deploy.sh --reset-schemas media`)
for the logical database and reset the durable media `data/` directory only
when the blob shape requires it; then re-upload media and re-establish
library/background references through app flows. Software does not detect,
upgrade, or backfill unsupported data shapes, and no old-backup conversion
path exists.

The current schema includes `assets.search_name` and the `tags`/`reference_tags`
tables. Mixed-version operation is unsupported: deploy the service and every
consuming app together as one coordinated current-shape cutover.

The media service is shared by consumer projects. Consumers with runtime response
guards require `ref.tags` on references and use the current tag/reference
contract: `POST /tags` is idempotent get-or-create with `200` existing/`201`
new, and both reference tag writes accept ID-only `tagIds`. Mixed-version
operation is unsupported: deploy the service and every consuming app together
as one coordinated cutover with no concurrent writes from another version.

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
   curl -s -X POST http://auth:${AUTH_PORT}/auth/api/v1/capabilities \
     -H "Authorization: Bearer ${APP_SESSION_TOKEN}" \
     -H "Content-Type: application/json" \
     -d '{"purpose":"media_read_asset","claims":{"asset_id":"<64-hex>"}}'
   ```

   `AUTH_PORT` and the other service ports are Compose interpolation
   variables; their defaults are owned by
   [`deploy/compose/.env.example`](../deploy/compose/.env.example).

   The response `token` is a short-lived `cap+jwt` capability. Send it to media as `?cap=<token>` for a private read or as `Authorization: Upload <token>` on the first-party chunk upload routes. The app never signs tokens and never stores media signing keys.

The management API is only reachable from other containers on the `backend` network. It is deliberately not routed through Caddy.

Uploads use one first-party, offset-addressed chunk protocol for both capability
(browser/app-issued) and internal service-principal callers; see
[Uploads](#uploads-offset-addressed-chunk-protocol). No Tus endpoint or
alternate streaming route exists; only this protocol is served.
The JSON create body carries `length`, `filename`, `visibility`, and optional
`kind`; all validation and state live in the upload service and PostgreSQL.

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

**Trust boundary:** one deployment is one trust domain. Media namespaces,
references, and capability scopes are caller-chosen labels within that
deployment; they are not a security boundary between mutually untrusted web
apps. Run separate deployments (separate auth, data, and edge) for that. See
[Deployment Identity](deployment-identity.md).

**Browser client:** none shipped by this service. Playback uses native media
elements and uploads use a consuming app's first-party chunk uploader built on
`fetch`/XHR and WebCrypto SHA-256; see [Browser Client Assets](client-assets.md).

## Architecture

The service lives in this repository rather than a separate submodule because it is coupled to the deployment assets (Compose mounts, Caddyfile routes, backup script, base images) and ships on the same bootstrap/update cycle.

```
Caddy
  /media/public/*   -> media:${MEDIA_PORT}   (public reads, immutable cache)
  /media/private/*  -> media:${MEDIA_PORT}   (capability-gated reads)
  /media/uploads*   -> media:${MEDIA_PORT}   (first-party chunk upload protocol)
  /media/api/*      -> 404         (internal only)
  app routes        -> app:${APP_SERVER_PORT} (consumer Caddyfile.app policy)
```

Port defaults are owned by [`deploy/compose/.env.example`](../deploy/compose/.env.example).

- `media` joins only the `backend` network (no internet access).
- Go (`net/http`) + libvips via govips (cgo) + one ffmpeg/ffprobe adapter (`internal/transcode`) + PostgreSQL (`pgx/v5`). No Redis. Multiple replicas are active-active: upload sessions, append/finish leases, token-fenced locks, derivative/deletion claims, byte-rate accounting, settings caches (`LISTEN/NOTIFY` invalidation + fresh row-lock writes), backup holds, publication intents, startup filesystem/clock probes, and the single maintenance leader are coordinated in PostgreSQL using database time; file deletion runs in coordinated background workers with durable outbox rows.
- `internal/derivatives` is the single owner of format/MIME/codec/filename tables, deterministic derivative plans, quality presets, and manifest projection. `ingest`, `variants`, `transcode`, `jobs`, `serve`, and `httpapi` consume that package rather than keeping duplicate format tables.
- Synchronous image sanitize, lazy image variants, poster encoding, and ingest validation share one bounded transform semaphore/queue (`transform_concurrency`/`transform_queue`). Slow video and audio transcodes run in separate durable worker classes with independent concurrency and queue caps.
- Capability handlers verify through a narrow verifier port (`internal/authcap`) backed by the shared `services/go-authkit/verifier`: media passes its service contract and explicit `media` audience, the shared verifier validates paired `user:`/`client:` identities and claims, and media maps capability verification failures to `401 invalid_capability` (read routes) or the upload taxonomy's `401 capability_invalid|capability_expired` and `503 auth_unavailable`. Local JWKS verification is the default and the current contract is TTL-only (`revocable:false`, `requireIntrospection:false`); a purpose can opt into introspection in the contract, and the shared verifier constructor then requires `AUTH_VERIFIER_CLIENT_SECRET`. Local verification does not check session liveness; TTL and the live capability lifetime caps are the revocation control. See [go-authkit.md](go-authkit.md).
- Management `Bearer` and upload `Upload` credentials are parsed with shared `services/go-authkit/httpauth` semantics (single `Authorization` field value, ASCII SP/HTAB OWS, case-insensitive scheme, visible-ASCII opaque credential, constant-time secret comparison); service route mappings remain media-owned.
- Runs as the `developer` user (UID 1000), like the other containers.

## Runtime permissions and at-rest boundary

Private media is access-controlled by scoped capabilities at the HTTP and
storage boundaries; it is **not encrypted at rest by the media service**.
At-rest confidentiality for private media and backups depends on host/export
permissions and encrypted off-cluster copies (see
[backup-restore.md](backup-restore.md)); the PostgreSQL data directory is
local cluster state with the same host/NFS permission boundary.

The service calls `syscall.Umask(0o007)` before storage or worker
initialization. Service-created owned directories use `0770` and owned files
use `0660` (`originals`/`derivatives`/`tmp`, upload temp, work directories, copy
destination, and image transform outputs); token work directories use `0700`
and AVIF temp files use the stricter `0600`. Auth keys remain under auth's tighter `0700`/`0600` policy. Bootstrap
and restore own re-applying mode alignment to existing host paths; code
performs no migration or permission rewriting of pre-existing files.

## Storage layout

PostgreSQL owns metadata (blobs, assets, references, tags, derivatives,
upload sessions/leases/chunks, deletion outbox, rate limits, backup holds,
settings, maintenance status) in logical database `media` (role `media_app`,
`DATABASE_URL`). Durable files live on the shared media root
(`HOST_MEDIA_DATA_DIR`, default `./data/media`, mounted at `/app/data/media`)
split into explicit durable `data/` and scratch `tmp/` roots:

```text
HOST_MEDIA_DATA_DIR/          # Compose bind / K3s shared RWX volume
  data/                       # MEDIA_DATA_DIR: durable, backed up, immutable
    originals/ab/cd/<sha256>.<token>.<ext>
    derivatives/ab/cd/<sha256>/<variant>.<format>.<token>[.staged]
  tmp/                        # MEDIA_TMP_DIR: scratch, excluded from backups
    uploads/<uploadId>/<token>[.tmp]
    work/<token>/...
```

`MEDIA_DATA_DIR` and `MEDIA_TMP_DIR` are deployment-owned generic paths
(different values in Compose vs K3s volumes); the service has no PVC/NFS
awareness. Every durable and scratch mutation uses a token-unique path and the
publish sequence write -> hash -> fsync file -> rename within the verified
filesystem -> fsync parent directory -> fenced metadata CAS. Durable
publications reserve a `pending_publications` intent before the rename and
consume it in the metadata transaction; derivative claims reserve
`staged_path`/`published_path` before creating files. Cross-device rename is an
error; there is no copy fallback. `data/` and `tmp/` must be on the same
filesystem (same NFS export in K3s) with the mount options documented in
[k3s-fleet.md](k3s-fleet.md).

Startup on every pod verifies observed mount options, runs a same-filesystem
create/fsync/rename/fsync-dir/unlink probe across `tmp/` and `data/`, and
checks PostgreSQL clock skew against the probe file mtime within 5 s. Any
failure is fail-closed: readiness fails and media refuses to mutate or serve.
Scratch is disposable and is cleared on schema/protocol cutover and restore;
restored in-flight upload rows cannot complete after the schema/scratch reset.

### Backup, restore, and reconciliation CLIs

The media image exposes two deployment-agnostic subcommands reachable through
the normal container config/DB credentials:

- `backup-hold acquire|renew|release --hold-id ID --owner OWNER [--ttl SECONDS]`
  owns a `backup_holds` row (default 600 s TTL). Acquisition takes the cleanup
  gate exclusively with a bounded lock wait (30 s; timeout returns retryable
  `backup_hold_timeout`), commits before the backup records its DB point, and
  renews before expiry; if renewal fails the backup aborts fail-closed.
  GC/unlink batches take the shared gate lock in bounded batches and re-check
  for any unexpired hold immediately before each unlink (multiple holds
  allowed). Release deletes only the caller's hold row. A killed backup's hold
  expires and normal cleanup resumes.
- `reconcile --report` is report-only (never deletes/repairs): it streams
  SHA-256/size checks for durable `data/` originals/derivatives against
  PostgreSQL metadata and reports missing/size/hash drift and orphan files as
  JSON lines plus a summary; exit 0 clean / 1 drift. Restore scripts run it
  before exposing traffic; any drift requires explicit operator sign-off.

Backups are online and never stop/quiesce media: `backup.sh`/`k3s/backup.sh`
acquire a hold, dump/base-backup PostgreSQL, then copy `data/` only (never
`tmp/`). See [Backup & Restore](backup-restore.md) for manifest/catalog,
retention, and restore ordering.

Logical derivative names are fixed by `internal/derivatives` (stored paths add
a claim-token segment):

- Images: `<variant>.<format>` for configured variants (`thumb`, `sm`, `md`, `lg` by default) and formats `avif`, `webp`, `jpg`.
- Video posters: `poster.avif`, `poster.webp`, `poster.jpg` (one still width, generated synchronously at ingest).
- Video outputs: `av1.webm` (AV1 + Opus, primary) and `h264.mp4` (H.264 + AAC-LC, fallback, `+faststart`).
- Audio outputs: `opus.opus` (Ogg Opus, `audio/ogg`, primary) and `aac.m4a` (AAC-LC M4A, `audio/mp4`, fallback).

Only `ready` derivative rows own files; `pending`, `running`, and `failed` rows own none. Published outputs are validated with `ffprobe` before the ready row commits. Manifest/API file names remain the logical allowlisted names while rows carry their token-unique `published_path`. Missing referenced files are diagnosed/marked failed, never silently repaired at a deterministic path; any new attempt claims a new token path. Unreferenced durable files are removed only after the orphan grace by maintenance under the cleanup gate, and scratch/temp leftovers are removed after the scratch grace.

- Local-disk storage is the design. An S3-compatible backend behind the storage interface (Garage, SeaweedFS, R2, …) is a possible future option, deliberately not chosen today — neither promised nor planned; revisit only if a deployment needs off-host media storage.
- Identical bytes deduplicate to one **blob** (token-named path `originals/<sha256[0:2]>/<sha256[2:4]>/<sha256>.<token>.<ext>`), and share one derivative set/rows, while every upload records its own **asset** row. Visibility and lifecycle belong to the asset, so the same bytes can be referenced both publicly and privately.
- Files are immutable once written, so public derivative reads are served with `Cache-Control: public, max-age=31536000, immutable`.
- Every service logical database is backed up online (`pg_dump` on Compose, pgBackRest base+WAL on K3s) with durable media copied under the backup hold; see [Backup and Restore](backup-restore.md).

## Configuration

The authoritative variable names, defaults, and comments are [`deploy/compose/.env.media.example`](../deploy/compose/.env.media.example) for service-only values and [`deploy/compose/.env.example`](../deploy/compose/.env.example) for shared values (the service token, port, and edge upload cap). Container-internal paths are fixed in [`deploy/compose/docker-compose.yml`](../deploy/compose/docker-compose.yml). This document describes behavior, not a second copy of that list.

The service reads `.env.media` (including generic PostgreSQL pool/timing bounds and `MEDIA_UPLOAD_*` protocol bounds; Compose does not forward these from `.env`) plus the shared values Compose forwards explicitly (`DATABASE_URL`, auth URL, token, `PUBLIC_ORIGIN`). Runtime limits are stored in PostgreSQL and can be changed by an admin at any time (Admin → Media in the web app, or `PATCH /media/api/v1/settings`); replicas receive `LISTEN/NOTIFY` invalidation and reload from a fresh repeatable-read snapshot, with reconnect/full-reload and 60 s jittered fallback resync. Environment values seed the defaults on first boot; after that the database is authoritative, except deployment-enforced caps such as `MEDIA_MAX_UPLOAD_MB`, which continue to bound stored values. Changing concurrency settings applies to subsequent claims; lowering a value does not interrupt in-flight jobs. Queue caps apply to subsequent admissions.

Runtime image/video/audio configuration:

- `MEDIA_VARIANTS` defines responsive image width targets. Duplicate names, duplicate widths, malformed entries, and the reserved name `poster` are rejected. Manifests cap each target at the source width, drop collapsed duplicates (first configured target wins), and order files by ascending effective width.
- `MEDIA_MAX_PIXELS` bounds image decode size; `MEDIA_STRIP_METADATA` controls sanitize re-encoding (auto-rotate and metadata stripping, default `true`; when `false`, original image bytes are stored after dimension validation); `MEDIA_ALLOWED_MIME` overrides the built-in MIME allowlist but can never allow `image/svg+xml` or `image/gif`.
- `MEDIA_POSTER_WIDTH` and `MEDIA_POSTER_SEEK_MS` configure video poster extraction. Poster quality is not configurable: image sanitize, lazy variants, and posters share one fixed code-owned quality preset table (AVIF 55, poster AVIF 60, WebP 80, JPEG 82). The `poster` variant name stays reserved from `MEDIA_VARIANTS`.

The setting keys, labels, defaults, ranges, and units are owned by
[`services/media-server/internal/settings/settings.go`](../services/media-server/internal/settings/settings.go),
environment seed names and mapping by
[`services/media-server/internal/config/config.go`](../services/media-server/internal/config/config.go),
and first-boot seed examples by
[`deploy/compose/.env.media.example`](../deploy/compose/.env.media.example). The
definitions cover transform/transcode concurrency and queue admission, video
and audio ingest caps, active upload-session caps, stream/finish concurrency,
and byte-pacing buckets for the capability and internal service profiles.
Upload protocol deadlines, session TTL, lease TTL, and terminal retention are
environment-owned `MEDIA_UPLOAD_*` bounds documented in and read from
[`deploy/compose/.env.media.example`](../deploy/compose/.env.media.example)
(Compose does not forward them from `.env`; K3s charts keep their values/chart defaults).

The settings API reports each setting's effective default/range and unit. Upload limits use two fixed, code-owned profiles: capability subjects (keyed by the verified `grant.Subject`) and the fixed internal principal `service:management`. There is no configurable principal-pattern matching or per-principal override; service-profile values never alter capability limits, and buckets are independent.

`MEDIA_MAX_UPLOAD_MB` appears in two files with two scopes:

- `.env` holds the **Caddy edge cap** for `/media/uploads*`. Compose forwards it to Caddy only.
- `.env.media` holds the **media service cap** and seeds the `max_upload_mb` setting. The media service enforces it for every chunk upload create, for both capability and service-principal callers.

The two settings are independent; the effective limit is the more restrictive of the two. Changing the `.env.media` value does not rewrite a value already stored in the database; the settings API reports the effective maximum. Change an initialized deployment through the settings API or the admin Media page, not the env file.

Two body limits apply inside the media service: JSON and form bodies are capped at 1 MiB (`413 payload_too_large`), while file bytes stream through the chunk upload routes one `Content-Length`-bounded chunk at a time and are bounded by the upload cap (`MEDIA_MAX_UPLOAD_MB` / `max_upload_mb`), the per-session `chunkSize`, and the Caddy edge cap. File bytes must go through the chunk routes, never a JSON body.

Capability verification configuration:

- `AUTH_SERVICE_URL` is Compose-owned and derived from `AUTH_PORT` (see [`deploy/compose/.env.example`](../deploy/compose/.env.example)). Media uses it to discover the issuer from `GET /config`; there is deliberately no `AUTH_ISSUER` override.
- `AUTH_JWKS_URL` optionally overrides the internal JWKS URL. The default is `${AUTH_SERVICE_URL}/auth/api/v1/jwks.json`, not the issuer-derived `jwksUrl`.
- `MEDIA_AUTH_CLOCK_SKEW_SECONDS` defaults to `60` (range 0–300).
- `AUTH_VERIFIER_CLIENT_SECRET` is optional and needed only if a purpose sets `requireIntrospection`. Set the same value in `.env.seed`; the deployment seed fails before registration when a purpose requires introspection and the verifier secret is absent, and the shared verifier constructor fails at startup if a purpose requires introspection without the secret. The current media contract is TTL-only and verifies locally; non-empty optional secrets are still accepted for future contract flips. Shared verifier semantics are documented in [go-authkit.md](go-authkit.md).
- The read lifetime cap is the live `private_url_ttl` setting. Upload capabilities use the fixed create-time lifetime invariant below; there is no separate live upload-grant TTL setting. Terminal upload-session rows (including their idempotency-key and capability bindings) are retained for `MEDIA_UPLOAD_TERMINAL_RETENTION` (default 24 h) after the terminal state and never before `capability_expires_at + 1 h`; active and finishing rows are never removed by retention. Lowering the read TTL cap immediately invalidates already-issued read tokens whose original lifetime exceeds it, even before their `exp`.

Media starts and serves public reads even when auth is down. Capability-protected operations fail closed with `503 auth_unavailable` when issuer/JWKS discovery, a required refresh/failure cooldown, or introspection is unavailable; malformed, wrong-purpose/scope/identity, or invalid claim tokens map to `401 invalid_capability` (or existing scope/claim errors). No `Retry-After` header is added for auth unavailability. Expired keys are never served; a warm, unexpired JWKS cache continues to verify until it expires. See [go-authkit.md](go-authkit.md).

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
nullable width/height/duration_ms, and unique token-unique `original_path`).
`assets` hold upload instances, the displayed `original_name`, a derived
`search_name` key, and visibility/lifecycle timestamps; `search_name` is
computed on every asset insert path from the displayed `original_name` through
the shared `internal/textnorm` package (NFC, Cc/Zl/Zp mapped to spaces,
Unicode whitespace trimmed/collapsed to ASCII space, full Unicode case-folded)
and is never exposed on the wire. `asset_refs` holds app-owned references and
an opaque JSON payload. `tags` holds namespace-scoped tag definitions (`id`
constrained to 64 lowercase hex characters, `namespace`, display `name`, full
case-folded `normalized_name`, `created_at`, `updated_at`, unique `(namespace,
normalized_name)` and unique `(id, namespace)`). `reference_tags` holds
reference membership (`namespace`, `ref_key`, `tag_id`, `created_at`) with
composite primary key and cascading foreign keys to `asset_refs` and `tags`
plus `idx_reference_tags_tag(namespace, tag_id, ref_key)`. `derivatives` is the
only owner of derivative plans/rows/file names/statuses; each row carries blob
id, variant, format, role (`image`, `poster`, `video`, `audio`), status
(`pending`, `running`, `ready`, `failed`), MIME, video/audio codecs, nullable
dimensions/duration/size, attempts, last error/failed_at, claim token/owner/
timestamps/lease, token-unique `published_path` (unique when non-null and
required when ready) and `staged_path` (unique when non-null), and timestamps.

Upload coordination tables are current-shape and active-active:

- `upload_sessions` — `upload_id` PK, `idempotency_key` NOT NULL UNIQUE,
  nullable `grant_jti` (display/binding audit only; internal service uploads
  store `NULL`), `principal`, `capability_issuer`, `capability_subject`,
  `declared_bytes > 0`, `bytes_received <= declared_bytes`, state
  (`active|finishing|completed|failed|aborted|expired`), `filename`,
  `visibility`, `kind`, `chunk_size` snapshot, `finishing_at`,
  `resume_attempts`, `failure_reason`, `completed_asset_id`, immutable
  `expires_at`, `capability_expires_at`, and timestamps.
- `upload_leases` — one row per upload while an operation holds a live lease:
  `upload_id` PK, unique `claim_token`, `operation` (`append|finish`),
  `holder_instance_id`, `holder_backend_pid`, `holder_backend_start`, DB-time
  `lease_expires_at`, and `updated_at`. Every state-changing CAS checks token,
  operation, and lease expiry; stale holders cannot commit.
- `upload_chunks` — immutable committed chunk rows keyed by
  `(upload_id, offset)` with `length > 0`, lowercase 64-hex `sha256`, unique
  `file_name`, `claim_token`, `created_at`, cascading from the session.
- `upload_byte_rates` — one token bucket per principal (`principal` PK,
  `tokens >= 0`, `capacity`, `refill_per_second`, `updated_at`), snapshotted
  capacity/rate on first use and refilled in PostgreSQL time under row locks.
- `pending_publications` — `path` PK, `owner_lease_token`, `operation`,
  DB-time `expires_at`, `created_at`; created before durable renames and
  consumed by the metadata CAS.

`file_deletions` is the durable unlink outbox with kinds `original` and
`derivative`, token-fenced claim columns, attempts/last_error, and due
`next_attempt_at`; only ready rows enqueue derivative deletions.
`backup_holds` and `maintenance_status` remain the backup-hold and single-leader
fence owners.

### Blobs, assets, and references

The database separates immutable content from mutable usage:

- **`blobs`** — one row per unique byte sequence, keyed by the SHA-256 of the stored bytes. Immutable content facts only (canonical MIME, extension, size, dimensions, duration, kind).
- **`assets`** — one row per upload instance, with a random 64-hex `id`, a `blob_id`, the cleaned original name, the derived `search_name` filename-search key (never a wire field), `visibility` (`public`/`private`), and lifecycle timestamps `referenced_at` / `unreferenced_at`.
- **`asset_refs`** — app-owned keys that keep assets live: `(namespace, key) -> asset_id` plus an opaque JSON `payload`.
- **`tags`** — namespace-scoped tag definitions with stable random 64-lowercase-hex ids, case-preserving display names, full Unicode case-folded `normalized_name` uniqueness keys, and timestamps.
- **`reference_tags`** — tag memberships attached to reference keys; deleting a reference or tag cascades memberships only.
- **`derivatives`** — content-derived derivative plan/job/publication rows, keyed by `(blob_id, variant, format)`.
- **`file_deletions`** — the durable unlink outbox used by maintenance.

The lifecycle invariant is **an asset is live only while at least one reference points at it**. An upload starts unreferenced; the app creates a reference to publish or use it. Removing the last reference makes the asset unreadable immediately while keeping its bytes for a configurable retention window. There is no app-facing soft-delete flag: references are the logical lifecycle.

Tags are organization metadata on references, never a liveness owner. Adding, replacing, renaming, or deleting tags or memberships never changes `assets.referenced_at`/`unreferenced_at`, retention, GC, visibility, or capability behavior; deleting a reference removes its memberships via foreign-key cascade without altering other references. Tag-only replacement writes only `reference_tags`, preserves retained membership `created_at`, and leaves `asset_refs.updated_at` unchanged.

References are generic, not background-specific. The service validates the namespace/key shape, that the target asset exists, and that the payload is valid JSON under 4 KiB. It never parses `file`, `kind`, `mime`, or any other application field. Multiple references may point at one asset (the asset stays live until the last one is removed), and moving a reference from asset A to asset B is one transaction: readers never see the key missing, and A becomes unreferenced only if nothing else uses it.

Reads and mutations address the **asset id**. A public read requires a live reference and that asset's `visibility=public`; a private read requires a live reference and a valid media capability whose scope covers the requested asset. Deleting an unreferenced asset never deletes a blob another asset still uses. GC reclaims a blob (and its derivative rows and files) only when no asset rows remain.

### Visibility and public-media updates

Visibility is an immutable property of an asset, fixed at ingest by the upload create `visibility` (a capability caller must match its capability's `visibility` claim). There is no management API or store path to change it. The public route checks `visibility=public`, and the private route requires a capability and does not re-check visibility. The metadata API can list/filter by visibility, but it only reflects the stored value.

- **Same bytes, independent assets.** Identical bytes deduplicate to one blob and derivative set, but each upload still creates a distinct random-id asset row with its own visibility and lifecycle. The same clip or image can therefore exist as both a public asset and a private asset without copying bytes. Asset ids are random, not hashes of the content.
- **References do not carry visibility.** A reference is only an app-owned usage key. One asset may have many references across namespaces, and all of them inherit the asset's visibility. A public asset referenced by a private-context key such as `admin_background` is still anonymously readable at `/media/public/<assetId>/...` for as long as any reference keeps it live. Private delivery of that asset through `/media/private/...` uses a short-lived capability and `no-store`, but does not make the asset private. Use a private asset (and repoint the reference) when the content must not be public.
- **Updating public media creates a new asset.** There is no in-place content or visibility overwrite. Upload a new asset (with the desired visibility), then atomically move each reference to the new asset id with `PUT /refs/:namespace/:key`. The new asset gets a new URL, so public caching remains valid. The old asset becomes unreferenced and immediately unreadable at the origin when its last reference moves or is deleted; its bytes are retained for the retention window and then reclaimed by GC unless another reference or asset still uses them.
- **Cached copies outlive reference changes.** Removing a public reference or asset stops the origin from serving that URL, but copies already cached by Cloudflare or a browser can continue to be served until the cache entry expires or is purged. A Cloudflare purge clears Cloudflare's edge cache only; it cannot clear browser caches that stored a response under the one-year immutable `Cache-Control` header. See [Cloudflare setup](cloudflare-setup.md#browser-cache-ttl) and [Service Exposure](service-exposure.md#non-negotiable-rules) for edge and exposure policy.

## Processing model

### Ingest (synchronous, before storage commit)

1. Sniff magic bytes and check the allowlist; SVG and GIF are always rejected (`415`). **Images** (JPEG/PNG/WebP/AVIF) must decode within `max_pixels`. When `MEDIA_STRIP_METADATA=true` (default), they are sanitized (auto-rotate, metadata strip) into canonical bytes; when `false`, the original bytes are stored after dimension validation. Media/container inputs are probed through the ffmpeg/ffprobe adapter; kind is resolved by stream probe: audio-only MP4/M4A and WebM containers become `audio`, cover-art attached pictures are ignored, and audio-only QuickTime (`.mov`) is rejected.
2. **Video** validation enforces a finite positive duration, orientation-aware display dimensions within `video_max_long_edge`/`video_max_short_edge`, and HDR policy. It extracts one frame to a lossless temp image (seek `MEDIA_POSTER_SEEK_MS` clamped to duration, retry at 0 if no frame), then encodes AVIF, WebP, and JPEG posters through the libvips raw processor under the transform gate before taking the blob hash lock. Poster width is `MEDIA_POSTER_WIDTH` capped at the frame width. Missing tools return `503 video_pipeline_unavailable`; extraction/encode failure returns `422 video_decode_failed`.
3. **Audio** validation enforces a finite positive duration and runs full decode validation to null under the transform gate; corrupt audio returns `422 audio_decode_failed`, missing tools `503 audio_pipeline_unavailable`.
4. All work runs in a token-unique scratch work directory; no filesystem operation occurs inside a database transaction or under row locks. The service reserves `pending_publications` intents for each token-unique durable target, writes/hashes/fsyncs each output, renames within the verified filesystem, and fsyncs the parent directory. One metadata transaction then verifies the live owned intents and file existence, reuses an existing verified blob/ready poster file or CAS-repairs a missing path with a new token path (the losing concurrent publisher removes only its own unreferenced file), checks per-class queue caps against pending+running output rows and storage quota, creates the asset, updates derivative rows, and consumes the intents. Video plans `av1.webm` + `h264.mp4`; audio plans `opus.opus` + `aac.m4a`, initially `pending`. Identical-byte re-upload creates a new asset and can reset `failed` derivative rows to `pending` (attempts reset) subject to admission; there is no retry API. Queue-full admission returns `503 video_transcode_queue_full` or `audio_transcode_queue_full` before metadata commit; quota maps to `507 storage_quota_exceeded`.

### Async video/audio workers

- Separate worker classes run for `video` and `audio`; each class caps active jobs at its live concurrency setting (bounded by 8) and claims rows with short PostgreSQL transactions using `FOR UPDATE SKIP LOCKED` plus token-fenced leases. Work runs outside database transactions; claims record a 60 s DB-time lease, heartbeat every 15–20 s, and reserve token-unique staged/published paths before creating files.
- Generation priority claims fast fallback first (`h264` before `av1`; `aac` before `opus`) so a playable fallback appears first. Manifest delivery order is intentionally independent and modern-first (`av1` then `h264`; `opus` then `aac`).
- `attempts` increments on claim and stops at 5. Failures release under the current token with exponential backoff to `pending`; rows at the attempt cap become terminal `failed` with `last_error`/`failed_at` so poison inputs cannot loop forever. Lease-expired `running` rows are reclaimable by a new token; there is no startup/shutdown reset of interrupted claims, and stale workers cannot publish, overwrite, or complete after takeover. A panic is recovered and marks the row failed.
- **Video transcodes:** input autorotates (ffmpeg default), deinterlaces interlaced inputs with `yadif`, tone-maps HDR to SDR via `zscale`+`tonemap` when available (otherwise rejects `video_hdr_unsupported`), fits display aspect inside an orientation-aware 1920×1080 box (long edge ≤1920, short edge ≤1080, no upscale), rounds both axes down to even values, squares pixels with `setsar=1`, caps frame rate at 30 only when the source exceeds 30 fps, and outputs `yuv420p`. H.264 MP4 uses libx264 `veryfast` CRF 23 with optional AAC-LC 128k stereo 48 kHz and `+faststart`; AV1 WebM uses libsvtav1 preset 8 CRF 32 with optional Opus 96k stereo 48 kHz. Streams are mapped explicitly; attached pictures/subtitles/data, metadata, and chapters are stripped.
- **Audio transcodes:** map the selected audio stream, strip video/metadata/chapters, and encode Ogg Opus 96k stereo 48 kHz or AAC-LC M4A 128k stereo 48 kHz with `+faststart`.
- Every output is `ffprobe`-validated (codec, container, dimensions, audio channel/rate, finite duration, non-empty) before publishing. Outputs are written to the claimed staged path, fsynced, renamed to the claimed token-unique published path, and committed as `ready` with a claim-token/row-identity ABA check and quota check. Over-quota output marks the row `failed` without publishing a file; a stale token never deletes or overwrites a winner's path.
- All ffmpeg/ffprobe calls use argv arrays (no shell), minimal environment (`PATH`, `LC_ALL=C`, `HOME=/tmp`, `TMPDIR=/tmp`), local-file protocol whitelist, fixed thread caps, capped stderr, and context timeouts: probe ≤15 s, poster extraction ≤15 s, ingest/audio validation ≤30 s, audio job ≤5 min, video job ≤30 min. Duration caps are media-content limits enforced at ingest; wall-clock caps bound every subprocess.
- Ordered shutdown stops new HTTP acceptance, cancels workers/ffmpeg children in their process groups, waits for workers, drains/force-closes HTTP and waits for handlers, and closes PostgreSQL only when safe; if handlers cannot drain it skips DB close and exits non-zero. Interrupted claims are recovered by lease expiry/fencing rather than destructive startup resets.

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

A private read requires a `cap+jwt` capability issued by auth for the `media` audience. The media service verifies it through the shared `services/go-authkit/verifier` (contract and explicit `media` audience, paired principal identity, claim schema; local JWKS by default, or introspection when the purpose requires it), checks the lifetime against the live `private_url_ttl` setting, and enforces the grant's scope:

| Purpose | Claims | Scope check |
|---|---|---|
| `media_read_asset` | `asset_id`, optional `file` | The path asset equals `asset_id`. |
| `media_read_reference` | `namespace`, `key`, optional `file` | `(namespace, key)` resolves to the path asset; a moved reference fails. |
| `media_read_namespace` | `namespace`, optional `prefix`, optional `file` | The path asset has a live reference in `namespace` whose key starts with `prefix` (exact prefix, not a SQL pattern). |

- An absent, empty, or duplicated `cap` is rejected; malformed or expired tokens return `401 invalid_capability`; a valid token that does not cover the resource returns `403 capability_scope`. Auth/issuer/JWKS/introspection unavailability and verifier failure cooldowns return `503 auth_unavailable` with no `Retry-After` header; see [go-authkit.md](go-authkit.md).
- Visibility is not re-checked on the private route. A capability for a public asset can read it through `/media/private/*`; visibility controls anonymous access, while the capability controls named access.
- One capability covers all descendants/files of the scoped asset/reference/namespace. No new capability purposes were added for manifests or derivatives.
- Reads use the same file-name allowlist, ready-state checks, `Range`/`If-Range`/`If-None-Match` handling, and `no-store` semantics as public reads. Responses are `Cache-Control: private, no-store`.
- **Capability TTL limitation (accepted):** the app mints private URLs at page render and its requested lifetime is capped at 600 s (and by the live `private_url_ttl` setting). Default duration limits (120 s video, 600 s audio) fit within one playback window; a page left open beyond the TTL needs a reload to mint fresh URLs. Browser clients do not call the media management API or mint capabilities.
- The app mints a capability only after its own authorization check. Media never uses app roles; it enforces the purpose contract and the live resource policy.

> **Design decision:** private media uses short-lived bearer capabilities rather than Caddy `forward_auth` or media-signed URLs. The app stays out of the data path, auth remains the only signer, and exposure is bounded by TTL plus scope. Local JWKS verification is the default and all current purposes are TTL-only; the shared verifier retains per-purpose introspection support for future contract changes.

> **Expected log noise:** video clients routinely open a request and cancel it once they have enough data (preload, seeking, or navigation to another page). Reverse proxies then log `aborting with incomplete response` and `connection reset by peer`, and a tunnel logs `stream … canceled by remote with error code 0` (`error code 0` is a normal cancellation). These are client-side cancellations, not media failures. A genuine range problem looks different: the request completes with `200` and the full file is transferred again — which is why responses carry a strong ETag that `If-Range` can match.

### Uploads (offset-addressed chunk protocol)

The service exposes one active-active upload protocol for both capability
(browser/app-issued) and internal service-principal callers. There is no Tus
handler, `memorylocker`, `.info` metadata, or second streaming API.

```
POST   /media/uploads                       create or idempotently return a session
GET    /media/uploads/{id}                  status (JSON body)
HEAD   /media/uploads/{id}                  same status headers, no body
PUT    /media/uploads/{id}/chunks/{offset}  append one chunk at the committed boundary
POST   /media/uploads/{id}/complete         request asynchronous completion
DELETE /media/uploads/{id}                  abort an active session
```

Only these methods/forms are routed under `/media/uploads`; Tus `PATCH`/`OPTIONS`
and any unknown method or subroute return `405` with `Allow` and
`{ "error": "method_not_allowed" }`. Unknown or malformed upload ids return
`404 upload_not_found`. All upload responses set `Cache-Control: no-store`.

**Credentials and binding.** Send either `Authorization: Upload <media_upload
capability JWT>` or `Authorization: Bearer <MEDIA_API_TOKEN>` (service
principal `service:management`). The capability carries `max_bytes`, required
`visibility` (`public`/`private`), and optional `kind` (`image`, `video`,
`audio`, `document`). Media verifies signature/issuer/audience/time/claims
through the shared verifier on every operation before acquiring a lock or
touching state; an expired capability returns `401 capability_expired`, other
invalid/missing credentials `401 capability_invalid`, and auth unavailability
`503 auth_unavailable`.

Service callers must send a valid `Idempotency-Key` header
(`[A-Za-z0-9._:-]{1,200}`). Capability callers use the capability JWT `jti` as
the idempotency key; a supplied header must be absent or equal to that `jti`
(otherwise `409 upload_claim_mismatch`). Create binds
`(principal, capability issuer, capability subject, idempotency key,
declared_bytes, visibility, normalized kind, normalized filename)`. Repeating an
identical create returns `200` with the same session; changing any bound field
returns `409 upload_claim_mismatch`, and no second session or quota charge is
created. Only the binding-holder may read/mutate/delete a session; another
principal or JTI receives `403 binding_mismatch`.

Create requires `length > 0`, `filename`, `visibility`, and optional `kind`
(JSON unknown fields are rejected). Filenames are NFC-normalized, control
characters removed, trimmed, must not contain `/` or `\`, and are bounded to
255 runes. Declared length above the lower of the capability `max_bytes` and
the live `max_upload_mb` setting returns `413 length_exceeds_limit`; zero-byte
uploads are rejected by design with `400 validation_error`. The service claims
`capability_exp >= create time + MEDIA_UPLOAD_SESSION_TTL +
MEDIA_UPLOAD_FINISH_MAX_DURATION + 5 min` using PostgreSQL time; a shorter
capability returns `401 capability_ttl_too_short`. Service sessions derive that
retention bound from PostgreSQL time.

**Status response** (create `201` first time / `200` idempotent, `GET` `200`,
`HEAD` same headers with no body):

```json
{
  "uploadId": "<32-lowercase-hex>",
  "state": "active|finishing|completed|failed|aborted|expired",
  "offset": 0,
  "length": 123456,
  "chunkSize": 8388608,
  "expiresAt": "2026-12-31T12:00:00.000Z",
  "assetId": "<64-hex, present when completed>",
  "error": "reason, present when failed"
}
```

`chunkSize` is server-owned (`MEDIA_UPLOAD_CHUNK_BYTES`, default 8 MiB, max
32 MiB) and snapshotted on the session; `expiresAt` is immutable at create and
equals the earlier of DB creation time plus `MEDIA_UPLOAD_SESSION_TTL` and the
capability expiry. Activity never extends it.

**Chunk PUT contract.** `Content-Length` is required in
`1..chunkSize` and must not exceed the remaining declared bytes; transfer
encoding / unknown length returns `411 length_required`, zero length `400
validation_error`, and over-limit `413 length_exceeds_limit`. The body must be
raw bytes with lowercase 64-hex `Upload-Chunk-SHA256` (missing/malformed/uppercase
returns `400 validation_error`). `offset > committed` returns `409
offset_mismatch` with the committed offset in the body. `offset < committed` is
an idempotent metadata-only replay: it verifies the committed chunk at that
exact offset has identical length and SHA-256 and that its file exists, then
returns `200` with the current status without reading/charging a body. A
mismatching replay or a new chunk with the wrong hash returns `422
chunk_hash_mismatch`; bytes already streamed are charged, and committed-offset
divergence increments `resume_attempts` (after 5 divergent attempts the session
becomes terminal `failed` and later requests return `409 upload_terminal`).

An accepted chunk reserves a pod-local stream slot
(`upload_stream_concurrency`, default/max 4; exhaustion `503 storage_unavailable`
with `Retry-After: 1`), then reserves the body length from the principal's
PostgreSQL byte token bucket (`upload_rate_mb_per_min` /
`upload_rate_burst_mb` for capability subjects, service values for
`service:management`; insufficient tokens `429 rate_limited` with bounded
`Retry-After`). The request acquires the per-upload advisory lock and an append
lease (DB-time 60 s TTL, heartbeat every 15 s on the held reserve connection),
then streams the body with a per-read stall deadline (`MEDIA_UPLOAD_STALL_TIMEOUT`)
and overall request deadline (`MEDIA_UPLOAD_REQUEST_MAX_DURATION`) into a
token-unique temp file under `tmp/uploads/<uploadId>/`. It hashes, fsyncs,
renames to the token-unique committed scratch path, fsyncs the parent directory,
and commits the chunk row and offset under the current lease token. Unread bytes
are refunded on a failed/partial request; bytes read (including hash-mismatch
attempts) stay charged. Concurrent replicas can never make bucket tokens
negative or exceed capacity.

**Completion and async finish.** `POST complete` with committed offset below
declared length returns `409 upload_incomplete` with the committed offset;
terminal states other than already-completed return `409 upload_terminal` with
state; an expired active session returns `409 upload_expired`. A complete
upload transitions `active -> finishing` and installs an immediately
reclaimable finish lease marker, returning `202` with `state: "finishing"` and
`Retry-After: 1`; repeats while finishing return `202`, and already-completed
returns `200` with `assetId`. The short HTTP request never assembles or ingests
bytes, so proxy disconnects cannot cancel an accepted completion.

Each replica's finish worker scans `finishing` sessions (pod-local concurrency
`upload_finish_concurrency`, default/max 2), takes the per-upload lock, claims or
steals only an expired finish lease (DB-time TTL `MEDIA_UPLOAD_LEASE_TTL`,
heartbeat + bounded budget `MEDIA_UPLOAD_FINISH_MAX_DURATION`), assembles
committed chunks in offset order verifying length, SHA-256, and file existence
in a token work directory, and runs the existing ingest/publish-metadata flow.
Publication uses `pending_publications` intents and token-unique durable paths;
the final transaction verifies the live finish token, consumes intents, creates
or reuses blob/asset/poster/derivative rows, sets `state='completed'` plus
`completed_asset_id`, and deletes the finish lease. A stale or budget-exceeded
worker cannot commit; budget expiry marks `failed` (`finish_timeout`). Finish
failures record `state='failed'` with the error reason in `error`; the client
must start a new upload session (there is no inspect/retry endpoint).

**DELETE semantics.** DELETE on an active unexpired session transitions it to
`aborted` and returns `204`; lapsed active becomes `expired`; aborted/expired is
idempotent `204`. Under the per-upload lock it clears committed chunk rows and
removes their scratch files/directories; the terminal session row is retained
for retention/audit. DELETE while `finishing` returns `409 upload_finishing`;
DELETE on `completed` or `failed` returns `409 upload_terminal`. DELETE never
deletes a completed accepted upload.

**Operation x state matrix:**

| State | GET/HEAD | PUT chunk | POST complete | DELETE |
|---|---|---|---|---|
| `active`, unexpired | `200` status | boundary append or idempotent replay; wrong offset `409`; lapsed `409 upload_expired` | start finishing if complete, else `409 upload_incomplete` | `204` → `aborted` |
| `active`, lapsed `expires_at` | `200 state=expired` | `409 upload_expired` | `409 upload_expired` | `204` idempotent (`expired`) |
| `finishing` | `200 state=finishing` | `409 upload_finishing` | `202` while finishing | `409 upload_finishing` |
| `completed` | `200` with `assetId` | `409 upload_terminal` | `200` same status | `409 upload_terminal` |
| `failed` | `200` with `error` | `409 upload_terminal` | `409 upload_terminal` | `409 upload_terminal` |
| `aborted`/`expired` | `200` terminal state | `409 upload_terminal` | `409 upload_terminal` | `204` idempotent |
| unknown id / wrong binding | `404 upload_not_found` / `403 binding_mismatch` | same | same | same |

**Admission limits and quota.** Admission runs in one transaction under global
and per-principal advisory locks and counts only `active` (unexpired) and
`finishing` sessions:

- Per-principal active-session cap: `upload_sessions_per_subject` for
  capability subjects, `upload_service_sessions` for `service:management`
  (`429 rate_limited`, `Retry-After` 1–300).
- Global active-session cap: `upload_sessions_total` (`503 storage_unavailable`,
  `Retry-After` 1–300).
- Storage quota: existing usage plus live session reservations plus new
  `declared_bytes` against the live `max_total_gb` setting (`507 storage_full`,
  `Retry-After: 1`).

Terminal rows stop counting immediately; lapsed active rows stop counting even
before the sweep transitions them. The same protocol is used by a consuming Go
app server for service uploads; it sends `Authorization: Bearer
<MEDIA_API_TOKEN>` and a caller-supplied `Idempotency-Key`.

**Error taxonomy.** Mutation errors use `{ "error": "..." }` with optional
`state`/`offset` fields and `Cache-Control: no-store`:

| Status | Codes |
|---|---|
| `400` | `validation_error`, JSON `payload_too_large` (1 MiB body cap) |
| `401` | `capability_invalid`, `capability_expired`, `capability_ttl_too_short` |
| `403` | `binding_mismatch` |
| `404` | `upload_not_found` |
| `405` | `method_not_allowed` (with `Allow`) |
| `409` | `upload_claim_mismatch`, `offset_mismatch`, `upload_incomplete`, `upload_finishing`, `upload_terminal`, `upload_expired` |
| `411` | `length_required` |
| `413` | `length_exceeds_limit` |
| `422` | `chunk_hash_mismatch` |
| `429` | `rate_limited` (with `Retry-After`) |
| `503` | `lock_busy`, `storage_unavailable`, `auth_unavailable` (capacity cases with `Retry-After`) |
| `507` | `storage_full` (with `Retry-After`) |

**Retention and cleanup.** Active and finishing sessions/chunks are never
deleted. Abandoned active sessions expire at `expiresAt`; maintenance's 45 s
drain pass expires lapsed rows without a live append lease and removes committed
chunk rows/files plus session scratch directories for terminal sessions after a
10-minute terminal grace under the per-upload lock. Terminal `upload_sessions`
rows (including their unique idempotency binding) are purged by GC only after
both `MEDIA_UPLOAD_TERMINAL_RETENTION` and `capability_expires_at + 1 h`, and
never while any `upload_chunks` row remains. Uncommitted scratch files are
removed by the temp sweep only after a 10-minute + 30-second grace and after
rechecking they are not committed chunk files or under an active/finishing
session directory. A failed upload's source/work files are removed; only the
terminal session row remains until retention.

Accepted input formats are images (JPEG, PNG, WebP, AVIF), video containers (MP4, WebM, QuickTime), audio (MP3, Ogg, WAV, audio-only WebM, MP4/M4A, FLAC), and documents on the built-in allowlist (PDF, plain text). `MEDIA_ALLOWED_MIME` overrides the allowlist but never permits SVG or GIF. Because ingestion runs asynchronously after `POST complete`, ingest failures transition the upload session to `failed` and record the reason in the status `error` field (the complete request already returned `202`):

| Ingest failure class | Error reasons (examples) |
|---|---|
| `415` | `unsupported_media_type`, `unsupported_media_kind`, `invalid_image`, `unsupported_image` |
| `422` | `image_too_large`, `video_too_long`, `video_too_large`, `video_hdr_unsupported`, `video_decode_failed`, `audio_too_long`, `audio_decode_failed` |
| `503` | `image_pipeline_unavailable`, `video_pipeline_unavailable`, `audio_pipeline_unavailable`, `transform_queue_full`, `video_transcode_queue_full`, `audio_transcode_queue_full`, queue/storage deferrals that retry under the finish lease until the finish budget expires |
| `507` | `storage_quota_exceeded` (terminal failure reason) |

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
image files are not yet materialized. The Go response structs validate every
field, enum, nullable value, and status; consumers with runtime response guards
should validate the same fields for rendering and status polling.

### Tags and reference search

Tags are flat, namespace-scoped definitions attached to reference keys. All tag/reference routes require the management `Bearer` token, are backend-only, and share the `api` rate-limit bucket.

```
GET    /media/api/v1/tags?namespace=&q=&limit=&offset=  -> { items, total, limit, offset }
POST   /media/api/v1/tags                              -> store.Tag   { "namespace": "...", "name": "..." } (get-or-create: 201 new, 200 existing)
GET    /media/api/v1/tags/:tagId                       -> store.Tag
PATCH  /media/api/v1/tags/:tagId                       -> store.Tag   { "name": "..." }
DELETE /media/api/v1/tags/:tagId                       -> { "success": true }
PUT    /media/api/v1/refs/:namespace/:key/tags         -> { ref, asset }   { "tagIds": [...] } (required)
```

Every tag response uses one wire shape (create, get, rename, and list items):

```json
{
  "id": "<64-lowercase-hex>",
  "namespace": "example-app",
  "name": "Hero",
  "referenceCount": 2,
  "createdAt": "2026-12-08T00:00:00.000Z",
  "updatedAt": "2026-12-08T00:00:00.000Z"
}
```

- Tag ids are generated with `crypto/rand` as 64 lowercase hex characters and stay stable across rename. Malformed ids in paths or inputs return `400 invalid_tag_id`; `GET`/`PATCH` on a well-formed missing id return `404 tag_not_found`; `DELETE` on a well-formed existing or missing id is idempotent `{ "success": true }`. `POST` is an idempotent get-or-create by `(namespace, normalized_name)`: a new definition returns `201` with `referenceCount: 0`; an existing normalized match returns `200` with the existing definition unchanged (same id, canonical display name, timestamps, and current `referenceCount`). Concurrent creates converge on one row; `POST /tags` does not return `tag_name_conflict`.
- `referenceCount` counts live tagged references namespace-wide using the reference-list liveness predicate (asset `unreferenced_at IS NULL` and the reference exists), regardless of asset visibility. It is computed set-wise for each page and changes immediately on tag assignment/deletion; it is not an active-tab/result count.
- `PATCH` accepts case-only renames and a rename to the tag's own normalized name (excluding self from conflict checks); an identical display name is a `200` no-op. Another tag's normalized name returns `409 tag_name_conflict`.

Tag names and search queries use one normalization owner (`internal/textnorm`):

- **Tag names:** reject any rune in Unicode categories Cc (including NUL, tab, CR/LF, NEL), Zl, or Zp before whitespace handling; NFC-normalize; trim leading/trailing Unicode whitespace and collapse every remaining internal Unicode whitespace run (including Zs such as NBSP) to one ASCII space; require 1–64 Unicode code points. Display text (case preserved) is stored in `name`; a full Unicode case-folded key (multi-rune expansions such as `ß`→`ss`, ligature `ﬀ`→`ff`, final sigma, `İ`) is stored in `normalized_name`. Uniqueness is `(namespace, normalized_name)`. Other scalar values (including Cf/private-use) are permitted, and punctuation such as comma `,`, semicolon `;`, and colon `:` remains legal literal characters. A reference may carry at most 32 distinct tags.
- **Search queries (`q`):** absent, empty, or whitespace-only means no filter. Raw `q` and the normalized/folded result are both bounded to 128 Unicode code points; Cc/Zl/Zp and over-length values return `400 invalid_query`. Non-empty queries use the same NFC/trim/collapse/full-fold rules. Tag search matches `instr(tags.normalized_name, ?) > 0`; filename search matches `instr(assets.search_name, ?) > 0`. All matching is literal, parameterized substring matching (no `LIKE`/`GLOB` or wildcard syntax). `original_name` remains the display name; `search_name` is derived at asset insert from it without exposing a `searchName` field on the wire.
- Tag list results are ordered by `normalized_name ASC, id ASC`; empty `items` serialize as `[]`.

### References

```
GET    /media/api/v1/refs?namespace=...&prefix=...&tag=...&q=...&visibility=...&kind=...&limit=&offset=  -> { items, total, limit, offset }
GET    /media/api/v1/refs/:namespace/:key       -> { ref, asset }
PUT    /media/api/v1/refs/:namespace/:key       -> { ref, asset }   { "assetId": "...", "payload": {...}, "tagIds": [...] }
PUT    /media/api/v1/refs/:namespace/:key/tags  -> { ref, asset }   { "tagIds": [...] } (required)
DELETE /media/api/v1/refs/:namespace/:key       -> { "success": true }
```

- `namespace` matches `^[a-z0-9][a-z0-9_-]{0,63}$`; `key` matches `^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`. The colon supports app-owned library keys such as `library:<assetId>`.
- `prefix` is optional and matches `^[A-Za-z0-9._:-]{0,127}$`; it is an exact string prefix, never a `LIKE` pattern. Without filters the list is ordered by `ref_key ASC` and returns live references only.
- `assetId` is required and must be an existing asset id. `payload` is optional opaque JSON up to 4 KiB and defaults to `{}`; app reference payloads store no file/kind/MIME selection.
- `PUT /refs/:namespace/:key` is an atomic create-or-move. It never leaves the key absent mid-replacement, and the previous asset becomes unreferenced only when no other reference uses it. `tagIds` is optional: missing preserves the key's existing memberships (empty for a new reference); `[]` replaces them with none; a supplied array replaces them atomically in the same transaction. Present `tagIds: null`, a non-array, or a non-string element returns `400 invalid_tags`. Unknown request fields are ignored.
- `PUT /refs/:namespace/:key/tags` replaces one existing reference's membership set atomically without changing payload, asset, `asset_refs.updated_at`, or asset liveness timestamps; retained memberships keep `created_at`, an identical set is a no-op, and last committed write wins. The request object must contain `tagIds`: missing (including `{}`/empty/non-object) → `400 invalid_tags`; present `null`/non-array or non-string element → `400 invalid_tags`. Present empty `[]` clears all tags.
- `tagIds` accepts only 64-lowercase-hex namespace tag ids: deduplicated preserving first occurrence before the 32-distinct limit (`400 too_many_tags`); malformed, unknown, or cross-namespace ids return `400 invalid_tag_id`. Neither reference-write route normalizes tag names, creates tag definitions, or resolves names; tag definitions are created or reused only through `POST /tags`.
- Ordered validation/error precedence for `PUT /refs`: path params → JSON/body shape (`invalid_reference_body`, `invalid_asset_id`, payload/`tagIds` shape errors) → asset existence (`404 asset_not_found`) → tag-id format/dedupe/cap/existence → atomic write. For `PUT .../tags`: path params → JSON/body presence/type checks → existing reference (`404 reference_not_found`) → `tagIds` format/dedupe/cap/existence → atomic membership replacement. Any failure rolls back reference/membership changes and never creates tags.
- Reference responses always include `ref.tags` as an array of `{ "id", "name" }` ordered by `normalized_name ASC, id ASC` (no normalized name/timestamps on the leaf), and every tagged, untagged, new, get, put, tag-replace, and list response serializes an empty array as `[]`, never `null`.
- `GET /refs` filters: `tag` selects one tag id (present-empty/malformed → `400 invalid_tag_id`; well-formed unknown or cross-namespace tag yields empty results, not 404); `q` searches the folded filename key; `visibility` is `public` or `private` (present-empty/invalid → `400 invalid_visibility`); repeatable `kind` values are `image`, `video`, `audio`, or `document` (empty/unknown → `400 invalid_kind`, duplicates deduplicated; multiple values OR within kind). All filter types AND together; `total` reflects all filters. Loaded page tags are fetched in one batch so multi-tag references never duplicate rows or skew totals. Offset pagination is deterministic for a static dataset, not snapshot-consistent under concurrent mutation.
- Strict query parsing applies to `GET /refs` and `GET /tags`: malformed percent-encoding or repeated scalar parameters (`namespace`, `prefix`, `q`, `tag`, `visibility`, `limit`, `offset`) return `400 invalid_query`; unknown parameters are ignored. `limit`/`offset` follow the existing `intQuery` bounds (limit default 50, clamped 1–200; offset default 0, clamped 0–`MaxInt32`, fractions floor, invalid values fall back). The existing `/media` list filter parsing remains lenient and unchanged.
- `GET` returns `404 reference_not_found` when the key is absent or its asset is no longer live. `DELETE` is idempotent and removes tag memberships via foreign-key cascade; deleting a tag also removes its memberships without affecting references or assets.

A reference response looks like:

```json
{
  "ref": {
    "namespace": "example-app",
    "key": "home_background",
    "assetId": "<64-hex>",
    "payload": {},
    "tags": [{ "id": "<64-hex>", "name": "Hero" }],
    "createdAt": "2026-12-08T00:00:00.000Z",
    "updatedAt": "2026-12-08T00:00:00.000Z"
  },
  "asset": { "id": "<64-hex>", "referenced": true, "width": 1200, "height": 800, "durationMs": null, "...": "asset metadata" }
}
```

New tag/reference error codes (existing asset/upload/auth/rate-limit/JSON/reference errors still apply):

| Status/code | Conditions |
|---|---|
| `400 invalid_namespace` / `invalid_prefix` | Missing/invalid namespace or reference prefix. |
| `400 invalid_tag_name` | Tag name missing/non-string/empty/whitespace-only, over 64 runes, or containing Cc/Zl/Zp. |
| `400 invalid_tag_id` | Malformed id in path/query/input, or unknown/cross-namespace id on reference tag input. |
| `400 invalid_tags` | Missing `tagIds` for tag replace; null/non-array `tagIds` on reference writes; or non-string element. |
| `400 too_many_tags` | More than 32 distinct tag ids after deduplication. |
| `400 invalid_query` | Malformed query encoding, repeated scalar params, bad `q` length/chars. |
| `400 invalid_visibility` / `invalid_kind` | Present visibility not public/private, or empty/unknown kind. |
| `404 tag_not_found` / `reference_not_found` | GET/PATCH well-formed absent tag id; tag replace on missing reference. |
| `409 tag_name_conflict` | Rename conflict with another tag's normalized name in namespace (excluding self on rename); `POST /tags` does not return this code. |

Constraint failures are mapped to these stable errors before logging; user-supplied tag names, searches, ids, and query strings are never logged as content (only method/path/identifiers/counts/status), and expected validation/rate-limit failures are not logged as server failures.

### Management API (Bearer token, backend network only)

```
GET    /media/api/v1/media                     list live (referenced) assets (?limit=&offset=&kind=&visibility=)
GET    /media/api/v1/media/:mediaId            metadata for any non-purged asset, including referenced/unreferencedAt
DELETE /media/api/v1/media/:mediaId            hard-delete an unreferenced asset (409 asset_referenced otherwise)
GET    /media/api/v1/manifests/:assetId        plan-derived manifest for one asset
POST   /media/api/v1/manifests                 plan-derived manifests for a bounded asset id batch
GET    /media/api/v1/capability-contract       versioned media capability contract (no-store)
GET    /media/api/v1/tags                      list/search tags in a namespace
POST   /media/api/v1/tags                      get-or-create a tag definition by normalized name
GET    /media/api/v1/tags/:tagId               read a tag and its namespace-wide reference count
PATCH  /media/api/v1/tags/:tagId               rename a tag preserving id/memberships
DELETE /media/api/v1/tags/:tagId               delete a tag (idempotent; cascades memberships only)
GET    /media/api/v1/refs                      list/search/filter references by namespace/prefix/tag/q/visibility/kind
GET    /media/api/v1/refs/:namespace/:key      read a reference and its live asset
PUT    /media/api/v1/refs/:namespace/:key      atomically create or move a reference (optional ID-only tagIds)
PUT    /media/api/v1/refs/:namespace/:key/tags replace one reference's tag set only
DELETE /media/api/v1/refs/:namespace/:key      remove a reference (idempotent)
GET    /media/api/v1/settings                  effective settings + definitions + configured variants
PATCH  /media/api/v1/settings                  update limits (validated per definition)
GET    /media/api/v1/stats                     counters, storage usage, derivative status counts/bytes, maintenance, pending deletions, references
POST   /media/api/v1/maintenance/gc            run all maintenance tasks; partial failures are reported
```

`GET /media/api/v1/stats` exposes `storage.bytes`, `storage.media`,
`storage.assets`, and `storage.derivatives:
{pending, running, ready, failed, bytes}`.
`GET /media/api/v1/settings` includes the configured `variants` array
used by the manifest planner.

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
cap at 3600 s; upload defaults to 90000 s (25 h) and caps at 172800 s (48 h) so callers can satisfy the
`capability_exp >= create_time + MEDIA_UPLOAD_SESSION_TTL + MEDIA_UPLOAD_FINISH_MAX_DURATION + 5 min`
invariant at default bounds. All purposes verify
locally today; `requireIntrospection` is present so an operator can move a
purpose to auth introspection, at which point the shared verifier constructor
requires `AUTH_VERIFIER_CLIENT_SECRET`. All current purposes keep
`revocable:false` (TTL-only); see [go-authkit.md](go-authkit.md).

The seed registers the purposes through auth's management API, validates
media-owned fields exactly, adds app minter IDs by union, and fails closed on
drift. Media never reads the auth purpose registry at runtime and never knows
minter identities.

### Health

```
GET /healthz -> { "status": "ok" }
```

Every fixed-shape response envelope is a named Go type in
`services/media-server/internal/httpapi/responses.go`, pinned by contract tests. See
[`api-response-contracts.md`](api-response-contracts.md) for the inventory,
the `settings` map exception, and how to change a response safely.

### Scheduled maintenance

GC runs every `gc_interval_hours` (default 24, `0` disables the periodic loop) after a short boot delay, with jitter. The durable file-deletion worker always runs, even when periodic GC is disabled, because normal reference operations enqueue unlink intents.

The maintenance tasks are independent; one failure does not stop the others:

| Task | Behavior | Policy |
|---|---|---|
| Purge unreferenced assets | Never-referenced uploads after their grace; previously referenced assets after retention; blob metadata, derivative rows, and outbox rows (kinds `original`/`derivative`) commit in one transaction; only ready rows enqueue derivative deletions | `orphan_grace_hours`, `unreferenced_retention_days` |
| Reclaim orphan blobs | Crash leftovers with no asset rows | `orphan_grace_hours` |
| Drain file deletions | Leader claims up to 100 due outbox rows under the shared cleanup gate; immediately rechecks the token, active backup hold, and metadata reference for each path, unlinks + fsyncs parent, then token-fenced completes; failures use backoff | outbox backoff |
| Reconcile files | Walk token-named durable `data/` files; remove unreferenced files past the orphan grace in bounded batches under the shared cleanup gate after rechecking metadata/intent/deletion protection and backup holds; never rewrites or repairs a path deterministically | `orphan_grace_hours` |
| Sweep uploads | Expire lapsed active sessions with no live append lease; remove committed chunks/files and session scratch for terminal sessions past a 10-minute grace under the per-upload lock; rows remain for retention | `MEDIA_UPLOAD_SESSION_TTL`, 10-minute cleanup grace |
| Sweep sessions | Delete terminal `upload_sessions` rows (including idempotency-key bindings) only after `MEDIA_UPLOAD_TERMINAL_RETENTION` and `capability_expires_at + 1 h`, and only when no `upload_chunks` rows remain; active/finishing rows are never deleted | `MEDIA_UPLOAD_TERMINAL_RETENTION` |
| Sweep temp files | Remove unreferenced `tmp/` files past the 10-minute + 30-second scratch grace in bounded batches under the shared cleanup gate after rechecking committed chunk/session protection and holds | fixed 10-minute scratch grace |
| Diagnose missing files | Report live assets whose original is absent and ready derivative rows whose file is missing (marking derivative rows `failed` with diagnostics); never deletes metadata | — |

Every destructive task is skipped when the startup-validated filesystem/DB
clock skew probe exceeds 5 s; all batch work is bounded to 30 s and checks the
maintenance run token. The result reports `failedFiles`, `removedOrphanFiles`,
`removedSessions`, `removedUploads`, and `missingFiles` (plus purged counts and
removed files/temp). The upload sweep and deletion drain run on the deletion
worker's 45 s cadence (immediately at startup and on each tick), so abandoned
uploads and queued deletions do not wait for `gc_interval_hours`.
`GET /media/api/v1/stats` exposes the last run, last success, failure count,
derivative status counts/bytes, pending file deletions, and reference count.
`POST /media/api/v1/maintenance/gc` remains available on the internal API for
manual runs and returns partial results with errors. Manual and periodic runs
share the single leader/run token; a concurrent run returns `409 already_running`.

### Durability

Files are written and fsynced before metadata commits; metadata deletes commit before unlinks, which are recorded in the durable `file_deletions` outbox with claim tokens/heartbeats. Every publish reserves a token-unique durable target (through `pending_publications` for originals/posters or `derivatives.staged_path`/`published_path` for derivatives), writes -> hashes -> fsyncs -> renames within the verified filesystem -> fsyncs the parent directory -> commits metadata with a fenced CAS that consumes the intent. There are no deterministic pre-CAS paths and no cross-device copy fallback; a crash leaves only unreferenced token/orphan files that maintenance reaps. Correctness never depends on pod clocks, process-local mutexes, POSIX/NFS locks, or filesystem mtime leases; PostgreSQL time and lease/run tokens fence every mutation. A missing-file diagnostic reports live assets without deleting rows so an operator can restore from backup or reconcile. Cleanup takes the shared cleanup gate, re-checks unexpired `backup_holds` and path protection immediately before each unlink, and backup holds acquire the exclusive gate with a bounded wait so a backup copy never loses a referenced file.

## Authentication Model

Three credential classes, each with a different holder and lifetime:

| Credential | Header / parameter | Holder | Lifetime | Reusable? |
|---|---|---|---|---|
| Service token | `Authorization: Bearer <MEDIA_API_TOKEN>` | A trusted app/server process | Deployment | Yes |
| Read capability | `?cap=<cap+jwt>` | The viewing client | Minutes | Yes, until expiry |
| Upload capability | `Authorization: Upload <cap+jwt>` | The uploading client | Covers the whole upload session plus finish/retry window | No — bound to one session via JTI/idempotency key |

- The **service token** authenticates a trusted backend to the management API, including contract registration, manifests, and reference writes. It is a deployment secret, not a user credential, and must never reach a browser.
- A **read capability** is issued by auth after the app authorizes the user. It is scoped to an asset, a reference, or a namespace/prefix, and media enforces that scope on every read.
- An **upload capability** is issued by auth after the app authorizes an upload. It carries a byte cap, required visibility, and optional kind; media validates those claims at create, compares visibility/kind bindings, and binds its `jti` (as the session idempotency key) to one upload session. The service principal uses the same upload routes with `Authorization: Bearer <MEDIA_API_TOKEN>` and a caller-supplied `Idempotency-Key`.

Only auth holds signing keys. Media delegates capability verification to the
shared [`web-deploy-env/services/go-authkit`](go-authkit.md) `verifier` (explicit service
contract and `media` audience, paired principal identity, local JWKS by default
or per-purpose introspection when the contract requires it; all current
purposes are TTL-only). Management `Bearer` and upload `Upload` `Authorization`
headers are parsed with shared `httpauth` semantics: one header field value,
ASCII SP/HTAB OWS, case-insensitive scheme, visible-ASCII opaque credential,
and constant-time secret comparison. Media maps management credential failures
to `401 unauthorized` (or `503 api_token_not_configured` when unset) and upload
credential failures to `401 capability_invalid`, `401 capability_expired`, or
`503 auth_unavailable`.

## Recommended Web App Integration

1. **Keep the service token server-side.** Never ship `MEDIA_API_TOKEN` to the browser (no public client env variable, client bundle, or log). Treat it like a database password.
2. **Authorize in your app first.** Every capability request, manifest read, and media mutation must pass your own session/role check. The media server enforces the capability, not your user model.
3. **Never expose the management API publicly.** Route only `/media/public/*`, `/media/private/*`, and (if needed) `/media/uploads*` through your reverse proxy; keep `/media/api/*` internal.
4. **Choose visibility at ingest.** Upload public media for anything every visitor may see and private media for user-owned or restricted content. Visibility belongs to the asset and is enforced on the public read; the private route is capability-gated.
5. **Serve public media by URL, private media by capability.** Public URLs are immutable and cacheable; private responses are `no-store`, so mint a short-lived capability just in time and share one grant per page/scope.
6. **Do not proxy media bytes through your app** unless you need per-request authorization. Capabilities keep large transfers out of your application server.
7. **Use the chunk upload protocol for uploads that may exceed the edge limit.** Ask auth for a `media_upload` capability with the byte cap, visibility, and optional kind, then let the client create a session, send `Content-Length`-bounded SHA-256 chunks at the server-advertised chunk size, complete, and poll `finishing` with bounded backoff. A consuming browser app should implement create/chunk/status/complete/delete, resume, abort, and error mapping in a first-party uploader; there is no Tus client dependency.
8. **Reference assets explicitly.** Persist an `asset_refs` key for every place the asset is used, with your own ownership/ACL fields in the opaque payload if useful. An upload without a reference is unpublished and expires. Replacing a reference is atomic; removing the last reference starts retention instead of deleting bytes immediately.
9. **Fetch manifests server-side and validate them.** Use `GET /media/api/v1/manifests/:id` or the bounded batch endpoint, map the plan to `<picture>`, `<video>`, `<audio>`, or download UI, and pass private URL-builder callbacks that share one capability. Do not call the media management API from browser components.
10. **Handle backpressure explicitly.** Upload `429 rate_limited` (request limiter, per-principal session caps, or byte bucket), `503 storage_unavailable`/`lock_busy`/`auth_unavailable`, `507 storage_full`, `409` state/offset conflicts, `422 chunk_hash_mismatch`/ingest reasons, and `413 length_exceeds_limit` are expected states; show a clear error and respect `Retry-After` on 429/503/507 rather than crashing the request. A `failed` upload requires a new session; resume from `GET` status for active sessions.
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
| Uploads | Capability or service-auth session bound to one idempotency key; declared length required (zero-byte rejected); per-principal/global session caps, stream/finish slots, DB byte bucket, and bounded chunk/hash/offset retries |

Rate limiting keys on the client IP resolved as documented in [client-ip.md](client-ip.md); this service is edge-facing and never trusts `X-Client-IP`. Internal management calls from the app therefore share the app container's bucket, which is why the per-user capability-request limit in the app remains the meaningful per-user control (see Recommended integration). Tag and reference-tag endpoints share the `api` bucket; an exhausted bucket returns the existing `429 rate_limited` contract with `Cache-Control: no-store` and `Retry-After` and performs no tag/reference writes.

Tag/request bounds are code-owned: 64-rune tag names, raw and post-fold 128-code-point search queries, 32 distinct tags per reference, list `limit` 1–200, offset 0–`MaxInt32`, and the existing upload limits. There is no per-namespace tag quota. Full filename/tag substring scans (`instr`) and shared API-bucket traffic are accepted small-deployment-scale trade-offs; web apps bound/debounce searches and expose bounded pagination rather than assuming ranked search. Routine successful requests, health/readiness probes, and expected client/domain validation or rate-limit failures emit no access/server-failure log entries. Tag names, filename/tag search text, and query strings are user content and are never logged as content; error logs carry only method/path (no query string), identifiers, counts, and status codes.

### Protection route classes and response contract

Media uses the PostgreSQL-shared protection state from
[Service Protection](service-protection.md#shared-postgresql-protection-state) with class-prefixed
client keys:

| Class | Routes |
|---|---|
| `public` | `/media/public/*` reads |
| `private` | `/media/private/*` capability-gated reads |
| `upload` | `/media/uploads*` first-party chunk upload routes |
| `api` | Management/read routes and other `/media/api/*` calls |
| `settings_write` | Settings requests other than GET/HEAD |
| `gc` | Management maintenance GC |
| Exempt | `/healthz` |

The live setting definitions are owned by
[`services/media-server/internal/settings/settings.go`](../services/media-server/internal/settings/settings.go),
env seed names by
[`services/media-server/internal/config/config.go`](../services/media-server/internal/config/config.go),
and first-boot seed examples by
[`deploy/compose/.env.media.example`](../deploy/compose/.env.media.example).
Per-IP buckets are flood backstops; per-subject upload session/byte/concurrency
profiles remain the meaningful per-user controls.

Every JSON response, including errors and 429/503 protection refusals,
defaults to `Cache-Control: no-store`; byte and streaming responses keep their
documented cache headers. Success and refusal responses never emit
`RateLimit-*` quota headers. Refusals use the stable JSON error envelope:

- `429 rate_limited` carries `Cache-Control: no-store` and a computed
  whole-second ceiling `Retry-After` with a minimum of `1`.
- Upload per-principal session caps and byte-bucket refusals return
  `429 rate_limited` with bounded `Retry-After`; global upload-session capacity
  returns `503 storage_unavailable` with bounded `Retry-After`; stream-slot
  refusals and lock contention return `503 storage_unavailable`/`lock_busy`
  with `Retry-After: 1`; storage quota admission returns `507 storage_full`
  with `Retry-After: 1`.
- Shared transform/transcode queue-full responses (`503 transform_queue_full`,
  `video_transcode_queue_full`, and `audio_transcode_queue_full`) carry
  `Retry-After: 1` as a documented minimum backoff for a bounded queue, not a
  drain-time estimate.
- Queues whose capacity is exhausted return `503`; storage quota returns
  `507 storage_quota_exceeded` (ingest/derivative) or `507 storage_full`
  (upload admission). Permanent pipeline/unavailable and dependency
  unavailability responses do not carry `Retry-After`.

Tune against a load test representative of your deployment (recommended for
consumer projects) and watch `GET /media/api/v1/stats`. The toolkit does not ship
a load-test script.

## Security model

- **Uploads and private reads are capability-authenticated.** The app authorizes its user, then asks auth for a scoped capability. The media service never accepts anonymous writes and never signs or mints a credential.
- **Private media is enforced at the storage boundary**, not only by app routing: the private namespace requires a valid capability whose scope covers the asset/reference/namespace, and the public namespace checks the resolved asset's visibility.
- **Untrusted content**: magic-byte sniffing plus stream probe for media containers, MIME allowlist, decode pixel cap and timeout, metadata stripping/EXIF orientation (when `MEDIA_STRIP_METADATA=true`; `false` opts out of sanitize re-encoding and preserves original image bytes), `X-Content-Type-Options: nosniff`, `Content-Disposition: attachment` for documents, CSP sandbox for documents. SVG uploads are rejected (`415 unsupported_media_type`) because SVG can carry script; no SVG is ever stored or served. SVG and GIF are hard-blocked even when
listed in `MEDIA_ALLOWED_MIME` (SVG can carry script; GIF is outside the
modern image policy).
- **ffmpeg/ffprobe work** runs through one adapter with argv arrays (no shell), a minimal subprocess environment (no service tokens or capability secrets), local-file protocol whitelist, selected stream indices, fixed thread caps, capped stderr tails, and context timeouts; timeouts/cancellation kill and wait for the child. The container already runs non-root with `cap_drop: ALL`, `no-new-privileges`, and a read-only root filesystem; transcode/poster work writes only to the media data directory.
- **No media signing secret exists.** Media holds only public JWKS material (and an optional introspection client secret). Private keys stay in auth.
- **Trust boundary:** one deployment is one trust domain. Media namespaces/references and capability scopes are caller-chosen labels within the deployment, not isolation between mutually untrusted web apps; use separate deployments for that. See [Deployment Identity](deployment-identity.md).
- **At-rest boundary:** private media is access-controlled, not encrypted at rest by the service. Service-owned runtime modes (`0770` dirs/`0660` files, process umask `007`) keep world bits off newly created paths; host/volume/backup encryption is the at-rest encryption boundary. See [Runtime permissions and at-rest boundary](#runtime-permissions-and-at-rest-boundary) and [backup-restore.md](backup-restore.md).
- Durable and scratch paths are token-unique under validated SHA-256/upload ids; derivative logical names come from the fixed allowlist and are stored with claim-token segments; no user-controlled path segment reaches the filesystem.

## Cloudflare limits

- Request bodies: 100 MB (Free/Pro), 200 MB (Business), up to 5 GB (Enterprise). Use the configured chunk size (8 MiB default, 32 MiB max) below the edge limit.
- Cacheable responses: 512 MB on Free/Pro/Business.
- Video and disproportionate large-file delivery are restricted by Cloudflare's terms for tunnel public hostnames; use a DNS-only hostname or private network route for large media.

## Host verification

Run on the operator/CI host after a coordinated cutover with no concurrent writes from another version: deploy the updated `web-deploy-env` submodule and consuming apps together (consumer clients and guards update runtime request/response shapes together; mixed versions are unsupported). Consumer-owned admin UI and E2E verification belongs in the consuming project's own docs.

1. **Current-shape reset / stop-all upload cutover:** stop app/capability issuance first (wait for app replicas zero), verify media has no active upload requests/replicas, then stop media; run the guarded reset for the `media` logical database (`deploy.sh --reset-schemas media` / `k3s/deploy.sh --reset-schemas media`), clear old/current scratch (`tmp/`), and for a blob-shape change clear the durable `data/` tree (destructive: wipes references, tags, and blobs). Start current media then current app together; there is no mixed protocol/schema. Verify containers healthy, `/healthz` returns `{"status":"ok"}`, the fresh PostgreSQL schema includes `assets.search_name`, `tags` (64-lowercase-hex id check, `(namespace, normalized_name)` uniqueness), `reference_tags`, `upload_sessions`/`upload_leases`/`upload_chunks`/`upload_byte_rates`/`pending_publications`, and `derivatives.published_path`/`staged_path` with live claim columns; verify the tag tables start empty, startup mount/rename/fsync/skew probes pass, and `GET /media/uploads` with `OPTIONS`/`PATCH` returns `405` with `Allow`. Only the current-shape schema and protocol run; no migration, backfill, or dual protocol.
2. **Tags:** through a consuming app BFF/admin API or direct service API in a non-production environment (never with the service token in a browser), create/get/rename/delete tags; verify normalization, full-folding reuse (`straße`/`STRASSE` returns the same tag with `200`, stable id/name/timestamps), stable ids, unified shapes/`referenceCount`, `GET /tags/:id`, idempotent delete-missing, rename conflicts still `409 tag_name_conflict`, stable error codes, and that literal punctuation such as commas, semicolons, and colons are accepted in tag create/rename. Verify reference writes use ID-only `tagIds` (`PUT /refs` absent preserves, `[]` clears, array replaces; `PUT .../tags` requires `tagIds` and rejects missing/null/non-array; invalid/cross-namespace IDs → `invalid_tag_id`; >32 distinct → `too_many_tags`); verify failed writes roll back atomically and reference routes never create tags.
3. **Reference search/filter:** tag a `library:` reference; search by folded/NFC filename (`assets.search_name`) and tag; filter by visibility and repeated `kind`; paginate with totals; verify display `originalName` is unchanged, strict malformed/repeated-parameter errors, present-empty rules, deterministic order, namespace-wide counts, and literal `instr` behavior for `%`, `_`, and `\`.
4. **Uploads/picker:** exercise upload and picker/reference flows through a consuming app or the service API: verify both asset insert paths derive `search_name`, strict same-visibility browse/upload, app-owned target reference writes clear tags (`tagIds: []`), picker/reference uploads apply optional freeform `tagIds` to the new library entry while the target reference remains untagged, idempotent finalize/reconciliation with exact tag IDs (including timeout readback), rollback/cleanup/orphan behavior, visibility isolation, and no cross-visibility exposure. Consumer-owned UI state and E2E flows are verified in the consuming project's own tests and docs.
5. **Liveness:** delete a tag membership, delete a tag, and delete a library reference; verify references/assets/liveness follow reference rules only, tag-only replacements leave reference/asset timestamps unchanged, other references keep assets live, and retention/GC behavior is unchanged.
6. **Privacy and exposure:** trigger success, expected validation failure, and forced failure; verify captured/operational logs contain no tag names, search text, or query strings, no service token reaches browser responses, no new public route exists (`/media/api/*` remains hidden; only existing media routes are exposed), and consumer BFF upload/finalize handlers enforce admin, same-origin, and bounded inputs.
7. **Backup/restore:** verify online backup takes a media hold, includes the current-shape PostgreSQL dump/base and `data/` only (never scratch `tmp/`), reconcile reports clean after same-shape offline restore, and drift requires operator sign-off. Verify restore is offline data-only (deployment stays down, no service start/redeploy/seed), clears restored scratch, and fails closed on any missing/drifted file. Exercise `backup-hold` expiry/multi-hold/timeout, `reconcile --report` size/hash/missing/orphan detection, and the A13a no-start contract.

## Development

```bash
cd services/media-server
DATABASE_URL=postgres://media_app:<password>@localhost:5432/media?sslmode=disable \
  MEDIA_DATA_DIR=./data/media/data MEDIA_TMP_DIR=./data/media/tmp \
  GOWORK=off go run ./cmd/server   # or build and run ./server
gofmt -l .
GOWORK=off go vet ./...
GOWORK=off go test -race ./...          # unit tests; PostgreSQL tests skip without TEST_DATABASE_URL
TEST_DATABASE_URL=postgres://... GOWORK=off go test -race ./...  # full store/HTTP integration
```

The image pipeline needs libvips headers at build time (`pkg-config --modversion vips`) and the libvips shared library plus the libheif AV1 encoder plugin (`libheif-plugin-aomenc`) at runtime for AVIF output. Video and audio need `ffmpeg` and `ffprobe` on `PATH` (Debian 13 ffmpeg 7.1.6 provides the required encoders/muxers/filters); the media runtime image installs them, and the shared development base includes them so local `GOWORK=off go test -race ./...` runs the real transcode integration tests. When tools are absent, affected ingest/transforms return typed `503 *_pipeline_unavailable` errors and the corresponding worker class stays disabled.

Before tuning limits, consumer projects should run a load test that matches their expected concurrency and file sizes. This repository does not ship a load-test script; the service's counters and `GET /media/api/v1/stats` are the observability inputs.
