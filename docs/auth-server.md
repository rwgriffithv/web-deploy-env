# Auth Server

The shared identity service for every site deployed with `web-deploy-env`. One
container (`auth`) built from `auth-server/`, backend-only, owning user
accounts, password login, sessions, and derived credentials. It answers **"who
is calling?"** — each web app still answers **"what may they do here?"** with
its own roles, assignments, and permission checks.

The current design is session-rooted and asymmetric:

- The **session token** is the only root credential. There are no refresh
  tokens.
- **Access tokens** are short-lived Ed25519 JWTs scoped to one audience.
- **Capability tokens** are Ed25519 JWTs bound to one purpose and audience,
  with a strict custom-claim schema.
- **JWKS** publishes public keys so verifiers validate locally. Management,
  service, session, access, and capability credentials are not interchangeable.
- A fresh database and an empty key directory are valid, self-initializing
  states. An old auth database is rejected by a schema guard; there is no
  in-app migration.

## Quick start

1. Bootstrap creates deployment symlinks, data directories, and env files, and
   generates `AUTH_API_TOKEN` in `.env` if missing:

   ```bash
   ./web-deploy-env/scripts/bootstrap.sh
   ```

   It also creates the empty, correctly-owned `HOST_AUTH_DATA_DIR/keys`
   directory. The auth service generates the first Ed25519 key on startup.

2. Set `DOMAIN` and `TUNNEL_TOKEN` in `.env`, then deploy:

   ```bash
   ./deploy.sh
   ```

   `deploy.sh` starts auth, media, speech, and message, waits for their health
   checks, runs the app image's one-shot seed service, then starts the rest of
   the stack. The seed registers the app's first-party client through
   `PUT /auth/api/v1/admin/clients/{clientId}`, reconciles the configured
   account through the management API, and registers the media/speech/message
   capability contracts. It never writes the auth database directly.

3. From the app's server code, log in and resolve the session:

   ```bash
   curl -s -X POST http://auth:${AUTH_PORT:-8082}/auth/api/v1/sessions \
     -H "Content-Type: application/json" \
     -d '{"identifier":"alice","password":"…","clientId":"app"}'

   curl -s http://auth:${AUTH_PORT:-8082}/auth/api/v1/sessions/current \
     -H "Authorization: Bearer <sessionToken>"
   ```

The auth service is a **backend-only control plane**: Caddy answers 404 for
every public `/auth/*` path except the exact public JWKS route. The app proxies
login and session handling from its own server actions/route handlers.

## Exposure

**Class:** `backend-only` control plane, plus `edge-public-key` for
`/.well-known/jwks.json`. See the
[Service Exposure Model](service-exposure.md).

Auth owns credentials, sessions, management, and signing keys, so browsers
must never call it directly. The app proxies login, session, logout, and
capability minting over the backend network; only the public key document is
edge-readable, because every verifier needs it to validate tokens locally.
The trade-off is an app hop for session actions and coupling to app
availability, in exchange for no public auth API, no CORS surface, and one
browser cookie owned by the app.

**Browser client:** none. The app BFF is the browser's only auth surface; see
[Browser Client Assets](client-assets.md).

## Architecture

```
Cloudflare Tunnel → Caddy → app:${APP_PORT:-3000} ──(backend network)──→ auth:${AUTH_PORT:-8082}
                              │  login / session / logout / access tokens
                              └── app stores the auth sub + its own roles

public verifier ──→ https://<domain>/.well-known/jwks.json ──→ auth (public keys only)
```

- `auth` joins only the `backend` network: no internet access, no published
  ports, no public API surface.
- One process: Go (`net/http`) + SQLite (pure-Go driver) + an in-process rate
  limiter. No Redis, no worker, no external JWT library.
- Runs as UID/GID 1000 with a read-only root filesystem; its data directory and
  key directory are the only writable mounts.
- One auth instance and one SQLite writer are assumed. Rate limits and key
  writes are in-process.

## Storage layout

All state lives under `HOST_AUTH_DATA_DIR` (default `./data/auth`, mounted at
`/app/data/auth`):

```
auth/
  db/auth.db          # users, clients, sessions, account tokens, audit, settings
  keys/keys.json      # key metadata: active kid, status, timestamps
  keys/<kid>.pem      # Ed25519 private key, PKCS#8 PEM, mode 0600
```

- `db/auth.db` uses WAL. All timestamps are integer Unix seconds; the HTTP
  boundary maps identity/audit/account-token timestamps to ISO-8601.
- The key directory is mode `0700`; private key files are `0600`. The service
  refuses to start if metadata is corrupt, a key file is missing, or
  permissions are too open.
