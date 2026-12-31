# API Response Contracts

- **Date:** 2026-12-30
- **Status:** Active.
- **Scope:** `services/auth-server/internal/httpapi`, `services/media-server/internal/httpapi`,
  and `services/message-server/internal/httpapi`.
- **Consumers:** the parent app server's typed clients and contract guards
  (auth, media, speech, and message), plus the parent application's browser-safe
  response guards for feature API modules and media manifests that validate
  derived app-server payloads for every endpoint the browser app calls, plus any
  backend caller of the management APIs. Endpoints with no app consumer remain
  unguarded; the guards are not a generic JSON-schema engine.

## Context

The Go services expose fixed-shape JSON envelopes. The request bodies were
already typed; the responses were ad hoc `map[string]any` / `map[string]bool`
literals repeated at each call site. A key rename or an accidental `omitempty`
would compile and silently change the API the web app validates at runtime.

Every fixed-shape response is now a named transport struct in the service's
`internal/httpapi/responses.go`, and the current wire shape is pinned by
characterization tests. The named-envelope pass was shape-preserving at the time; subsequent product
changes (such as the media manifest and derivative pipeline) update the named
structs, their contract tests, and the web client guards together.

## Design decisions

1. **Envelope-only DTOs.** Response structs live in the transport package and
   reuse the existing JSON-tagged domain types for leaf records (`store.*`,
   `settings.Definition`, `config.VariantConfig`, `maintenance.*`,
   `metrics.CounterSnapshot`, `store.IdentityUser`). There is no second parallel
   model and no duplication of JSON tags.
2. **`settings` stays a map.** Settings values are data keyed by name, so they
   are the documented response-map exception. Closed counter sets became
   structs (`authCounterSnapshot`, `metrics.CounterSnapshot`).
3. **AST regression guard.** `responses_test.go` in each service rejects a
   `writeJSON` call whose payload is a direct map composite literal.
4. **`writeJSON` encodes before the header.** A marshal failure now returns
   `500 {"error":"internal_error"}` instead of an empty response with the
   intended status. That fallback body is the one deliberate exception to
   "every response is a named struct": it is a hand-written literal because the
   encoder itself has failed, and it still matches `errorResponse`.
5. **This record.** The durable description lives here; `go.md`
   points at it.
6. **`metrics.CounterSnapshot` owns its JSON tags.** The media `metrics`
   package defines the closed counter set, so `httpapi` imports it rather than
   redeclaring a transport copy; the tags live with the counters to avoid
   duplication and an import cycle.

## Blueprint

### Auth server

| Handler / route | Envelope type |
|---|---|
| `GET /healthz` | `healthResponse` |
| all API errors | `errorResponse` |
| `login` banned account | `bannedLoginResponse` |
| `createUser`, `getUser`, `patchUser`, `restoreUser`, `banUser`, `unbanUser`, `patchMe` | `store.IdentityUser` |
| `listUsers` | `identityListResponse` (`items`, `total`, `limit`, `offset`, optional `nextCursor` keyset page link) |
| `deleteUser` (soft) | `successResponse` |
| `deleteUser?purge=true` | `deleteUserResponse` |
| `adminResetPassword` | `successChangedResponse` |
| `logout`, `revokeSession`, `revokeOtherSessions`, `adminRevokeSession`, `adminRevokeAllSessions`, `passwordResetConfirm`, `deletePurpose`, `revokeCapability`, `revokeClientSecret` | `successResponse` |
| `login`, `changePassword` | `loginResponse` |
| `currentSession` | `currentSessionResponse` |
| `getMe` | `meResponse` |
| `getConfig` | `authConfigResponse` |
| `listSessions`, `adminListSessions` | `sessionListResponse` |
| `mintAccessToken` | `accessTokenResponse` |
| `mintCapability` | `capabilityResponse` |
| `mintAccountToken` | `issuedAccountTokenResponse` |
| `confirmAccountToken` | `confirmedAccountTokenResponse` |
| `listAccountTokens` | `accountTokenListResponse` |
| `passwordResetRequest` | `passwordResetRequestResponse` |
| `listEvents` | `auditEventListResponse` |
| `introspectAccessToken` | `accessIntrospectResponse` |
| `introspectCapability` | `capabilityIntrospectResponse` (includes `issuedAt` so verifiers can enforce lifetime caps) |
| `getSettings` | `authSettingsResponse` |
| `patchSettings` | `settingsUpdateResponse` |
| `stats` | `authStatsResponse` (`countPair`, `authCounterSnapshot`) |
| `maintenanceGC` | `authMaintenanceGCResponse` |
| `listClients`, `upsertClient`, `getClient` | `clientListResponse`, `store.Client` |
| `createClientSecret`, `listClientSecrets` | `createdClientSecretResponse`, `clientSecretListResponse` |
| `listPurposes`, `upsertPurpose`, `getPurpose`, `upsertPurposeMinters` | `purposeListResponse`, `store.CapabilityPurpose` |
| `getJWKS` | `jwksResponse` |
| `listKeys`, `rotateKey`, `emergencyRotateKey` | `keyListResponse`, `keyRotateResponse` |

