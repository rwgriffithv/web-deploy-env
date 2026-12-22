# Message Server

The message service (`message-server/`) owns an application-neutral inbox,
outbox, durable groups, threads, send-time audiences, optional email
forwarding, and the durable verification/forwarding email queue. It is a Go
1.27.5 service with SQLite (`modernc.org/sqlite`) and verifies capabilities
with `go-authkit`.

The service is **backend-only**. It has no Caddy proxy route and no host port:
`/message/*` returns 404 at the edge, there are no CORS headers, and no browser
client ships. The app BFF or another backend caller on the `backend` network
calls it with short-lived capabilities or the shared `MESSAGE_API_TOKEN`.
Compose also attaches `message` to a dedicated non-internal `egress` network
with no published ports and no other services so the SMTP worker can reach
Gmail SMTP; the other services remain on the internal `backend` network only.
The deployment seed registers the service's four capability purposes in auth
(`message_read`, `message_send`, `message_address`,
`message_group_manage`) under contract version **1**. The parent app provides
the user and admin UI in [`docs/features/messages.md`](../../docs/features/messages.md);
this service has no separate UI behavior. The app builds verification links
from the shared canonical `PUBLIC_ORIGIN`, which the service requires at
startup for verification-link origin checks. SMTP sender identity is configured
explicitly in `.env.message`; it is not derived from `PUBLIC_ORIGIN`.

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
the exact expected **14-table** set and exact table/index definitions (columns,
types, constraints, checks, foreign keys with delete actions, unique and partial
indexes, and timestamps). Any other version, legacy table, stray table, or
mutated table/index definition (including an old 12-table directory) is a hard
startup error with no runtime migration and no writes; the error tells the
operator to back up and recreate the message data directory. Back up or wipe
`HOST_MESSAGE_DATA_DIR` before deploying a revision with a different schema.

Core tables:

- `messages` — immutable logical message content; `(source_app,
  sender_principal, idempotency_key)` is unique and `request_hash` stores the
  canonical hash. Optional `group_id`, `thread_id`, and `reply_to_message_id`
  scope conversation messages; `forward_to_email` and `recipient_limit`
  (1–1,000,000) are internal columns. Only the optional group/thread/reply
  identifiers appear on `Message` JSON, and direct messages omit them.
- `deliveries` — one per recipient `auth_sub` and message, with inbox state
  `unread`, `read`, or `archived`, plus soft-delete and update timestamps.
  `seq INTEGER PRIMARY KEY AUTOINCREMENT` is an internal monotonic ordering
  key (`json:"-"`); `id` remains the API and email-job reference key (unique).
  Includes `idx_deliveries_recipient_seq(recipient_auth_sub, seq)` for inbox
  newest-first pagination, `idx_deliveries_message_seq(message_id, seq)` for
  outbox delivery/email-job pages, and the bounded-summary indexes.
- `email_jobs` — unified durable queue for `verification` and `forward` email,
  with sanitized state, attempts, backoff, lease, claim token, and error code;
  `delivery_id` references the unique `deliveries(id)` and joined pagination
  uses the delivery's `seq`.
- `email_addresses` — per-`auth_sub` forwarding address, verification hash and
  expiry, and verified/cooldown timestamps. There is no global address
  uniqueness.
- `email_preferences` — per-`auth_sub` forwarding toggle.
- `idempotency_tombstones` — `(source_app, sender_principal,
  idempotency_key)` with the original `request_hash`, message id, and expiry
  recorded after a purged message.
- `settings` — first-boot settings seeds; the database is authoritative after
  first boot.
- `groups` — durable label-keyed, role-bearing roster (not a send or an
  audience): label, `kind` (`list`/`room`), `post_policy`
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
  `(thread_id, auth_sub)` with `added_at`/`added_by_auth_sub`. Group-bound
  threads store no participant roster.
- `audiences` — send-time recipient source. `id`, `source_app`, optional
  `client_key` (unique per `(source_app, created_by_auth_sub)` when present),
  `kind` (`group`/`explicit`), `group_id` + `membership_version` for `group`,
  `state` (`collecting`/`sealed`/`sent`), `target_count` (the sole owner of the
  frozen target size; `NULL` while explicit collecting, `0..1,000,000` for
  explicit sealed/sent, `1..1,000,000` for group), `created_by_auth_sub`
  (creator, open-cap key, and authorization owner for `/audiences` capability
  routes), timestamps, and `updated_at` (last lifecycle change, including entry
  adds). Per-kind CHECK constraints enforce the grouped/grouped-state
  invariants; indexes are `uq_audiences_source_creator_client`,
  `idx_audiences_group`, `idx_audiences_state_updated`, and
  `idx_audiences_creator_state`. There is no `sent_message_id` copy:
  `fanout_jobs.message_id` is the sole audience-to-message link.
- `audience_entries` — explicit audience `auth_sub` members keyed by
  `(audience_id, auth_sub)` with `added_at`; entries cascade with the
  audience.
- `fanout_jobs` — one durable job per async message: `message_id` (PK, FK to
  messages, `ON DELETE CASCADE`), `audience_id` (`NOT NULL UNIQUE`, FK to
  audiences, `ON DELETE RESTRICT`), `cursor_auth_sub`, `delivered_count`
  (`>= 0`; bounded by the joined `audiences.target_count` in
  worker/application code, not a same-row CHECK), `state`
  (`pending`/`sending`/`complete`/`failed`), `attempts`, backoff, lease, claim
  token, sanitized `last_error` (`target_mismatch`/`snapshot_mismatch`, etc.),
  and failure/completion timestamps. Kind, group id, membership version, and
  target count are joined from `audiences` rather than copied.

The schema and API use `auth_sub` (`authSub`), `recipient_auth_sub`
(`recipientAuthSub`), `sender_auth_sub` (`senderAuthSub`), and
`sender_principal` (`senderPrincipal`). The JWT subject claim remains `sub`
(`user:<auth_sub>`); the service stores the part after `user:` as `auth_sub`.
Group `label`/thread label tokens are lowercase `^[a-z][a-z0-9._-]{0,63}$`.

## Terminology

- **Audience** — a send-time source of recipients (`audiences`): either an
  internal **group audience** snapshot or a staged **explicit audience**. It is
  not a durable group, subscription list, or reusable named list.
- **Group** — a durable, label-keyed, role-bearing roster (`groups` +
  `group_memberships`). Creating a group is a roster operation, not a send or
  an audience.
- **Group audience** — an internal send-time snapshot reference (`kind=group`)
  created directly in `sent` state for an async group-snapshot send; it is not
  a group and never exposes `collecting`/`sealed`.
- **Explicit/staged audience** — a one-shot recipient list built through
  `/audiences` with `collecting -> sealed -> sent` (`kind=explicit`). The
  phrase “explicit audience” is reserved for this resource; request
  `recipients` arrays are called **immediate recipients**, never explicit
  audiences.
- **Immediate recipients** — `recipients` on a direct or conversation request,
  or the standalone omitted-recipient thread path, delivered synchronously in
  the send transaction (no audience/job). This includes direct sends with
  `recipients`, standalone thread create/reply with supplied or omitted
  `recipients`, and group-thread root-attach/reply with supplied `recipients`.
- **Thread participants** — standalone thread membership in `thread_members`;
  group-bound threads have no participant roster (they use group membership).
- **Delivery recipients** — resolved `deliveries` rows created for a message.
- **Sealed cursor** — the AES-256-GCM encrypted, route-bound pagination token
  defined under Cursors; it carries no readable identity in a browser link.

## Exposure and credentials

Class: **backend-only** per [`service-exposure.md`](service-exposure.md). There
is no Caddy route: `templates/Caddyfile` explicitly answers `/message/*` with
404, matching `/auth/*`.

| Credential | Header | Routes | Behavior |
|---|---|---|---|
| None | — | `GET /healthz` | Liveness and SQLite check; exempt from rate limits |
| Service token | `Authorization: Bearer <MESSAGE_API_TOKEN>` | contract, service sends, admin stats/settings/retry/GC, admin fanout list/retry | Required at startup (missing/blank exits non-zero with a clear error). Compared in constant time (`crypto/hmac`); missing/bad token returns `401 unauthorized`. This token authenticates service routes only. Cursor sealing uses the separate required `MESSAGE_CURSOR_KEY`, so rotating the service token invalidates service-token clients but leaves outstanding cursors valid |
| `message_read` capability | `Authorization: Capability <jwt>` | inbox/outbox list/item/state/delete; group/thread reads, message lists, member/participant directories | Required `box`: `inbox`, `outbox`, `both`, or `none`; optional `group_scope`: `member` or `all`. Direct mailbox routes require a box grant; group/thread read routes require `group_scope` and apply the access matrix below |
| `message_send` capability | `Authorization: Capability <jwt>` | `POST /messages`, `POST /groups/{id}/messages`, `POST /threads`, `POST /threads/{id}/messages`, `/audiences` create/get/entries/seal/messages/delete | Required `max_recipients` integer 1–1,000,000. Direct sends retain the 1–100 request schema; conversation sends use the uniform delivery budget and runtime sync/admission caps; audience preparation and send enforce `min(grant.max_recipients, max_group_recipients)` at entry add/seal and re-evaluate budget/admission at send. Every `/audiences` route is creator-only and scoped by `(source_app, created_by_auth_sub)` from the verified grant; a non-owner receives `404 not_found` |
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
`scope=all` allows any group in the caller's `source_app`. Every `/audiences`
capability route additionally scopes by `(source_app, created_by_auth_sub)` from
the verified grant; another creator, another source app, and a missing audience
all return the same `404 not_found` with no state disclosure or side effect.
Group audiences use the sender's verified auth sub as creator.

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
  600 mints/min. Its description covers preparing and sending one logical
  message to immediate recipients, a group/thread snapshot, or a staged
  explicit audience, with the delivery budget enforced at audience add, seal,
  and send. The purpose stays `message_send` v1 (no new purpose or version).
