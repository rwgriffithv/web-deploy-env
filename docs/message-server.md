# Message Server

The message service (`message-server/`) owns an application-neutral inbox,
outbox, durable groups, threads, optional email forwarding, and the durable
verification/forwarding email queue. It is a Go 1.27.5 service with SQLite
(`modernc.org/sqlite`) and verifies capabilities with `go-authkit`.

The service is **backend-only**. It has no Caddy proxy route and no host port:
`/message/*` returns 404 at the edge, there are no CORS headers, and no browser
client ships. The app BFF or another backend caller on the `backend` network
calls it with short-lived capabilities or the shared `MESSAGE_API_TOKEN`.
The deployment seed registers the service's four capability purposes in auth
(`message_read`, `message_send`, `message_address`,
`message_group_manage`) under contract version **2**. The parent app provides
the user and admin UI in [`docs/features/messages.md`](../../docs/features/messages.md);
this service has no separate UI behavior. The app builds verification links
from its canonical `APP_ORIGIN`, which must be listed in
`MESSAGE_EMAIL_ALLOWED_ORIGINS` when SMTP is enabled.

## Quick Start

From `message-server/` in this repository:

```bash
go test ./...
go build ./...
```

The service runs as part of the deployment described in the repository
[`README.md`](../README.md); host checks are listed under
[Host verification](#host-verification).

## Storage and schema

Compose mounts `${HOST_MESSAGE_DATA_DIR:-./data/message}` at
`/app/data/message`; the service opens `/app/data/message/db/message.db` with
WAL, `synchronous=NORMAL`, foreign keys on, a busy timeout, and a single writer
connection (`_txlock=immediate`, `SetMaxOpenConns(1)`). `MESSAGE_DATA_DIR` and
`MESSAGE_DB_PATH` override the container paths for local runs.

Schema version 1 is fresh-data only: `PRAGMA user_version` must be `0` on an
empty database (the service creates the current schema) or exactly `1` with
the exact expected **12-table** set and exact table/index definitions (columns,
types, constraints, checks, foreign keys with delete actions, unique and partial
indexes, and timestamps). Any other version, legacy table, stray table, or
mutated table/index definition is a hard startup error with no runtime
migration and no writes; the error tells the operator to back up and recreate
the message data directory. Back up or wipe `HOST_MESSAGE_DATA_DIR` before
deploying a revision with a different schema.

Core tables:

- `messages` — immutable logical message content; `(source_app,
  sender_principal, idempotency_key)` is unique and `request_hash` stores the
  canonical hash. Optional `group_id`, `thread_id`, and `reply_to_message_id`
  scope conversation messages; `forward_to_email` and `recipient_limit`
  (1–1,000,000) are internal columns. Only the optional group/thread/reply
  identifiers appear on `Message` JSON, and direct messages omit them.
- `deliveries` — one per recipient `auth_sub` and message, with inbox state
  `unread`, `read`, or `archived`, plus soft-delete and update timestamps.
  Includes fan-out ordering and bounded-summary indexes.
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
- `groups` — durable audience: label, `kind` (`list`/`room`), `post_policy`
  (`members`/`owners`), `member_visibility` (`members`/`owners`),
  `member_limit`, post-increment `membership_version`, creator, timestamps,
  and soft-delete `deleted_at`; unique `(source_app, label)`.
- `group_memberships` — versioned membership intervals keyed by
  `(group_id, auth_sub, added_version)`; one active interval per
  `(group_id, auth_sub)` (`removed_version IS NULL`), role `owner`/`member`,
  and snapshot index `(group_id, auth_sub, added_version, removed_version)`.
- `threads` — durable group-bound or standalone thread: `source_app`, optional
  `group_id`, optional `label`, `root_message_id` (unique partial index when
  non-null), creator, timestamps. Root attachment sets `messages.thread_id` in
  the same transaction.
- `thread_members` — standalone thread participant set keyed by
  `(thread_id, auth_sub)` with `added_at`/`added_by_auth_sub`.
- `fanout_jobs` — one durable snapshot job per async conversation message:
  `message_id`, `group_id`, `membership_version`, `cursor_auth_sub`,
  `target_count`, `delivered_count`, `state`
  (`pending`/`sending`/`complete`/`failed`), `attempts`, backoff, lease, claim
  token, error, failure/completion timestamps.

The schema and API use `auth_sub` (`authSub`), `recipient_auth_sub`
(`recipientAuthSub`), `sender_auth_sub` (`senderAuthSub`), and
`sender_principal` (`senderPrincipal`). The JWT subject claim remains `sub`
(`user:<auth_sub>`); the service stores the part after `user:` as `auth_sub`.
Group `label`/thread label tokens are lowercase `^[a-z][a-z0-9._-]{0,63}$`.

## Exposure and credentials

Class: **backend-only** per [`service-exposure.md`](service-exposure.md). There
is no Caddy route: `templates/Caddyfile` explicitly answers `/message/*` with
404, matching `/auth/*`.

| Credential | Header | Routes | Behavior |
|---|---|---|---|
| None | — | `GET /healthz` | Liveness and SQLite check; exempt from rate limits |
| Service token | `Authorization: Bearer <MESSAGE_API_TOKEN>` | contract, service sends, admin stats/settings/retry/GC, admin fanout list/retry | Compared in constant time (`crypto/hmac`). Missing/bad token returns `401 unauthorized`; unset `MESSAGE_API_TOKEN` returns `503 api_token_not_configured` |
| `message_read` capability | `Authorization: Capability <jwt>` | inbox/outbox list/item/state/delete; group/thread reads, message lists, member/participant directories | Required `box`: `inbox`, `outbox`, `both`, or `none`; optional `group_scope`: `member` or `all`. Direct mailbox routes require a box grant; group/thread read routes require `group_scope` and apply the access matrix below |
| `message_send` capability | `Authorization: Capability <jwt>` | `POST /messages`, `POST /groups/{id}/messages`, `POST /threads`, `POST /threads/{id}/messages` | Required `max_recipients` integer 1–1,000,000. Direct sends retain the 1–100 request schema; conversation sends use the uniform delivery budget and runtime sync/admission caps |
| `message_address` capability | `Authorization: Capability <jwt>` | addresses, confirm, preferences | Required `action: "manage"` (exact existing schema) |
| `message_group_manage` capability | `Authorization: Capability <jwt>` | group create/patch/delete, membership batch, role update | Required `scope` (`owned`/`all`) and `max_members` integer 1–1,000,000 |

Capabilities are minted by the auth service for audience `message` with purpose
`message_*`; the service verifies signature, issuer, audience, purpose, time
window (with clock skew), JOSE `typ`, and purpose claim schema. The caller's
`source_app` comes from the verified `client_id` (or the required `sourceApp`
field for service sends), never from a client-supplied identity header. All
group/thread reads and writes are additionally scoped to the verified
`source_app`; a group or thread from another app behaves as missing
(`404 not_found`). `scope=owned` group management requires owner role;
`scope=all` allows any group in the caller's `source_app`.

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

### Purpose registration

The deployment seed registers the four purposes below in auth on first
deployment. This is a pre-release system with no existing deployments, so there
is no version transition, compatibility shim, or rollback path for stored
purpose definitions: if a definition changes, reset the auth data and redeploy
the service, app, and seed together. The current definitions are:

- `message_read`: required `box` enum `["inbox","outbox","both","none"]`;
  optional `group_scope` enum `["member","all"]`; TTL 600/3600; 6,000
  mints/min.
- `message_send`: required `max_recipients` integer 1–1,000,000; TTL 900/3600;
  600 mints/min.
- `message_address`: `action: "manage"`; TTL 600/3600; 600 mints/min.
- `message_group_manage`: required `scope` enum `["owned","all"]`, required
  `max_members` integer 1–1,000,000; TTL 900/3600; 600 mints/min.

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
| GET | `/message/api/v1/capability-contract` | service | Versioned purpose schemas for the deployment seed |
| POST | `/message/api/v1/messages` | `message_send` | Direct send to 1–100 recipients as the subject |
| GET | `/message/api/v1/inbox` | `message_read` | Cursor list; `state=active` (default), `archived`, or `all`; `limit` 1–50 |
| GET | `/message/api/v1/inbox/{id}` | `message_read` | One delivery with message body/data |
| PATCH | `/message/api/v1/inbox/{id}` | `message_read` | Transition to `read`, `unread`, or `archived` |
| DELETE | `/message/api/v1/inbox/{id}` | `message_read` | Soft delete a delivery |
| GET | `/message/api/v1/outbox` | `message_read` | Messages sent by the subject; cursor list, `limit` 1–50 |
| GET | `/message/api/v1/outbox/{id}` | `message_read` | One sent message with paginated deliveries/email jobs, metadata, summaries, and fan-out state |
| GET/POST | `/message/api/v1/groups` | `message_read` (`group_scope`) / `message_group_manage` | List visible groups / create or idempotently get a group |
| GET/PATCH/DELETE | `/message/api/v1/groups/{id}` | `message_read` (`group_scope`) / `message_group_manage` / `message_group_manage` | Group metadata / patch `postPolicy`/`memberLimit` / soft delete |
| GET/POST | `/message/api/v1/groups/{id}/members` | `message_read` (`group_scope`) / `message_group_manage` | Member directory / atomic membership batch |
| PATCH | `/message/api/v1/groups/{id}/members/{auth_sub}` | `message_group_manage` | Set member role `owner`/`member` |
| GET | `/message/api/v1/groups/{id}/messages` | `message_read` (`group_scope`) | Delivery-filtered group message page |
| POST | `/message/api/v1/groups/{id}/messages` | `message_send` | Group top-level message or thread start (async fan-out) |
| POST | `/message/api/v1/threads` | `message_send` | Create standalone thread or attach a thread to an existing visible message |
| GET | `/message/api/v1/threads/{id}` | `message_read` (`group_scope`) | Thread metadata |
| GET/POST | `/message/api/v1/threads/{id}/messages` | `message_read` (`group_scope`) / `message_send` | Delivery-filtered thread message page / reply |
| GET | `/message/api/v1/threads/{id}/participants` | `message_read` (`group_scope`) | Standalone thread participant directory; group-bound returns `400 invalid_request` |
| GET | `/message/api/v1/addresses` | `message_address` | Current address, verified flag, and forwarding preference |
| PUT | `/message/api/v1/addresses` | `message_address` | Set address and enqueue verification email |
| POST | `/message/api/v1/addresses/confirm` | `message_address` | Confirm a one-time token |
| DELETE | `/message/api/v1/addresses` | `message_address` | Remove the address (preference remains) |
| PATCH | `/message/api/v1/preferences` | `message_address` | Toggle `forwardToEmail` |
| POST | `/message/api/v1/service/messages` | service | System/admin direct message send (requires `sourceApp`) |
| GET | `/message/api/v1/admin/stats` | service | Uptime, counters, storage counts, email-job states |
| GET/PATCH | `/message/api/v1/admin/settings` | service | Read definitions/values or update settings |
| POST | `/message/api/v1/admin/email/{job_id}/retry` | service | Requeue a failed email job (resets attempts/error/backoff) |
| GET | `/message/api/v1/admin/fanout` | service | List fan-out jobs; `state` filter; `limit` 1–100 default 50; cursor `(createdAt,messageId)` |
| POST | `/message/api/v1/admin/fanout/{message_id}/retry` | service | Retry a failed fan-out job inside failed retention |
| POST | `/message/api/v1/admin/maintenance/gc` | service | Run one retention pass |

Unknown routes and unsupported methods return `404 not_found`. A resource
owned by another subject or app and a missing resource return the same
`404 not_found`.

### Send request and canonical hash (direct)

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

Direct `RequestHash` is `sha256("v1:" + canonicalJSON)` over the fixed field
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

### Groups

Group create-or-get, PATCH, delete, membership batches, and role updates all
require `message_group_manage` (`scope` `owned`/`all`, `max_members`). Writes
to a missing, cross-app, or soft-deleted group return `404 not_found`; the one
exception is idempotent `DELETE` of an already soft-deleted group, which returns
`200` with the same metadata. Errors never reveal whether a missing id belongs
to another app or user.

`POST /groups` requires all five fields:

```json
{
  "label": "project-x",
  "kind": "room",
  "postPolicy": "members",
  "memberVisibility": "members",
  "memberLimit": 100
}
```

- Existing active group with the same `(source_app, label)`: if the caller can
  manage it and the requested immutable `kind` matches, returns `200`
  `{group, created:false}` with stored metadata unchanged (mutable policy/limit
  from the request are ignored and not revalidated against the grant);
  otherwise `409 group_label_taken`. Soft-deleted rows keep their label reserved
  (`409 group_label_taken`) until hard GC purges the group.
- None: `memberLimit` is parsed 1–1,000,000; above `grant.max_members` returns
  `403 capability_scope`, else above runtime `max_group_members` returns
  `409 group_member_limit`. Inserts the group (`membership_version=1`) and the
  creator's active `owner` interval, returning `201 {group, created:true}`.
- Response `Group`: `id`, `label`, `kind`, `postPolicy`, `memberVisibility`,
  `memberLimit`, `membershipVersion`, `role`, timestamps, optional
  `memberCount` (omitted for non-owners when `memberVisibility=owners`), and
  optional `deletedAt`. No owner list or email is returned.

`PATCH /groups/{id}` accepts `postPolicy` and/or `memberLimit` (at least one).
`label`, `kind`, and `memberVisibility` are immutable (`400 invalid_json_body`
when unknown). `postPolicy` is `members` or `owners`. `memberLimit` must be
1–1,000,000; above `grant.max_members` is `403 capability_scope`, above runtime
`max_group_members` or below the current active member count is
`409 group_member_limit`. Returns `200 {group}`.

`DELETE /groups/{id}` soft-deletes the group; metadata, history, and pending
fan-out remain, reads follow the access matrix, and all new writes return
`404 not_found`. Hard GC purges only empty soft-deleted groups after
`group_membership_retention_days`.

`POST /groups/{id}/members` accepts `{add?: [auth_sub], remove?: [auth_sub]}`
with 1..runtime `max_group_batch_recipients` total entries, unique across both
lists (overlap is `400 invalid_request`), each a visible 1–128 character opaque
value. Inside one write transaction the service computes the resulting active
set and applies deterministic precedence: zero remaining owners →
`409 group_owner_required`; active count above `grant.max_members` →
`403 capability_scope`; active count above stored `memberLimit` or runtime
`max_group_members` → `409 group_member_limit`; else applies changes, bumps
`membershipVersion` once if anything changed, and returns
`{added, removed, unchanged, memberCount, membershipVersion}`. Retrying a batch
is a no-op (`added=0, removed=0, unchanged=all`, no version bump). New members
get role `member`; existing roles are preserved.

`PATCH /groups/{id}/members/{auth_sub}` accepts `{role: "owner" | "member"}`.
The target must have an active membership (else `404 not_found`); demoting the
last active owner returns `409 group_owner_required`. Returns
`{member: {authSub, role, addedAt}}`. Role changes do not bump the membership
version.

`GET /groups` accepts `limit` 1–50 (default 50), `cursor`, and
`includeDeleted=true|false` (default false). Under `group_scope=member` it
lists groups where the caller has an active membership; under `all`, all groups
in the source app; soft-deleted groups appear only with `includeDeleted=true`.
`GET /groups/{id}` applies the same scope rules and returns metadata including
`deletedAt` for soft-deleted groups.

`GET /groups/{id}/members` accepts `limit` 1–200 (default 50) and an opaque
`cursor` over `auth_sub` order; entries are `{authSub, role, addedAt}`. Under `group_scope=all`
any group in the source app is readable; under `member` the caller must have
an active membership and either the group has `memberVisibility=members` or
the caller is an owner — a non-owner active member in an owners-only directory
gets `403 group_directory_forbidden`. Raw `authSub` values are opaque backend
identifiers consumed only by the parent server, which resolves display names.

### Threads and conversation sends

Conversation sends (`POST /groups/{id}/messages`, `POST /threads`,
`POST /threads/{id}/messages`) share content validation with direct sends:
`kind`, `subject`, `body`, `data`, `actionUrl`, `sourceRef`,
`idempotencyKey`, and `forwardToEmail`; `sourceApp` is rejected. They use
`message_send` and the uniform budget:

1. Capability verification (claim range 1–1,000,000).
2. Strict body/field/label/recipient syntax validation.
3. Idempotency lookup by `(source_app, sender_principal, idempotency_key)`
   before mutable target/membership/policy/limit checks (including
   `thread_exists`): same hash returns `200` with the stored message/thread and
   current fan-out view (`idempotentReplay:true`, no new rows); different hash
   returns `409 idempotency_conflict`; live matching tombstone returns
   `410 idempotency_expired`; mismatched tombstone hash returns `409
   idempotency_conflict`.
4. Resource/access checks: missing/cross-app/non-member/non-participant content
   access returns `404 not_found`; active-member policy denial returns
   `403 group_post_forbidden`; explicit group-thread subset non-member returns
   `403 recipient_not_member`.
5. Recipient/participant validation and zero-target check: `400 invalid_request`
   for sender/duplicate/empty/over-batch/cross-thread/hidden reply target;
   standalone participant overflow `409 thread_participant_limit`; zero
   deliverable recipients `400 no_recipients`.
6. Budget: target count `> grant.max_recipients` → `403 capability_scope`; `>
   runtime max_group_recipients` → `409 recipient_limit`; synchronous sends
   also `> runtime max_sync_recipients` → `409 recipient_limit`. Async sends
   then check backlog admission (`429 fanout_backlog_full`).
7. Transaction inserts (members, participants, message, optional thread,
   deliveries and forward jobs or one fan-out job) and role/limit checks are
   atomic under `BEGIN IMMEDIATE`.

The conversation hash is `sha256("v2:" + canonicalJSON)` over the route
operation object below; omitted optional fields are omitted entirely (never
serialized empty), `recipients` arrays are sorted, `label` is included when
present, and `data` is canonicalized:

| Route | `op` | Target key | Optional hash fields |
|---|---|---|---|
| `POST /groups/{id}/messages` | `group_message` | `groupId` | `label` (from `threadLabel`), `kind`, `subject`, `body`, `data`, `actionUrl`, `sourceRef`, `forwardToEmail`; `recipients`/`replyToMessageId` rejected/absent |
| `POST /threads` with `rootMessageId` | `thread_create_root` | `rootMessageId` | `label`, `recipients` (when supplied, sorted), content/forward fields |
| `POST /threads` without `rootMessageId` | `thread_create_standalone` | none | `label`, required `recipients` (sorted), content/forward fields |
| `POST /threads/{id}/messages` | `thread_reply` | `threadId` | `replyToMessageId` (when supplied), `recipients` (when supplied, sorted; omission distinct), content/forward fields |

Direct `POST /messages` keeps the version-1 hash and wire shape unchanged.

**`POST /groups/{id}/messages`** accepts optional `threadLabel` plus content
fields; `recipients` must be absent (`400 invalid_request`). The actor must be
an active group member; if `post_policy=owners`, also an owner (active
non-owner member → `403 group_post_forbidden`; non-member → `404 not_found`).
Targets are the current member snapshot at the group's `membership_version`
minus sender. One message (plus a new thread when `threadLabel` is supplied,
with the new message as thread root and a group-bound thread) and one durable
pending `fanout_jobs` row are inserted; no deliveries exist until the fan-out
worker runs. Admission checks per-principal pending jobs and global pending
deliveries when those caps are non-zero.

**`POST /threads`** creates a standalone thread or attaches a thread to an
existing visible unthreaded message:

- `rootMessageId` supplied: the actor must see that root (sender or non-deleted
  delivery recipient), else `404 not_found`. If the root is already attached to
  a thread → `409 thread_exists` (after idempotency replay). If the root is a
  group message, the group must be active and the actor must be an active
  member/owner per policy; the new group-bound thread is attached (`root.thread_id
  = thread.id`), and the first reply has `replyToMessageId` pointing at the root.
  With `recipients` omitted the delivery audience is the full current group
  snapshot excluding sender (async fan-out); with `recipients` supplied it must
  be 1..`max_group_batch_recipients` unique current active group members
  excluding sender (non-member → `403 recipient_not_member`), delivered
  synchronously with no fan-out job.
  If the root is standalone, a standalone thread is created with participants
  seeded from root sender (if a user), non-deleted root delivery recipients,
  and actor; seed count above `min(max_group_batch_recipients,
  max_sync_recipients)` returns `409 thread_participant_limit`. With `recipients`
  omitted, delivery is synchronous to seed participants minus actor (zero →
  `400 no_recipients`); with `recipients` supplied, the exact supplied list is
  added to `thread_members` (within the participant limit) and receives the
  reply synchronously; existing participants not in the list receive no
  delivery and cannot read that reply.
- No `rootMessageId`: `recipients` is required, 1..`max_group_batch_recipients`
  unique valid auth subs excluding sender. Participants are actor + recipients,
  bounded by `min(max_group_batch_recipients, max_sync_recipients)`
  (`409 thread_participant_limit` if exceeded). The new message is the thread
  root, delivered synchronously to the recipients (not sender).

**`POST /threads/{id}/messages`** replies in an existing thread (group-bound or
standalone). Base access is required (active group member for group threads,
standalone participant for standalone threads, or sender/non-deleted delivery
visibility in that thread), else `404 not_found`. Optional `replyToMessageId`
must reference a visible message in the same thread, else `400 invalid_request`
(no hidden-message existence leak). Group-bound threads follow group policy and
the same omitted-recipients snapshot vs supplied subset rules as above.
Standalone replies with `recipients` omitted go synchronously to all current
participants minus actor (zero → `400 no_recipients`); supplied recipients are
validated, added as participants within the limit, and are the exact synchronous
audience.

All three conversation routes return the same envelope:
`{message, thread?, fanout?, idempotentReplay}` with status `201` (new) or `200`
(replay). `thread` is omitted when a top-level group message has no thread;
`fanout` is present only for async snapshot sends and reports `state`,
`membershipVersion`, `recipientLimit`, `targetCount`, `deliveredCount`, and
`attempts`. Deliveries and email jobs are never included; read them through
the paginated outbox detail.

### Read access matrix and message visibility

Group/thread reads require `message_read` with `group_scope` present (`member`
or `all`). `group_scope=all` expands metadata/directory visibility only; it
never widens message content. Message rows (group or thread) are always
delivery-filtered: visible iff the actor sent the message or has a non-deleted
delivery for it. Newly joined group members and newly added standalone
participants therefore see only messages sent/received after joining and may
see replies whose parent/root they cannot see; the parent UI renders those
without missing context.

| Route | `group_scope=member` | `group_scope=all` |
|---|---|---|
| `GET /groups` | Groups with active caller membership; soft-deleted only with `includeDeleted=true` | All source-app groups; soft-deleted only with `includeDeleted=true` |
| `GET /groups/{id}` | Active membership required; soft-deleted metadata readable with `deletedAt` | Any source-app group including soft-deleted |
| `GET /groups/{id}/members` | Active membership required; directory allowed if `memberVisibility=members` or caller is owner; else `403 group_directory_forbidden` | Any source-app group including soft-deleted |
| `GET /groups/{id}/messages` | Content base access: active membership or sender/non-deleted delivery in group; delivery-filtered rows; else `404 not_found` | Same base access and delivery filter |
| `GET /threads/{id}` | Group thread: active group member or sender/non-deleted delivery; standalone: participant or sender/non-deleted delivery; else `404 not_found` | Metadata for any source-app thread including group threads of soft-deleted groups |
| `GET /threads/{id}/messages` | Same base access; delivery-filtered rows; else `404 not_found` | Same base access and delivery filter |
| `GET /threads/{id}/participants` | Standalone only; participant or sender/non-deleted delivery required; group-bound → `400 invalid_request` | Standalone metadata directory; group-bound → `400 invalid_request` |

`GET /threads/{id}` returns `{thread, callerIsParticipant?}`: the optional
boolean is present only for standalone threads and reports whether the caller
is in the participant set (the reply requirement), so clients do not infer it
from a participant directory page.

`GET /groups/{id}/messages` pages newest first: `(createdAt DESC, id DESC)`,
`limit` 1–50 default 20; each item is `{message, delivery?, thread?}` where
`delivery` is the caller's non-deleted delivery projection (`id`, `state`,
`readAt?`, `archivedAt?`, `createdAt`, `updatedAt`) and `thread` is optional
`{id, label?, rootMessageId?}`. `GET /threads/{id}/messages` pages
chronologically `(createdAt ASC, id ASC)`, same limit/item shape, and includes
the root when visible. Both responses are byte-bounded to ≤1 MiB JSON: rows are
added until the next row would exceed the cap (always at least one row for a
non-empty page) and `nextCursor` continues from the last included row.