### Media server

| Handler / route | Envelope type |
|---|---|
| `GET /healthz` | `healthResponse` |
| API errors (including upload/session 403, 404, 410, 413, 429, 503, 507) | `errorResponse` |
| unknown route / method | `notFoundResponse` |
| `uploadMedia`, `getMedia` | `store.MediaRow` |
| `listMedia` | `mediaListResponse` |
| `deleteMedia` | `deleteMediaResponse` |
| `getManifest` | `derivatives.Manifest` (plan-derived, nullable sizes/dimensions/duration, enum statuses/format variants) |
| `batchManifests` | `manifestBatchResponse` (`items` array of `derivatives.Manifest`; deduped order, missing ids omitted) |
| `capabilityContract` | `contract.Contract` from `services/go-authkit/contract` |
| `listTags` | `tagListResponse` (`store.Tag`); empty `items` is `[]` |
| `createTag`, `getTag`, `patchTag` | `store.Tag` (`id`, `namespace`, `name`, `referenceCount`, `createdAt`, `updatedAt`) |
| `deleteTag` | `successResponse` |
| `listReferences` | `referenceListResponse` (`store.ReferenceAsset`; requires `ref.tags` array of `store.ReferenceTag` `{id,name}` ordered by normalized name then id) |
| `putReference`, `getReference`, `replaceReferenceTags` | `referenceResponse` (`store.Reference.tags` is always an array, never `null`) |
| `deleteReference` | `successResponse` |
| `getSettings` | `mediaSettingsResponse` |
| `patchSettings` | `settingsUpdateResponse` |
| `stats` | `mediaStatsResponse` (`storageStats` including `derivatives` status counts/bytes, `metrics.CounterSnapshot`, `maintenance.Status`) |
| `maintenanceGC` (success) | `maintenance.GcResult` (`removedSessions`, `removedUploads`) |
| `maintenanceGC` (partial) | `gcPartialResponse` |

Both manifest endpoints set `Cache-Control: no-store`, return no URLs,
capability tokens, or filesystem paths, and are validated as fixed-shape
structs by Go contract tests plus the TypeScript runtime guards. The stats
storage envelope keeps the `media`/`assets` counts and adds
`derivatives` (`pending`, `running`, `ready`, `failed`, `bytes`); settings
values are the documented dynamic map, and the manifest plan uses the
configured image-width list (`variants`).

Upload mutation endpoints return the fixed status JSON shape (`uploadId`,
`state`, `offset`, `length`, `chunkSize`, `expiresAt`, optional `assetId`, and
optional `error`) on create, status, chunk append/replay, completion
request/polling, and error paths; `HEAD` returns the same headers without a
body, and `DELETE` returns `204`. Asynchronous completion returns `202` with
`state: "finishing"` and `Retry-After: 1`, and final completed status carries
`assetId`; no completion metadata is sent as custom `X-Media-*` headers.

Upload route, state, validation, capability, and capacity errors use
`{"error":"..."}` (optional `state`/`offset` fields) with
`Cache-Control: no-store`: only `400 validation_error`, `401
capability_invalid|capability_expired|capability_ttl_too_short`, `403
binding_mismatch`, `404 upload_not_found`, `409
upload_claim_mismatch|offset_mismatch|upload_incomplete|upload_finishing|upload_terminal|upload_expired`,
`411 length_required`, `413 length_exceeds_limit`, `422 chunk_hash_mismatch`,
`429 rate_limited`, `503 lock_busy|storage_unavailable`, and `507 storage_full`
are documented (plus `503 auth_unavailable` and `405 method_not_allowed` with
`Allow`). Capacity responses include an integer delta-seconds `Retry-After` at
least `1` and capped at `300` (`1` for stream slots, quota, lock contention,
and global limits; per-subject caps may carry a larger bounded retry).