- `message_address`: `action: "manage"`; TTL 600/3600; 600 mints/min.
- `message_group_manage`: required `scope` enum `["owned","all"]`, required
  `max_members` integer 1–1,000,000; TTL 900/3600; 600 mints/min.

## API routes

Prefix `/message/api/v1`. Every response body is a named struct encoded to
JSON; errors are `{"error":"code"}`. Request bodies require
`application/json` (`415 unsupported_media_type`), are limited to 1 MiB by
`http.MaxBytesReader` (`413 payload_too_large`), and must decode as exactly one
JSON object with unknown/trailing fields rejected (`400 invalid_json_body` for
syntax/type/trailing errors; `400 invalid_request` for field validation). All
affected request structs are **presence-strict**: a disallowed field is rejected
whenever its key is present, even as `[]`, `null`, or `""`
(`400 invalid_request`); optional allowed fields must be omitted or carry a
valid non-empty value (`recipients` empty/null rejected; `clientKey`
empty/null/whitespace rejected). Opaque ids are visible values (non-empty, no
whitespace/control characters, ≤128 runes). Every list cursor is a sealed
envelope (see Cursors). The HTTP server sets `ReadHeaderTimeout` 10 s,
`ReadTimeout` 15 s, `WriteTimeout` 15 s, and `IdleTimeout` 5 s.

| Method | Route | Credential | Purpose |
|---|---|---|---|
| GET | `/healthz` | none | Liveness and database check |
| GET | `/message/api/v1/capability-contract` | service | Versioned purpose schemas for the deployment seed |
| POST | `/message/api/v1/messages` | `message_send` | Direct immediate send to 1–100 recipients as the subject (synchronous; no `fanout`) |
| GET | `/message/api/v1/inbox` | `message_read` | Sealed-cursor list; `state=active` (default), `archived`, or `all`; `limit` 1–50; newest first by delivery `seq` |
| GET | `/message/api/v1/inbox/{id}` | `message_read` | One delivery with message body/data |
| PATCH | `/message/api/v1/inbox/{id}` | `message_read` | Transition to `read`, `unread`, or `archived` |
| DELETE | `/message/api/v1/inbox/{id}` | `message_read` | Soft delete a delivery |
| GET | `/message/api/v1/outbox` | `message_read` | Messages sent by the subject; sealed-cursor list, `limit` 1–50 |
| GET | `/message/api/v1/outbox/{id}` | `message_read` | One sent message with paginated deliveries/email jobs by delivery `seq`, metadata, summaries, and fan-out state |
| GET/POST | `/message/api/v1/groups` | `message_read` (`group_scope`) / `message_group_manage` | List visible groups / create or idempotently get a durable group roster |
| GET/PATCH/DELETE | `/message/api/v1/groups/{id}` | `message_read` (`group_scope`) / `message_group_manage` / `message_group_manage` | Group metadata / patch `postPolicy`/`memberLimit` / soft delete |
| GET/POST | `/message/api/v1/groups/{id}/members` | `message_read` (`group_scope`) / `message_group_manage` | Member directory / atomic membership batch |
| PATCH | `/message/api/v1/groups/{id}/members/{auth_sub}` | `message_group_manage` | Set member role `owner`/`member` |
| GET | `/message/api/v1/groups/{id}/messages` | `message_read` (`group_scope`) | Delivery-filtered group message page |
| POST | `/message/api/v1/groups/{id}/messages` | `message_send` | Group top-level message or group-thread start (always a group snapshot send: async fan-out; `recipients` presence rejected) |
| POST | `/message/api/v1/threads` | `message_send` | Create standalone thread or attach a thread to an existing visible message; `recipients` presence selects immediate vs group-snapshot delivery |
| GET | `/message/api/v1/threads/{id}` | `message_read` (`group_scope`) | Thread metadata |
| GET/POST | `/message/api/v1/threads/{id}/messages` | `message_read` (`group_scope`) / `message_send` | Delivery-filtered thread message page / reply (omitted recipients in a group thread = async group snapshot; supplied recipients = immediate subset) |
| GET | `/message/api/v1/threads/{id}/participants` | `message_read` (`group_scope`) | Standalone thread participant directory; group-bound returns `400 invalid_request` (use group members) |
| POST | `/message/api/v1/audiences` | `message_send` | Create-or-get a staged explicit audience (`201 created`/`200 existing`) for the verified creator with optional `clientKey` |
| GET/DELETE | `/message/api/v1/audiences/{id}` | `message_send` | Creator-scoped metadata with joined `messageId` / delete a `collecting` or `sealed` audience |
| POST | `/message/api/v1/audiences/{id}/entries` | `message_send` | Creator-only idempotent bounded entry batch for a `collecting` explicit audience |
| POST | `/message/api/v1/audiences/{id}/seal` | `message_send` | Creator-only re-check of the current entry cap, then freeze the service-counted target (`0` allowed); idempotent for `sealed`/`sent` |
| POST | `/message/api/v1/audiences/{id}/messages` | `message_send` | Creator-only send from a `sealed` explicit audience (async fan-out, idempotent; content fields only) |
| GET | `/message/api/v1/addresses` | `message_address` | Current address, verified flag, and forwarding preference |
| PUT | `/message/api/v1/addresses` | `message_address` | Set address and enqueue verification email |
| POST | `/message/api/v1/addresses/confirm` | `message_address` | Confirm a one-time token |
| DELETE | `/message/api/v1/addresses` | `message_address` | Remove the address (preference remains) |
| PATCH | `/message/api/v1/preferences` | `message_address` | Toggle `forwardToEmail` |
| POST | `/message/api/v1/service/messages` | service | System/admin direct message send (requires `sourceApp`) |
| GET | `/message/api/v1/admin/stats` | service | Uptime, counters, storage counts, email-job states |
| GET/PATCH | `/message/api/v1/admin/settings` | service | Read definitions/values or update settings |
| POST | `/message/api/v1/admin/email/{job_id}/retry` | service | Requeue a failed email job (resets attempts/error/backoff) |
| GET | `/message/api/v1/admin/fanout` | service | List fan-out jobs; `state` filter; `limit` 1–100 default 50; sealed cursor `(createdAt,messageId)` |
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
`{message, deliveries, idempotentReplay}`. Direct sends are immediate
recipients: synchronous, with no audience or fan-out job and no `fanout` field.

### Recipient paths — choose deliberately

There are three distinct recipient paths with distinct route shapes. Callers
must use the same terms in service docs, parent docs, UI copy, and tests:

| Term | Request shape | Delivery | Audience/Job |
|---|---|---|---|
| **Immediate recipients** | Direct send with `recipients`; standalone thread create/reply with supplied `recipients` or (with or without root) omitted `recipients` targeting current/seeded thread participants; group-thread root-attach/reply with supplied `recipients` | Synchronous; deliveries inserted in the send transaction | None |
| **Group snapshot send** | `POST /groups/{id}/messages` (top-level always; rejects `recipients`); group-thread root-attach with `recipients` omitted; group-thread reply with `recipients` omitted | Asynchronous fan-out against group membership pinned to `membership_version`, sender excluded | Internal `group` audience + job |
| **Staged audience send** | `/audiences` create → entries → seal → send | Asynchronous fan-out to `audience_entries` | `explicit` audience + job |

Only top-level group sends and group-thread omitted-recipient sends are async
group snapshots; there is intentionally no async selected-subset thread path.
Do not route ordinary small sends through create/add/seal/send; the broadcast
UI/server helper hides that protocol behind one action.

Enforced request-shape rules and response semantics:

- All affected request structs are presence-strict: a disallowed field is
  rejected whenever its key is present, even as `[]`, `null`, or `""`
  (`400 invalid_request`); optional allowed fields must be omitted or carry a
  valid non-empty value (`recipients` null/empty rejected; `clientKey` null/
  empty rejected). Opaque ids are visible (non-empty, no whitespace/control
  characters, ≤128 runes).
- `POST /groups/{id}/messages` rejects presence of `recipients` (including
  `[]`/`null`); it is always a group snapshot send or group-thread root start
  and always async.
- `POST /messages` requires `recipients` (1..100 unique non-sender visible
  subs; >100, empty, duplicate, or invalid → `400 invalid_request`) and is
  immediate/sync.
- Standalone thread create with neither a root message nor `recipients`
  returns `invalid_request`. Standalone thread create/reply with supplied or
  omitted `recipients` is immediate/sync: supplied `recipients` are added to
  `thread_members` within participant bounds; omitted recipients target the
  current/seeded thread participants minus sender. Group-thread root-attach or
  reply with supplied `recipients` is an immediate active-member subset and
  does not write `thread_members`.
- Sync limit errors: direct route >100 / invalid → `invalid_request`;
  conversation sends over `max_sync_recipients` or runtime/grant budgets →
  `recipient_limit` (grant budget overage → `capability_scope`); standalone
  thread create/reply recipient growth over the participant bound →
  `thread_participant_limit`.