- The database never stores signing keys. Back up the database **and** the key
  directory together.

Tables:

- `users`: identity, password hash, active/banned/deleted state. No roles and
  no email.
- `clients`: first-party and service clients; `enabled`, `can_introspect`.
- `client_secrets`: SHA-256 digests of service-client secrets, with optional
  expiry and revocation.
- `client_audiences` / `client_scopes`: the per-client audience/scope
  allowlists used for access-token minting.
- `sessions`: one row per login, the unit of liveness and revocation.
- `account_tokens`: single-use purpose-bound opaque tokens.
- `audit_events`: append-only lifecycle log; metadata is JSON.
- `settings`: runtime policy seeded from env on first boot.
- `capability_purposes`, `capability_purpose_minters`,
  `capability_purpose_session_minters`, `revoked_capabilities`.

## Configuration

[`templates/.env.auth.example`](../templates/.env.auth.example) is the
authoritative list of service-only variables; [`templates/.env.example`](../templates/.env.example)
owns shared values such as `AUTH_API_TOKEN` and `AUTH_PORT`.
[`templates/docker-compose.yml`](../templates/docker-compose.yml) fixes the
container paths and mounts.

Only a few values are deployment environment:

| Variable | Owner | Meaning |
|---|---|---|
| `AUTH_API_TOKEN` | `.env` | Management/seed credential. Rotate deliberately. |
| `AUTH_ISSUER` | `.env.auth` (optional) | `iss` value; defaults to the internal service URL. Set the public origin when external verifiers validate tokens. Must be an `http`/`https` origin with no path, query, fragment, or userinfo; malformed values fail startup. |
| `AUTH_KEY_DIR` | `.env.auth` (optional) | Key directory; defaults to `AUTH_DATA_DIR/keys`. Compose fixes it at `/app/data/auth/keys`. |
| `AUTH_DATA_DIR` / `AUTH_DB_PATH` | Compose | Fixed container paths. |
| `AUTH_PORT` | `.env` | Internal listen port (default 8082). |

Everything else — session/access/capability TTLs, password minimum, rate
limits, audit retention — is a **runtime setting** in the `settings` table.
Env values only seed first boot; after that the database is authoritative and
editing `.env.auth` does nothing. Malformed, out-of-range, or cross-field
inconsistent seeds fail startup instead of falling back or clamping. Settings
are integers; fractional updates are rejected. Change settings through
`PATCH /auth/api/v1/admin/settings` or an admin UI built on it. Already-issued
tokens keep their baked-in lifetimes.

There is no `AUTH_SIGNING_SECRET` and no refresh setting. Do not add legacy
aliases.

## Credentials and trust boundaries

| Credential | Holder | Form | Used for |
|---|---|---|---|
| Management token (`AUTH_API_TOKEN`) | Operator, app admin server, seed job | Deployment secret in `Authorization: Bearer` | `/auth/api/v1/admin/*` |
| Service client secret | Capability minter, verifier | 256-bit random, SHA-256 at rest | `POST /capabilities`, introspection |
| Session token | App/BFF/CLI server | Opaque 256-bit random, SHA-256 at rest | Session self-service, access-token minting |
| Access token | Calling service | Ed25519 JWT (`typ=at+jwt`) | Resource-service calls; local JWKS verification |
| Capability token | Service or browser holding one scoped grant | Ed25519 JWT (`typ=cap+jwt`) | One purpose/audience operation |

- Session tokens never reach browser JavaScript; the BFF sets its own
  `__Host-` session cookie, and CSRF is the BFF's responsibility. Access tokens
  are server-to-server only. Capability tokens are deliberately different:
  they are short-lived, purpose-bound bearer grants, and a browser may hold one
  for a single read or upload. They are not interchangeable with sessions or
  access tokens.
- The auth service does not trust client-supplied identity headers.
  `X-Client-IP` is accepted only from a private peer; `X-Forwarded-For` is
  never trusted. See [client-ip.md](client-ip.md).
- Management credentials have no user identity. Audit events describe the actor
  in metadata (`self`, `admin`, `system`), never by pretending it is a `sub`.

## Sessions and self-service API

Session, self-service, capability, and management routes are prefixed with
`/auth/api/v1`. Service discovery and health are root-level exceptions:
`GET /config`, `GET /healthz`, and the public `GET /.well-known/jwks.json`
(plus the internal `GET /auth/api/v1/jwks.json`). Session endpoints take
`Authorization: Bearer <sessionToken>` unless noted. JSON request bodies are
capped at 1 MiB; unknown fields and trailing JSON values are rejected.