### Message server

| Handler / route | Envelope type |
|---|---|
| `GET /healthz` | `healthResponse` |
| API errors | `errorResponse` |
| `GET /capability-contract` | `contract.Contract` from `services/go-authkit/contract` |
| `sendServiceMessage` | `sendResponse` (`message`, `deliveries`, `idempotentReplay`); service-token sync plaintext only |
| `listInbox` | `inboxListResponse` (`items` of `inboxItemResponse`, optional `nextCursor`); strict `includeContent=false` default omits `message.contentEnvelope` |
| `getInboxItem` | `inboxDetailResponse` (`delivery`, `message`) |
| `patchInboxItem` | `deliveryResponse` |
| `deleteInboxItem`, `putAddress`, `confirmAddress`, `deleteAddress` | `successResponse` |
| `listOutbox` | `outboxListResponse` (`items` of `store.Message`, optional `nextCursor`); strict `includeContent=false` default omits `message.contentEnvelope` |
| `getOutboxItem` | `outboxDetailResponse` (`message`, `deliveries`, `recipientLimit`, `deliveriesHasMore`, optional `group`, `thread`, `fanout`, `deliverySummary`, `nextDeliveriesCursor`); intentionally omits notification email jobs, skip reasons, and recipient preference outcomes |
| `retrySenderFanout` (`message_box` outbox) | `fanoutRetryResponse` (`success`, `job` of `fanoutAdminJob`); sender-only failed-fanout retry, no body; service-token callers return `404` |
| `getAddress` | `addressResponse` (`address` nullable string, `verified`) |
| `getPreferences`, `putPreferences` | `preferencesResponse` (`success`, `preferences` with strict six fields `direct`/`group`/`thread` booleans and canonical `mutedDirect`/`mutedGroup`/`mutedThread` string arrays) |
| `getModerationStatus` (`message_moderation` `status`) | `moderationStatusResponse` (`activeBan` null or `{bannedUntil, optional reason}`, `warnings` of `{id, reason, createdAt}`); never terms or message content |
| `acknowledgeModerationWarning` (`message_moderation` `acknowledge`) | `successResponse`; empty-body self-only acknowledgement, missing/other-user/revoked returns `404` |
| `listGroups` | `groupListResponse` (`groups` of `store.Group`, optional `nextCursor`) |
| `createGroup`, `createDirectGroup` | `createGroupResponse` (`group`, `created`); `201` for a new group and `200` for a client-key replay |
| `getGroup`, `patchGroup`, `deleteGroup` | `groupResponse` (`group` of `store.Group`) |
| `listGroupMembers` | `groupMembersResponse` (`members` of `store.GroupMember`, optional `nextCursor`) |
| `batchGroupMembers` | `membershipBatchResponse` (`added`, `removed`, `unchanged`, `memberCount`, `membershipVersion`) |
| `patchGroupMember` | `groupMemberResponse` (`member` of `store.GroupMember`) |
| `listGroupMessages`, `listThreadMessages` | `groupMessagesResponse` / `threadMessagesResponse` (`messages` of `messageItemResponse` with `message` + optional caller `delivery` projection / `thread` summary, optional `nextCursor`); strict `includeContent=false` default is metadata-only |
| `sendGroupMessage`, `createThread`, `sendThreadMessage`, `sendAudienceMessage` | `conversationResponse` (`message`, optional `thread`, optional `fanout`, `idempotentReplay`; no `deliveries`); `fanout` is present iff the send is asynchronous (group snapshot or staged explicit audience) and carries `audienceKind` plus optional `groupId`/`membershipVersion` for group audiences |
| `createAudience` | `createAudienceResponse` (`audience` of `audienceMetadataResponse`, `created`) |
| `getAudience`, `sealAudience` | `audienceMetadataResponse` (explicit: `entryCount`, optional `targetCount`/`sealedAt`/`sentAt`/`messageId`; group: `groupId`/`membershipVersion`/`targetCount` and never `entryCount`; `messageId` joined while the job exists) |
| `addAudienceEntries` | `store.AudienceEntriesResult` (`added`, `unchanged`, `entryCount`) |
| `deleteAudience` | `successResponse` |
| `getThread` | `threadResponse` (`thread` of `store.Thread` with required `rootMessageId`, optional derived `contentProtection`, optional `label`/`groupId`, optional `callerIsParticipant` for group-less standalone threads) |
| `listThreadParticipants` | `threadParticipantsResponse` (`participants` of `store.ThreadParticipant`, optional `nextCursor`) |
| `listFanoutJobs` (service `GET /admin/fanout`) | `fanoutListResponse` (`jobs` of `fanoutAdminJob`, optional `nextCursor`); read-only, jobs always carry `audienceKind`, with optional `groupId`/`membershipVersion` for group audiences and joined `targetCount` |
| `getModerationLexicon`, `replaceModerationLexicon` | `lexiconResponse` (`revision`, `updatedAt`, `terms` as `string[]` block words); PUT takes `expectedRevision`, `terms` strings, optional `actorAuthSub` and returns `400 invalid_lexicon`/`409 lexicon_conflict` |
| `moderationDirectory` | `moderationDirectoryResponse` (`users` of `{authSub, activeBan, unacknowledgedWarnings, totalWarnings, lastWarningAt, lastBannedAt}`, `total`, `limit`, `offset`); POST body filters/sorts/pagination; no warning content or lexicon terms |
| `getModerationUser` | `moderationUserDetailResponse` (`authSub`, `activeBan`, `warningSummary` of `active`/`acknowledged`/`revoked`/`total`, `warnings` of `moderationAdminWarningResponse` with optional `acknowledgedAt`/`revokedAt`/`revokedBy`) |
| `getModerationSummaries` | `moderationSummariesResponse` (`users` of `{authSub, activeBan, unacknowledgedWarnings, totalWarnings}`) |
| `createModerationWarning`, `revokeModerationWarning` | `moderationWarningEnvelope` (`warning` of `moderationAdminWarningResponse`); revoke returns `409 warning_not_active` when no active unacknowledged warning |
| `banModerationUser` | `moderationBanEnvelope` (`ban` of `{bannedUntil, optional reason, issuedBy, issuedAt, updatedAt}`); duration 1–315,360,000 seconds |
| `unbanModerationUser` | `successResponse`; `409 user_not_banned` when no active ban |
| `listModerationEvents` | `moderationEventsResponse` (`events` of `{seq, kind, optional authSub, actor, optional detail, createdAt}`, optional `nextCursor`); GET `limit` ≤100 |
| `getSettings` | `settingsListResponse` (`settings` map, `definitions` — 38 definitions) |
| `patchSettings` | `settingsUpdateResponse` (`settings` map) |
| `stats` | `statsResponse` (`uptimeSeconds`, `counters` `metrics.CounterSnapshot`, `storage` `messageStorageStats` with `messages`/`deliveries`/`unread`/`read`/`archived`/`softDeleted`/`addresses`/`tombstones`/`preferences`, `emailJobs` `store.EmailJobStats`) |
| `listAdminEmailJobs` (`GET /admin/email`) | `adminEmailJobsResponse` (`jobs` of `adminEmailJob`, `nextCursor` always present string\|null); fixed row keys `id`, `purpose`, `state`, `attempts`, `nextAttemptAt` (int\|null), `createdAt`, `updatedAt`, `skipReason` (string\|null), `lastError` (string\|null), `sentAt` (int\|null); no `authSub`, `deliveryId`, address, token, or verification URL; empty list is `[]` |
| `retryEmail` (`POST /admin/email/{job_id}/retry`) | `successResponse` (fixed `200 {"success":true}`, no job/object payload); `404 not_found`, `409 invalid_email_state` |
| `triggerMaintenanceGC` (`POST /admin/maintenance/gc`) | `gcStatusResponse` (`run` of `gcRunResponse`); status `202` with current running or newly begun run, or an already-terminal run if it completed before serialization |
| `getMaintenanceGCRun` (`GET /admin/maintenance/gc`) | `gcStatusResponse` (`run` nullable); status `200`, `{"run":null}` before any run, no rate-limit bucket |