- `POST /audiences/{id}/messages` rejects presence of `groupId`, `threadId`,
  `replyToMessageId`, `recipients`, `sourceApp`, `label`, and other non-content
  fields with `400 invalid_request`; audience sends are top-level staged
  broadcasts.
- Presence of `fanout` in a conversation envelope is the discriminator:
  present iff delivery is asynchronous (group snapshot or staged audience);
  absent for every immediate/synchronous send. No separate `deliveryMode`
  field exists. `fanout` carries `state`, `audienceKind` (`group`/`explicit`),
  optional `groupId`/`membershipVersion` (group only), `recipientLimit`,
  `targetCount`, `deliveredCount`, and `attempts`.
- Group-bound thread `recipients` is a one-message subset delivery: active
  group members only, no `thread_members` rows, no roster change; the next
  omitted-recipient reply targets the full current group snapshot. Standalone
  thread `recipients` are added to `thread_members` and affect future
  omitted-recipient replies. The group-bound thread participants endpoint
  returns `400 invalid_request`; use group members. Parent UI labels distinguish
  “Reply to group” / “Reply to selected members (this message only)” from
  standalone “Add participants.”

### Groups

Group create-or-get, PATCH, delete, membership batches, and role updates all
require `message_group_manage` (`scope` `owned`/`all`, `max_members`). Writes
to a missing, cross-app, or soft-deleted group return `404 not_found`; the one
exception is idempotent `DELETE` of an already soft-deleted group, which returns
`200` with the same metadata. Errors never reveal whether a missing id belongs
to another app or user.

`POST /groups` is a durable roster operation using `message_group_manage`, not
a send or an audience. It requires all five fields:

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
- Group creation has natural-key create-or-get semantics: existing manageable
  matching-kind groups return `created:false` with stored metadata and ignore
  requested mutable policy/limit values; deleted, kind-mismatched, or
  unauthorized label matches return `409 group_label_taken`. The creation body
  carries no initial member list (the creator becomes owner), and
  creation/membership batches are separate, so a group with only its owner is
  valid while batches continue. Labels remain reserved while soft-deleted until
  hard GC. No `bc-` broadcast group or reserved broadcast-label namespace
  remains; ordinary label tokens are the only label policy.

`PATCH /groups/{id}` accepts `postPolicy` and/or `memberLimit` (at least one).
`label`, `kind`, and `memberVisibility` are immutable (`400 invalid_json_body`
when unknown). `postPolicy` is `members` or `owners`. `memberLimit` must be
1–1,000,000; above `grant.max_members` is `403 capability_scope`, above runtime
`max_group_members` or below the current active member count is
`409 group_member_limit`. Returns `200 {group}`.

`DELETE /groups/{id}` soft-deletes the group; metadata, history, and pending
fan-out remain, reads follow the access matrix, and all new writes return
`404 not_found`. Hard GC purges only empty soft-deleted groups after
`group_membership_retention_days`, and only when no messages, threads, fan-out
jobs through audiences, or `audiences` rows reference the group. Group
hard-purge and label reuse are therefore delayed by audience/message retention
as well as `group_membership_retention_days` and the parent's 90-day broadcast
record window.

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

`GET /groups` accepts `limit` 1–50 (default 50), sealed `cursor`, and
`includeDeleted=true|false` (default false). Under `group_scope=member` it
lists groups where the caller has an active membership; under `all`, all groups
in the source app; soft-deleted groups appear only with `includeDeleted=true`.
`GET /groups/{id}` applies the same scope rules and returns metadata including
`deletedAt` for soft-deleted groups.

`GET /groups/{id}/members` accepts `limit` 1–200 (default 50) and a sealed
`cursor` over `auth_sub` order; entries are `{authSub, role, addedAt}`. Under `group_scope=all`
any group in the source app is readable; under `member` the caller must have
an active membership and either the group has `memberVisibility=members` or
the caller is an owner — a non-owner active member in an owners-only directory
gets `403 group_directory_forbidden`. Raw `authSub` values are opaque backend
identifiers consumed only by the parent server, which resolves display names;
the sealed cursor never exposes a readable `authSub` in a browser link.

### Threads and conversation sends

Conversation sends (`POST /groups/{id}/messages`, `POST /threads`,
`POST /threads/{id}/messages`) share content validation with direct sends:
`kind`, `subject`, `body`, `data`, `actionUrl`, `sourceRef`,
`idempotencyKey`, and `forwardToEmail`; `sourceApp` is rejected. They use
`message_send` and the uniform budget, and follow the recipient-path rules
above:

1. Capability verification (claim range 1–1,000,000).
2. Presence-strict body/field/label/recipient syntax validation: disallowed
   fields are rejected on presence including `[]`/`null`/`""`; route shapes
   select immediate, group-snapshot, or staged-audience delivery.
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
   deliveries and forward jobs or one group audience + fan-out job) and
   role/limit checks are atomic under `BEGIN IMMEDIATE`. Immediate paths create
   no audience.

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
| `POST /audiences/{id}/messages` | `audience_message` | `audienceId` | `kind`, `subject`, `body`, `data`, `actionUrl`, `sourceRef`, `forwardToEmail` (content fields only; forbidden fields rejected) |

Direct `POST /messages` keeps the version-1 hash and wire shape unchanged.

**`POST /groups/{id}/messages`** accepts optional `threadLabel` plus content
fields; `recipients` must be absent (`400 invalid_request`, including `[]` or
`null`). The actor must be an active group member; if `post_policy=owners`, also
an owner (active non-owner member → `403 group_post_forbidden`; non-member →
`404 not_found`). Targets are the current member snapshot at the group's
`membership_version` minus sender. One message (plus a new thread when
`threadLabel` is supplied, with the new message as thread root and a
group-bound thread), one internal `group` audience created directly in `sent`
state, and one durable pending `fanout_jobs` row are inserted in the same
transaction; no deliveries exist until the fan-out worker runs. Admission
checks per-principal pending jobs and global pending deliveries when those caps
are non-zero.

**`POST /threads`** creates a standalone thread or attaches a thread to an
existing visible unthreaded message:

- `rootMessageId` supplied: the actor must see that root (sender or non-deleted
  delivery recipient), else `404 not_found`. If the root is already attached to
  a thread → `409 thread_exists` (after idempotency replay). If the root is a
  group message, the group must be active and the actor must be an active
  member/owner per policy; the new group-bound thread is attached (`root.thread_id
  = thread.id`), and the first reply has `replyToMessageId` pointing at the root.
  With `recipients` omitted the delivery audience is the full current group
  snapshot excluding sender (async group snapshot fan-out); with `recipients`
  supplied it must be 1..`max_group_batch_recipients` unique current active
  group members excluding sender (non-member → `403 recipient_not_member`),
  delivered synchronously with no audience or fan-out job and no roster change.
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
  unique valid auth subs excluding sender; omission returns `400
  invalid_request`. Participants are actor + recipients, bounded by
  `min(max_group_batch_recipients, max_sync_recipients)`
  (`409 thread_participant_limit` if exceeded). The new message is the thread
  root, delivered synchronously to the recipients (not sender).

**`POST /threads/{id}/messages`** replies in an existing thread (group-bound or
standalone). Base access is required (active group member for group threads,
standalone participant for standalone threads, or sender/non-deleted delivery
visibility in that thread), else `404 not_found`. Optional `replyToMessageId`
must reference a visible message in the same thread, else `400 invalid_request`
(no hidden-message existence leak). Group-bound threads follow group policy:
with `recipients` omitted the reply is an async group snapshot send (group
audience + job) against the full current group snapshot minus sender; with
`recipients` supplied it is a synchronous one-message subset to active group
members only with no `thread_members` roster change, so the next
omitted-recipient reply still targets the full current group snapshot.
Standalone replies with `recipients` omitted go synchronously to all current
participants minus actor (zero → `400 no_recipients`); supplied recipients are
validated, added as `thread_members` participants within the limit, and are the
exact synchronous recipients; future omitted-recipient replies include them.

All three conversation routes plus the explicit-audience send return the same
envelope: `{message, thread?, fanout?, idempotentReplay}` with status `201`
(new) or `200` (replay). `thread` is omitted when a top-level group message
has no thread. `fanout` is present exactly for asynchronous sends (group
snapshot or staged audience) and omitted for every immediate/synchronous send;
it reports `state`, `audienceKind` (`group` or `explicit`), optional
`groupId`/`membershipVersion` (present only for group audiences), `recipientLimit`,
`targetCount`, `deliveredCount`, and `attempts`. `targetCount` is joined from
`audiences.target_count`; `fanout_jobs.message_id` is the sole
audience-to-message link. Deliveries and email jobs are never included; read
them through the paginated outbox detail.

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

### Thread participants

Thread membership uses the standard term **participants**, not “audience”.
Standalone threads (`group_id IS NULL`) own a bounded participant set in
`thread_members`: it is seeded from the root message's sender/deliveries plus
the creator, grows only through supplied reply recipients (and standalone
thread create recipients), and caps at
`min(max_group_batch_recipients, max_sync_recipients)`. Omitted-recipient
standalone replies are immediate/sync to the current participants minus the
sender. Group-bound threads store `group_id` and no `thread_members` roster:
they use the group's versioned membership at send time, posting follows
`post_policy`, and omitted-recipient group sends/replies fan out
asynchronously through a group audience snapshot.