### Thread audiences

A thread's audience is either explicit or by reference. Standalone threads
(`group_id IS NULL`) own a bounded participant set in `thread_members`: it is
seeded from the root message's sender/deliveries plus the creator, grows only
through explicit reply recipients, and caps at
`min(max_group_batch_recipients, max_sync_recipients)`. Group-bound threads
store `group_id` and no roster: the audience is the group's versioned
membership at send time, posting follows `post_policy`, and full-snapshot sends
fan out asynchronously.

The two are deliberately not merged into one participant table. Group
membership is external, continuously mutable, role-bearing, and can reach
1,000,000 rows; a copied per-thread roster would be stale on the next join or
leave, scale as O(members × threads), and still would not answer the
`post_policy=owners` rule because a roster holds ids, not roles. The
participant set is also not reduced to a hash or Bloom filter: a hash of a set
cannot answer "is X in it" without the set, a probabilistic filter would trade
an indexed lookup for false positives, and both would lose the participant
identities the directory returns. Read access for both thread kinds is unified
in the delivery-filtered matrix above; only the reply requirement differs
(participant vs. active group membership plus policy), and
`callerIsParticipant` is returned only for standalone threads because that set
is the reply requirement the app cannot otherwise derive.

### Outbox detail pagination, metadata, and summaries