`store.EmailJob` is the internal durable domain record and is never serialized
directly on the admin email list; `adminEmailJob` is the fixed allowlist
projection with always-present keys listed above. `store.EmailJobStats` is
queue depth derived from DB state (`pending`, `sending`, `sent`, `failed`,
`skipped`). The admin email retry UI display-allowlists `purpose`, `state`,
`attempts`, and optional `skipReason`, `lastError`, `nextAttemptAt`, `sentAt`,
`createdAt`, and `updatedAt`. Sender outbox responses never include email jobs,
skip reasons, or recipient preferences. `store.Message` serializes `sourceApp`,
`senderPrincipal`, optional `senderAuthSub`, `senderKind`,
`contentProtection`, optional `contentEnvelope` (present only when content is
included), optional `notificationPath`, `idempotencyKey`, `createdAt`, and
optional `groupId`/`threadId`/`replyToMessageId`; `seq`, `senderDisplayName`,
`requestHash`, and `recipientLimit` are internal (`json:"-"`).
`store.Delivery` and `store.EmailAddress` internal fields are likewise omitted.

GC run/status wire contract:

- `gcStatusResponse` always has one key: `run` is `null` or a `gcRunResponse`.
- `gcRunResponse` fixed keys are `runId` (string), `trigger`
  (`manual`/`periodic`), `state`
  (`running`/`completed`/`failed`/`interrupted`), `startedAt` and `updatedAt`
  (non-negative integers), `finishedAt` (non-negative integer or `null`),
  `errorCode` (`gc_error`/`interrupted` or `null`), and `result` with all nine
  non-negative integer `store.GcResult` keys: `deliveriesPurged`,
  `messagesPurged`, `emailJobsPurged`, `audiencesPurged`, `tombstonesCreated`,
  `tombstonesPurged`, `verificationHashesCleared`,
  `moderationWarningsPurged`, and `moderationEventsPurged`. State pair
  consistency is `running` => `finishedAt`/`errorCode` null, `completed` =>
  `finishedAt` non-null and `errorCode` null, `failed` => `finishedAt`
  non-null and `errorCode:"gc_error"`, `interrupted` => `finishedAt` non-null
  and `errorCode:"interrupted"`. No `hasMore` field exists; the internal pass
  continuation flag never serializes.