Group-thread `recipients` supplied on root-attach or reply is a one-message
targeted delivery to active group members with no `thread_members` roster
change (immediate/sync); the next omitted-recipient reply targets the full
current group snapshot. Standalone thread `recipients` are added to
`thread_members` and affect future omitted-recipient replies. The
group-bound thread participants endpoint returns `400 invalid_request`; use
group members. Parent UI labels distinguish “Reply to group”, “Reply to
selected members (this message only)”, and standalone “Add participants.”

The two thread models are deliberately not merged into one participant table.
Group membership is external, continuously mutable, role-bearing, and can
reach 1,000,000 rows; a copied per-thread roster would be stale on the next
join or leave, scale as O(members × threads), and still would not answer the
`post_policy=owners` rule because a roster holds ids, not roles. The
participant set is also not reduced to a hash or Bloom filter: a hash of a set
cannot answer "is X in it" without the set, a probabilistic filter would trade
an indexed lookup for false positives, and both would lose the participant
identities the directory returns. Read access for both thread kinds is unified
in the delivery-filtered matrix above; only the reply requirement differs
(participant vs. active group membership plus policy), and
`callerIsParticipant` is returned only for standalone threads because that set
is the reply requirement the app cannot otherwise derive.

### Explicit audiences

All `/audiences` routes are capability-only (`message_send`) and return JSON
envelopes; request/response fields are presence-strict. Authorization is
creator-only: the service derives source app and owner exclusively from the
verified grant (`grant.SourceApp`, `grant.AuthSub`) and scopes every
create/get/add/seal/send/delete by `(source_app, created_by_auth_sub)`.
Another creator, another source app, and a missing audience all return the same
`404 not_found`; a non-owner cannot read state, replay a result, mutate, or
delete another creator's audience. There is no mixed service-token GET/DELETE
on the same route, and internal worker/GC access does not use these capability
routes. Group audiences use the sender's verified auth sub as creator. A
separate `/admin/audiences/{id}` service-token read/cleanup route is not
planned; any ops route would have to be separate.

Lifecycle is the minimum safety model, not ceremony:

- Explicit audiences: `collecting` (mutable, idempotent, bounded batches) →
  `sealed` (atomic freeze with service-counted target, immutable entries, zero
  allowed) → `sent` (bound to one fan-out job/message, not “delivered”).
- Group audiences: created directly in `sent` state for an async group snapshot
  send; they never expose `collecting`/`sealed`. The shared contract is the
  audience/job reference and target ownership, not one state machine. Seal is a
  preflight/commit point (automatic inside the broadcast completion action), not
  an extra admin step.
- An audience is a one-shot snapshot, not a mailing list: it is not a durable
  group, subscription list, or reusable named list. A repeat broadcast creates a
  new audience and rescans. Groups remain durable role-bearing rosters; thread
  participants remain the thread access roster. A future reusable named list
  needs its own resource/lifecycle/capability rather than stretching
  `audiences`.

App vs service responsibilities: the parent app owns targeting/eligibility and
scans auth; message-server never reads the auth database and treats `auth_sub`s
as opaque. The app wraps the multi-call protocol and reconciles its record; the
service owns the snapshot, count, idempotency, bounds, fan-out, and GC. The scan
guarantee is "eligible users observed by a bounded scan with a stable auth
total"; constant-total churn can miss an account, and auth keyset pagination is
a separate follow-up.

| Method | Route | Status | Behavior / response |
|---|---|---|---|
| POST | `/audiences` | 201 created / 200 existing | Body `{clientKey?}`; `clientKey` presence must be a visible 1..128-rune value (empty/null/whitespace/non-string → `invalid_request`); create-or-get an explicit audience in `collecting` state for `(grant.SourceApp, grant.AuthSub)`, keyed by `(source_app, created_by_auth_sub, client_key)`; returns `{audience, created}` where `audience` uses GET metadata. The owner-scoped `clientKey` lookup precedes open-cap accounting, so the creator's existing key is returned even at cap; another creator's identical key is a distinct audience charging that creator's cap |
| GET | `/audiences/{id}` | 200 | Metadata scoped to `(grant.SourceApp, grant.AuthSub)`; non-owner/other-app/missing → `404 not_found`; `messageId` is joined from the unique fan-out job by `audience_id` when present (omitted after job/message purge). Explicit: `{id, kind:"explicit", state, entryCount, targetCount?, createdAt, sealedAt?, sentAt?, messageId?}` (`targetCount` omitted while collecting). Group: `{id, kind:"group", state:"sent", groupId, membershipVersion, targetCount, createdAt, sealedAt, sentAt, messageId?}` (`entryCount` omitted) |
| POST | `/audiences/{id}/entries` | 200 | Body `{add:[auth_sub]}`; creator-only (`404 not_found` otherwise); `collecting` only (`sealed`/`sent` → `409 invalid_state`); entries `1..max_group_batch_recipients`, each visible 1..128 runes, whole batch `400 invalid_request` on any invalid item; repeated subs in-request are deduped (first occurrence is new/existing; repeats count as `unchanged`); same `BEGIN IMMEDIATE` transaction enforces `min(grant.max_recipients, max_group_recipients)` after dedupe (over grant → `403 capability_scope`, over runtime → `409 recipient_limit`, no partial writes); response `{added, unchanged, entryCount}` where `added` = new unique inserts, `unchanged` = existing plus intra-batch repeats, `entryCount` = total unique entries |
| POST | `/audiences/{id}/seal` | 200 | Creator-only (`404 not_found` otherwise); `collecting -> sealed` in one `BEGIN IMMEDIATE` transaction with `target_count = count(entries)` (0 allowed); before the transition the collecting entry count is re-checked against `min(grant.max_recipients, max_group_recipients)` (over grant → `403 capability_scope`, over runtime → `409 recipient_limit`, state remains `collecting`); idempotent for `sealed`/`sent` (returns stored metadata without re-checking caps); body if present must be empty |
| POST | `/audiences/{id}/messages` | 201 created / 200 replay | Creator-only (`404 not_found` after no matching sender-principal idempotency); content fields only; rejects forbidden presence (`groupId`, `threadId`, `replyToMessageId`, `recipients`, `sourceApp`, `label`, and other non-content fields) with `400 invalid_request`; idempotency lookup runs inside the same `BEGIN IMMEDIATE` transaction before audience state checks; `collecting` → `409 invalid_state`; `target_count = 0` → `400 no_recipients` before writes; `evaluateConversationBudget(target, false, limits)` (async) + `checkFanoutAdmission`; CAS `sealed -> sent`; insert message (`recipient_limit` = effective budget) and fan-out job (`audience_id` unique, `message_id` new) in the same transaction; returns conversation envelope with `fanout` (`audienceKind:"explicit"`, no group fields) |
| DELETE | `/audiences/{id}` | 200 | Creator-only (`404 not_found` otherwise, including for sent audiences); body `{success:true}`; delete `collecting`/`sealed` only in one `BEGIN IMMEDIATE` transaction (`DELETE ... WHERE id=? AND source_app=? AND created_by_auth_sub=? AND state IN (...)`), entries cascade and `client_key` is released; owner deleting `sent` → `409 invalid_state`; missing/other source_app/other creator → `404 not_found`; retry after delete → `404 not_found` (parent treats as cleaned) |

Response `messageId`/`targetCount`/`sealedAt`/`sentAt` are omitted when not
applicable; `messageId` is absent after GC cascades the job. A group audience
never exposes `entryCount` and is created directly in `sent`. Send
transaction/idempotency precedence:

1. The whole sequence runs in one `BEGIN IMMEDIATE` transaction. Check existing
   message/tombstone idempotency (`source_app`, principal, key) before any
   audience state lookup; matching key + hash returns replay (200) even if the
   audience is `sent`; different hash → `409 idempotency_conflict`; expired
   tombstone → `410 idempotency_expired` (the app recovers a sent audience via
   GET `messageId` while the job exists).
2. Load the audience by `(id, source_app, sender auth_sub)`; missing or
   non-owner → `404 not_found`.
3. `collecting` → `409 invalid_state`; `target_count = 0` → `400 no_recipients`;
   evaluate grant/runtime budget (`evaluateConversationBudget(target, false,
   limits)`) and `checkFanoutAdmission`.
4. CAS `UPDATE audiences SET state='sent', sealed_at=COALESCE(sealed_at, now),
   sent_at=now, updated_at=now WHERE id=? AND source_app=?
   AND created_by_auth_sub=? AND state='sealed'`; require one row.
5. Insert message and fan-out job (`audience_id` unique, `message_id` = new
   message, target joined from audience); on idempotency unique conflict roll
   back and resolve via the existing conflict/replay helper.
6. Request hash: `op:"audience_message"` including `audienceId` plus the
   existing content fields; key/principal excluded.

Explicit audiences do not exclude the sender by send-call behavior; sender
exclusion is an entry/scan property (`excludeAuthSub` = initiating admin), not
a property of the sending call. The initiating admin is the audience creator and
only they can resume/abandon/clean it up; another admin is included if present
in entries. Group audiences exclude the sender by snapshot construction and use
that sender auth sub as creator.

Bounds and settings are distinct phases:

- Entries are capped cumulatively by `min(grant.max_recipients,
  max_group_recipients)` at add and seal and re-evaluated at send; seal
  freezes the service-counted target.
- `max_open_audiences_per_principal` (default 4, min 0, max 1000, unit
  “audiences”; 0 disables) caps pre-send `collecting` + `sealed` explicit
  audiences per `(source_app, created_by_auth_sub)`. Only new audience creation
  counts; the owner-scoped `clientKey` lookup precedes the cap; cap breach
  returns `429 audience_limit`. The creator is charged; another creator's
  identical `clientKey` is a separate audience under their own cap.
