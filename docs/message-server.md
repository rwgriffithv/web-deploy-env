# Message Server

The message service (`message-server/`) is an application-neutral Go service
that stores bounded opaque content envelopes, delivers inbox/outbox messages,
owns durable groups (including direct groups), flat threads, send-time
explicit audiences, asynchronous fan-out, recipient notification preferences,
verification/notification email jobs, normalized block-word moderation,
manual warnings, messaging-scoped timed bans, moderation audit history,
sealed-cursor pagination, and retention. It is a Go service using `modernc.org/sqlite`
and `go-authkit`, with its Go version pinned in `message-server/go.mod`.

The service is **backend-only**. There is no Caddy proxy route and no host
port: `/message/*` returns 404 at the edge, no CORS headers are sent, and no
browser client ships. The app BFF or another backend caller on the `backend`
network uses short-lived capabilities or the shared `MESSAGE_API_TOKEN`.
Compose attaches `message` to a dedicated non-internal `egress` network with no
published ports so its SMTP worker can reach outbound SMTP; no other service
joins that network.

Protection layers and the shared limiter are described in
[Service Protection](service-protection.md). Message enforces its own limits
from process state and live settings.

The service is **encryption-agnostic**: it holds no content key, never parses
or renders the inner payload, and stores only a canonical bounded envelope and
route metadata. E2EE, app-managed (app key), and plaintext protection are
chosen explicitly by the caller on every send; the service only enforces the
outer shape, the protection enum, and route derivation/matching. The parent app
owns the user/admin UI and the canonical browser/server codec
([`docs/features/messages.md`](../../docs/features/messages.md)). The service
owns normalization, block-list validation/matching, block enforcement, and
messaging-scoped bans; the parent BFF extracts bounded transient
`moderationText` for app-readable capability sends and never sends it for
E2EE. Moderation never depends on the content key, and E2EE envelopes are
never scanned.

One deployment is one trust domain
([`deployment-identity.md`](deployment-identity.md)). `source_app` scoping
separates clients' message content inside a deployment, but
`email_addresses`/`email_preferences` and authorization principals are keyed by
`auth_sub` rather than `source_app`; this is not a security boundary between
mutually untrusted apps co-hosted in one deployment.

The deployment seed registers the service's five purposes at capability
contract revision 3: `message_box`, `message_send`, `message_notifications`,
`message_group_manage` (`scope: "owned"` only), and `message_moderation`
(`action: "status"` or `"acknowledge"`). Breaking message/auth contract changes
require the destructive resets documented below and in
[`auth-server.md`](auth-server.md). Canonical `PUBLIC_ORIGIN` is required at
startup and used to validate verification-link origins and render
notification links at claim time; SMTP sender identity is configured
explicitly in `.env.message` and is not derived from `PUBLIC_ORIGIN`.

## Quick Start

From `message-server/` in this repository:

```bash
GOWORK=off go test ./...
GOWORK=off go build ./...
```

