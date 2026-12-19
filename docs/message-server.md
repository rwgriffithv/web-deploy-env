# Message Server

The message service (`message-server/`) owns an application-neutral inbox,
outbox, optional email forwarding, and the durable verification/forwarding email
queue. It is a Go 1.27.5 service with SQLite (`modernc.org/sqlite`) and verifies
capabilities with `go-authkit`.

The service is **backend-only**. It has no Caddy proxy route and no host port:
`/message/*` returns 404 at the edge, there are no CORS headers, and no browser
client ships. The app BFF or another backend caller on the `backend` network
calls it with short-lived capabilities or the shared `MESSAGE_API_TOKEN`.
The deployment seed registers the service's three capability purposes in auth
(`message_read`, `message_send`, `message_address`). The parent app provides the
user and admin UI in [`docs/features/messages.md`](../../docs/features/messages.md);
this service has no separate UI behavior. The app builds verification links
from its canonical `APP_ORIGIN`, which must be listed in
`MESSAGE_EMAIL_ALLOWED_ORIGINS` when SMTP is enabled.

## Storage and schema

Compose mounts `${HOST_MESSAGE_DATA_DIR:-./data/message}` at
`/app/data/message`; the service opens `/app/data/message/db/message.db` with
WAL, `synchronous=NORMAL`, foreign keys on, a busy timeout, and a single writer
connection. `MESSAGE_DATA_DIR` and `MESSAGE_DB_PATH` override the container
paths for local runs.

Schema version 1 is fresh-data only: `PRAGMA user_version` must be `0` on an
empty database (the service creates the current schema) or exactly `1` with the
exact expected table set. Any other version, legacy table, or stray table is a
hard startup error with no runtime migration. Back up or wipe
`HOST_MESSAGE_DATA_DIR` before deploying a revision with a different schema.

Core tables:

- `messages` — immutable message content; `(source_app, sender_principal,
  idempotency_key)` is unique and `request_hash` stores the canonical hash.
- `deliveries` — one per recipient `auth_sub` and message, with inbox state
  `unread`, `read`, or `archived`, plus soft-delete and update timestamps.
- `email_jobs` — unified durable queue for `verification` and `forward` email,
  with sanitized state, attempts, backoff, lease, claim token, and error code.
- `email_addresses` — per-`auth_sub` forwarding address, verification hash and
  expiry, and verified/cooldown timestamps. There is no global address
  uniqueness.
- `email_preferences` — per-`auth_sub` forwarding toggle.
- `idempotency_tombstones` — `(source_app, sender_principal,
  idempotency_key)` with the original `request_hash`, message id, and expiry
  recorded after a purged message.
- `settings` — first-boot settings seeds; the database is authoritative after
  first boot.

The schema and API use `auth_sub` (`authSub`), `recipient_auth_sub`
(`recipientAuthSub`), `sender_auth_sub` (`senderAuthSub`), and
`sender_principal` (`senderPrincipal`). The JWT subject claim remains `sub`
(`user:<auth_sub>`); the service stores the part after `user:` as `auth_sub`.

## Exposure and credentials

Class: **backend-only** per [`service-exposure.md`](service-exposure.md). There
is no Caddy route: `templates/Caddyfile` explicitly answers `/message/*` with
404, matching `/auth/*`.

| Credential | Header | Routes | Behavior |
|---|---|---|---|
| None | — | `GET /healthz` | Liveness and SQLite check; exempt from rate limits |
| Service token | `Authorization: Bearer <MESSAGE_API_TOKEN>` | contract, service sends, admin stats/settings/retry/GC | Compared in constant time (`crypto/hmac`). Missing/bad token returns `401 unauthorized`; unset `MESSAGE_API_TOKEN` returns `503 api_token_not_configured` |
| `message_read` capability | `Authorization: Capability <jwt>` | inbox list/item/state/delete, outbox list/item | Claim `box`: `inbox`, `outbox`, or `both`; each operation checks the narrowing claim |
| `message_send` capability | `Authorization: Capability <jwt>` | `POST /messages` | Claim `max_recipients` integer 1–100; recipients beyond the claim return `403 capability_scope` |
| `message_address` capability | `Authorization: Capability <jwt>` | addresses, confirm, preferences | Claim `action: "manage"` |