- `fanout_max_pending_jobs_per_principal` remains active and distinct: it caps
  post-send `pending`/`sending` fan-out jobs per principal (enforced for every
  async send in `checkFanoutAdmission`). Neither cap replaces the other.
- `audience_retention_days` (default 90, min 1, max 3650) controls
  unreferenced-audience GC separately from the active
  `group_membership_retention_days`.

Recovery, metadata ownership, and cleanup contract:

- Create-or-get `clientKey`, idempotent entry batches, idempotent seal, and send
  idempotency lookup before state checks inside one transaction support safe
  retries. GET returns `messageId` while the fan-out job exists; after message
  GC cascades the job, a `sent` audience has no `messageId` and is terminal
  history that is never resent.
- Reconcile from GET/status errors: `sent` with `messageId` recovers a lost
  send response; `sent` without `messageId` is terminal sent-history;
  `sealed` with zero target becomes `no_recipients`; a new key against a `sent`
  audience returns `invalid_state`; an abandon/send race is resolved by GET or
  DELETE `invalid_state` reconciliation. Non-transient structured errors
  (`invalid_request`, `capability_scope`, `recipient_limit`, `audience_limit`,
  `invalid_state`, `idempotency_conflict`, `idempotency_expired`,
  `no_recipients`, `not_found`) stop the workflow; transport/429
  rate-limit/backlog/auth-unavailable errors stay resumable.
- Cleanup sweep: terminal non-sent broadcast records (`stopped`,
  `no_recipients`, `abandoned`) retain `audienceId` until DELETE succeeds or
  returns `not_found`; the parent attempts cleanup on the terminal transition
  and sweeps those records before creating a new audience. The sweep is
  owner-only: each admin considers only records whose `excludeAuthSub` matches
  their verified session auth sub, so another admin's record and audience are
  untouched. Success/`not_found` clears `audienceId`; `invalid_state`
  reconciles a concurrent send via GET; transient failure retains the id and
  returns a retryable error without creating a new audience. GC
  (`audience_retention_days`) is the mandatory safety net for crashes, lost
  responses, or direct API clients that never clean up; owner cleanup with
  retention as backstop is the normal path.
- `audiences.target_count` is the single owner of the frozen target size for
  both kinds (group audiences always >=1; explicit sealed >=0; explicit sent
  >=1 and zero never creates a message/job). Worker/reporting/outbox/admin paths
  join `fanout_jobs.audience_id -> audiences.id`; no target count is copied onto
  `fanout_jobs`. `fanout_jobs.message_id` is the single owner of the
  audience-to-message link, and `UNIQUE(audience_id)` allows at most one job per
  audience (exactly one job while the message exists). The
  `delivered_count <= target_count` bound is worker/application-enforced after
  joins, not a same-row DB CHECK; admission sums clamp each row
  (`COALESCE(SUM(MAX(target_count - delivered_count, 0)), 0)`).
- GC/retention chain: message GC cascades `fanout_jobs`, leaving the `sent`
  audience unreferenced; unreferenced audiences older than
  `audience_retention_days` (by `updated_at`) are purged in `gcBatchSize`
  batches with the `audiencesPurged` counter and entries cascading, before
  membership-interval and group hard-purge stages (which never abort on FK
  errors). Group hard-purge requires no messages, threads, fan-out jobs through
  audiences, or `audiences` rows referencing the group. Do not add extra states
  (editing/partial seal), speculative list/convenience endpoints, or
  compatibility/old-cursor decoding.

### Outbox detail pagination, metadata, and summaries

`GET /outbox/{id}` keeps `message`, `deliveries`, `emailJobs` and adds:

- optional `group` (`id`, `label`, `kind`, `postPolicy`, `memberVisibility`),
  optional `thread` (`id`, `label`, `rootMessageId`), optional `fanout`
  (`state`, `audienceKind`, optional `groupId`, optional `membershipVersion`,
  `recipientLimit`, `targetCount`, `deliveredCount`, `attempts`, optional
  `lastError`, optional `failedAt`; `groupId`/`membershipVersion` are present
  only for group audiences and `targetCount` is joined from
  `audiences.target_count`);
- `recipientLimit`, `deliverySummary` (`unread`, `read`, `archived`, `deleted`,
  `total`), `emailJobSummary` (`pending`, `sending`, `sent`, `failed`,
  `skipped`, `total`), `deliveriesHasMore`, `emailJobsHasMore`, and optional
  `nextDeliveriesCursor`/`nextEmailJobsCursor`;
- query parameters `deliveriesLimit` and `emailJobsLimit` (1–100, default 100),
  `deliveriesCursor`, and `emailJobsCursor`.

Ordering uses the internal delivery `seq` everywhere: inbox lists newest first
(`seq DESC`); outbox deliveries and joined email jobs page ascending by the
delivery `seq` (`ORDER BY d.seq ASC`; email-job pages use the joined delivery's
`seq`). Cursors are sealed envelopes (see Cursors below) bound to the route,
message id, and list (outbox deliveries and outbox email jobs have distinct
route bindings); malformed, legacy/plain, tampered, wrong-route,
wrong-message, or oversized cursors return `400 invalid_cursor`. `*HasMore`
indicates another page; clients follow cursors while true.

Summaries for messages whose target/delivered/fan-out total is ≤10,000 rows
(`outboxSummaryMaxRows = 10000`) are returned in the same read transaction;
the target bound joins `audiences.target_count` through the fan-out job. Larger
fan-out messages omit `deliverySummary` and `emailJobSummary` to bound work;
clients use the O(1) `fanout` counters (`targetCount`/`deliveredCount`) and page
through details. `0` total is summarized; `10001` omits.

### Cursors

Every list cursor is sealed before it leaves the service. The codec lives in
`internal/cursor` and is constructed at startup with an HKDF-SHA256-derived
AES-256-GCM key from the required service-only `MESSAGE_CURSOR_KEY` using a
fixed salt/info domain string. `MESSAGE_CURSOR_KEY` is independent of
`MESSAGE_API_TOKEN`; bootstrap generates it in `.env.message` (mode 600), it is
never forwarded to the app or seed, and startup fails when it is missing, blank,
or shorter than 32 bytes.
Envelope: `base64url(12-byte random nonce || AES-256-GCM ciphertext/tag)` over a
strict JSON payload; AAD binds the route (plus the message id for outbox
routes). The service accepts at most 2048 bytes; the parent app’s 1024-character
opaque bound remains satisfied and a max-shape test checks it. Payloads keep the
internal `{v:1, route, ...}` marker, validate strictly after decryption, require
`seq > 0` for delivery lists, and use distinct `outbox_deliveries` /
`outbox_email_jobs` route constants so cross-list reuse is rejected:

- inbox: `{v:1, route:"inbox", seq}` (DESC successor = last delivery `seq`);
- outbox deliveries: `{v:1, route:"outbox_deliveries", messageId, seq}` (ASC);
- outbox email jobs: `{v:1, route:"outbox_email_jobs", messageId, seq}` (ASC,
  joined delivery `seq`);
- group members/thread participants: `{v:1, route, authSub}` (alphabetical,
  encrypted so no readable `auth_sub` reaches a browser link);
- created-at lists (groups, group messages, thread messages, admin fan-out):
  `{v:1, route, createdAt?, id?}`.

There is no envelope version/key-id or legacy cursor decoding. Any failure maps
to `400 invalid_cursor`; old unsealed cursors are rejected. Rotating
`MESSAGE_CURSOR_KEY` invalidates every outstanding cursor while the unchanged
service token still authenticates; rotating `MESSAGE_API_TOKEN` rejects
service-token clients while existing cursors still open under the unchanged
cursor key. Cursors are disposable page links.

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
(`pending`, `sending`, `complete`, `failed`), `limit` 1–100 default 50, and a
sealed keyset cursor `(createdAt, messageId)`. Each job shows `messageId`,
`audienceKind` (`group` or `explicit`, always present), optional `groupId` and
`membershipVersion` (present only for group audiences), `state`, `targetCount`
(joined from `audiences.target_count`), `deliveredCount`, `attempts`, optional
`lastError`/`failedAt`, and timestamps. `POST /admin/fanout/{message_id}/retry`
requeues a `failed` job only while `now <= failed_at +
fanout_failed_retention_days`; it resets attempts/backoff/error/lease to
`pending` while preserving cursor and delivered count. Missing jobs return
`404 not_found`; non-failed or expired-retention jobs return
`409 fanout_not_retryable`.

### Error codes