`GET /outbox/{id}` keeps `message`, `deliveries`, `emailJobs` and adds:

- optional `group` (`id`, `label`, `kind`, `postPolicy`, `memberVisibility`),
  optional `thread` (`id`, `label`, `rootMessageId`), optional `fanout`
  (`state`, `membershipVersion`, `recipientLimit`, `targetCount`,
  `deliveredCount`, `attempts`, optional `lastError`, optional `failedAt`);
- `recipientLimit`, `deliverySummary` (`unread`, `read`, `archived`, `deleted`,
  `total`), `emailJobSummary` (`pending`, `sending`, `sent`, `failed`,
  `skipped`, `total`), `deliveriesHasMore`, `emailJobsHasMore`, and optional
  `nextDeliveriesCursor`/`nextEmailJobsCursor`;
- query parameters `deliveriesLimit` and `emailJobsLimit` (1–100, default 100),
  `deliveriesCursor`, and `emailJobsCursor`.

Ordering is `(created_at ASC, id ASC)` for direct and synchronous messages. For
messages with a fan-out job, deliveries page in `recipient_auth_sub ASC` order
(matching snapshot batch insertion), and email jobs page in joined delivery
`recipient_auth_sub` order, so pagination is append-safe while the worker adds
later batches. Cursors are opaque base64url JSON payloads bound to the route,
message id, and ordering mode; malformed, wrong-message, or wrong-mode cursors
return `400 invalid_cursor`. `*HasMore` indicates another page; clients follow
cursors while true.