Capabilities are minted by the auth service for audience `message` with purpose
`message_*`; the service verifies signature, issuer, audience, purpose, time
window (with clock skew), JOSE `typ`, and purpose claim schema. The caller's
`source_app` comes from the verified `client_id` (or the required `sourceApp`
field for service sends), never from a client-supplied identity header.

Credentials are never interchangeable: a service token on a capability route
returns `401 capability_required`, and a capability on a service route returns
`401 unauthorized`. Auth unavailability fails closed with
`503 auth_unavailable`; malformed or wrong-purpose tokens return
`401 invalid_capability`. There is no service-token fallback for user routes.

No client-IP header is read (`CF-Connecting-IP`, `X-Client-IP`, and
`X-Forwarded-For` are ignored). Rate limits key on the verified principal
(`user:<auth_sub>` or `service:<source_app>`), mirroring the speech service's
identity-keyed limits. Every response carries `Cache-Control: no-store` and
`Content-Type: application/json; charset=utf-8`; no CORS headers are set.

## API routes

Prefix `/message/api/v1`. Every response body is a named struct encoded to
JSON; errors are `{"error":"code"}`. Request bodies require
`application/json` (`415 unsupported_media_type`), are limited to 1 MiB by
`http.MaxBytesReader` (`413 payload_too_large`), and must decode as exactly one
JSON object with unknown/trailing fields rejected (`400 invalid_json_body` for
syntax/type/trailing errors; `400 invalid_request` for field validation). The
HTTP server sets `ReadHeaderTimeout` 10 s, `ReadTimeout` 15 s, `WriteTimeout`
15 s, and `IdleTimeout` 5 s.

| Method | Route | Credential | Purpose |
|---|---|---|---|
| GET | `/healthz` | none | Liveness and database check |
| GET | `/message/api/v1/capability-contract` | service | Purpose schemas for the deployment seed |
| POST | `/message/api/v1/messages` | `message_send` | Send to 1–100 recipients as the subject |
| GET | `/message/api/v1/inbox` | `message_read` | Cursor list; `state=active` (default), `archived`, or `all`; `limit` 1–50 |
| GET | `/message/api/v1/inbox/{id}` | `message_read` | One delivery with message body/data |
| PATCH | `/message/api/v1/inbox/{id}` | `message_read` | Transition to `read`, `unread`, or `archived` |
| DELETE | `/message/api/v1/inbox/{id}` | `message_read` | Soft delete a delivery |
| GET | `/message/api/v1/outbox` | `message_read` | Messages sent by the subject; cursor list, `limit` 1–50 |
| GET | `/message/api/v1/outbox/{id}` | `message_read` | One sent message with delivery and email-job states |
| GET | `/message/api/v1/addresses` | `message_address` | Current address, verified flag, and forwarding preference |
| PUT | `/message/api/v1/addresses` | `message_address` | Set address and enqueue verification email |
| POST | `/message/api/v1/addresses/confirm` | `message_address` | Confirm a one-time token |
| DELETE | `/message/api/v1/addresses` | `message_address` | Remove the address (preference remains) |
| PATCH | `/message/api/v1/preferences` | `message_address` | Toggle `forwardToEmail` |
| POST | `/message/api/v1/service/messages` | service | System/admin message send (requires `sourceApp`) |
| GET | `/message/api/v1/admin/stats` | service | Uptime, counters, storage counts, email-job states |
| GET/PATCH | `/message/api/v1/admin/settings` | service | Read definitions/values or update settings |
| POST | `/message/api/v1/admin/email/{job_id}/retry` | service | Requeue a failed email job (resets attempts/error/backoff) |
| POST | `/message/api/v1/admin/maintenance/gc` | service | Run one retention pass |

Unknown routes and unsupported methods return `404 not_found`. A resource
owned by another subject and a missing resource return the same
`404 not_found`.

### Send request and canonical hash

`POST /messages` (and `/service/messages`) accepts:

```json
{
  "recipients": ["alice"],
  "kind": "qa_reply",
  "subject": "Your question was answered",
  "body": "An admin replied in the app.",
  "data": {"threadId": "42"},
  "actionUrl": "https://app.example/threads/42",
  "sourceRef": "thread-42",
  "idempotencyKey": "qa-reply-thread-42-msg-7",
  "forwardToEmail": true,
  "sourceApp": "system"
}
```

- `recipients`: 1–100 unique non-empty `auth_sub` values, 1–128 visible
  characters each; duplicates return `400 invalid_request`; order does not
  affect the hash.