| Code | HTTP | Trigger |
|---|---|---|
| `invalid_request` | 400 | Bad field value, duplicate recipient, bad URL, extra `sourceApp`, disallowed field presence (`[]`/`null`/`""`), malformed group/member/thread/audience input, sender in immediate recipient list, cross-thread/hidden reply target, standalone thread create without root or recipients, zero/oversize/invalid audience entry batch or `clientKey` |
| `invalid_json_body` | 400 | Malformed JSON, non-object, trailing data, unknown field, wrong type |
| `invalid_cursor` | 400 | Malformed, legacy/unsealed, tampered, wrong-route, wrong-message, or oversized (>2048-byte service bound) sealed cursor |
| `invalid_verification` | 400 | Expired, invalid, or reused verification token |
| `invalid_setting` | 400 | Unknown, out-of-range, or invalid admin setting |
| `no_recipients` | 400 | Group/thread/immediate send resolves to zero deliverable recipients, or a sealed explicit audience has `target_count = 0` (no writes) |
| `unauthorized` | 401 | Missing/bad service token |
| `capability_required` | 401 | Missing capability header |
| `invalid_capability` | 401 | Malformed/expired/wrong-purpose capability or bad claims |
| `capability_scope` | 403 | Valid capability without needed claim, recipient/group/audience budget above grant (including cumulative entry cap), or group member count above grant `max_members` |
| `group_directory_forbidden` | 403 | Member directory request by non-owner active member when `memberVisibility=owners` |
| `group_post_forbidden` | 403 | Active member posting in a group/thread with `postPolicy=owners` while not an owner |
| `recipient_not_member` | 403 | Explicit group-thread subset contains a non-current member |
| `not_found` | 404 | Missing/cross-app/unauthorized resource, non-member content access, unknown route/method |
| `idempotency_conflict` | 409 | Same namespace/key with a different canonical request |
| `idempotency_expired` | 410 | Live tombstone with the same key/hash after the message was purged |
| `invalid_state` | 409 | Illegal inbox transition, explicit-audience transition (entries/seal/send/delete), or send against an audience not in `sealed` |
| `invalid_email_state` | 409 | Admin retry from a non-`failed` job |
| `group_label_taken` | 409 | Create label exists for mismatched kind/unmanageable/soft-deleted group |
| `group_owner_required` | 409 | Membership batch/role change would leave zero active owners |
| `group_member_limit` | 409 | Group member count/limit exceeds runtime or stored group limit |
| `recipient_limit` | 409 | Conversation/audience target exceeds runtime `max_group_recipients` (entry add/seal cap or send), or sync `max_sync_recipients` |
| `thread_exists` | 409 | `POST /threads` root message already attached to a thread |
| `thread_participant_limit` | 409 | Standalone participant set exceeds `min(max_group_batch_recipients, max_sync_recipients)` |
| `fanout_not_retryable` | 409 | Admin retry of non-failed job or failed retention expired |
| `email_disabled` | 409 | Address write while SMTP is not configured |
| `rate_limited` | 429 | Any rate-limit bucket or verification resend cooldown |
| `audience_limit` | 429 | Open-audience cap (`max_open_audiences_per_principal`) reached for `(source_app, created_by_auth_sub)` when creating a new explicit audience; existing `clientKey` lookup is returned before the cap check |
| `fanout_backlog_full` | 429 | Async fan-out admission cap reached (global pending deliveries or per-principal pending jobs), including staged audience sends |
| `payload_too_large` | 413 | Request body over 1 MiB |
| `unsupported_media_type` | 415 | Missing or non-JSON content type |
| `auth_unavailable` | 503 | Capability verifier cannot reach auth |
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
| `read` | `rate_limit_read` (120/window) | Inbox/outbox reads and state updates, soft delete, all group/thread/member/participant reads, and GET `/audiences/{id}` |
| `address` | `rate_limit_address` (10/window) | Address PUT/DELETE/confirm and preference PATCH |
| `gc` | `rate_limit_gc` (2/window) | Admin GC route, keyed by service principal |
| `settings_write` | `rate_limit_settings_write` (10/window) | Admin settings PATCH, keyed by service principal |
| `group_manage` | `rate_limit_group_manage` (60/window) | Group create/PATCH/DELETE, membership batch, role update |
| `group_send` | `rate_limit_group_send` (30/window) | Group/thread conversation sends and explicit-audience POST create/entries/seal/messages and DELETE, keyed per principal |
| `group_send_global` | `rate_limit_group_send_global` (300/window) | Shared by all group/thread conversation sends and explicit-audience mutations |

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

### Set up Gmail SMTP

This walkthrough enables verification and forwarding email through Gmail SMTP
using a dedicated free Gmail account. Gmail SMTP host, port, and TLS defaults
are built in: leaving `MESSAGE_SMTP_HOST` empty selects `smtp.gmail.com`, port
`587`, and STARTTLS. Sender identity is not derived: to enable Gmail SMTP, set
`MESSAGE_SMTP_FROM`, `MESSAGE_SMTP_USERNAME`, and `MESSAGE_SMTP_PASSWORD`
explicitly in `.env.message`. Both FROM and USERNAME must be the exact Gmail
account address; PASSWORD is a 16-character Google app password. Setting only
one or two of those three values fails startup. Never commit filled-in
credentials. Variable names, defaults, and override guidance are owned by
[`templates/.env.message.example`](../templates/.env.message.example).

Gmail sends from its Gmail address, not `noreply@DOMAIN`. Free Gmail is
intended for low-volume use: Google limits sending to 500 recipients in a
single email and 500 emails per day.

Do not substitute Cloudflare Email Service for this service: Cloudflare
generates its own `Message-ID` header (the header is platform-controlled),
while the message server relies on a stable `job-id@from-domain` `Message-ID`
and matching `In-Reply-To`/`References` headers that Stage 9 verifies in
delivered `.eml` files. Cloudflare Workers Free also sends only to verified
destination addresses in that Cloudflare account, so forwarding to arbitrary
recipients would require Workers Paid.

#### Prerequisites

- A dedicated free Gmail account with 2-Step Verification enabled, a
  16-character Google app password, and the account's exact Gmail address for
  both `MESSAGE_SMTP_FROM` and `MESSAGE_SMTP_USERNAME`.
- A separate real mailbox you can read for the verification and forwarding
  test.
- A completed deployment (`./deploy.sh` has run) with `DOMAIN` set in `.env`,
  so Compose provides `PUBLIC_ORIGIN=https://${DOMAIN}` and
  `DEPLOYMENT_NAME`. For local or non-Compose runs, set `PUBLIC_ORIGIN`
  explicitly (it is required at startup). `PUBLIC_ORIGIN` is used for
  verification-link origin checks, not to derive SMTP sender identity.
- Outbound TCP access from the Docker host to `smtp.gmail.com` on port `587`
  (STARTTLS) or `465` (implicit TLS). The template attaches only `message` to
  the non-internal `egress` network; no ports are published. Preserve that
  egress path if you customize the Compose file.

#### Choose the Gmail sender address

Create or choose a dedicated Gmail account and use the exact Gmail address
shown for that account as both `MESSAGE_SMTP_FROM` and `MESSAGE_SMTP_USERNAME`.

- Gmail usernames are 6-30 characters using letters, numbers, and periods
  only. Any available username that satisfies those rules is fine; there is no
  required naming pattern or derivation from `DOMAIN`.
- Gmail ignores periods in addresses: `noreply.example.com@gmail.com` and
  `noreplyexamplecom@gmail.com` are the same mailbox. Periods do not create a
  separate account, and a dotted form is unavailable when the undotted
  username is already taken.
- Use the exact Gmail address shown for the account as both
  `MESSAGE_SMTP_FROM` and `MESSAGE_SMTP_USERNAME`. Do not use
  `noreply@DOMAIN`: free Gmail sends as its Gmail address.

#### Enable 2-Step Verification and create an app password

Google no longer supports signing in to SMTP with only a Google account
password ("less secure apps"), and Google issues app passwords only for
accounts with 2-Step Verification enabled. This service authenticates with an
SMTP username and password (it does not implement Google OAuth), so 2-Step
Verification is required on the dedicated sending account; there is no
supported way to skip it with this setup.