| Method | Path | Purpose |
|---|---|---|
| `GET` | `/config` | Non-secret policy: password minimum, TTLs, issuer, JWKS URL. |
| `POST` | `/sessions` | Login with `{identifier, password, clientId}`. |
| `GET` | `/sessions/current` | Validate/touch the current session. |
| `DELETE` | `/sessions/current` | Logout; revoke the current session (idempotent). |
| `GET` | `/sessions` | List the caller's active sessions. |
| `DELETE` | `/sessions/{id}` | Revoke one of the caller's sessions. |
| `POST` | `/sessions/revoke-others` | Revoke every session except the current one. |
| `POST` | `/sessions/current/access-tokens` | Mint an audience/scope access token. |
| `GET` / `PATCH` | `/me` | Read/update the caller's name or username. |
| `POST` | `/change-password` | Verify the current password, revoke all sessions, return a fresh session. |
| `POST` | `/password-reset/confirm` | Consume a reset token, set the password, revoke all sessions. |

Login requires a registered, enabled **first-party** client. The service binds
that `client_id` to the session; it never accepts a caller-supplied identity
for access-token minting. Unknown identifiers, wrong passwords, and disabled or
unknown clients all return generic 401-style errors; `account_disabled`,
`account_banned` (with `bannedUntil`), and rate limits are the only distinct
login outcomes after a correct password.

The login response is:

```json
{
  "sessionToken": "<opaque>",
  "session": {
    "id": "<uuid>", "createdAt": "...", "lastSeenAt": "...",
    "idleExpiresAt": 1730000000, "absoluteExpiresAt": 1730043200,
    "clientId": "app", "userAgent": "...", "clientIp": "..."
  },
  "user": { "sub": "...", "username": "...", "name": "...", "...": "..." }
}
```

Session behavior:

- Idle TTL default 30 min, absolute TTL 12 h, touch interval 60 s. Touching
  extends `idle_expires_at`, capped at `absolute_expires_at`.
- A session is live only while `revoked_at IS NULL` and both expiry instants
  are in the future. Validation also re-checks that the account is active,
  not deleted, not banned, and the client is still enabled and first-party.
- Logout revokes one session. Password change/reset, deactivation, ban, and
  delete revoke all sessions in the same transaction as the state change.
  Restore/unban require a fresh login.
- `GET /sessions` returns `{items, total, limit, offset}` with the public session
  id, client, timestamps, current marker, and revoke metadata where applicable.
  `limit` defaults to 50 (max 200) and `offset` pages through the result.
- GC deletes a session once it can no longer be used: at idle expiry for a
  session that was never revoked, and at absolute expiry for every session. A
  revoked session stays visible through `?includeRevoked=true` until its
  absolute expiry.
- `DELETE /sessions/{id}` revokes only a session owned by the caller; unknown
  or other-user ids return 404.

Access-token minting:

```
POST /auth/api/v1/sessions/current/access-tokens
{ "audience": "reports", "scopes": ["reports:read"], "ttlSeconds": 900 }
```

The session's client must have every requested audience/scope registered. The
response is `{token, expiresAt, audience, scopes, sessionId}`. TTL is capped at
the `access_ttl_seconds` setting (default 900 s) and may not be below 60 s. A
token carries at most 32 scopes; duplicates are removed before the limit is
applied. The same limit applies when registering a client's scope allowlist.

## Client registry

One registry covers first-party clients, service clients, and verifiers:

- `first_party`: may log users in and mint access tokens from a session. It has
  no secret; its `client_id` is policy metadata bound at login, not a bearer
  credential. The BFF registers it through the one-shot seed.
- `service`: holds hashed secrets and is used by server-to-server callers.
  With `can_introspect`, it may call the access/capability introspection
  endpoints.
- Every client declares its allowed `audiences` and per-audience `scopes`.
  Scopes are opaque strings owned by the resource service; auth enforces only
  the registered allowlist. A client may register at most 32 scopes per
  audience.

Management endpoints:

```
PUT    /auth/api/v1/admin/clients/{clientId}     upsert (idempotent; seed-safe)
GET    /auth/api/v1/admin/clients                list
GET    /auth/api/v1/admin/clients/{clientId}     read
POST   /auth/api/v1/admin/clients/{clientId}/secrets        create; raw secret returned once
GET    /auth/api/v1/admin/clients/{clientId}/secrets        list metadata
DELETE /auth/api/v1/admin/clients/{clientId}/secrets/{id}   revoke
```