Run the service only through the deployment described in the repository
[`README.md`](../README.md); host verification is listed under
[Host verification](#host-verification).

## Storage and schema

Compose mounts `${HOST_MESSAGE_DATA_DIR:-./data/message}` at
`/app/data/message`; the service opens `/app/data/message/db/message.db` with
WAL, `synchronous=NORMAL`, foreign keys on, a busy timeout, and a single writer
connection. `MESSAGE_DATA_DIR` and `MESSAGE_DB_PATH` override container paths
for local runs.

The message service initializes its current schema itself at startup (current
schema DDL with `IF NOT EXISTS`). There is no migration or legacy-shape
detection; schema details are listed below. In the current shape
`email_jobs.to_address` and `email_jobs.verification_url` are both nullable,
the `moderation_*` tables use the block-list/manual-warning shape, `groups` has
no `kind` column (direct groups are identified by the reserved `label='direct'`),
and the capability contract is revision 3 with five purposes. Existing data directories from an older schema or contract
shape are unsupported and require the destructive `HOST_MESSAGE_DATA_DIR`
reset and re-seed described under
[Reset and deletion limitations](#reset-and-deletion-limitations).

At startup the service sets umask `007` before initializing the database,
workers, or any storage paths. The DB parent directory is created `0770`, and
SQLite `message.db`, `-wal`, and `-shm` files inherit the process umask (no
world bits). Host data directories are created `0770` and files `0660` by
`bootstrap.sh`/`restore.sh`; re-running those scripts applies the same modes
to existing host paths. No permission migration is performed in application
code ([`README.md`](../README.md) owns the runtime permission policy).

Tables:

- `messages` — opaque row plus route metadata. `seq INTEGER PRIMARY KEY
  AUTOINCREMENT` is internal ordering (`json:"-"`); `id TEXT NOT NULL UNIQUE`
  is the API id. Columns: `source_app`, `sender_principal`, `sender_auth_sub`
  (nullable for service sends), `sender_kind` (`user`/`service`),
  `sender_display_name` (internal, nullable, bounded 1–128 visible/trimmed
  chars, never serialized as a normal Message field), `content_protection`
  (`e2ee`/`managed`/`plaintext`), `content_envelope` (canonical unpadded
  base64url, 1–174,763 chars), optional `notification_path` (SQL NULL when
  absent; relative `/…` ≤2,048 bytes, never `//`, query, fragment, backslash,
  whitespace, or control chars), `request_hash`, `idempotency_key` (8–128),
  `created_at`, optional `group_id`/`thread_id`/`reply_to_message_id`, and
  `recipient_limit`. `(source_app, sender_principal, idempotency_key)` is
  unique; named `idx_messages_group_seq` and `idx_messages_thread_seq` support
  seq ordering. No content columns, content digest, or sender notification flag
  exist. Root messages have `thread_id NULL`; replies set `thread_id`.
- `deliveries` — one row per recipient and message (`id` unique, internal
  `seq` ordering), state `unread`/`read`/`archived`, read/archived/delete
  timestamps, and recipient/state/seq/message indexes.
- `email_jobs` — durable queue for purposes `verification` and `notification`
  with state, attempts, backoff, lease/claim token, sanitized `last_error`,
  nullable `to_address`, nullable optional `verification_url`, and internal
  skip reasons (`no_verified_address`, `notifications_disabled`,
  `sender_muted`, `email_disabled`, `address_changed`, `source_unavailable`).
  Pending, sending, reclaimed-to-pending, and failed rows retain the required
  recipient address (and the verification URL for verification jobs). Every
  transition to `sent` or `skipped` clears both `to_address` and
  `verification_url` to SQL NULL, including address supersede bulk skips,
  claim-time skip reasons, retry-after-expiry claim skips, and
  skipped-at-insert notification rows (`email_disabled`). Failed notification
  jobs retain their address until retry, delivery-cascade deletion, or GC.
  Notification jobs reference a delivery; verification jobs do not. No content
  or `actionUrl` is stored; JSON excludes both payload columns and logs are
  metadata-only.
- `email_addresses` — per-`auth_sub` notification address, verification hash
  and expiry/cooldown timestamps. Addresses are not globally unique. Replacing,
  removing, or re-verifying never resets the preferences row.
- `email_preferences` — recipient-controlled notification preferences:
  required `notify_direct`/`notify_group`/`notify_thread` booleans (default 1)
  and canonical no-whitespace JSON arrays `muted_direct`/`muted_group`/
  `muted_thread` (default `[]`). Absent rows behave as all enabled/empty.
- `moderation_lexicon`, `moderation_terms` — sole-row lexicon metadata
  (`id=1`, `revision`, `updated_at`, `updated_by`) and normalized block terms
  (`term` primary key, `raw_term`; no action column). Admin replacement
  compiles/validates before swapping the stored terms and revision atomically.
- `moderation_warnings` — manual admin warnings only (`id`, `auth_sub`, bounded
  `reason` 1–256 bytes, `issued_by`, timestamps, and nullable
  acknowledgement/revocation columns; no source, matched-term, or message
  fields). Acknowledged/revoked warnings are terminal for
  acknowledgement/revocation; GC purges inactive history.
- `moderation_bans` — one current row per `auth_sub` (`banned_until`, optional
  bounded reason, `issued_by`, `issued_at`, `updated_at`); active while
  `banned_until > now`. Expired rows remain inert until replaced/unbanned.
- `moderation_events` — append-only audit log (`seq`, kind
  `warning_issued`/`warning_revoked`/`ban_issued`/`ban_lifted`/
  `lexicon_replaced`, optional `auth_sub`, `actor`, optional bounded `detail`,
  `created_at`), with `idx_moderation_events_auth_kind` on
  `(auth_sub, kind, created_at DESC)` for directory aggregates. It records no
  message content, lexicon terms, or `moderationText`.
- No table, projection, response, error body, or log stores `moderationText`.
- `idempotency_tombstones`, `settings`.
- `gc_run_state` — single-row durable GC run record (`id=1`, bounded unique
  `run_id`, `trigger` `manual`/`periodic`, `state`
  `running`/`completed`/`failed`/`interrupted`, timestamps, nullable
  `finished_at`, nullable `last_completed_at`, nullable `error_code`
  `gc_error`/`interrupted`, and the nine non-negative `GcResult` counters).
  It holds the current running run or the most recent terminal run when idle;
  there is no run history table. Schema checks enforce exact state/error pairs
  and timestamp ordering/clamping. `last_completed_at` is carried forward on
  begin/fail/interrupt/reconcile and updated only when a run reaches
  `completed`.
- `groups` — durable roster metadata: `id`, `source_app`, `label` (lowercase
  token; direct groups use the reserved `direct` label), **required non-null
  `display_name`** (1–80 Unicode code points, ≤320 UTF-8
  bytes, ASCII-space trimmed, rejecting control/format/line/paragraph chars),
  `content_protection`, `post_policy`, `member_visibility`, `member_limit`,
  `membership_version`, creator, optional `client_key` +
  `client_request_hash` (partial unique per `(source_app, created_by_auth_sub,
  client_key)`), timestamps, soft-delete `deleted_at`.
- `group_memberships` — versioned membership intervals with one active interval
  per `(group_id, auth_sub)`, role `owner`/`member`, adder, added/removed
  timestamps. Deleted auth accounts remain inert membership rows (P20).
- `threads` — flat threads: `id`, `source_app`, optional `group_id`, optional
  first-reply `label`, **`root_message_id TEXT NOT NULL UNIQUE`** (immutable
  and retained after root purge; no `ON DELETE SET NULL`), creator/timestamps.
  There is no stored thread protection column; `thread_members` covers
  standalone group-less threads while group-bound threads use the group roster.
- `thread_members`, `audiences`, `audience_entries`, `fanout_jobs` — staged
  one-shot explicit audiences (`collecting -> sealed -> sent`, owner-scoped by
  creator auth subject), group-snapshot audiences, and durable async fan-out
  jobs with backoff/lease/attempts/failure retention.

`auth_sub`/`source_app` refs are 1–128 visible chars without whitespace/control.
Group display names are trimmed and bounded; generic groups reject blank/clear,
while direct-group clear-to-default is app-side behavior.

## Exposure and credentials

Class: **backend-only** per [service-exposure.md](service-exposure.md).

| Credential | Header | Routes | Behavior |
|---|---|---|---|
| None | — | `GET /healthz` | Liveness and SQLite check; exempt from rate limits |
| Service token | `Authorization: Bearer <MESSAGE_API_TOKEN>` | contract, service sends, admin stats/settings/GC status+trigger/email list+retry/fan-out list, moderation lexicon/directory/user summaries/detail/warnings/bans/audit events | Required at startup; missing/blank fails startup. Shared `httpauth` Bearer parsing (single header, ASCII OWS, case-insensitive scheme) and constant-time comparison. Never accepted by sender-retry route (404). GC status `GET` is not rate limited; POST consumes `rate_limit_gc` only when starting a new run. |
| `message_box` capability | `Authorization: Capability <jwt>` | inbox/outbox read/state/delete, sender fan-out retry, group/thread reads and message lists, directories | Required `box`: `inbox`/`outbox`/`both`/`none`; optional `group_scope`: `member`/`all`. Sender retry requires `box` covering outbox and no body. Admin scope `all` reads all groups including direct/deleted; group-less messages are excluded from scope-all reads. |
| `message_send` capability | `Authorization: Capability <jwt>` | `/direct-groups`, group/thread sends, `/audiences` create/get/entries/seal/messages/delete | Required `max_recipients` 1–1,000,000; enforced as total delivery budget at entry add/seal/send and bounded by runtime limits. Audience operations are creator-only (`(source_app, created_by_auth_sub)`); non-owner gets 404. |
| `message_notifications` capability | `Authorization: Capability <jwt>` | `/addresses`, `/addresses/confirm`, `/preferences` | Required `action: "manage"` (exact schema). Caller-only. |
| `message_group_manage` capability | `Authorization: Capability <jwt>` | group create/patch/delete, membership batch, role update | Required `scope: "owned"` only and `max_members` 1–1,000,000. |
| `message_moderation` capability | `Authorization: Capability <jwt>` | `GET /moderation/status`, `POST /moderation/warnings/{id}/acknowledge` | Required `action`: `"status"` for status, `"acknowledge"` for acknowledgement (exact schema). Scoped to the verified `auth_sub`; missing/other-user/revoked warning returns 404. |

Capability verification delegates the shared pipeline to
`go-authkit/verifier`: issuer discovery, JWKS cache/forced refresh and failure
cooldown, local or per-purpose introspection rules, principal identity pair
and claim-schema validation, and invalid vs unavailable classification. The
message wrapper retains only its five-purpose allowlist, grant extraction,
session-minted user-principal policy (a `user:` principal requires a non-empty
`sid`; a valid paired `client:` principal is rejected by message routes),
`source_app` scoping, and route error envelopes. `Authorization: Capability`
parsing uses shared `go-authkit/httpauth`: missing/wrong scheme maps to
`401 capability_required`, while malformed matching schemes map to
`401 invalid_capability`. See [go-authkit.md](go-authkit.md).

Capabilities are minted by auth for audience `message` with one of the five
purposes; the service verifies signature, issuer, audience, purpose, time
window with configurable clock skew, JOSE `typ`, and the purpose claim schema.
`source_app` comes from the verified client id (or required `sourceApp` on
service sends), never a client-supplied identity header. Group/thread routes
are scoped to the verified `source_app`; another app's resource behaves as
missing (404). All responses set `Cache-Control: no-store`.

### Purpose registration

Runbook for a fresh or reset deployment:

1. Wipe `HOST_AUTH_DATA_DIR` and `HOST_MESSAGE_DATA_DIR` (destructive, no
   migration/compatibility; also delete every `auth_sub`-keyed app row or reset
   the app DB, preserving only non-keyed settings such as `site_config`).
2. Deploy the matching seed, auth, message, and app images together.
3. The seed fetches `GET /message/api/v1/capability-contract` with
   `MESSAGE_API_TOKEN`, validates contract revision **3** and audience
   `message`, requires all five purposes and their exact claim schemas
   (including owned-only `scope: "owned"` and moderation `action` enum), fails
   closed on any message-owned drift, registers absent purposes through auth's
   management API, and unions the app as a minter. An unset
   `MESSAGE_SERVICE_URL` skips the stage cleanly.
4. Confirm auth's registry contains only `message_box`, `message_send`,
   `message_notifications`, `message_group_manage`, and `message_moderation`
   for this contract, with `message_group_manage` accepting only
   `scope: "owned"` and `message_moderation` accepting only `action: "status"`
   or `"acknowledge"`. Old names and `all` claims are rejected.

### Protection route classes and error contract

Message is backend-only and never reads client-IP headers or the socket
address. Rate-limit keys use the verified principal (`user:<auth_sub>` or
`service:<source_app>`), verified service identity, or fixed shared-capacity
keys, as described in [client-ip.md](client-ip.md). Concrete setting keys,
defaults, ranges, and seed names are owned by
[`message-server/internal/settings/settings.go`](../message-server/internal/settings/settings.go),
[`message-server/internal/config/config.go`](../message-server/internal/config/config.go),
and [`templates/.env.message.example`](../templates/.env.message.example).

Fixed-window buckets use the shared limiter with the live tracked-entry bound
on every hit. Every response is `Cache-Control: no-store`; success and refusal
responses emit no legacy `RateLimit-*` headers.

| Outcome | Status and code | Retry behavior |
|---|---|---|
| Per-principal send/read/address/group/thread/audience buckets, shared global send buckets, cooldown, and service-token settings/GC/moderation-write buckets | `429 {"error":"rate_limited"}` | `Retry-After` is the computed ceiling reset delay (minimum `1`); cooldown uses its remaining delay |
| Per-principal pending fan-out job cap | `429 {"error":"fanout_backlog_full"}` | Terminal caller quota; no `Retry-After` |
| Shared pending fan-out delivery capacity | `503 {"error":"fanout_capacity_exhausted"}` | Shared capacity with unbounded worker drain time; no `Retry-After` |
| Per-principal audience quota | `429 {"error":"audience_limit"}` | Terminal caller quota; no `Retry-After` |

Validation/auth/permission errors keep their documented codes and do not
consume unrelated quota state. A resend cooldown is independent of the
per-route bucket and never relies on mutating already-set quota headers.

## API routes

All routes are under `/message/api/v1` unless noted. See
[api-response-contracts.md](api-response-contracts.md) for exact response
shapes and error mapping.

| Method | Route | Auth | Purpose |
|---|---|---|---|
| GET | `/healthz` | none | Health |
| GET | `/capability-contract` | service | Versioned contract and purposes |
| GET | `/inbox` | `message_box` inbox | List inbox deliveries (`state=active\|archived\|all`, `limit` ≤50, `cursor`, `includeContent=false` omits envelope) |
| GET/PATCH/DELETE | `/inbox/{delivery_id}` | `message_box` inbox | Detail / state transition (`read`/`unread`/`archived`) / soft delete |
| GET | `/outbox` | `message_box` outbox | List own sent messages (`limit` ≤50, `cursor`, `includeContent`) |
| GET | `/outbox/{message_id}` | `message_box` outbox | Detail with deliveries/fan-out/group/thread metadata; no notification job/preference rows |
| POST | `/outbox/{message_id}/fanout/retry` | `message_box` outbox | Sender-only failed-fanout retry; no body; user sender match |
| GET/PUT/DELETE | `/addresses` | `message_notifications` | Get / set (enqueue verification) / remove notification address |
| POST | `/addresses/confirm` | `message_notifications` | Confirm one-time verification token |
| GET/PUT | `/preferences` | `message_notifications` | Get defaults/current or strict full-replacement recipient preferences |
| GET | `/moderation/status` | `message_moderation` `action:"status"` | Caller's active ban (optional reason) and active unacknowledged warnings; never lexicon terms or content |
| POST | `/moderation/warnings/{id}/acknowledge` | `message_moderation` `action:"acknowledge"` | Self-only idempotent warning acknowledgement; empty body; missing/other-user/revoked returns 404 |
| POST | `/service/messages` | service | Sync service-principal message (`plaintext` only); exempt from moderation and rejects `moderationText` |
| POST | `/direct-groups` | `message_send` | Group-only fresh direct start (1..N non-self recipients, explicit protection, required displayName, optional retry-only clientKey) |
| GET/POST | `/groups` | `message_box` `group_scope` / `message_group_manage` | List visible/all groups / fresh group create with explicit protection, required displayName, initialMembers, policies, optional clientKey |
| GET/PATCH/DELETE | `/groups/{id}` | `message_box` / `message_group_manage` / `message_group_manage` | Metadata / patch allowed fields (never protection) / soft delete |
| GET/POST | `/groups/{id}/members` | `message_box` / `message_group_manage` | Directory (visibility-filtered) / atomic add/remove batch |
| PATCH | `/groups/{id}/members/{auth_sub}` | `message_group_manage` | Role update (last-owner guarded) |
| GET/POST | `/groups/{id}/messages` | `message_box` / `message_send` | Group timeline / send requiring explicit protection matching group |
| POST | `/threads` | `message_send` | Thread start: existing unthreaded visible `rootMessageId` + first reply envelope atomically; optional first-reply label and same-thread `replyToMessageId` |
| GET | `/threads/{id}` | `message_box` `group_scope` | Thread metadata and derived protection |
| GET/POST | `/threads/{id}/messages` | `message_box` / `message_send` | Flat timeline / reply requiring protection matching derived thread protection |
| GET | `/threads/{id}/participants` | `message_box` | Thread participants/roster |
| POST | `/audiences` | `message_send` | Create or replay staged explicit audience by optional `clientKey` |
| GET/DELETE | `/audiences/{id}` | `message_send` | Creator-only metadata / delete |
| POST | `/audiences/{id}/entries` | `message_send` | Add bounded explicit recipients (`add` array) |
| POST | `/audiences/{id}/seal` | `message_send` | Seal explicit audience (empty seals allowed but cannot send) |
| POST | `/audiences/{id}/messages` | `message_send` | Send one plaintext envelope to the sealed audience |
| GET/PATCH | `/admin/settings` | service | Read definitions/settings or update validated settings |
| GET | `/admin/stats` | service | Counters (exact 15-key flat set), storage, and email-job depth stats |
| GET | `/admin/email` | service | Bounded admin email job page (`state` `failed\|skipped\|pending\|sending\|sent\|all` default `failed`, strict `limit` 1–100 default 20, sealed cursor bound to state); fixed allowlist row fields without address/URL/token/`authSub`/`deliveryId` |
| POST | `/admin/email/{job_id}/retry` | service | Retry a failed email job; fixed `200 {"success":true}` (no job payload); `404 not_found` missing, `409 invalid_email_state` other states |
| GET | `/admin/fanout` | service | Read-only failed/all fan-out discovery including direct/expanded/service rows |
| GET/POST | `/admin/maintenance/gc` | service | `GET` current/last durable GC run (`200 {"run":<gcRun>\|null}`, no rate limit) / `POST` start or return active async run (`202 {"run":<gcRun>}`, no body/query; new runs consume `rate_limit_gc`, active-run responses do not) |
| GET/PUT | `/admin/moderation/lexicon` | service | Read block-term list revision/terms (`terms` is `string[]`) or replace the whole list with `expectedRevision` CAS |
| POST | `/admin/moderation/directory` | service | Filtered/sorted/paginated moderated-user directory (`authSubs` optional ≤100 unique, `banStatus`/`warningStatus` `any\|active\|none`, `minWarnings`, `sort`, `direction`, `limit` 1–100 default 20, `offset` ≤1,000,000) |
| POST | `/admin/moderation/users/summaries` | service | Active-ban/warning summaries for ≤100 unique auth subjects |
| GET | `/admin/moderation/users/{auth_sub}` | service | Active ban, warning summary, and bounded recent warning history |
| POST | `/admin/moderation/users/{auth_sub}/warnings` | service | Create manual admin warning (`reason`, optional `actorAuthSub`) |
| POST | `/admin/moderation/users/{auth_sub}/warnings/{warning_id}/revoke` | service | Revoke an active unacknowledged warning (`actorAuthSub` optional; `409 warning_not_active`) |
| POST | `/admin/moderation/users/{auth_sub}/ban` | service | Timed messaging ban (`durationSeconds`, optional `reason`/`actorAuthSub`); replaces/extends from now |
| POST | `/admin/moderation/users/{auth_sub}/unban` | service | Lift current active messaging ban (`409 user_not_banned` when none active) |
| GET | `/admin/moderation/events` | service | Recent moderation audit events (`limit` ≤100, sealed cursor) |

## Send content and protection

Every human/service send carries `idempotencyKey`, explicit
`contentProtection` (`e2ee`/`managed`/`plaintext`), and `contentEnvelope`.
`senderDisplayName` is an optional human-only presence-strict field (1–128
visible/trimmed chars, reject control/format/line/paragraph; explicit null or
non-string rejects) stored internally for notification context and excluded
from hashes; service sends reject it. Unknown content fields are rejected.

The service validates the outer envelope only: canonical unpadded base64url
characters, encoded length 1–174,763, and decoded length ≤131,072 bytes via
canonical decoding (padding/whitespace/non-zero trailing bits reject). It never
decodes the inner JSON or enforces inner payload fields. `/service/messages`
and audience sends accept only `plaintext`, and admin broadcasts are plaintext;
group-less root threads accept explicit `managed`/`plaintext` matching the root
and reject E2EE with `400 content_protection_unsupported`. Every group/thread
send must match its group's or derived thread's protection, else
`409 content_protection_mismatch`. Protection is immutable.

The parent app's codec owns the structured payload inside the opaque envelope
and uses canonical wire names `kind`, `subject`, `body`, optional `data`,
`actionUrl`, and `sourceRef`; fixed Preset A structured bounds are a parent-codec concern
(canonical JSON payload ≤65,536 bytes, subject 1–200 UTF-8 bytes, body
1–16,384 bytes, canonical `data` object ≤16,384 bytes, absolute http(s)
`actionUrl` ≤2,048 bytes, `sourceRef` 1–128 bytes, optionals absent never null,
unknown/duplicate/lone-surrogate rejection, recursively sorted `data` keys).
Reply AAD binds the retained `rootMessageId` (empty for roots/top-level
messages), never the server-generated `threadId`. The service treats the inner
payload as opaque and enforces no inner JSON fields.

Message/group idempotency hashes are canonical and route/target-bound: message
sends hash source app, group id, root/thread/reply ids, recipients or audience,
protection, exact envelope hash, and normalized notification path/NULL
(`senderDisplayName` excluded); group/direct create hash protection, sorted
initial members, label, display name, and policies. Same principal + key + hash
replays the stored result (idempotent); changed hash conflicts
(`409 idempotency_conflict`); expired tombstones return `410
idempotency_expired`.

`notificationPath`, when present, must be a relative path ≤2,048 bytes with a
single leading `/`, not `//`, no scheme/host, backslash, whitespace/control,
query, or fragment (`/` is accepted); invalid fails `400
invalid_notification_path`. Absent is stored as SQL NULL.

## Block-word moderation, manual warnings, and messaging bans

- **`moderationText` send field:** Capability envelope-send routes
  (`POST /groups/{id}/messages`, `POST /threads`, `POST /threads/{id}/messages`,
  `POST /audiences/{id}/messages`) require a strict UTF-8 string
  `moderationText` of 0–65,536 bytes for `plaintext`/`managed` sends and forbid
  it for `e2ee` (`400 invalid_request` for missing/extra/wrong type). Unknown
  fields still reject. The parent BFF extracts it from the validated structured
  payload (subject, body, and recursively sorted string values in `data`); for
  `managed` this caller-supplied extract is a trust boundary, not a
  cryptographic binding to ciphertext. Group/direct `displayName`,
  `senderDisplayName`, and thread first-reply `label` are scanned directly;
  admin label catalog tokens are excluded. `moderationText` is used only
  in-request for matching and is excluded from request hashes, stored rows,
  responses, logs, and error bodies; idempotent replays skip moderation.
  `/service/messages` keeps its strict shape, is exempt, and rejects
  `moderationText`.
- **Block list and matching:** deterministic NFKC + Unicode case folding, strip
  control/format/default-ignorable/selector characters, collapse
  space/punctuation/symbol separator runs to single spaces, and match bounded
  literals with ASCII word-boundary awareness through a compiled automaton (no
  regex rules). The lexicon is block-only: ≤5,000 terms, each raw and
  normalized term ≤128 code points and ≤512 UTF-8 bytes, total normalized
  lexicon ≤512 KiB. Any block match rejects the request with `403
  content_blocked` before persistence and stores/delivers/logs nothing—no
  message, delivery, email/fan-out job, warning, event, or idempotency
  tombstone. There are no automatic warnings, warn rules, or automatic bans.
  Lexicon replacement validates/compiles first, then swaps atomically with
  `expectedRevision` CAS (`409 lexicon_conflict`; invalid terms/schema `400
  invalid_lexicon`).
- **Manual warnings:** admin-only create/revoke (`reason` trimmed 1–256 bytes,
  optional `actorAuthSub` audit label); users see active unacknowledged
  warnings through `moderation/status` and acknowledge them idempotently.
  Warnings are advisory before bans; they never auto-escalate or auto-ban.
- **Directory:** `POST /admin/moderation/directory` runs one read transaction
  with one captured `now` over users with at least one non-revoked warning or an
  active ban, returning `{users,total,limit,offset}` with per-user `authSub`,
  `activeBan`, `unacknowledgedWarnings`, `totalWarnings` (all retained warning
  rows), `lastWarningAt`, and `lastBannedAt` (current ban row or retained
  `ban_issued` event). Filters: optional `authSubs` (absent unfiltered, `[]`
  empty page, ≤100 unique valid subs), `banStatus` (`any`/`active`/`none`),
  `warningStatus` (`any`/`active`/`none`), `minWarnings` (on `totalWarnings`).
  Sorts: `last_warning` (default), `total_warnings`,
  `unacknowledged_warnings`, `last_ban`, `ban_expiry` (active ban only);
  `direction` `asc`/`desc`, nulls last, tie-break `auth_sub ASC`. No warning
  content or lexicon terms are returned.
- **E2EE boundary:** `e2ee` envelopes are opaque and are not keyword-scanned.
  Admins can still issue manual warnings or messaging bans.
- **Messaging bans:** keyed by the verified capability `auth_sub`, independent
  of auth account bans (auth still owns login, sessions, and account status).
  Checked after capability verification and before query/body parsing and
  quota/rate-limit acquisition. While active (`banned_until > now`), blocked
  mutations return `403 messaging_banned`: capability sends and thread create
  (`POST /groups/{id}/messages`, `POST /threads`, `POST
  /threads/{id}/messages`, `POST /audiences/{id}/messages`), `POST
  /direct-groups`, group create/patch and membership batch/role updates, and
  audience create/entries/seal. Still allowed: `message_box` reads and inbox
  receipt state/delete, notification address/preferences routes, sender-only
  retry of an existing message, deleting own groups/audiences (`DELETE
  /groups/{id}`, `DELETE /audiences/{id}`), service-token routes,
  `/service/messages`, and self moderation routes. Admin ban replaces/extends
  the single row from now; unban deletes it; expiry is evaluated without
  restart. Admin writes accept optional `actorAuthSub` only as an audit label
  stored as `admin:<sub>` (otherwise `service:api`); the service token remains
  the authorization boundary.
- **Errors:** `403 content_blocked`, `403 messaging_banned`, `400
  invalid_lexicon`, `409 lexicon_conflict`, `400 invalid_reason`, `400
  invalid_duration`, `409 warning_not_active`, and `409 user_not_banned`.
  Warning reasons are trimmed, 1–256 bytes, with no control characters;
  durations are integer seconds 1–315,360,000.

## Recipient paths and conversations

- **Direct groups (`POST /direct-groups`):** 1..N unique non-self recipients
  (caps from `max_group_batch_recipients`, `max_group_members`,
  `max_group_recipients`, and grant `max_recipients`). N=1 creates symmetric
  owners; N>1 creates the sender as owner and recipients as members. Every call
  is a fresh `label='direct'` group; there is no dedupe or pair reuse.
  `clientKey` is creator-scoped retry idempotency (same payload replays; changed
  payload conflicts; deleted/inactive resource invalid state).
- **General groups:** explicit `label` (configured catalog token, never the
  reserved `direct`), required `displayName`, explicit `contentProtection`,
  `postPolicy`, `memberVisibility`, `memberLimit`, optional `initialMembers`
  (unique non-self, bounded); E2EE groups require a non-empty roster. Members
  can be added/removed in non-E2EE groups; E2EE membership is immutable
  (`409 group_members_immutable`). Group names/labels are non-unique; fresh
  create per call with optional `clientKey`.
- **Group messages:** no inline thread creation/topic selector; explicit
  protection must match; members post per `postPolicy` (`members` or `owners`),
  active membership and not-deleted required.
- **Threads (P19):** `POST /threads` requires an existing visible unthreaded
  `rootMessageId` and atomically inserts the thread with `root_message_id` plus
  the first reply; the root keeps `thread_id NULL`. `threads.label` is optional
  on that first reply only. Later replies are flat via the thread route; an
  optional `replyToMessageId` must reference a message in the same flat thread
  and source app. Rootless create, recipient-array create, inline thread labels
  on group sends, nested thread objects/routes, and adding participants to a
  group-bound thread are rejected. Thread protection derives from owning group
  → root message → earliest surviving reply; all surviving messages must agree,
  otherwise unknown/rejected. Later flat replies may carry an optional bounded
  recipient subset (active members for group-bound threads; standalone
  participants otherwise); recipient arrays are rejected on `POST /threads`. Group-less root
  threads accept only explicit `managed`/`plaintext` matching the root. The
  root id survives root purge and is retained in thread metadata; replies
  remain readable via derived protection. `GET /threads/{id}/participants`
  serves standalone threads only; group-bound threads return `400
  invalid_request` and use the group membership directory.
- **Read matrices:** group/thread reads require `group_scope`; `member` sees
  groups where the caller has an active membership and reads only own-app
  resources; `all` (admin read-only) sees all groups in the verified source app
  including direct/expanded/deleted and unfiltered thread metadata/messages, but
  never group-less messages (scope-all group lists exclude them and admin
  discovery is the failed-fanout list plus the caller's own outbox). Owner-only
  writes are enforced with `message_group_manage`; admins have no member/role/
  delete overrides.
- **Deleted accounts (P20):** there is no cross-service account-deletion hook,
  self-promotion, or admin membership override. Rows for deleted auth subjects
  remain inert; owner loss can leave a group read-only. Operator recovery is
  destructive reset or manual SQL, not a service feature.
- **Admin fan-out discovery:** `GET /admin/fanout` supports `state`
  (`pending`/`sending`/`complete`/`failed`), `limit` ≤100, and opaque cursor;
  rows carry message id, audience kind, state, target/delivered counts,
  attempts, bounded `lastError`, and failure/creation timestamps (group metadata
  only for group audiences). It is read-only.

## Sender failed-fanout retry

`POST /outbox/{message_id}/fanout/retry` is sender-only. It rejects service
token/other callers (404), requires `message_box` covering `outbox`, accepts no
body, applies send-class rate limits, and verifies
`source_app` + `sender_principal` + user `sender_auth_sub`. Only failed jobs
within `fanout_failed_retention_days` are retryable; already-queued/complete
retries are idempotent success where eligible; outside retention,
cross-app/non-sender/missing rows, and service-token jobs return 404. A retry
resets attempts/backoff for a new cycle. Sender outbox/detail never exposes
notification email jobs, skip reasons, or recipient preference outcomes.

## Notification email

Notification semantics are recipient-controlled (P9) and metadata-only
(P10):

- Eligibility is evaluated when a delivery is created and rechecked at claim.
  A recipient needs a verified notification address, the matching category
  enabled, and the sender not muted for that category; when SMTP is disabled
  the job is recorded internally as skipped. Recipients are never notified for
  their own sender/audience inclusion. No sender-side notification flag exists.
- Categories: thread messages use `thread` (precedence); direct sends,
  group-less service/admin broadcast messages, and direct groups use `direct`;
  other group messages use `group`. User senders are muted by their auth sub in
  the category's canonical array. Service-token senders have no auth sub and
  cannot be muted (category-only). Address verification emails remain purpose
  `verification` and their copy refers to notification addresses.
- Claim-time rechecks fail closed: missing source message/group yields internal
  `source_unavailable`; disabled category/sender mute/address change/no
  verified address/SMTP disabled produce internal skipped reasons. These
  suppressions are visible only to the service/workers and are never exposed to
  senders or in outbox views.
- Claim is a two-phase head-of-line-aware transaction: a first skip sweep
  inspects up to 100 due pending jobs in `(next_attempt_at, created_at, id)`
  order and skips any job with a skip reason before applying caps (returning
  the skipped count for metrics); a global per-minute cap is evaluated once
  after the sweep; the recipient-cap candidate query excludes recipients
  already at their per-hour cap in SQL so capped recipients remain pending
  without blocking unrelated recipients, with a bounded candidate loop of 100.
  `0` caps mean unlimited; lease/claim-token CAS semantics are unchanged.
- Email-job payload follows terminal lifecycle minimization: pending,
  sending, reclaimed, and failed verification/notification rows retain
  `to_address` (and `verification_url` for verification jobs); every
  `sent`/`skipped` transition clears both columns to NULL, including
  skipped-at-insert `email_disabled` notification rows, address supersede
  skips, claim-time skip reasons, and a failed verification job retried after
  its stored token expired (skipped at claim). Failed notification jobs retain
  their address until retry, delivery-cascade deletion, or GC. Admin retry is
  service-token only at `POST /message/api/v1/admin/email/{job_id}/retry`: it
  returns the fixed `200 {"success":true}` response and requeues only a failed
  job (missing or cascade-deleted job returns `404 not_found`, other states
  return `409 invalid_email_state`). Admin visibility is service-token only at
  `GET /message/api/v1/admin/email` with fixed `{jobs,nextCursor}` rows
  (`id`, `purpose`, `state`, `attempts`, nullable `nextAttemptAt`,
  `createdAt`, `updatedAt`, nullable `skipReason`, nullable `lastError`,
  nullable `sentAt`), ordered `updated_at DESC, id DESC`; no `authSub`,
  `deliveryId`, address, verification URL, or token is exposed, and logs remain
  metadata-only.
- The rendered email contains only the sender display snapshot (sanitized and
  truncated), bounded group display name, thread catalog label only (never root
  subject/title), and a safe link. It never includes content, `actionUrl`,
  envelope/ciphertext, message identifiers, or root subject in any protection
  mode. The link is built at claim time from the current canonical
  `PUBLIC_ORIGIN` plus optional stored `notificationPath`; absent path uses the
  origin root without a trailing slash. Long links fold safely in plain text.
- `GET /preferences` returns `{success:true, preferences:{direct,group,thread,
  mutedDirect,mutedGroup,mutedThread}}`, defaulting all categories enabled and
  mute arrays empty when no row exists. `PUT /preferences` is strict full
  replacement: exactly those six fields, booleans and string arrays, no
  unknown/null fields; arrays are sorted by UTF-8 bytes, unique, max 500 per
  category, each element a 1–128 visible user authSub. The service does not
  check sender existence. Absent rows are not created by verification; existing
  rows persist across address replacement/removal/reverification.
- SMTP configuration is optional. When no SMTP is configured, address writes
  return `409 email_disabled`, notification jobs become internal skipped rows,
  and inbox/outbox still work.

### SMTP setup walkthrough (Gmail example)

1. Use a real mailbox for verification and notification email; configure all
   three sender values explicitly in `.env.message`: `MESSAGE_SMTP_FROM`,
   `MESSAGE_SMTP_USERNAME`, and `MESSAGE_SMTP_PASSWORD` (Gmail requires a
   16-character app password with 2-Step Verification). `MESSAGE_SMTP_HOST`
   defaults to `smtp.gmail.com`, `MESSAGE_SMTP_PORT=587`,
   `MESSAGE_SMTP_TLS=starttls`; `implicit` and private-relay `none` (auth
   disabled, loopback/private host only) are supported.
2. Keep `.env.message` secret and mode `600`; the app and seed never receive
   SMTP credentials. The service derives no sender identity from
   `PUBLIC_ORIGIN`.
3. Redeploy/restart message with the updated `.env.message`, verify
   `/healthz`, then save and verify a notification address in
   `/messages/settings`. Send test messages in each mode: expect metadata-only
   notification mail with a safe link and no content/`actionUrl`/ciphertext;
   inspect `email_jobs` for internal state/skip reasons as needed.
4. If SMTP is disabled, expect `409 email_disabled` only on address writes;
   mail is not retried forever and no content is logged.

## Cursors

Sealed route-bound opaque cursors are AES-256-GCM encrypted with a key derived
from the single required service-only `MESSAGE_CURSOR_KEY` (≥32 bytes; rotated
only by changing the key, which invalidates all outstanding cursors as
`400 invalid_cursor`). There is no readable route/principal data in links.

- Inbox and group/thread message pages use `seq` positions; outbox, deliveries,
  directories, admin fan-out, and admin email jobs use created/keyset positions
  bound to the route (outbox delivery cursors also bind the message id; admin
  email cursors bind the state filter as well as `updatedAt`/`id`).
- Cursors are validated strictly (canonical base64url, length, route match);
  malformed, cross-route, tampered, or expired-key cursors return `400
  invalid_cursor`. The app recovers by restarting the page.
- Page limits are bounded (`limit=50` default where applicable, max 50/100 per
  route) and response pages enforce a ≤1 MiB cap; `includeContent=false`
  returns metadata-only projections with the envelope omitted.

## Email worker, fan-out worker, and GC

- Durable workers claim due jobs with leases and claim tokens, apply bounded
  attempts/backoff/retry, and release/expire leases on shutdown. Verification
  resend cooldown is enforced with `429 rate_limited` plus `Retry-After`.
  Email claim runs the two-phase skip sweep/cap candidate logic above and
  returns the skipped count for metrics; email/fan-out metrics increment only
  after a committed CAS transition.
- Fan-out jobs snapshot the audience at send and insert deliveries in bounded
  batches, honoring the pending-delivery and per-principal pending-job
  admission settings plus `max_sync_recipients`. Admission distinguishes
  per-principal pending-job saturation (`429 fanout_backlog_full`, terminal
  quota) from shared pending-delivery saturation (`503
  fanout_capacity_exhausted`, shared capacity); neither response carries
  `Retry-After`. Async fan-out failures remain durable through failure
  retention and are visible read-only to admins/senders as described above.
- GC is asynchronous and coordinator-owned. `POST /admin/maintenance/gc`
  snapshots policy/now, commits the durable `running` row before publishing
  active state or returning `202 {run}`, and executes bounded passes in the
  background without any HTTP deadline; an active trigger returns the current
  run without consuming `rate_limit_gc`. `GET /admin/maintenance/gc` returns
  the current/last durable run as `{run:<gcRun>|null}` without rate limiting
  and lazily reconciles a stale `running` row left by a dead process.
  `gc_run_state` state transitions use `run_id`/`state='running'` CAS;
  completion sets `last_completed_at`, failures record `gc_error`, shutdown
  cancellation persists committed counters and records `interrupted`, and
  panics attempt a failed terminal write while terminal CAS failures log a
  safe event and leave the row for startup/lazy reconciliation. The periodic
  loop (`gc_interval_hours=0` disables automatic triggers; manual triggers
  still work) polls the durable `last_completed_at` (`NULL` means due) and
  does not duplicate completed manual runs; failed/interrupted runs remain
  eligible on the next poll.
- Each GC pass walks the fixed 11-stage order with one bounded transactional
  step per stage, hard limit 100 rows, and deterministic ordering: expired
  failed fan-out → delivery/message purge → unreferenced audiences → group
  membership intervals → empty-thread cleanup → soft-deleted empty group purge
  → terminal email-job purge → tombstone purge → expired verification-hash
  clearing → moderation warnings → moderation events. The coordinator repeats
  bounded passes (25 stage steps per pass) until no stage reports more work;
  `HasMore` is internal and never serialized. Retention purges soft-deleted
  deliveries after `soft_delete_retention_days`, optionally delivery rows older
  than `delivery_max_age_days`, idle tombstones after
  `idempotency_tombstone_days`, terminal email jobs after
  `email_job_retention_days`, expired group-membership intervals,
  unreferenced audiences, old failed fan-out jobs, and acknowledged/revoked
  moderation warnings plus moderation audit events older than
  `moderation_history_retention_days` (active warnings, expired/active bans,
  and the lexicon are preserved). Soft-delete of a group keeps its message
  history; GC hard-purges up to 100 soft-deleted empty groups per step only
  after their messages, threads, and audiences are gone. GC results include all
  nine counters (`deliveriesPurged`, `messagesPurged`, `emailJobsPurged`,
  `audiencesPurged`, `tombstonesCreated`, `tombstonesPurged`,
  `verificationHashesCleared`, `moderationWarningsPurged`,
  `moderationEventsPurged`). No content is written to logs.
- `/admin/stats` publishes the exact closed 15-key counter set owned by
  [api-response-contracts.md](api-response-contracts.md): `requests`,
  `rateLimited`, `httpServerErrors`, `emailSent`, `emailRetried`,
  `emailFailed`, `emailSkipped`, `emailReclaimed`, `fanoutBatches`,
  `fanoutCompleted`, `fanoutFailed`, `gcStarted`, `gcCompleted`, `gcFailed`,
  and `gcInterrupted`. GC counters increment only when the durable begin or
  terminal CAS commits; startup/lazy reconciliation increments
  `gcInterrupted` once per reconciled run. Message log event names/fields are
  owned by [service-logging.md](service-logging.md).

## App-owned crypto rows and GC orphans

The parent app owns `message_crypto_identities`, `message_crypto_backups`,
`message_crypto_group_wraps`, and `message_prepared_sends`; the message service
never reads or writes those tables and its GC does not cascade across the
service/app boundary. E2EE conversation deletion is parent-owned: after the
message service soft-deletes the group, the parent synchronously deletes all
`message_crypto_group_wraps` rows for that group. Deleted E2EE history is
intentionally and permanently unrecoverable; the service emits no per-group
purge signal and its bounded group hard-purge stage only removes eligible
empty soft-deleted groups. Non-E2EE deleted groups retain readable history in
the parent. Soft-delete or GC hard-purge of a legacy group does not create a
retroactive wrap cleanup hook: pre-change orphan wrap rows are not migrated or
backfilled and require manual cleanup or the destructive auth-sub-keyed app
data reset/wipe documented in the operator runbook. Auth/message resets remove
all `auth_sub`-keyed app rows as part of that runbook. Prepared-send cache rows
are cleaned by the parent-owned bounded maintenance loop
(`PurgeExpiredPreparedSendsBatch`) past their 31-day TTL plus 60-day
post-expiry grace; the message service GC never touches them and parent admin
GC no longer performs synchronous prepared-send cleanup.

## Settings and retention

Runtime configuration is stored in SQLite (`settings`), seeded on first boot
from `.env.message` only when the row is absent; the database is authoritative
afterward. Replace keys through `PATCH /admin/settings` or read the current
effective shapes with `GET /admin/settings`. The moderation additions are
`rate_limit_moderation_write` (service-token admin moderation writes) and
`moderation_history_retention_days`; their defaults, ranges, and units are owned
by the settings definitions linked below.

The authoritative table of setting keys, labels, defaults, ranges, and units
is [`message-server/internal/settings/settings.go`](../message-server/internal/settings/settings.go).
Environment seed names and mapping are owned by
[`message-server/internal/config/config.go`](../message-server/internal/config/config.go),
and first-boot seed examples by
[`templates/.env.message.example`](../templates/.env.message.example). The
groups cover fixed-window rate limits and tracked-entry capacity, retention/GC,
email delivery, and group/audience/fan-out admission.

Settings require the service token (`MESSAGE_API_TOKEN`), are validated as
integers against each definition's min/max (`invalid_setting` for
unknown/invalid values, including fractional numbers and non-numeric or
fractional strings; integer numeric strings are accepted), and are updateable
only through the admin API. Rate limits key on the verified
principal (`user:<auth_sub>` or `service:<source_app>`), never client IP;
verification resend cooldown uses auth_sub.

## Reset and deletion limitations

- Breaking schema/contract reset: the current schema includes the nullable
  email-job columns, the single-row `gc_run_state` durable GC run table,
  the block-list/manual-warning `moderation_*` shape
  (`moderation_terms` has no action column; `moderation_warnings` has no
  source/matched-term/message columns; `idx_moderation_events_auth_kind`
  exists), a `groups` table without `kind` (direct groups are identified by
  reserved `label='direct'`), and the capability contract is revision 3 with
  five purposes. Existing data directories from an older schema or contract
  shape (including the earlier warn/block lexicon, automatic-warning moderation
  schema, group `kind` schema, or pre-async-GC schema without `gc_run_state`)
  are unsupported; there is no migration or backfill. Remove and recreate
  `HOST_MESSAGE_DATA_DIR` (destructive) and re-seed; this discards all message
  data — messages, deliveries, groups, memberships, threads, audiences,
  addresses, preferences, email/fan-out jobs, tombstones, moderation
  lexicon/warnings/bans/events, durable GC run state, and settings — with no
  preservation or backfill. Never restore an older-shape message backup into
  the new schema.
- Wiping `HOST_MESSAGE_DATA_DIR` and `HOST_AUTH_DATA_DIR` is the destructive
  reset for breaking message/auth contract or data changes; there is no
  backup/restore path from old message rows. Also delete every `auth_sub`-keyed
  app row (`user_roles`, `verified_identities`, message crypto identity/backup/
  wrap/prepared-send tables) or reset the app DB, preserving only non-keyed
  settings such as `site_config`.
- Rollback requires the same destructive wipe on both message and auth data
  plus cleanup of `auth_sub`-keyed app rows; restoring old data into new
  binaries or new-contract auth data into old binaries is unsupported. Old
  E2EE data cannot be recovered across an auth wipe or identity reset.
- P20: deleted auth accounts are inert group memberships; there is no
  cross-service deletion hook, self-promotion, or admin membership override.
  Sole-owner loss can make a group read-only; recovery is operator-only
  destructive reset/manual SQL.
- P21 (parent crypto tables): explicit E2EE identity reset deletes only wraps
  where the caller is recipient, keeps caller-created wraps for others, blocks
  repairing wraps into groups predating the caller's current identity, and does
  not revoke old keys. The service treats parent crypto rows as opaque app data
  outside its database and keeps group history; the reset caller needs a new
  group. Parent deletion of an E2EE conversation synchronously removes its
  wraps, making deleted encrypted history permanently unrecoverable; the
  service has no per-group app-wrap cleanup hook or purge signal. Pre-change
  orphan wraps require manual cleanup or the documented auth-sub-keyed app
  data wipe/reset.
- The service has no content key, no message decryption, no admin escrow, and
  no key rotation for managed/E2EE content. Plaintext envelopes remain readable
  by anyone with DB/app access and are used only where appropriate (public
  groups/boards, service messages, admin broadcasts, verification email).

## Host verification

Run on a host with the updated submodule and deployment files:

1. Confirm `.env.message` has `MESSAGE_API_TOKEN`, `MESSAGE_CURSOR_KEY`, valid
   `PUBLIC_ORIGIN`, optional SMTP settings (moderation adds no secret or
   Compose topology; `.env.message` seeds `MESSAGE_RATE_LIMIT_MODERATION_WRITE`
   and `MESSAGE_MODERATION_HISTORY_RETENTION_DAYS`), and **no**
   `MESSAGE_CONTENT_KEY`;
   `npm run config:check` must pass and Compose must forward
   `MESSAGE_CONTENT_KEY` only to the app service (use a redacted presence check,
   never print raw Compose config).
2. Build/test Go in both `message-server` and `auth-server`: `gofmt -w`,
   `GOWORK=off go vet ./...`, `GOWORK=off staticcheck ./...` (must pass clean),
   `GOWORK=off go test ./...`, and `GOWORK=off go build ./...`.
3. Stop the deployment; wipe `HOST_MESSAGE_DATA_DIR` and `HOST_AUTH_DATA_DIR`
   (destructive per the reset above); delete all `auth_sub`-keyed app rows or
   reset the app DB; redeploy matching images and run the seed; verify the
   auth capability purposes (contract revision 3 with five purposes) and the
   message contract registration, `/healthz` OK, and the current message schema
   (initialized with `IF NOT EXISTS`, including the `moderation_*` tables,
   `gc_run_state`, `groups` without `kind`, and the current settings definitions linked above). If upgrading app data
   without resetting `site_config`, explicitly re-save the message label
   catalog (old catalogs containing group `kind` fail validation and fall back
   to defaults with an admin warning until re-saved).
4. Reinitialize first account/roles and create non-admin test users A/B through
   the app/admin flow; each user establishes their own E2EE identity+backup.
   Open `/admin/messages`: verify the structured **Group labels** and **Thread
   labels** row editors (no JSON catalog textarea), save normalized rows plus
   the non-admin member cap atomically (old stored catalogs containing group
   `kind` show the malformed-catalog warning and defaults until explicitly
   re-saved), and confirm the saved `site_config.message_labels` shape has no
   `kind`. Run the E2E/UI checks in the parent docs: setup/restore/encrypt/decrypt,
   managed/plaintext flows, admin read-only all-group visibility and opaque E2EE,
   sender-only failed-fanout retry (service-token rows worker-only), metadata-only
   notification SMTP with recipient preferences/mutes/self exclusion, P19
   first-reply threads/flat replies/board group, broadcast composer/auto-runner,
   cursor pagination recovery, the admin single block-word list (save, CAS
   conflict, invalid list), app-readable block on plaintext/managed rejecting
   before persistence with no warning/event created, E2EE unscanned behavior,
   manual warning banner/acknowledgement/revoke, manual warning/ban/unban with
   self-action guards, banned-user read-only access and blocked mutations, the
   moderation directory (username search/filter/sort/pagination and
   auth-unavailable fallback), and P20/P21 limitations.
5. Inspect SQLite read-only: envelope/protection bounds; moderation current-shape
   tables and constraints (lexicon revision/terms as strings with no action
   column, manual warning acknowledgement/revocation states with no
   source/matched-term/message columns, ban expiry filtering, event metadata,
   and `idx_moderation_events_auth_kind`) and verify no `moderationText`,
   lexicon terms in logs/events, or test plaintext markers were stored;
   `groups` has no `kind` column with direct groups using reserved
   `label='direct'`; required group `display_name`; `threads.root_message_id NOT NULL UNIQUE`
   without `ON DELETE SET NULL`; root messages `thread_id NULL`;
   `email_preferences` categories/mute arrays; optional `notification_path`
   SQL NULL or valid relative path; `email_jobs.to_address` and
   `verification_url` nullable with `sent`/`skipped` rows storing NULL for both
   and pending/sending/failed rows retaining required payload; `gc_run_state`
   is the single `id=1` row with exact state/error/timestamp checks and
   preserved `last_completed_at`. For E2EE/managed
   flows, unique test plaintext/`actionUrl` must not appear in message DB/email
   payloads; logs must not contain content, lexicon terms, or moderation
   context; never claim plaintext mode is secret.
6. Verify rollback only as a paired service+parent image/commit restore with
   the same destructive data reset and `auth_sub`-keyed app-row cleanup; older
   images expecting `action`/`source`/`matched_term` columns cannot read the
   current-shape database and old backups must not be restored into newer code.
7. Record failures as deployment blockers. Logs must contain no secrets,
   content, recovery codes, group keys, raw auth subjects from E2EE/wraps, or
   recipient mute lists.