Summaries for messages whose target/delivered/fan-out total is ≤10,000 rows
(`outboxSummaryMaxRows = 10000`) are returned in the same read transaction.
Larger fan-out messages omit `deliverySummary` and `emailJobSummary` to bound
work; clients use the O(1) `fanout` counters (`targetCount`/`deliveredCount`)
and page through details. `0` total is summarized; `10001` omits.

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

Inbox and outbox item messages include optional `groupId`, `threadId`, and
`replyToMessageId` only for conversation messages; direct message JSON is
unchanged.

### Admin fan-out recovery

`GET /admin/fanout` (service token) lists fan-out jobs with optional `state`
(`pending`, `sending`, `complete`, `failed`), `limit` 1–100 default 50, and
keyset cursor `(createdAt, messageId)`. Each job shows `messageId`, `groupId`,
`state`, `membershipVersion`, `targetCount`, `deliveredCount`, `attempts`,
optional `lastError`/`failedAt`, and timestamps. `POST /admin/fanout/{message_id}/retry`
requeues a `failed` job only while `now <= failed_at +
fanout_failed_retention_days`; it resets attempts/backoff/error/lease to
`pending` while preserving cursor and delivered count. Missing jobs return
`404 not_found`; non-failed or expired-retention jobs return
`409 fanout_not_retryable`.