Only service clients may hold secrets. Secret creation returns the raw value
once; only its SHA-256 digest is stored. A secret may have an `expiresAt` for
overlap during rotation. Disabling a client invalidates its sessions at
validation time; deleting is not the normal disable path.

## Access tokens and JWKS

Access-token claims:

```json
{
  "iss": "https://example.com",
  "sub": "<user sub>",
  "aud": "reports",
  "scope": "reports:read",
  "client_id": "app",
  "sid": "<session id>",
  "jti": "<uuid>",
  "iat": 1730000000,
  "nbf": 1730000000,
  "exp": 1730000900,
  "token_use": "access"
}
```

JOSE header: `alg="EdDSA"`, `kid="<RFC 7638 thumbprint>"`, `typ="at+jwt"`.
One audience per token. No `tv`, no `fam`, no token-version claim. Every JWS
segment is canonical unpadded base64url (zero trailing bits, no embedded
newlines).

Public keys:

```
GET /auth/api/v1/jwks.json        backend network
GET /.well-known/jwks.json        public through Caddy
```

The public response is `{keys:[{kty:"OKP",crv:"Ed25519",x,kid,alg:"EdDSA",use:"sig"}]}`
with `Cache-Control: public, max-age=300` and an `ETag`. Private fields are
never exposed. `/auth/*` remains 404 publicly; only the exact well-known path
is proxied.

Verifiers should:

1. Cache the JWKS.
2. Require `alg` in an allowlist (`EdDSA` only), require `kid`, and reject
   `none`/HMAC.
3. Check `iss`, `aud`, `token_use`, `exp`, `nbf`, and the required scope.
4. On an unknown `kid`, refresh the JWKS once and retry.
5. Bound cache age. Never fetch keys on every request.

Introspection is the revocation-sensitive path:

```
POST /auth/api/v1/introspect
{ "token": "<access token>", "audience": "reports" }
Authorization: Bearer <service client secret>
```

The verifier client must have `can_introspect`. An invalid/expired token or a
revoked session returns `{"active": false}` with no identity data. An active
response includes the user, client, session, audience, scope, JTI, and expiry.
Rate limits key on the authenticated verifier client.

## Capability tokens

A capability is a signed statement authorizing a specific action on specific
resources, with no user session required. Example claims:

```json
{
  "iss": "https://example.com",
  "sub": "user:<user-sub>",
  "aud": "storage-proxy",
  "purpose": "raw_asset_fetch",
  "client_id": "ingestion",
  "sid": "<session id, user-initiated only>",
  "jti": "<uuid>",
  "iat": 1730000000,
  "nbf": 1730000000,
  "exp": 1730000600,
  "token_use": "capability",
  "claims": {
    "bucket": "media-raw",
    "object_key": "job-8841/track.wav",
    "max_bytes": 524288000
  }
}
```

JOSE header: `alg="EdDSA"`, `kid`, `typ="cap+jwt"`.

- A purpose defines exactly one audience. A request cannot override `aud` or
  `purpose`.
- `sub` is `user:<sub>` for session-initiated capabilities and
  `client:<clientId>` for service-initiated capabilities. Callers cannot
  override it.
- `sid` is present only for session-initiated capabilities. Introspection
  checks that the session is still live.
- Custom claims live under `claims`. Reserved names cannot be overridden, and
  unknown claims are rejected.

Purpose registry (management):

```
GET    /auth/api/v1/admin/capability-purposes
PUT    /auth/api/v1/admin/capability-purposes/{name}
GET    /auth/api/v1/admin/capability-purposes/{name}
DELETE /auth/api/v1/admin/capability-purposes/{name}
PUT    /auth/api/v1/admin/capability-purposes/{name}/minters
```

Each purpose defines `audience`, optional `description` (at most 512 chars),
`defaultTtlSeconds`, `maxTtlSeconds`, a strict `claimSchema`, `revocable`,
`requireIntrospection`, `maxMintsPerMinute`, `enabled`, and the service/session
minter sets. Schemas are a deliberately small JSON subset: `required`,
`properties` with `type` (`string`, `integer`, `number`, `boolean`), `enum`,
`minimum`, `maximum`, `minLength`, `maxLength`, `pattern`, and `format`
(`uuid`, `date-time`, `uri`). The object is flat, `additionalProperties` is
always false, and property count/serialized size are bounded. Unsupported
schema keys are rejected, so a misspelled constraint fails registration
instead of being silently ignored.

Minting:

```
POST /auth/api/v1/capabilities
{ "purpose": "raw_asset_fetch", "ttlSeconds": 300, "claims": { ... } }
Authorization: Bearer <service client secret or session token>
```