1. Sign in to the dedicated Google account and enable **2-Step Verification**
   at [Google Account security](https://myaccount.google.com/security), using
   an authenticator app or Google prompt (accounts secured only by security
   keys may not offer app passwords). Google may ask for phone or recovery
   details when creating a new account.
2. Create an app password at
   [Google Account app passwords](https://myaccount.google.com/apppasswords).
   Name it for this deployment (for example, `web-starter-app SMTP`) and copy
   the 16-character password, omitting any displayed spaces.
3. Keep the app password out of commits and logs. Changing the Google account
   password revokes app passwords; generate a new app password and update
   `.env.message` if that happens. Work or school accounts may have app
   passwords disabled by their administrator; use a personal Gmail account.

#### Configure `.env.message` on the host

Only the `message` container loads `.env.message`; do not put SMTP credentials
in `.env`, `.env.app`, or `.env.seed`. From the project root on the host, edit
`.env.message` (mode `600`) and set all three required Gmail values explicitly:

```dotenv
MESSAGE_SMTP_FROM=<exact Gmail account address>
MESSAGE_SMTP_USERNAME=<same exact Gmail account address>
MESSAGE_SMTP_PASSWORD=<16-character Google app password, no spaces>
```

- All three values are required to enable Gmail SMTP. The service does not
  derive `MESSAGE_SMTP_FROM` or `MESSAGE_SMTP_USERNAME`, and does not copy one
  to the other. For Gmail SMTP (host unset or `smtp.gmail.com`), setting only
  part of the trio fails startup.
- Leave all SMTP values unset to keep all email features disabled.
- `MESSAGE_SMTP_PASSWORD` is the 16-character app password, not the Google
  account password. The Gmail host, port, and TLS mode still default to
  `smtp.gmail.com`, `587`, and `starttls`; set `MESSAGE_SMTP_PORT=465` and
  `MESSAGE_SMTP_TLS=implicit` to use implicit TLS instead.
- For a different SMTP setup, override `MESSAGE_SMTP_HOST`,
  `MESSAGE_SMTP_PORT`, `MESSAGE_SMTP_TLS`, `MESSAGE_SMTP_FROM`,
  `MESSAGE_SMTP_USERNAME`, and/or `MESSAGE_SMTP_PASSWORD`. A custom host
  requires `MESSAGE_SMTP_FROM`; username and password must be set together or
  both empty for an unauthenticated relay. `MESSAGE_SMTP_TLS=none` is only for
  loopback or private relays without SMTP authentication; never use it for
  Gmail.
- Verification-link origins are validated against the shared `PUBLIC_ORIGIN`;
  there is no separate allowlist override. Keep `PUBLIC_ORIGIN` set to the
  canonical app origin (`https://${DOMAIN}` in Compose). It does not derive
  SMTP sender identity.

#### Recreate the message service

From the project root on the host (after `./deploy.sh` has written
`DEPLOYMENT_NAME`):

```bash
chmod 600 .env.message
docker compose up -d --force-recreate --wait --wait-timeout 300 message
docker compose ps message
```

Compose creates and attaches the non-internal `egress` network as part of
this recreate. If startup rejects the configuration, inspect
`docker compose logs message`, correct `.env.message`, and rerun the command
above. Do not print or paste `.env.message` when sharing errors.

#### Verify from the app

1. Sign in and open `/messages/settings`; save the real mailbox address and
   open the verification link from the received email.
2. Confirm the message was sent from the Gmail address and that the receiving
   mailbox shows SPF, DKIM, and DMARC passing in the original headers
   (authentication is for the Gmail domain).
3. Enable forwarding, send a test message with email forwarding enabled, and
   confirm the forwarded message arrives and the outbox email job reaches
   `sent`. Confirm the delivered `Message-ID` matches the app's
   `<job-id@FROM-domain>` form (the domain comes from `MESSAGE_SMTP_FROM`,
   usually `gmail.com`) and replies carry `In-Reply-To`/`References`. When the
   test mailbox is Gmail, use **Show original** and download the original
   message for `.eml` checks; do not use a forwarded copy, which changes
   headers.
4. Confirm `docker compose logs message` contains no mailbox address, payload,
   verification token, or SMTP credentials.

#### Troubleshooting

Inspect the sanitized email-job error and the Gmail account's sent mail:

- Startup fails when `PUBLIC_ORIGIN` is missing or invalid: ensure the Compose
  template forwards `PUBLIC_ORIGIN=https://${DOMAIN}` to `message`, or set a
  canonical `PUBLIC_ORIGIN` for non-Compose runs.
- Startup fails because `MESSAGE_SMTP_FROM`, `MESSAGE_SMTP_USERNAME`, or
  `MESSAGE_SMTP_PASSWORD` is missing for Gmail SMTP: set all three explicitly.
  There is no derived Gmail address and one identity value does not default to
  the other.
- `auth_error` (SMTP 535): wrong username or app password. Use the full Gmail
  address and the 16-character app password from an account with 2-Step
  Verification enabled (omit spaces; do not use the Google account password).
  A Google password change revokes app passwords.
- `smtp_550`: Gmail refused the sender or recipient. Verify
  `MESSAGE_SMTP_FROM` matches the exact Gmail address and check Gmail's daily
  sending limits or account restrictions.
- `tls_error`: the port and `MESSAGE_SMTP_TLS` disagree; use `587` with
  `starttls` or `465` with `implicit`.
- `timeout` or `network_error`: check host DNS, outbound TCP access to
  `smtp.gmail.com` on port `587` or `465`, and that `message` is attached to
  `egress`.
- If Stage 9 reports a `Message-ID` or threading-header mismatch, inspect the
  downloaded original `.eml` headers. This service uses SMTP, not the Gmail
  API (which overwrites custom `Message-ID`), and depends on Gmail preserving
  the custom `Message-ID`, `In-Reply-To`, and `References` headers submitted
  over SMTP; rendered mailbox views and forwarded copies are not valid header
  checks.
- Other failures: see [Failure modes](#failure-modes), correct the
  configuration, and retry the job from the admin email controls.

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
   app from its canonical `PUBLIC_ORIGIN` and must match the service's own
   canonical `PUBLIC_ORIGIN`.
3. `POST /addresses/confirm {token}` performs one conditional update matching
   `(auth_sub = caller, verification_hash = sha256(token), expires_at > now)`,
   sets `verifiedAt`, and clears the hash/expiry. Expired, invalid, reused, or
   cross-subject tokens return `400 invalid_verification`. Concurrent
   confirmation succeeds exactly once.
4. Forwarding remains off until `PATCH /preferences {forwardToEmail: true}`.

### Sender, SMTP, and threaded headers

SMTP is configured only in `.env.message` (see
[`templates/.env.message.example`](../templates/.env.message.example)). When any
of `MESSAGE_SMTP_HOST`, `MESSAGE_SMTP_FROM`, `MESSAGE_SMTP_USERNAME`, or
`MESSAGE_SMTP_PASSWORD` is set, SMTP is enabled; otherwise all email features
are disabled: address writes return `email_disabled`, and a requested forward is
recorded as a `skipped` job (`email_disabled`) while the inbox delivery still
succeeds. `MESSAGE_SMTP_PORT` defaults to 587 and `MESSAGE_SMTP_TLS` to
`starttls` (`implicit` and `none` are the other modes).

With `MESSAGE_SMTP_HOST` empty, Gmail defaults select host `smtp.gmail.com`,
port `587`, and `starttls`. Gmail SMTP requires all three of
`MESSAGE_SMTP_FROM`, `MESSAGE_SMTP_USERNAME`, and `MESSAGE_SMTP_PASSWORD`
explicitly; sender identity is never derived from `PUBLIC_ORIGIN` or copied
between FROM and USERNAME. A custom host requires `MESSAGE_SMTP_FROM`, and
username/password must be set together (or both empty for an unauthenticated
relay). `PUBLIC_ORIGIN` is required at startup and is the only accepted
verification-link origin; it is independent of SMTP sender identity.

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

See the Gmail SMTP setup walkthrough above for 2-Step Verification, app
password, real-mailbox testing, and header checks. For Gmail SMTP, set both
`MESSAGE_SMTP_FROM` and `MESSAGE_SMTP_USERNAME` to the exact Gmail account
address.

## Fan-out worker

Async sends create one `fanout_jobs` row and no deliveries initially: group
snapshot sends (top-level group messages and group-thread root-attach/replies
with `recipients` omitted) create a group audience in `sent` state; staged
explicit-audience sends bind the sealed explicit audience to the job. A second
worker loop claims pending jobs with a 120 s lease and a stale-claim reclaim
path, then reads the next `fanout_batch_size` slice according to the joined
audience kind:

- **group**: the current group membership snapshot at the audience's stored
  `membership_version`: active members whose `added_version <=
  membership_version < removed_version`, ordered by `auth_sub` after the saved
  `cursor_auth_sub`, excluding the sender.
- **explicit**: the frozen `audience_entries` rows ordered by `auth_sub` after
  the saved `cursor_auth_sub`; the sender is included if present in entries.

Membership intervals are retained by GC while any pending/sending or retryable
failed group-audience job can still need them (join through `audiences`). Each
batch runs in its own `BEGIN IMMEDIATE` transaction, inserts deliveries plus
optional forward jobs with `ON CONFLICT` idempotency, updates the
cursor/delivered count and renews the lease, and commits; a lost claim or
failed batch rolls back cleanly and retries with exponential backoff
(`fanout_max_attempts`, `fanout_retry_base_seconds`,
`fanout_retry_max_seconds`). A long job releases the claim as pending between
bounded ticks so it does not consume its attempt budget.

Target count is read from `audiences.target_count` via join and
`fanout_jobs.message_id` is the sole audience-to-message link. On completion the
worker verifies `delivered_count = target_count` and the message's delivery
count matches `target_count`; a mismatch marks the job `failed` with sanitized
`last_error='snapshot_mismatch'` rather than completing short. If
`delivered_count >= target_count` while remaining recipients still exist, the
worker fails the job with sanitized `target_mismatch` instead of looping with
zero-limit claims. Failed jobs remain retryable via the admin routes for
`fanout_failed_retention_days` (now stored in `failed_at`); after that window
GC purges the message's remaining deliveries, forward jobs, and the message
(creating an idempotency tombstone even when zero deliveries remain). Logs
contain ids, counts, and sanitized error codes only.

Admission at async send (inside the send transaction) checks current runtime
settings: when `fanout_max_pending_jobs_per_principal > 0`, pending/sending
fan-out jobs for the sender principal may not exceed the cap; when
`fanout_max_pending_deliveries > 0`, the estimated remaining pending deliveries
across pending/sending jobs (joining `audiences.target_count` and clamping each
row's negative difference to zero) plus the new target count may not exceed the
cap. Either refusal rolls back creation and returns
`429 fanout_backlog_full`. Synchronous sends bypass backlog admission but obey
`max_sync_recipients` and the budget checks.

## Settings and retention

First-boot settings seeds come from `MESSAGE_*` variables in `.env.message`
(see the example file for all 36 names); afterwards the `settings` table is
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
| `max_group_recipients` | 100000 | 1–1000000 | Max deliveries per group/thread conversation message or staged-audience entry cap |
| `max_group_batch_recipients` | 1000 | 1–10000 | Max entries in one membership batch, immediate recipient list, or audience entry batch |
| `max_sync_recipients` | 1000 | 1–10000 | Max deliveries in a synchronous conversation send / participant limit component |
| `fanout_batch_size` | 1000 | 1–10000 | Deliveries and jobs inserted per fan-out batch |
| `fanout_max_attempts` | 5 | 1–20 | Fan-out attempts before failed |
| `fanout_retry_base_seconds` | 30 | 1–3600 | Fan-out retry backoff base |
| `fanout_retry_max_seconds` | 3600 | 1–86400 | Fan-out retry backoff cap |
| `fanout_failed_retention_days` | 7 | 1–365 | Failed fan-out retry window before GC purge/tombstone |
| `fanout_max_pending_deliveries` | 1000000 | 0–100000000 | Global pending fan-out delivery admission cap; `0` disables |
| `fanout_max_pending_jobs_per_principal` | 10 | 0–10000 | Per-principal pending/sending fan-out job cap after send; `0` disables |
| `max_open_audiences_per_principal` | 4 | 0–1000 | Open explicit audiences (`collecting`+`sealed`) per `(source_app, created_by_auth_sub)` creator before send; `0` disables |
| `group_membership_retention_days` | 90 | 1–3650 | Removed membership interval retention and empty deleted group retention |
| `audience_retention_days` | 90 | 1–3650 | Unreferenced audience retention (separate from membership retention) |
| `rate_limit_group_manage` | 60 | 1–100000 | Group management writes per principal per window |
| `rate_limit_group_send` | 30 | 1–100000 | Group/thread sends and explicit-audience mutations per principal per window |
| `rate_limit_group_send_global` | 300 | 1–100000 | Shared group/thread send and explicit-audience mutation requests per window |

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
  idempotency_tombstone_days`. Message deletion cascades its `fanout_jobs` row
  (audience becomes unreferenced); a retained `sent` audience without a job or
  `messageId` is expected terminal history and is never resent.
- Failed fan-out messages, remaining deliveries, forward jobs, and needed
  membership intervals are retained while `failed_at + fanout_failed_retention_days
  >= now`, allowing admin retry. Once expired, GC purges remaining deliveries/
  jobs, creates a tombstone from the request hash, and deletes the message
  (cascading the fan-out job), including zero-delivery failures.
- Unreferenced audiences older than `audience_retention_days` (measured from
  `updated_at`) are purged in bounded `gcBatchSize` batches after message GC
  and before membership-interval and group hard-purge stages; entries cascade
  and the `audiencesPurged` GC counter increments. An audience referenced by a
  fan-out job is never purged.
- Tombstones past `expires_at` are deleted by GC; after that a new send with
  the same key is allowed. A live tombstone with the same hash returns
  `410 idempotency_expired`; with a different hash `409 idempotency_conflict`.
- Terminal email jobs older than `email_job_retention_days` are deleted;
  `pending` and `sending` rows are never deleted.
- Removed membership intervals are retained while any pending/sending or
  retryable failed group-audience job's snapshot version could need them
  (`added_version <= membership_version < removed_version`, joined through
  `fanout_jobs.audience_id -> audiences.id`), then for
  `group_membership_retention_days` after `removed_at` before purge.
- Empty threads (no remaining messages) are deleted, cascading
  `thread_members`; `root_message_id` becomes NULL if the root is purged while
  replies remain. Soft-deleted groups with no messages, threads, fan-out jobs
  through audiences, or `audiences` rows referencing the group are hard-purged
  after `group_membership_retention_days`, cascading memberships and freeing the
  label for reuse; active groups are never purged. Audience/message retention
  and the parent's 90-day broadcast-record window extend the effective label
  reuse delay.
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
| `MESSAGE_API_TOKEN` missing/blank | Startup fails non-zero with a clear error; the service never runs with unauthenticated service routes |
| `MESSAGE_CURSOR_KEY` missing/blank/shorter than 32 bytes | Startup fails non-zero with a clear error naming `MESSAGE_CURSOR_KEY`; the service never runs with an ephemeral or token-derived cursor key |
| `MESSAGE_API_TOKEN` rotated | Every service-token client receives `401 unauthorized`; outstanding sealed cursors remain valid because they use the unchanged `MESSAGE_CURSOR_KEY`; update service clients |
| `MESSAGE_CURSOR_KEY` rotated | Every outstanding sealed cursor fails with `400 invalid_cursor`; service-token auth and audience/message state are unchanged; clients refresh page links (cursors are disposable) |
| SQLite unavailable at `/healthz` | `503 {"status":"unavailable"}`; startup fails on schema/version/shape mismatch |
| Open-audience cap reached | New explicit audience creation returns `429 audience_limit`; existing `clientKey` get is still returned; parent terminal cleanup sweep releases terminal non-sent records and retaining the id makes cleanup retryable |
| SMTP not configured | Address writes return `409 email_disabled`; forward requests become skipped jobs; inbox works |
| SMTP transient outage | Jobs retry with backoff up to `email_max_attempts`, then fail; admin retry requeues |
| SMTP permanent rejection | Job fails with sanitized `smtp_NNN`; admin retry available |
| Worker process crashes | Email sending leases expire after 120 s and are reclaimed; stale results are discarded by claim-token CAS; at-least-once delivery. Fan-out leases reclaim and resume from the saved cursor and audience version/entries |
| Fan-out backlog full | Async conversation/audience send returns `429 fanout_backlog_full`; synchronous sends and direct sends continue |
| Fan-out failed | Job `state=failed` kept for failed retention with sanitized `last_error` (`target_mismatch`/`snapshot_mismatch`, etc.); visible in `/admin/fanout`; retryable until retention expires, then GC purges and tombstones |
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
   `./data/message/db/message.db` exists. On fresh data confirm the exact
   14-table schema and new owner-scoped audience client-key index exist, and
   the seed registered the four purposes (fresh auth DB) and that admin
   settings show 36 fields. Confirm startup rejects an old 12-table/mutated
   directory and the prior global `uq_audiences_source_client` index, fails
   when `MESSAGE_API_TOKEN` or `MESSAGE_CURSOR_KEY` is unset/blank (and when the
   cursor key is shorter than 32 bytes), and succeeds when both are set.
   Rotate only `MESSAGE_API_TOKEN`: old service token gets `401` while an
   existing cursor still opens under the unchanged cursor key. Rotate only
   `MESSAGE_CURSOR_KEY`: old cursor gets `400 invalid_cursor` while the
   unchanged service token still authenticates.
2. Send a service message via the app container on the backend network and
   read it from the recipient's inbox. Then send a user-capability message,
   read it from that user's outbox, replay the same `idempotencyKey` for `200`,
   and change the body for `409`.
3. Page the inbox with sealed cursor/limit across >100 rows and confirm every
   delivery appears once, newest first; repeat for outbox deliveries and email
   jobs (>100 rows) and confirm directory links carry sealed cursors only (no
   readable `auth_sub`, within bounds) and old plain cursors return
   `400 invalid_cursor`.
4. Create a group, add/remove members in batches, verify visibility/policy and
   owner rules, send group messages, start a thread, reply to all and to a
   specific member, verify delivery-filtered visibility, immediate vs
   group-snapshot responses (`fanout` presence/audienceKind and optional
   group fields), and that one logical message appears once in outbox with
   fan-out progress and paginated deliveries/jobs.
5. Exercise creator-only `/audiences` authorization with two admins in the same
   source app: both may use the same `clientKey` to get distinct audiences
   under their own caps, while the non-owner gets `404 not_found` for
   GET/entries/seal/messages/delete on the other's collecting, sealed, and sent
   audiences with no mutation. Send a group message and confirm its group
   audience is readable by the sender and `404` for another sender.
6. Run the app broadcast from `/admin/messages/broadcast`: confirm no group or
   `bc-` label is created, the explicit audience reaches `sent`, the outbox
   message shows `audienceKind=explicit` with target = sealed entry count,
   recipients receive it, and a zero-eligible case reports `no_recipients`
   without a message. Confirm a second admin sees the record read-only with no
   advance/abandon controls and that their own start/sweep leaves the first
   admin's record/audience untouched. Run four stopped/zero-recipient
   broadcasts and confirm the cleanup sweep releases the open-audience cap;
   resume from the initiating admin and confirm initiator exclusion plus
   second-admin inclusion; kill/retry a send window and confirm recovery
   (including terminal sent-without-`messageId` behavior after a simulated
   purge).
7. Replay group/membership/group-send/thread-send/audience-send keys after
   soft-delete or membership change; verify idempotent replay, conflict,
   `thread_exists`, and audience replay/`invalid_state` behavior.
8. With real SMTP and a signed-in app flow, PUT an address, confirm the token,
   enable the preference, send with `forwardToEmail: true`, verify the email
   and `email_jobs.state=sent`, check threaded forward `Message-ID`/
   `In-Reply-To`/`References`, and confirm logs contain no payload/address/
   token.
9. Point SMTP at a failing relay and exercise retry/backoff/permanent failure
   and admin retry; force/observe fan-out failure, discover it via
   `/admin/fanout`, retry inside failed retention, and verify GC purge/tombstone
   after retention; confirm GC purges a consumed/unreferenced audience in
   batches (`audiencesPurged`) and a soft-deleted group only after retention
   without aborting later GC stages; restart the stack to verify lease reclaim
   and persistence.
10. Run `./backup.sh`; then follow the stop → move data aside →
   `./restore.sh` → start sequence in [`backup-restore.md`](backup-restore.md),
   and confirm inbox, address, job, group, membership, thread, participant,
   audience, delivery, settings, and email-preference rows restored.
11. Verify the edge boundary: `curl https://$DOMAIN/message/api/v1/admin/stats`
    and `/message/api/v1/groups` return 404 and no CORS headers appear on any
    response.

Local development cannot run Docker image builds; the operator runs host checks
on the host.