### Error codes

| Code | HTTP | Trigger |
|---|---|---|
| `invalid_request` | 400 | Bad field value, duplicate recipient, bad URL, extra `sourceApp`, malformed group/member/thread input, sender in explicit recipient list, cross-thread/hidden reply target |
| `invalid_json_body` | 400 | Malformed JSON, non-object, trailing data, unknown field, wrong type |
| `invalid_cursor` | 400 | Malformed, wrong-route, wrong-message, or oversized cursor |
| `invalid_verification` | 400 | Expired, invalid, or reused verification token |
| `invalid_setting` | 400 | Unknown, out-of-range, or invalid admin setting |
| `no_recipients` | 400 | Group/thread send resolves to zero deliverable recipients after excluding sender |
| `unauthorized` | 401 | Missing/bad service token |
| `capability_required` | 401 | Missing capability header |
| `invalid_capability` | 401 | Malformed/expired/wrong-purpose capability or bad claims |
| `capability_scope` | 403 | Valid capability without needed claim, recipient/group budget above grant, or group member count above grant `max_members` |
| `group_directory_forbidden` | 403 | Member directory request by non-owner active member when `memberVisibility=owners` |
| `group_post_forbidden` | 403 | Active member posting in a group/thread with `postPolicy=owners` while not an owner |
| `recipient_not_member` | 403 | Explicit group-thread subset contains a non-current member |
| `not_found` | 404 | Missing/cross-app/unauthorized resource, non-member content access, unknown route/method |
| `idempotency_conflict` | 409 | Same namespace/key with a different canonical request |
| `idempotency_expired` | 410 | Live tombstone with the same key/hash after the message was purged |
| `invalid_state` | 409 | Illegal inbox transition |
| `invalid_email_state` | 409 | Admin retry from a non-`failed` job |
| `group_label_taken` | 409 | Create label exists for mismatched kind/unmanageable/soft-deleted group |
| `group_owner_required` | 409 | Membership batch/role change would leave zero active owners |
| `group_member_limit` | 409 | Group member count/limit exceeds runtime or stored group limit |
| `recipient_limit` | 409 | Conversation target exceeds runtime `max_group_recipients` or sync `max_sync_recipients` |
| `thread_exists` | 409 | `POST /threads` root message already attached to a thread |
| `thread_participant_limit` | 409 | Standalone participant set exceeds `min(max_group_batch_recipients, max_sync_recipients)` |
| `fanout_not_retryable` | 409 | Admin retry of non-failed job or failed retention expired |
| `email_disabled` | 409 | Address write while SMTP is not configured |
| `rate_limited` | 429 | Any rate-limit bucket or verification resend cooldown |
| `fanout_backlog_full` | 429 | Async fan-out admission cap reached (global pending deliveries or per-principal pending jobs) |
| `payload_too_large` | 413 | Request body over 1 MiB |
| `unsupported_media_type` | 415 | Missing or non-JSON content type |
| `auth_unavailable` | 503 | Capability verifier cannot reach auth |
| `api_token_not_configured` | 503 | Service-token route while `MESSAGE_API_TOKEN` is unset |
| `internal_error` | 500 | Unexpected failure |