The caller must be an assigned minter for that purpose. The service validates
the caller, purpose, schema, reserved names, TTL, and rate limit, then signs and
audits. Response: `{token, jti, expiresAt, purpose, audience, sub}`.

Verification:

```
POST /auth/api/v1/capabilities/introspect
{ "token": "<capability>", "audience": "storage-proxy", "purpose": "raw_asset_fetch" }
Authorization: Bearer <verifier service client secret>
```

The verifier client must have `can_introspect`. The service validates the
signature/issuer/audience/use/time window, the session when `sid` is present,
the revocation denylist, and that the token's purpose still exists and is
enabled. When `purpose` is supplied, the token's purpose must match; omit it
only when any purpose for that audience is acceptable. Invalid tokens return
`{"active": false}`. Active responses include the claims payload.

Revocation: short TTL is the primary control. Revoked `jti` values are stored
for every verified capability and checked on introspection; a row for a
purpose that does not use introspection has no runtime effect:
`POST /auth/api/v1/admin/capabilities/revoke {token, reason?}` (optional
`reason`, at most 256 chars). Purposes with
`requireIntrospection` must not be validated locally. Local verification is
bounded by TTL or the verifier's explicit cache policy.

## Management API

`Authorization: Bearer <AUTH_API_TOKEN>`; backend network only.

### Users

```
POST   /admin/users                         create
GET    /admin/users                         list (?limit=&offset=&cursor=&q=&username=&deleted=true)
GET    /admin/users/{sub}                   read
PATCH  /admin/users/{sub}                   {username?, name?, isActive?}
DELETE /admin/users/{sub}                   soft-delete (?purge=true hard-deletes)
POST   /admin/users/{sub}/restore           restore a tombstone
POST   /admin/users/{sub}/ban               {durationSeconds, reason?}
POST   /admin/users/{sub}/unban             lift a ban
POST   /admin/users/{sub}/password          admin reset; revokes sessions only when changed
```

#### Admin users keyset pagination

`GET /admin/users` keeps the existing offset parameters (`limit`, `offset`,
`q`, `username`, `deleted`) and adds an optional opaque `cursor` for stable
keyset scans. The cursor is unsigned base64url JSON (no new secret) and never
changes authorization; the route still requires the management token.

- **Raw presence is checked before defaults.** Any duplicate `cursor`, `offset`,
  `q`, `username`, `deleted`, or `limit` query parameter returns
  `400 {"error":"invalid_request"}`. `cursor` is mutually exclusive with
  `offset`, `q`, and `username`, including `offset=0` and empty values such as
  `offset=`, `q=`, or `username=` (`400 invalid_request`).
- **Cursor shape.** Strict unpadded base64url JSON
  `{"v":1,"deleted":bool,"at":positiveUnixSeconds,"sub":"..."}`, maximum
  **1,024 characters**. It must have exactly those four fields and no extras or
  duplicate JSON keys; `sub` must be 1–128 visible characters (valid UTF-8,
  printable non-space), and `deleted` must match the effective
  `deleted=true` mode. Empty, malformed, non-canonical, oversized, wrong-mode,
  or invalid-field cursors return `400 {"error":"invalid_cursor"}`. Generated
  `nextCursor` values are checked against the same bound.
- **Ordering and keyset.** Active listings order by `(created_at DESC, sub
  DESC)`; deleted listings order by `(deleted_at DESC, sub DESC)`. Cursor
  predicates compare the full `(timestamp, sub)` pair, so ties are never
  skipped or duplicated. The service fetches `limit + 1` rows and derives
  `nextCursor` from the last returned row only. The response keeps
  `{items,total,limit,offset}` and adds `nextCursor` only when more rows exist.
  Cursor pages return `offset` 0; `total` is the filter-only count (stable
  across cursor pages while the filter/data set is unchanged).
- **Snapshot caveats.** Active scans treat `created_at/sub` as immutable
  ordering keys: accounts created after a scan starts sort before the cursor
  and are not visited, deleted accounts disappear, and a restored older account
  may sort past the cursor and appear on a later page. In deleted mode
  `deleted_at` is mutable: a row re-deleted or otherwise moved to a newer
  timestamp sorts before the cursor and can be missed, while a key moved past
  the cursor can reappear. `total` can drift with such churn.
- **Compatibility.** Existing offset callers and UI keep working unchanged
  (including defaulted `limit`/`offset` behavior and empty offset-query
  values); offset pages return the same page shape plus optional `nextCursor`
  when more rows remain. This feature adds no auth schema version or secret.