- Stats `counters` is the exact closed flat 15-key object owned by
  `services/message-server/internal/metrics`: `requests`, `rateLimited`,
  `httpServerErrors`, `emailSent`, `emailRetried`, `emailFailed`,
  `emailSkipped`, `emailReclaimed`, `fanoutBatches`, `fanoutCompleted`,
  `fanoutFailed`, `gcStarted`, `gcCompleted`, `gcFailed`, and `gcInterrupted`
  (all non-negative integers; no missing, unknown, or nested keys).
Moderation responses never echo `moderationText`, message envelopes, lexicon
internal actor fields, or service tokens: warnings expose bounded manual
reason, issuer, and timestamps; directory rows expose only auth subject, active
ban, warning counts, and warning/ban timestamps; events expose kind, optional
auth subject, actor label, bounded detail, and time. Event kinds are
`warning_issued`, `warning_revoked`, `ban_issued`, `ban_lifted`, and
`lexicon_replaced`. Optional `acknowledgedAt`, `revokedAt`, and `revokedBy`
are omitted when absent; nullable `lastWarningAt`/`lastBannedAt` are explicit
`null`. Empty lists (inbox/outbox/group/thread messages, deliveries, groups,
members, participants, admin fan-out jobs, admin email jobs, moderation
warnings/users/directory users/events/terms) marshal as `[]`; optional
`nextCursor`/`nextDeliveriesCursor` keys are omitted on the last page, except
`adminEmailJobsResponse.nextCursor` is always present and explicit `null` on
the last page.

Outbox detail pagination/summaries:

- `deliveriesLimit` is 1–100 (default 100); `deliveriesHasMore` signals
  continuation and `nextDeliveriesCursor` is present only when true. Ordering
  uses the internal delivery `seq` (inbox newest-first `seq DESC`; outbox
  deliveries ascending `seq ASC`); there is no per-message ordering mode.
  Cursors are sealed AES-256-GCM envelopes (HKDF-SHA256 key from
  `MESSAGE_CURSOR_KEY`, 12-byte random nonce, AAD bound to route plus message
  id for outbox routes, 2048-byte service bound; parent bound 1024 characters)
  wrapping strict `{v:1, route, ...}` JSON. The outbox delivery route
  (`outbox_deliveries`) payload is `{route, messageId, seq}` with `seq > 0`.
  Malformed, unsealed, tampered, wrong-route, wrong-message, or
  oversized cursors return `400 invalid_cursor`. The same sealed envelope
  covers inbox (`{route:"inbox", seq}`), group/thread message seq routes
  (`group_messages`/`thread_messages`), directory cursors (`group_members`/
  `thread_participants`, `{route, authSub}`, encrypted so no readable
  `auth_sub` reaches a browser link), created-at keyset list cursors
  (`outbox`, `groups`, `admin_fanout`, `{route, createdAt, id}`), and the
  admin email list updated-at cursor (`admin_email_jobs`, payload
  `{route, state, updatedAt, id}` bound to both the route and state filter;
  cross-route or cross-state replay returns `400 invalid_cursor`); there is no
  envelope version or key-id header. Rotating
  `MESSAGE_CURSOR_KEY` invalidates all outstanding cursors while leaving
  service-token clients working; rotating `MESSAGE_API_TOKEN` rejects service
  clients while existing cursors remain valid.
- `deliverySummary` (`unread`, `read`, `archived`, `deleted`, `total`) is
  computed over all deliveries only when the message has ≤10,000 delivery rows
  (`outboxSummaryMaxRows = 10000`); larger fan-out messages omit it and
  clients use the O(1) `fanout` counters (`targetCount`, `deliveredCount`) plus
  pages. `fanout` also reports `state`, `audienceKind`, optional `groupId` and
  `membershipVersion` (present only for group audiences), `recipientLimit`, and
  `attempts`, optional `lastError` and `failedAt`.
- `messageItemResponse` on group/thread message lists contains `message` plus
  optional non-deleted caller `delivery` projection (`id`, `state`, optional
  `readAt`/`archivedAt`, `createdAt`, `updatedAt`) and optional `thread`
  summary (`id`, optional `label`, `rootMessageId`, derived
  `contentProtection`, `replyCount`).
- Group/thread message list responses are byte-bounded to ≤1 MiB JSON per
  page: rows are appended until the next would cross the cap (at least one
  row for a non-empty page), with `nextCursor` from the last included row.
- `conversationResponse` omits `deliveries` and email-job data. Immediate sends
  (standalone group-less thread creation/replies, and thread replies with
  explicit recipients) are synchronous and omit `fanout`; group snapshot sends
  (top-level group sends, group-bound thread first replies, and group-bound
  thread replies without recipients) and staged-audience sends are asynchronous
  and include `fanout` (`state`, `audienceKind`, optional `groupId`/
  `membershipVersion` for group audiences, `recipientLimit`, `targetCount`,
  `deliveredCount`, `attempts`), plus optional `thread`. The response status is
  `201` for a new send and `200` for replay.
- Audience GET metadata is per-kind: explicit audiences expose `entryCount`,
  state `collecting|sealed|sent`, optional `targetCount`, `sealedAt`, `sentAt`,
  and joined `messageId`; group audiences expose `groupId`, `membershipVersion`,
  `targetCount`, state `sent`, and never `entryCount`. Optional fields are
  omitted when not applicable; `messageId` disappears after message GC cascades
  the fan-out job (a `sent` audience without `messageId` is terminal history,
  never resent). Every `/audiences` route is creator-only from the verified
  grant; non-owner, other-source-app, and missing resources return the same
  `404 not_found` without metadata. Preserve these omission and authorization
  rules in transport structs and client guards.

### Allowed dynamic maps

Only data keyed by a caller-defined name stays a map:

- settings values (`settings` in the settings/stats envelopes);
- audit-event `metadata` and reference `payload` (opaque, stored as JSON).

Metric counters and every other fixed key set are structs. A new open
dictionary needs an argued exception and an explicit allowlist in the AST
guard; do not add a silent map literal.

### Rules the types encode