Bucket refusals include `RateLimit-Limit`, `RateLimit-Remaining`,
`RateLimit-Reset`, and `Retry-After` (minimum 1 s). The verification resend
cooldown returns `429 rate_limited` with `Retry-After` but no limiter bucket
headers. `fanout_backlog_full` is an admission decision, not a limiter refusal
(no limiter bucket headers).

### Rate limits

The in-memory fixed-window limiter (single instance, reset on restart) is keyed
by rate class plus verified principal and never by client IP. Entries are
bounded by `rate_limit_max_entries` with expiry sweep and eviction. Every
limited route sets `RateLimit-Limit`, `RateLimit-Remaining`, and
`RateLimit-Reset`; refusals return `429 rate_limited`, `Retry-After`, and
increment the `rateLimited` counter in `/admin/stats`. `/healthz` is exempt.

| Class | Setting (default) | Routes / key |
|---|---|---|
| `send` | `rate_limit_send` (30/window) | Direct capability and service sends, keyed per principal |
| `send_global` | `rate_limit_send_global` (300/window) | Shared by all direct sends; each send consults both send buckets |
| `read` | `rate_limit_read` (120/window) | Inbox/outbox reads and state updates, soft delete, and all group/thread/member/participant reads |
| `address` | `rate_limit_address` (10/window) | Address PUT/DELETE/confirm and preference PATCH |
| `gc` | `rate_limit_gc` (2/window) | Admin GC route, keyed by service principal |
| `settings_write` | `rate_limit_settings_write` (10/window) | Admin settings PATCH, keyed by service principal |
| `group_manage` | `rate_limit_group_manage` (60/window) | Group create/PATCH/DELETE, membership batch, role update |
| `group_send` | `rate_limit_group_send` (30/window) | Group/thread conversation sends, keyed per principal |
| `group_send_global` | `rate_limit_group_send_global` (300/window) | Shared by all group/thread conversation sends |

`RateLimit-Reset` is seconds until the current window resets. A direct send
uses the `send` + `send_global` pair; a conversation send uses `group_send` +
`group_send_global`. A send checks the per-principal bucket first and only an
allowed send consumes the shared global bucket; a refusal advertises whichever
bucket refused, so a per-principal refusal does not consume global capacity.
Verification resend cooldown (`verification_resend_cooldown_seconds`, default
60) returns `429 rate_limited` with `Retry-After` based on
`last_verification_at` and no limiter bucket headers.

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

### Sender, SMTP, and threaded headers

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
generated locally; caller HTML is never accepted. Headers are built with
`net/mail`/`mime` encoding, CR/LF injection is rejected, and `Message-ID` is
stable per email job (`<job-id@from-domain>`) for receiver-side dedupe.

Forwarded conversation email adds RFC 5322 threading headers from the stored
logical messages: the root/standalone message copy carries a logical
`Message-ID` with no `In-Reply-To`/`References`; a reply carries its logical
`Message-ID`, the parent message's logical `Message-ID` as `In-Reply-To`, and a
cycle-safe, deduplicated `References` chain (root first, then recent ancestors,
capped at 20 tokens, max depth 32; purged/missing ancestors stop the chain
safely). Message-id tokens are validated to contain no CR/LF, angle brackets,
whitespace, or control characters. Direct/unthreaded forward email and
verification email bytes are unchanged.