Creation rules: `username` is 3–254 chars (`[A-Za-z0-9._@+-]`, unique
case-insensitively; email-shaped values are allowed), `name` is 1–128 chars,
and `password` must satisfy `password_min_length` (max 1024). A soft-deleted
account keeps its username reserved (`409 username_reserved`); purging is a
deliberate two-step (`DELETE` then `DELETE ?purge=true`). Soft-deleted accounts
are invisible to normal reads and can be restored. Restore does not clear an
unexpired ban and does not resurrect old sessions.

Ban is a timed state (`durationSeconds` 1–315360000). Login after a correct
password returns `403 {"error":"account_banned","bannedUntil":...}`. Ban revokes
all sessions atomically; unban does not restore them — sign in again.

### Sessions

```
GET    /admin/users/{sub}/sessions                  active by default; ?includeRevoked=true&limit=&offset=
DELETE /admin/users/{sub}/sessions/{id}             revoke one
POST   /admin/users/{sub}/sessions/revoke-all       revoke all
```

### Account tokens

```
POST /admin/users/{sub}/account-tokens              {purpose, ttlSeconds?} -> {token, expiresAt, purpose}
GET  /admin/users/{sub}/account-tokens              metadata (?purpose=&limit=&offset=)
POST /admin/account-tokens/confirm                  {token, purpose} -> consume
POST /admin/password-reset/request                  {identifier} -> {found, token?, expiresAt?}
```

Account tokens are 256-bit random, single-use, stored as SHA-256 digests,
purpose-bound, and expire after the configured TTL (default 3600 s; a mint may
request 60 s–7 days). Issuing a new token for the same user/purpose consumes
older unconsumed tokens. Password changes consume outstanding reset tokens.
`password_reset` is rejected by the generic confirm endpoint; use
`/password-reset/confirm` so the service owns the effect. The app delivers the
token out-of-band.

### Clients, purposes, settings, operations

```
GET/PUT/DELETE  /admin/clients...
GET/PUT/DELETE  /admin/capability-purposes...
GET/PATCH       /admin/settings
GET             /admin/events                       (?sub=&type=&limit=&offset=)
GET             /admin/stats
POST            /admin/maintenance/gc
GET             /admin/keys
POST            /admin/keys/rotate
POST            /admin/keys/emergency-rotate
```

`/admin/events` lists the audit log; metadata never contains passwords, raw
tokens, or secret values. `/admin/stats` returns counters, user/session/client/
purpose counts, and current settings. GC prunes expired/revoked sessions,
expired account tokens, aged audit events, expired capability revocations, and
retirable keys. It runs automatically every `gc_interval_hours` (default 24,
`0` disables the periodic loop) after a short boot delay and with jitter; the
endpoint remains available for manual runs.

## Key management

Keys live in `AUTH_KEY_DIR` (default `AUTH_DATA_DIR/keys`):

- The service self-initializes an empty directory with one active Ed25519 key.
- Metadata `keys.json` records version, active `kid`, and per-key status
  (`active`, `retiring`, `retired`), creation/activation/retirement instants.
- `kid` is the RFC 7638 thumbprint of the public key.
- Startup fails closed on corrupt metadata, a missing active key, orphan key
  files without metadata, or private-key permissions broader than `0600`.

Scheduled rotation:

```
POST /auth/api/v1/admin/keys/rotate
```

Generates a new key, adds it to JWKS, marks the previous active key `retiring`,
and activates the new key. The retiring key remains in JWKS for a conservative
window derived from the maximum permitted access, capability, and clock-skew
settings, so lowering a TTL later can never retire a key before tokens issued
under the old value expire. The next GC removes it after that window.
Verifiers refresh on an unknown `kid`.

Emergency rotation:

```
POST /auth/api/v1/admin/keys/emergency-rotate
```

Activates a new key, removes every prior key from JWKS immediately, revokes all
sessions, and audits the event. Introspection and verifiers that fetch JWKS
reject old-key tokens immediately; a verifier that already cached the prior
public keys can keep accepting locally verified tokens until its cache expires
(at most 300 seconds, from the JWKS `max-age`) or the service restarts. Existing
sessions are revoked, so users must log in again. This is the response to key
compromise, not routine rotation.

`GET /admin/keys` returns metadata only; key files are never returned by the
API. Back up the key directory with the database. Losing keys invalidates
outstanding JWTs; existing sessions can mint new tokens once a key exists.

## Schema guard and destructive reset

`PRAGMA user_version = 1` records the current schema. Startup behavior:

- version 0 with no user tables → create the current schema and set version 1
  in one transaction;