- Every field has an explicit `json:"..."` tag.
- Always-emitted booleans, counts, and strings never use `omitempty`.
- Optional branches use pointers (`*string`, `*int64`) with `omitempty`, so an
  empty-but-present value still marshals (`"name":""`).
- Number types are preserved exactly (`int` vs `int64`); `json.Number` is not
  introduced into responses.
- Paginated lists are initialized slices, so an empty page is `[]`, not `null`.
- Domain types are reused as fields, never re-declared with copied JSON tags.
- `storageStats` keeps its historical names despite reading inverted: `media`
  is the referenced-asset count and `assets` is the total asset-row count.

### Client adherence

The parent app server consumes these envelopes through its typed service
clients using bounded Go HTTP clients and typed contract guards. The seed
contract guard requires contract revision 3, the `message` audience, valid
purpose shape, and
unique purpose names; it additionally requires the five purpose names
(`message_box`, `message_send`, `message_notifications`,
`message_group_manage`, and `message_moderation`), including owned-only
`message_group_manage.scope` and `message_moderation.action` (`status`/
`acknowledge`), and drift-checks each stored definition against the service's
published contract.
Browser-facing feature API modules guard the derived `/api/*` app-server
responses at the boundary, including fields the UI does not render yet, and
unwrap to a leaf only where the public function intentionally returns one. The
parent application's client-safe media manifest guards validate `MediaManifest`
single/batch responses (common fields, branch presence
by kind, format/variant order, container MIME, nullable sizes and dimensions,
enum statuses) for rendering and status polling; media feature guards validate
reference `tags` (required array of `{id,name}`, never null/optional), tag
CRUD/list shapes (`id`, `namespace`, `name`, `referenceCount`, timestamps),
reference-list filter serialization, settings definitions/variants, stats
derivative counters, and error codes. Tag/reference contract changes are
breaking: update every runtime-guard consumer together with the media service;
mixed versions are unsupported. Message feature APIs validate message
list/detail/send/address/preferences/groups/members/threads/participants/
conversation/outbox-pagination/admin-fanout/admin-email/settings/stats/GC
run+status/audience/moderation envelopes and display-allowlist rows through view models, with distinct
immediate/group-snapshot/selected-subset/staged-audience operations and
presence/absence checks for `fanout`; the response normalizers validate the
five-purpose version-3 capability contract and expose typed view models. Add a
field to the Go service struct and this record first, then extend the
corresponding parent app-server client and SPA guard together.

## Protection responses

Protection refusals use the same `errorResponse` (`{"error":"..."}`) envelope as
other API errors. Cross-service HTTP status, `Retry-After`, no-store, and
quota-header absence semantics are owned by
[Resource Protection Standards](../../agent-dev-env/rules/resource-protection.md);
deployment layering and PostgreSQL-shared protection state are owned by
[Service Protection](service-protection.md); each service doc owns its published
route classes, stable codes, and special cases.

Published retention/cache rules and protection error contracts are owned by
the service docs:
[Auth server](auth-server.md#protection-route-classes-and-error-contract),
[Media server](media-server.md#protection-route-classes-and-response-contract),
[Speech server](speech-server.md#protection-route-classes), and
[Message server](message-server.md#protection-route-classes-and-error-contract).

## Compliance

Each service's `internal/httpapi/responses_test.go` (auth, media, and message)
contains:

- unit marshal tests for every envelope (key sets, JSON kinds, branch shapes,
  empty arrays, pointer-empty-string);
- `TestWriteJSONRejectsMapLiterals`, the AST guard;
- `TestWriteJSONEncodesBeforeWritingStatus`, the marshal-failure path.

`internal/httpapi/server_test.go` adds HTTP-level characterization tests that
exercise the real handlers and store. When changing a response:

1. Update the struct in `responses.go`.
2. Update any parent app-server client and SPA guard that depends on the
   changed fields. The runtime guards model the whole envelope for every
   endpoint the app calls, including fields the UI does not render yet;
   endpoints with no client remain unguarded.
3. Update the unit and HTTP contract tests together.
4. Run `gofmt -l .`, `GOWORK=off go vet ./...`, `GOWORK=off staticcheck ./...`,
   and `GOWORK=off go test -race ./...` from the service module.

The contract is the JSON, not the Go type names. Key sets, omission behavior,
number representation, and status codes are the review surface.