### Durable queue and worker

- Forward jobs are enqueued in the same SQLite transaction as the inbox
  delivery (and, for async group sends, when the fan-out worker inserts the
  delivery). Verification jobs are enqueued in the address PUT transaction.
- The email worker claims one due `pending` job per write transaction (`BEGIN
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

## Fan-out worker

Async conversation messages (group sends and thread replies that target the
current group snapshot) insert one `fanout_jobs` row and no deliveries. A
second worker loop claims pending jobs with a 120 s lease and a stale-claim
reclaim path, then reads the current `fanout_batch_size` slice of the group
membership snapshot at the job's stored `membership_version`: active members
whose `added_version <= membership_version < removed_version`, ordered by
`auth_sub` after the saved `cursor_auth_sub`, excluding the sender. Membership
intervals are retained by GC while any pending/sending or retryable failed job
can still need them. Each batch runs in its own `BEGIN IMMEDIATE` transaction,
inserts deliveries plus optional forward jobs with `ON CONFLICT` idempotency,
updates the cursor/delivered count and renews the lease, and commits; a lost
claim or failed batch rolls back cleanly and retries with exponential backoff
(`fanout_max_attempts`, `fanout_retry_base_seconds`, `fanout_retry_max_seconds`).
A long job releases the claim as pending between bounded ticks so it does not
consume its attempt budget.

On completion the worker verifies `delivered_count = target_count` and the
message's delivery count matches `target_count`; a mismatch marks the job
`failed` with sanitized `last_error='snapshot_mismatch'` rather than completing
short. Failed jobs remain retryable via the admin routes for
`fanout_failed_retention_days` (now stored in `failed_at`); after that window
GC purges the message's remaining deliveries, forward jobs, and the message
(creating an idempotency tombstone even when zero deliveries remain). Logs
contain ids, counts, and sanitized error codes only.

Admission at async conversation create (inside the create transaction) checks
current runtime settings: when `fanout_max_pending_jobs_per_principal > 0`,
pending/sending fan-out jobs for the sender principal may not exceed the cap;
when `fanout_max_pending_deliveries > 0`, the estimated remaining pending
deliveries across pending/sending jobs plus the new target count may not
exceed the cap. Either refusal rolls back creation and returns
`429 fanout_backlog_full`. Synchronous sends bypass backlog admission but obey
`max_sync_recipients` and the budget checks.

## Settings and retention

First-boot settings seeds come from `MESSAGE_*` variables in `.env.message`
(see the example file for all 34 names); afterwards the `settings` table is
authoritative and changes go through `GET/PATCH /admin/settings` or the admin
UI. Seed and stored values are validated before any row is written;
out-of-range integers clamp to the definition range. Definitions:

| Key | Default | Range | Meaning |
|---|---|---|---|
| `rate_limit_send` | 30 | 1–100000 | Per-principal direct send class per window |
| `rate_limit_send_global` | 300 | 1–100000 | Shared direct send class per window |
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
| `email_max_attempts` | 5 | 1–20 | Maximum email send attempts before failed |
| `email_backoff_base_seconds` | 30 | 1–3600 | Email retry backoff base |
| `email_backoff_max_seconds` | 3600 | 1–86400 | Email retry backoff cap |
| `email_global_per_minute` | 60 | 1–100000 | Worker global email sends per minute |
| `email_per_recipient_per_hour` | 20 | 1–100000 | Worker email sends per `auth_sub` per hour |
| `max_group_members` | 100000 | 1–1000000 | Max active memberships per group / runtime member-limit cap |
| `max_group_recipients` | 100000 | 1–1000000 | Max deliveries per group/thread conversation message |
| `max_group_batch_recipients` | 1000 | 1–10000 | Max entries in one membership batch or explicit recipient array |
| `max_sync_recipients` | 1000 | 1–10000 | Max deliveries in a synchronous conversation send / participant limit component |
| `fanout_batch_size` | 1000 | 1–10000 | Deliveries and jobs inserted per fan-out batch |
| `fanout_max_attempts` | 5 | 1–20 | Fan-out attempts before failed |
| `fanout_retry_base_seconds` | 30 | 1–3600 | Fan-out retry backoff base |
| `fanout_retry_max_seconds` | 3600 | 1–86400 | Fan-out retry backoff cap |
| `fanout_failed_retention_days` | 7 | 1–365 | Failed fan-out retry window before GC purge/tombstone |
| `fanout_max_pending_deliveries` | 1000000 | 0–100000000 | Global pending fan-out delivery admission cap; `0` disables |
| `fanout_max_pending_jobs_per_principal` | 10 | 0–10000 | Per-principal pending/sending fan-out job cap; `0` disables |
| `group_membership_retention_days` | 90 | 1–3650 | Removed membership interval / empty deleted group retention |
| `rate_limit_group_manage` | 60 | 1–100000 | Group management writes per principal per window |
| `rate_limit_group_send` | 30 | 1–100000 | Group/thread sends per principal per window |
| `rate_limit_group_send_global` | 300 | 1–100000 | Shared group/thread send requests per window |

### GC rules

`POST /admin/maintenance/gc` runs one pass on demand; `gc_interval_hours`
drives the periodic loop (default 24 h, checked each minute, first due
immediately at startup). Passes use short batched transactions:

- Messages with a `pending`/`sending` fan-out job are exempt from delivery
  purge, max-age truncation, and orphan-message cleanup, and membership
  snapshot intervals needed by the job are retained; fan-out continues to
  completion even if the group was soft-deleted.
- Deliveries soft-deleted at least `soft_delete_retention_days` ago, or all
  deliveries older than `delivery_max_age_days` when that setting is `> 0`, are
  purged. A delivery with a `pending` or `sending` email job is skipped until a
  later pass; `sent`/`failed`/`skipped` jobs are deleted with the delivery.
- When the last delivery of a message is purged, the message row is deleted and
  a tombstone `(source_app, sender_principal, idempotency_key)` is written with
  the request hash, message id, `purged_at`, and `expires_at = now +
  idempotency_tombstone_days`.
- Failed fan-out messages, remaining deliveries, forward jobs, and needed
  membership intervals are retained while `failed_at + fanout_failed_retention_days
  >= now`, allowing admin retry. Once expired, GC purges remaining deliveries/
  jobs, creates a tombstone from the request hash, and deletes the message
  (cascading the fan-out job), including zero-delivery failures.
- Tombstones past `expires_at` are deleted by GC; after that a new send with
  the same key is allowed. A live tombstone with the same hash returns
  `410 idempotency_expired`; with a different hash `409 idempotency_conflict`.
- Terminal email jobs older than `email_job_retention_days` are deleted;
  `pending` and `sending` rows are never deleted.
- Removed membership intervals are retained while any pending/sending or
  retryable failed fan-out job's snapshot version could need them
  (`added_version <= membership_version < removed_version`), then for
  `group_membership_retention_days` after `removed_at` before purge.
- Empty threads (no remaining messages) are deleted, cascading
  `thread_members`; `root_message_id` becomes NULL if the root is purged while
  replies remain. Soft-deleted groups with no messages, threads, or fan-out
  jobs are hard-purged after `group_membership_retention_days`, cascading
  memberships and freeing the label for reuse. Active groups are never purged.
- Expired verification hashes are cleared while the unverified address row is
  kept (`verification_expires_at <= now`). `verification_resend_cooldown_seconds`
  still governs resends.

### Backups and retention limits

`backup.sh` copies the whole `HOST_MESSAGE_DATA_DIR` SQLite database with
`sqlite3 .backup` when available, and `restore.sh` restores and integrity-checks
it. Purged rows disappear from the live database only; **backups retain message
bodies, recipients, addresses, group memberships, and email jobs until
`BACKUP_ROTATION_KEEP` rotates them out**, and off-host copies remain until
their own retention expires. Choose retention windows and backup rotation
accordingly. Tombstones retain only keys/hashes, not message content, and
expire by GC.

## Failure modes

| Condition | Behavior |
|---|---|
| Auth service unreachable | Capability routes return `503 auth_unavailable`; service-token routes and `/healthz` remain available; verifier retries issuer discovery after a short cooldown |
| `MESSAGE_API_TOKEN` unset | Service-token routes return `503 api_token_not_configured`; capability routes work |
| SQLite unavailable at `/healthz` | `503 {"status":"unavailable"}`; startup fails on schema/version/shape mismatch |
| SMTP not configured | Address writes return `409 email_disabled`; forward requests become skipped jobs; inbox works |
| SMTP transient outage | Jobs retry with backoff up to `email_max_attempts`, then fail; admin retry requeues |
| SMTP permanent rejection | Job fails with sanitized `smtp_NNN`; admin retry available |
| Worker process crashes | Email sending leases expire after 120 s and are reclaimed; stale results are discarded by claim-token CAS; at-least-once delivery. Fan-out leases reclaim and resume from saved cursor/version |
| Fan-out backlog full | Async conversation create returns `429 fanout_backlog_full`; synchronous sends and direct sends continue |
| Fan-out failed | Job `state=failed` kept for failed retention; visible in `/admin/fanout`; retryable until retention expires, then GC purges and tombstones |
| Oversized/malformed request | `413 payload_too_large`, `415 unsupported_media_type`, or `400 invalid_json_body` before domain writes |
| Rate limit hit | `429 rate_limited` with `RateLimit-*`/`Retry-After`; body unchanged |
| Graceful shutdown | HTTP server drains (10 s), email and fan-out workers stop claiming and finish their in-flight bounded operations, maintenance loop stops (5 s), database closes; Compose allows a 60 s stop grace period |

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
   `./data/message/db/message.db` exists. Verify the seed registered the four
   purposes (fresh auth DB) and that the admin settings show 34 fields.
2. Send a service message via the app container on the backend network and
   read it from the recipient's inbox. Then send a user-capability message,
   read it from that user's outbox, replay the same `idempotencyKey` for `200`,
   and change the body for `409`.
3. Page the inbox with cursor/limit and confirm every delivery appears once.
4. Create a group, add/remove members in batches, verify visibility/policy and
   owner rules, send group messages, start a thread, reply to all and to a
   specific member, verify delivery-filtered visibility and that one logical
   message appears once in outbox with fan-out progress and paginated
   deliveries/jobs.
5. Replay group/membership/group-send/thread-send keys after soft-delete or
   membership change; verify idempotent replay, conflict, and `thread_exists`
   reattach behavior.
6. With real SMTP and a signed-in app flow, PUT an address, confirm the token,
   enable the preference, send with `forwardToEmail: true`, verify the email
   and `email_jobs.state=sent`, check threaded forward `Message-ID`/
   `In-Reply-To`/`References`, and confirm logs contain no payload/address/
   token.
7. Point SMTP at a failing relay and exercise retry/backoff/permanent failure
   and admin retry; force/observe fan-out failure, discover it via
   `/admin/fanout`, retry inside failed retention, and verify GC purge/tombstone
   after retention; restart the stack to verify lease reclaim and persistence.
8. Run `./backup.sh`; then follow the stop → move data aside →
   `./restore.sh` → start sequence in [`backup-restore.md`](backup-restore.md),
   and confirm inbox, address, job, group, membership, thread, participant,
   delivery, settings, and email-preference rows restored.
9. Verify the edge boundary: `curl https://$DOMAIN/message/api/v1/admin/stats`
   and `/message/api/v1/groups` return 404 and no CORS headers appear on any
   response.

Local development cannot run Docker image builds; the operator runs host checks
on the host.