- version 0 with old tables → fail with a reset message;
- version 1 → proceed;
- any other version → fail with a reset message.

There is no in-app migration, no compatibility read, and no dual schema. This
is an initialization guard per the toolkit's migration policy.

Reset runbook (destructive: auth identities, sessions, capability contracts, and
app rows keyed by the old `sub` values are lost):

1. Back up the deployment (`./backup.sh`), including `data/auth/db` and
   `data/auth/keys`, if anything must be preserved outside this app. No
   in-place migration or compatibility path exists.
2. Stop the deployment (`./down.sh`).
3. Move or remove `HOST_AUTH_DATA_DIR` (this wipes the auth contract/purpose
   registry, users, sessions, and signing keys). Destroyed keys cannot validate
   old tokens, and no old purpose definitions (`message_read`,
   `message_address`, or a `message_group_manage` schema containing `all`)
   survive the reset.
4. Delete every auth-subject-keyed app row (for example `user_roles`,
   `verified_identities`, message identity/backup/wrap/prepared-send rows) or
   reset the app database; new accounts receive new `sub` values, so old
   identities and E2EE material cannot be retained. Preserve only
   non-auth-keyed settings such as `site_config` if desired. Also reset
   message data when its schema changed (see `message-server.md`).
5. Redeploy the updated seed, auth, message, and app together (`./deploy.sh`,
   or start auth, media, speech, and message and run the seed job). Auth
   initializes a fresh database and key set; the seed registers the first-party
   client, the updated admin, and the bumped message capability contract with
   purposes `message_box`, `message_send`, `message_notifications`, and
   `message_group_manage` (`owned` only). The auth service stores purpose
   definitions and claim schemas generically; the message service owns the
   contract version bump and the seed validates and copies it. There is no
   alias for `message_read` or `message_address`, no aliasing/transition path,
   and old names/cross-user `all` claims are rejected after reset;
   `message_box` `group_scope="all"` remains valid for admin read-only
   visibility.
6. Reconcile or recreate app-owned data keyed by the new `auth_sub` values
   (roles, initial users, and test accounts) and verify the purpose registry
   contains no old purpose names or group-manage `all` enum.
7. Verify the reset is complete before traffic: `GET /auth/api/v1/admin/stats`
   and `/admin/capability-purposes` show fresh counts/definitions, and existing
   sessions/tokens fail closed. Rolling back requires matching fresh auth data;
   restoring an old auth database alongside bumped contracts is unsupported.

An identity-preserving migration is future operator tooling, not startup logic.
The auth database schema itself remains `PRAGMA user_version = 1`; this reset is
required for the contract/data cutover, not by an auth schema change, and adds
no new auth secret.

## Recommended app integration

1. **Keep every credential server-side.** `AUTH_API_TOKEN` and session tokens
   never reach browser JavaScript. Access tokens are minted server-to-server.
2. **Own authorization in the app.** Store the auth `sub` alongside local role
   assignments (for example `user_roles(auth_sub, role)`). Admin checks read
   the app database, never an auth field.
3. **Proxy login through the app.** The server action posts
   `{identifier, password, clientId}` to auth, sets one `__Host-` session
   cookie (`Secure`, `HttpOnly`, `SameSite=Lax`, `Path=/`, no `Domain`), and
   asserts the original client IP in `X-Client-IP`. Never forward
   `X-Forwarded-For`.
4. **Resolve identity with the session.** Call `GET /sessions/current` on each
   request that matters. Use request-scoped memoization only; do not add a
   cross-request identity cache by default.
5. **Logout** calls `DELETE /sessions/current` and clears the cookie.
6. **Password change** calls `/change-password` and replaces the cookie with
   the returned fresh session token.
7. **Seed the first-party client** from the app's one-shot seed:
   `PUT /admin/clients/{AUTH_CLIENT_ID}` with the app's audiences/scopes, then
   reconcile the configured admin. The seed is idempotent.
8. **Access tokens** are for server-to-server calls to a non-media resource
   service. Mint with the session token, send to the resource service, and let
   that service verify locally via JWKS. Use `/introspect` for
   revocation-sensitive operations. Do not register a `media` access-token
   audience/scope: media uses capabilities.
9. **Capabilities** are scoped bearer grants for one resource operation. Mint
   from a service client or a permitted session; verifiers check the
   purpose/audience and, when required, call introspection. A browser may hold
   one short-lived capability for a single media read or upload; it must never
   receive a session or access token.