- `kind`: `^[a-z][a-z0-9_-]{0,31}$`.
- `subject`: 1–200 code points; `body`: 1–65536 code points (valid UTF-8).
- `data`: optional JSON object, canonicalized with sorted keys; 16 KiB encoded
  limit.
- `actionUrl`: optional absolute `http(s)` URL up to 2048 code points, no
  credentials; `sourceRef`: optional up to 128 code points.
- `idempotencyKey`: 8–128 visible characters.
- `forwardToEmail`: optional boolean (default false).
- `sourceApp`: required for service sends; rejected on capability sends (the
  verified capability's `client_id` is used).

Canonical request hash: `sha256("v1:" + canonicalJSON)` over the fixed field
list `recipients` (sorted), `kind`, `subject`, `body`, `data` (canonical JSON;
omitted when absent/`null`), `actionUrl` (omitted when empty), `sourceRef`
(omitted when empty), and `forwardToEmail` (boolean). The hash excludes
`idempotencyKey`, `sourceApp`, and `senderPrincipal`; those form the namespace
`(source_app, sender_principal, idempotency_key)`. Strings compare by exact code
points (no Unicode normalization).

A repeated send in the same namespace with the same hash returns `200` with
`idempotentReplay: true` and the original message plus deliveries in stored
order; a different hash returns `409 idempotency_conflict` with no message or
delivery data. A concurrent unique violation re-reads the existing row or
tombstone and never becomes a 500.

Success status is `201` (new) or `200` (replay):
`{message, deliveries, idempotentReplay}`.

### Inbox state machine

- `unread -> read` sets `readAt`; `unread -> archived` sets `archivedAt`;
  `unread -> unread` is `409 invalid_state`.
- `read -> unread` clears `readAt`; `read -> archived` sets `archivedAt` and
  keeps `readAt`; `read -> read` is invalid.
- `archived -> read` clears `archivedAt` and sets `readAt` if absent;
  `archived -> unread` clears both; `archived -> archived` is invalid.
- Soft delete sets `deletedAt` and hides the delivery from reads and lists;
  deleting an already-deleted, missing, or other-subject delivery returns
  `404 not_found`.

### Error codes

| Code | HTTP | Trigger |
|---|---|---|
| `invalid_request` | 400 | Bad field value, duplicate recipient, bad URL, extra `sourceApp` on capability send |
| `invalid_json_body` | 400 | Malformed JSON, non-object, trailing data, unknown field, wrong type |
| `invalid_cursor` | 400 | Malformed, unknown, or oversized page cursor |
| `invalid_verification` | 400 | Expired, invalid, or reused verification token |
| `invalid_state` | 409 | Illegal inbox transition |
| `invalid_email_state` | 409 | Admin retry from a non-`failed` job |
| `invalid_setting` | 400 | Unknown, out-of-range, or invalid admin setting |
| `unauthorized` | 401 | Missing/bad service token |
| `capability_required` | 401 | Missing capability header |
| `invalid_capability` | 401 | Malformed/expired/wrong-purpose capability or bad claims |
| `capability_scope` | 403 | Valid capability without the needed claim or recipient count above `max_recipients` |
| `not_found` | 404 | Missing or unauthorized resource, unknown route/method |
| `idempotency_conflict` | 409 | Same namespace/key with a different canonical request |
| `idempotency_expired` | 410 | Live tombstone with the same key/hash after the message was purged |
| `email_disabled` | 409 | Address write while SMTP is not configured |
| `rate_limited` | 429 | Any rate-limit bucket or verification resend cooldown |
| `payload_too_large` | 413 | Request body over 1 MiB |
| `unsupported_media_type` | 415 | Missing or non-JSON content type |
| `auth_unavailable` | 503 | Capability verifier cannot reach auth |
| `api_token_not_configured` | 503 | Service-token route while `MESSAGE_API_TOKEN` is unset |
| `internal_error` | 500 | Unexpected failure |

Bucket refusals include `RateLimit-Limit`, `RateLimit-Remaining`,
`RateLimit-Reset`, and `Retry-After` (minimum 1 s). The verification resend
cooldown returns `429 rate_limited` with `Retry-After` but no limiter bucket
headers.

### Rate limits

The in-memory fixed-window limiter (single instance, reset on restart) is keyed
by rate class plus verified principal and never by client IP. Entries are
bounded by `rate_limit_max_entries` with expiry sweep and eviction. Every
limited route sets `RateLimit-Limit`, `RateLimit-Remaining`, and
`RateLimit-Reset`; refusals return `429 rate_limited`, `Retry-After`, and
increment the `rateLimited` counter in `/admin/stats`. `/healthz` is exempt.

| Class | Setting (default) | Routes / key |
|---|---|---|
| `send` | `rate_limit_send` (30/window) | Capability and service sends, keyed per principal |
| `send_global` | `rate_limit_send_global` (300/window) | Shared by all sends; each send consults both send buckets |
| `read` | `rate_limit_read` (120/window) | Inbox/outbox reads, state updates, soft delete |
| `address` | `rate_limit_address` (10/window) | Address PUT/DELETE/confirm and preference PATCH |
| `gc` | `rate_limit_gc` (2/window) | Admin GC route, keyed by service principal |
| `settings_write` | `rate_limit_settings_write` (10/window) | Admin settings PATCH, keyed by service principal |

`RateLimit-Reset` is seconds until the current window resets. Allowed sends
advertise the per-principal bucket. A send checks the per-principal bucket
first and only an allowed send consumes the shared `send_global` bucket; a
refusal advertises whichever bucket refused, so a per-principal refusal does
not consume global capacity. Verification resend cooldown
(`verification_resend_cooldown_seconds`, default 60) returns `429 rate_limited`
with `Retry-After` based on `last_verification_at` and no limiter bucket
headers.

## Email forwarding

Forwarding is optional: a subject can use inbox/outbox with no address and
forwarding off. The service owns the address and preference; apps never assert
"verified".

### Verification flow

1. `PUT /addresses {address, verificationUrl}` validates the bare email
   address and absolute http(s) verification URL (no credentials, length
   bounded). It rejects when SMTP is not configured (`409 email_disabled`
   without changing an existing address), enforces the resend cooldown, stores
   the address unverified, and enqueues a `verification` job in the same
   transaction. Replacing an address resets verification and marks older
   pending verification jobs `skipped` (`address_changed`).
2. The worker sends a one-time link: the URL is built with `net/url` from the
   app-supplied base with `token` set, preserving an existing query. The token
   is 32 random bytes, base64url encoded; only its SHA-256 hex digest is stored,
   and it expires in 1 hour. The verification link origin is supplied by the
   app from its canonical `APP_ORIGIN` and must match
   `MESSAGE_EMAIL_ALLOWED_ORIGINS` (the configured app origin allowlist).
3. `POST /addresses/confirm {token}` performs one conditional update matching
   `(auth_sub = caller, verification_hash = sha256(token), expires_at > now)`,
   sets `verifiedAt`, and clears the hash/expiry. Expired, invalid, reused, or
   cross-subject tokens return `400 invalid_verification`. Concurrent
   confirmation succeeds exactly once.
4. Forwarding remains off until `PATCH /preferences {forwardToEmail: true}`.

### Sender and SMTP configuration

SMTP is configured only in `.env.message` (see
[`templates/.env.message.example`](../templates/.env.message.example)):
`MESSAGE_SMTP_HOST`, `MESSAGE_SMTP_PORT` (default 587), `MESSAGE_SMTP_FROM`
(required when host set), optional `MESSAGE_SMTP_USERNAME`/`_PASSWORD` (must be
set together), `MESSAGE_SMTP_TLS` (`starttls` default, `implicit`, or `none`),
and `MESSAGE_EMAIL_ALLOWED_ORIGINS` (required when SMTP is enabled). When
`MESSAGE_SMTP_HOST` is empty, all email features are disabled: address writes
return `email_disabled`, and a requested forward is recorded as a `skipped`
job (`email_disabled`) while the inbox delivery still succeeds.

`tls: none` is allowed only for loopback or private relays and only with SMTP
authentication disabled, so credentials never cross a cleartext connection.
Certificate verification is always on. The stdlib SMTP sender bounds dial,
TLS handshake, and every SMTP read/write with a 30 s send deadline; a shorter
caller deadline still wins. Messages are text/plain only; verification mail is
generated locally; caller
HTML is never accepted. Headers are built with `net/mail`/`mime` encoding,
CR/LF injection is rejected, and `Message-ID` is stable per email job
(`<job-id@from-domain>`) for receiver-side dedupe.

### Durable queue and worker

- Forward jobs are enqueued in the same SQLite transaction as the inbox
  delivery. Verification jobs are enqueued in the address PUT transaction.
- The worker claims one due `pending` job per write transaction (`BEGIN
  IMMEDIATE`) with a 120 s lease and a fresh random `claim_token`; `attempts`
  increments at claim. Sending happens outside any transaction.
- Expired `sending` leases are reclaimed at worker startup and on each tick.
  Claim results are recorded with a compare-and-swap on the claim token; a
  stale worker's completion/failure is discarded.
- Transient failures (SMTP 4xx/network/timeout/TLS) retry with exponential
  backoff and jitter (`email_max_attempts`, `email_backoff_base_seconds`,
  `email_backoff_max_seconds`); permanent failures (SMTP 5xx, invalid address)
  fail immediately. State and sanitized error codes (`smtp_550`, `timeout`,
  `tls_error`, `auth_error`, `network_error`, `invalid_email`, `invalid_job`)
  are recorded; payloads, addresses, URLs, and tokens are never logged.
- Pending jobs are validated at claim time against current state. A forward
  job is skipped when email is disabled, the address changed or is missing or
  unverified, or forwarding is disabled; skipped reasons are
  `email_disabled`, `address_changed`, `no_verified_address`, and
  `forwarding_disabled`. Verification jobs are skipped when the address was
  replaced/removed, already verified, or the stored verification link expired
  (`address_changed`). The inbox delivery always remains.
- Global (`email_global_per_minute`, default 60) and per-recipient
  (`email_per_recipient_per_hour`, default 20) send caps are independent of the
  HTTP limiter; capped jobs stay pending for a later tick.
- Admin retry is allowed only from `failed` and resets attempts, backoff, error
  state, and lease fields to `pending`.
- Delivery is at-least-once: a crash after relay acceptance but before the
  `sent` write may resend on reclaim; the stable `Message-ID` is the dedupe
  aid. Async bounces are not processed in v1; remove an address through the
  API when needed.

Deliverability requires the operator to configure SPF, DKIM, and DMARC for the
authenticated `From` domain at the DNS provider and test with a real mailbox.
The `From` domain must be authorized by the relay.

## Settings and retention

First-boot settings seeds come from `MESSAGE_*` variables in `.env.message`
(see the example file for all 19 names); afterwards the `settings` table is
authoritative and changes go through `GET/PATCH /admin/settings` or the future
admin UI. Seed and stored values are validated before any row is written;
out-of-range integers clamp to the definition range. Definitions:

| Key | Default | Range | Meaning |
|---|---|---|---|
| `rate_limit_send` | 30 | 1–100000 | Per-principal send class per window |
| `rate_limit_send_global` | 300 | 1–100000 | Shared send class per window |
| `rate_limit_read` | 120 | 1–100000 | Read class per principal per window |
| `rate_limit_address` | 10 | 1–10000 | Address class per principal per window |
| `rate_limit_gc` | 2 | 1–1000 | Admin GC runs per service principal per window |
| `rate_limit_settings_write` | 10 | 1–1000 | Settings PATCH per service principal per window |
| `rate_limit_window_seconds` | 60 | 1–3600 | Fixed window length |
| `rate_limit_max_entries` | 10000 | 100–1000000 | Tracked limiter buckets |
| `soft_delete_retention_days` | 90 | 1–3650 | Purge soft-deleted deliveries after this age |
| `delivery_max_age_days` | 0 | 0–3650 | Purge all deliveries older than this; `0` disables |
| `idempotency_tombstone_days` | 30 | 0–3650 | Tombstone lifetime after message purge |
| `email_job_retention_days` | 30 | 1–3650 | Delete terminal email jobs older than this |
| `gc_interval_hours` | 24 | 0–720 | Periodic GC interval; `0` disables only the periodic loop |
| `verification_resend_cooldown_seconds` | 60 | 0–3600 | Minimum seconds between address PUT resends |
| `email_max_attempts` | 5 | 1–20 | Maximum send attempts before failed |
| `email_backoff_base_seconds` | 30 | 1–3600 | Retry backoff base |
| `email_backoff_max_seconds` | 3600 | 1–86400 | Retry backoff cap |
| `email_global_per_minute` | 60 | 1–100000 | Worker global send cap per minute |
| `email_per_recipient_per_hour` | 20 | 1–100000 | Worker cap per `auth_sub` per hour |

### GC rules

`POST /admin/maintenance/gc` runs one pass on demand; `gc_interval_hours`
drives the periodic loop (default 24 h, checked each minute, first due
immediately at startup). Passes use short batched transactions:

- Deliveries soft-deleted at least `soft_delete_retention_days` ago, or all
  deliveries older than `delivery_max_age_days` when that setting is `> 0`, are
  purged. A delivery with a `pending` or `sending` email job is skipped until a
  later pass; `sent`/`failed`/`skipped` jobs are deleted with the delivery.
- When the last delivery of a message is purged, the message row is deleted and
  a tombstone `(source_app, sender_principal, idempotency_key)` is written with
  the request hash, message id, `purged_at`, and `expires_at = now +
  idempotency_tombstone_days`.
- Tombstones past `expires_at` are deleted by GC; after that a new send with
  the same key is allowed. A live tombstone with the same hash returns
  `410 idempotency_expired`; with a different hash `409 idempotency_conflict`.
- Terminal email jobs older than `email_job_retention_days` are deleted;
  `pending` and `sending` rows are never deleted.
- Expired verification hashes are cleared while the unverified address row is
  kept (`verification_expires_at <= now`). `verification_resend_cooldown_seconds`
  still governs resends.

### Backups and retention limits

`backup.sh` copies the whole `HOST_MESSAGE_DATA_DIR` SQLite database with
`sqlite3 .backup` when available, and `restore.sh` restores and integrity-checks
it. Purged rows disappear from the live database only; **backups retain message
bodies, recipients, addresses, and email jobs until `BACKUP_ROTATION_KEEP`
rotates them out**, and off-host copies remain until their own retention
expires. Choose retention windows and backup rotation accordingly. Tombstones
also retain only keys/hashes, not message content, and expire by GC.

## Failure modes

| Condition | Behavior |
|---|---|
| Auth service unreachable | Capability routes return `503 auth_unavailable`; service-token routes and `/healthz` remain available; verifier retries issuer discovery after a short cooldown |
| `MESSAGE_API_TOKEN` unset | Service-token routes return `503 api_token_not_configured`; capability routes work |
| SQLite unavailable at `/healthz` | `503 {"status":"unavailable"}`; startup fails on schema mismatch |
| SMTP not configured | Address writes return `409 email_disabled`; forward requests become skipped jobs; inbox works |
| SMTP transient outage | Jobs retry with backoff up to `email_max_attempts`, then fail; admin retry requeues |
| SMTP permanent rejection | Job fails with sanitized `smtp_NNN`; admin retry available |
| Worker process crashes | Sending leases expire after 120 s and are reclaimed; stale results are discarded by claim-token CAS; at-least-once delivery |
| Oversized/malformed request | `413 payload_too_large`, `415 unsupported_media_type`, or `400 invalid_json_body` before domain writes |
| Rate limit hit | `429 rate_limited` with `RateLimit-*`/`Retry-After`; body unchanged |
| Graceful shutdown | HTTP server drains (10 s), worker stops claiming and finishes the in-flight send within its 35 s operation bound (30 s SMTP cap), maintenance loop stops (5 s), database closes; Compose allows a 60 s stop grace period |

## Host verification

Local checks (run from `message-server/`):

```bash
gofmt -l .
go vet ./...
staticcheck ./...
go test -race -count=1 ./...
go build ./...
```

Host checks with Docker and a configured `.env` / `.env.message`:

1. Start with `./deploy.sh`; confirm `docker compose ps message` is healthy and
   `./data/message/db/message.db` exists.
2. Send a service message via the app container on the backend network, then
   read the outbox with a `message_read` capability; replay the same
   `idempotencyKey` for `200` and change the body for `409`.
3. Page the inbox with cursor/limit and confirm every delivery appears once.
4. With real SMTP and a signed-in app flow, PUT an address, confirm the token,
   enable the preference, send with `forwardToEmail: true`, verify the email and
   `email_jobs.state=sent`, and confirm logs contain no payload/address/token.
5. Point SMTP at a failing relay and exercise retry/backoff/permanent failure
   and admin retry; restart the stack to verify lease reclaim and persistence.
6. Run `./backup.sh`, stop, `./restore.sh`, start, and confirm inbox, address,
   and job rows restored.
7. Verify the edge boundary: `curl https://$DOMAIN/message/api/v1/admin/stats`
   returns 404 and no CORS headers appear on any response.

Local development cannot run Docker image builds; the operator runs host checks
on the host.