10. **Register resource contracts in the seed.** A resource service owns its
    purpose definitions and exposes them on a management endpoint. The seed
    copies absent purposes through auth's management API, fails on drift, and
    unions in each app's minter. Media's contract is the worked example.
    Message publishes the bumped contract with four purposes: `message_box`
    (renamed from `message_read`; `group_scope="all"` remains live for admin
    read-only visibility), `message_send`, `message_notifications` (renamed
    from `message_address`), and `message_group_manage` (`owned` only; the
    `all` scope is removed). The seed registers absent purposes and fails
    closed on message-owned drift. Old purpose names are not accepted or
    aliased after the destructive auth contract/data reset described below;
    the auth service never stores the message contract version itself. Exact
    schemas live in [Message Server](message-server.md#purpose-registration).
11. **Session UI:** list/revoke by public session id; show client, created,
    last seen, idle/absolute expiry, and the current marker. Admin routes can
    list/revoke another user's sessions.

Roles remain in the app. The auth database cannot answer "is this user an
admin here?".

## Abuse resistance

| Layer | Control |
|---|---|
| Network | Backend-only; no public route except the exact JWKS path |
| Login | Per-IP and per-identifier fixed-window limits; generic errors; dummy password verify for unknown identifiers |
| Authenticated mutations | Per-IP/per-account limits; failed current-password proofs counted and cleared on success |
| Tokens | Short access TTL; session revocation; capability TTL caps and per-client rate limits |
| Passwords | Argon2id (PHC string with per-hash parameters), configurable minimum, per-user salts; successful logins rehash if parameters change |
| Storage | Session/account tokens and client secrets hashed at rest; JWTs asymmetric |
| Recovery | Account tokens single-use, purpose-bound, superseded; reset revokes all sessions; requests rate-limited |

Rate limiting keys on the client IP resolved per [client-ip.md](client-ip.md).
The service is backend-only, so it accepts the app tier's `X-Client-IP`
assertion from a private peer; a shell/container peer that is not private is
not trusted.

## Security model

- **No anonymous account creation.** Accounts exist only through the
  management API or the one-shot seed job.
- **No role data in auth.** A profile leak cannot reveal app privileges.
- **Enumeration resistance.** Generic login errors, case-insensitive unique
  usernames, no password hashes in responses.
- **Revocation is real for introspection.** Session revocation immediately
  affects current-session, access introspection, and session-derived
  capabilities. Locally verified tokens remain valid until expiry; access TTL
  is deliberately short.
- **Strict token classes.** `token_use` and JOSE `typ` separate access and
  capability tokens; session tokens are opaque and rejected by verifier paths.
  Negative tests cover cross-class confusion.
- **Keys fail closed.** Corrupt metadata, missing keys, or open permissions stop
  startup rather than generating a replacement that invalidates outstanding
  tokens.
- **Sensitive responses are not cacheable.** JSON responses default to
  `Cache-Control: no-store`; only the public JWKS overrides it with a short
  public cache lifetime.
- **Auditability.** Mutations append events; events never contain passwords,
  raw tokens, secret values, or sensitive capability claims.
- **Capability authority is bounded.** Per-client secrets, purpose/minter
  allowlists, strict schemas, short TTLs, audit, and rate limits constrain
  minting.

## Development

```bash
cd auth-server
go run ./cmd/server          # or: go build -o server ./cmd/server && ./server
go vet ./...
go test -race ./...
gofmt -l .
```

The healthcheck subcommand is used by Compose:

```bash
./server healthcheck
```

The service reads `AUTH_HOST`/`AUTH_PORT`, `AUTH_DATA_DIR`, `AUTH_DB_PATH`,
`AUTH_KEY_DIR`, `AUTH_ISSUER`, `AUTH_API_TOKEN`, and `LOG_LEVEL`. All other
policy is DB-backed.

## Design boundaries

- Identity is username-only. There is no email field, contact verification, or
  delivery channel; the app delivers account tokens.
- There is no refresh token, no access-token denylist, and no `token_version`.
  The session is the revocation unit.
- The auth service does not perform app authorization, roles, permissions, or
  resource policy.
- There is no migration path from the old HMAC/refresh schema. Use the
  destructive reset runbook above.
- Media's old HMAC grants and signed URLs are removed in the capability
  cutover; they are not migrated or accepted alongside capabilities.
- Multi-replica coordination, OIDC/third-party clients, and MFA/passkeys are out
  of scope. MFA/passkeys add enrollment/recovery complexity (and, for passkeys,
  platform authenticator and mobile-app support) disproportionate to this
  framework today; the login-to-token-issuance seam is where a second factor
  would slot in if ever adopted. Backend verification/client primitives live in
  [`go-authkit`](go-authkit.md); a shared verification service is still out of
  scope.
