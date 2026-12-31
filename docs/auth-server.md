# Auth Server

The shared identity service for every site deployed with `web-deploy-env`. One
container (`auth`) built from `services/auth-server/`, backend-only, owning user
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
  states. There is no in-app migration; each service initializes the current
  schema with `IF NOT EXISTS`.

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

   `deploy.sh` starts the present backend services, waits for their health
   checks, runs the one-shot seed service when the model has one, then starts
   the rest of the stack. The seed registers the app's first-party client
   through `PUT /auth/api/v1/admin/clients/{clientId}`, reconciles the
   configured account through the management API, and registers the present
   services' capability contracts. It never writes the auth database directly.

3. From the app's server code, log in and resolve the session:

   ```bash
   curl -s -X POST http://auth:${AUTH_PORT}/auth/api/v1/sessions \
     -H "Content-Type: application/json" \
     -d '{"identifier":"alice","password":"…","clientId":"app"}'

   curl -s http://auth:${AUTH_PORT}/auth/api/v1/sessions/current \
     -H "Authorization: Bearer <sessionToken>"
   ```

`AUTH_PORT` and the other service ports are Compose interpolation variables;
their defaults are owned by
[`deploy/compose/.env.example`](../deploy/compose/.env.example).

The auth service is a **backend-only control plane**: Caddy answers 404 for
every public `/auth/*` path except the exact public JWKS route. The app proxies
login and session handling through its own server endpoints.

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
Cloudflare Tunnel → Caddy → app:${APP_SERVER_PORT} ──(backend network)──→ auth:${AUTH_PORT}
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
- Service startup sets process umask `007` before opening storage. The database
  parent directory is created `0770`, and owned database/WAL/SHM files follow
  the `0660` no-world-bit policy in the [repository README](../README.md);
  existing host files are normalized by `bootstrap.sh`/restore, not by app
  migration.
- The key directory is mode `0700`; private key files and metadata are `0600`.
  Startup validates the canonical metadata/thumbprint/file matrix described in
  [Key management](#key-management) and fails closed rather than generating a
  replacement.
- The database never stores signing keys. Back up the database **and** the key
  directory together; see [Backup & Restore](backup-restore.md).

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

[`deploy/compose/.env.auth.example`](../deploy/compose/.env.auth.example) is the
authoritative list of service-only variables; [`deploy/compose/.env.example`](../deploy/compose/.env.example)
owns shared values such as `AUTH_API_TOKEN` and `AUTH_PORT`.
[`deploy/compose/docker-compose.yml`](../deploy/compose/docker-compose.yml) fixes the
container paths and mounts.

Only a few values are deployment environment:

| Variable | Owner | Meaning |
|---|---|---|
| `AUTH_API_TOKEN` | `.env` | Management/seed credential. Rotate deliberately. |
| `AUTH_ISSUER` | `.env.auth` (optional) | `iss` value; defaults to the internal service URL. Set the public origin when external verifiers validate tokens. Must be an `http`/`https` origin with no path, query, fragment, or userinfo; malformed values fail startup. |
| `AUTH_KEY_DIR` | `.env.auth` (optional) | Key directory; defaults to `AUTH_DATA_DIR/keys`. Compose fixes it at `/app/data/auth/keys`. |
| `AUTH_DATA_DIR` / `AUTH_DB_PATH` | Compose | Fixed container paths. |
| `AUTH_PORT` | `.env` | Internal listen port (default documented in [`deploy/compose/.env.example`](../deploy/compose/.env.example)). |
| `LOG_LEVEL` | `.env.auth` (optional) | Generic service log level; see [Service Logging](service-logging.md). |

Everything else — session/access/capability TTLs, password minimum, password
work capacity, rate limits, audit retention — is a **runtime setting** in the
`settings` table.
Env values only seed first boot; after that the database is authoritative and
editing `.env.auth` does nothing. Malformed, out-of-range, or cross-field
inconsistent seeds fail startup instead of falling back or clamping. Settings
are integers; fractional updates are rejected. Change settings through
`PATCH /auth/api/v1/admin/settings` or an admin UI built on it. Already-issued
tokens keep their baked-in lifetimes.

There is no `AUTH_SIGNING_SECRET` and no refresh setting.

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
- All `Authorization` headers use the shared
  [`services/go-authkit/httpauth`](go-authkit.md#httpauth) parser: one field value,
  case-insensitive scheme, ASCII SP/HTAB OWS trimming, and one non-empty
  visible-ASCII credential. Duplicate or malformed headers are refused;
  secrets are compared with the shared constant-time comparison. Management,
  service-introspection, and capability-mint routes return `401 unauthorized`;
  session routes return `401 invalid_session`; logout treats a non-matching or
  malformed credential like an absent one.
- Capability principals follow the shared
  [`services/go-authkit/capability`](go-authkit.md#capability) identity rules: minting
  constructs `user:<sub>` (with session id) or `client:<clientId>` (without
  session id) through the shared constructors, and capability introspection
  rejects pair mismatches or invisible/overlong identity claims as
  `{"active": false}`. Shared service verifiers enforce the same invariant.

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

## Password handling

Password hashing and verification use Argon2id in the canonical PHC format
`$argon2id$v=19$m=<m>,t=<t>,p=<p>$<salt>$<hash>` owned by
[`services/auth-server/internal/password`](../services/auth-server/internal/password/password.go).
The stored parser accepts only that exact canonical grammar: six parts, exact
version `v=19`, parameters in `m,t,p` order as canonical base-10 integers with
the existing parameter bounds, and canonical raw-standard base64 salt/hash
with re-encode equality and the existing length bounds. Non-canonical stored
hashes fail closed; an administrator password reset is the recovery path.

Request validation reuses [`validate.Password`](../services/auth-server/internal/validate/validate.go)
with no separate maximum constant:

- Login calls it with a zero minimum for `password`, and change-password does
  the same for `currentPassword`: presence and a maximum of 1024 bytes apply,
  but no minimum, so stored short passwords still verify at login and compare
  equal for admin reset. Errors are field-specific: `password_required` /
  `currentPassword_required` for missing, null, wrong-type, or empty values,
  and `password_too_long` / `currentPassword_too_long` above 1024 bytes. No
  trimming is added.
- New passwords (`create user`, `change-password`'s `newPassword`, and
  password-reset confirmation) also enforce the live `password_min_length`;
  below it returns `password_too_short` (and above 1024 bytes returns the
  field's `*_too_long` code).
- Admin reset validates presence and the 1024-byte maximum first, then compares
  the submitted value with the stored hash: equality (including stored short
  passwords) returns `Changed:false` without revoking sessions; otherwise the
  live minimum is enforced before hashing and the response is `Changed:true`
  after updating the password and revoking sessions.

Every Argon2id route uses a shared in-process password-work gate owned by
[`services/auth-server/internal/password/gate.go`](../services/auth-server/internal/password/gate.go)
and configured live by `password_concurrency` and `password_queue`. Their
definitions, defaults, ranges, and units live in
[`services/auth-server/internal/settings/settings.go`](../services/auth-server/internal/settings/settings.go),
env seed mapping in [`services/auth-server/internal/config/config.go`](../services/auth-server/internal/config/config.go),
and first-boot examples in [`deploy/compose/.env.auth.example`](../deploy/compose/.env.auth.example).
The gate reads one settings snapshot per acquisition and is strict FIFO with
no bypass while waiters are queued: lowering concurrency stops new grants until
active work drains below the new limit, lowering queue length applies only to
new admissions, queued work observes cancellation, and cancellation after a
grant releases the slot once. Active slots bound the number of concurrent
Argon2id operations (at baseline about 19 MiB each), not arbitrary stored
parameter work within the parser ceiling; tune the concurrency to the host's
memory budget.

Admission order for password routes is decode/authenticate/field bounds →
acquire the gate → caller-scoped rate bucket → password-related lookup/Argon2id
work → release before DB writes, audit, session creation, and response
encoding. A full active-slot set and queue returns
`503 {"error":"password_busy"}` with `Cache-Control: no-store` and an integer
`Retry-After: 1` (a documented minimum backoff, not a drain estimate); it does
not charge caller buckets, run Argon2id, consume account tokens, write audit
events, or mutate the database. Login rehash makes a nonblocking gate attempt:
if no slot is available it logs and skips rehash without failing or delaying a
valid login. Context cancellation is returned as cancellation, never mapped to
`password_busy`. The `Retry-After` header is owned by
[`httpapi.writeError`](../services/auth-server/internal/httpapi/server.go) via
`internal/apierr.RetryAfter`; both caller-scoped `429 {"error":"rate_limited"}`
and `503 password_busy` use it, and non-capacity errors omit it.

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
- `sid` is present only for session-initiated capabilities. The `user:`/`sid`
  and `client:`/empty-`sid` pairing and visible `client_id`/`jti` bounds are
  enforced by auth introspection and every shared service verifier. Introspection
  also checks that the session is still live.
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
signature/issuer/audience/use/time window, principal identity pairing and
visible bounds, the session when `sid` is present, the revocation denylist,
and that the token's purpose still exists and is enabled. When `purpose` is
supplied, the token's purpose must match; omit it only when any purpose for
that audience is acceptable. Invalid tokens return `{"active": false}`. Active
responses include the claims payload. Service-side local verification uses the
shared [`services/go-authkit/verifier`](go-authkit.md#verifier) contract.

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
- Existing offset callers and UI keep working unchanged (including defaulted
  `limit`/`offset` behavior and empty offset-query values); offset pages
  return the same page shape plus optional `nextCursor` when more rows
  remain.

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

Keys live in `AUTH_KEY_DIR` (default `AUTH_DATA_DIR/keys`) and are owned by
[`services/auth-server/internal/keys`](../services/auth-server/internal/keys/keys.go):

- The service self-initializes an empty directory with one active Ed25519 key.
- Metadata `keys.json` records version `1`, active `kid`, and per-key status
  (`active`, `retiring`, `retired`), creation/activation/retirement instants.
- A `kid` is a canonical 43-character unpadded base64url RFC 7638 thumbprint
  of the Ed25519 public key. Entries are unique, at least one exists, exactly
  one is `active`, and its `kid` equals `activeKid`.
- Timestamps must satisfy `createdAt >= 0`,
  `activatedAt >= createdAt`, and `retiresAt >= activatedAt` where present;
  `retiresAt` is absent on active entries and required on retiring/retired
  entries. Future timestamps are judged against the current time at load/GC,
  not rejected structurally.

Startup validation is fail-closed:

- `keys.json` and every key file must be regular non-symlink files with no
  group/other permission bits (same no-broader-than-`0600` policy). Metadata
  must be byte-equal to the canonical JSON produced by the current writer:
  unknown, trailing, duplicate, case-variant, null/default-mismatched fields
  and trailing tokens are rejected.
- The file-state matrix is:

  | Entry state | `<kid>.pem` requirement | Content handling |
  |---|---|---|
  | `active` | required | valid PKCS#8 Ed25519 PEM; public thumbprint equals `kid`; loaded into memory |
  | `retiring`, before `retiresAt` | required | same validation and load |
  | `retiring`, at/after `retiresAt` | optional (crash-window tolerance) | file type/permissions checked; content not trusted or loaded; excluded from JWKS/memory |
  | `retired` | optional (metadata-only) | file type/permissions checked; content not trusted or loaded; GC deletes it |

- Any unreferenced `.pem` or any `.tmp` file in the key directory is forbidden
  and fails startup. Recovery is restoring a valid current-shape key backup or
  the [destructive reset](#destructive-reset); startup never generates a
  replacement key over a suspect directory.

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

Commits the new active key and marks every prior non-retired entry `retired`,
then immediately evicts every prior key from memory and JWKS. The handler then
revokes all sessions in the database, audits the event, and only after that
best-effort deletes every retired `<kid>.pem` file (including previously
retired leftovers). Cleanup failure is logged and non-fatal: retired metadata
remains for GC retry. If database revocation fails, the metadata rotation
remains committed and prior files are retained for retry/GC; old keys are
already absent from memory/JWKS. `retiredKeys` in the response lists the newly
retired keys. Introspection and verifiers that fetch JWKS reject old-key
tokens immediately; a verifier that already cached the prior public keys can
keep accepting locally verified tokens until its cache expires (at most 300
seconds, from the JWKS `max-age`) or the service restarts. Existing sessions
are revoked, so users must log in again. This is the response to key compromise,
not routine rotation.

Pruning and GC (`Prune` via the periodic loop or
`POST /auth/api/v1/admin/maintenance/gc`) removes retired and expired-retiring
entries: it evicts their keys from memory, unlinks their `.pem` files first
(treating an already-missing file as removed), and only then commits reduced
metadata. A deletion failure leaves metadata intact for the next retry; a
metadata-write failure leaves old metadata whose missing files the next run
tolerates. Routine rotation keeps an unexpired retiring key verifiable through
its window.

`GET /admin/keys` returns metadata only; key files are never returned by the
API. Key protection is permission-only (`0700` directory, `0600` files) plus
non-root container execution, read-only root filesystem, and encrypted off-host
backups; the application does not add envelope encryption or a KMS. Leaving
keys unencrypted at rest is an accepted boundary that relies on host, volume,
and backup controls. Back up the key directory with the database. Losing keys
invalidates outstanding JWTs; existing sessions can mint new tokens once a key
exists.

Backups taken before an emergency rotation retain the prior private keys until
archive rotation/destruction; treat those archives per the compromise policy.
Restoring a pre-emergency backup is not a rollback path. Code rollback is
supported only before an emergency rotation; after an emergency rotation prior
code cannot load metadata-only retired entries and recovery is the destructive
auth reset/recreate procedure, never backup restore as rollback.

## Destructive reset

Reset is the operator procedure for breaking auth contract or data changes;
it is destructive: auth identities, sessions, capability contracts, and app
rows keyed by the old `sub` values are lost. There is no in-app migration,
no compatibility read, and no dual schema.

1. Back up the deployment (`./backup.sh`), including `data/auth/db` and
   `data/auth/keys`, if anything must be preserved outside this app.
2. Stop the deployment (`./down.sh`).
3. Move or remove `HOST_AUTH_DATA_DIR` (this wipes the auth contract/purpose
   registry, users, sessions, and signing keys). Destroyed keys cannot
   validate old tokens.
4. Delete every auth-subject-keyed app row (for example `user_roles`,
   `verified_identities`, message identity/backup/wrap/prepared-send rows) or
   reset the app database; new accounts receive new `sub` values, so old
   identities and E2EE material cannot be retained. Preserve only
   non-auth-keyed settings such as `site_config` if desired.

Redeploy the updated seed and auth together (`./deploy.sh`). Auth
initializes a fresh database and key set; the seed registers the
first-party client, the updated admin, and the reconciled capability
purposes. Reconcile or recreate app-owned data keyed by the new `auth_sub`
values (roles, initial users, and test accounts), and verify the purpose
registry after redeploy. Existing sessions and tokens fail closed until the
users sign in again.

## Recommended app integration

1. **Keep every credential server-side.** `AUTH_API_TOKEN` and session tokens
   never reach browser JavaScript. Access tokens are minted server-to-server.
2. **Own authorization in the app.** Store the auth `sub` alongside local role
   assignments (for example `user_roles(auth_sub, role)`). Admin checks read
   the app database, never an auth field.
3. **Proxy login through the app.** The app server's login endpoint posts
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
    Message publishes capability contract revision 3 with the purposes
    `message_box`, `message_send`, `message_notifications`,
    `message_group_manage` (`owned` only), and `message_moderation`
    (`action`: `"status"` or `"acknowledge"`). The seed registers absent
    purposes and fails closed on message-owned drift. Exact schemas live in
    [Message Server](message-server.md#purpose-registration).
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
| Passwords | Argon2id (canonical PHC string with per-hash parameters), strict stored-hash parsing, configurable minimum and 1024-byte maximum, per-user salts; successful logins rehash if parameters change |
| Password work | Shared strict-FIFO gate bounds active Argon2id slots and waiting requests from live settings; a full queue returns `503 {"error":"password_busy"}` with `Retry-After: 1` and does not charge caller buckets or mutate state |
| Storage | Session/account tokens and client secrets hashed at rest; JWTs asymmetric |
| Recovery | Account tokens single-use, purpose-bound, superseded; reset revokes all sessions; requests rate-limited |

Rate limiting keys on the client IP resolved per [client-ip.md](client-ip.md).
The service is backend-only, so it accepts the app tier's `X-Client-IP`
assertion from a private peer; a shell/container peer that is not private is
not trusted.

### Protection route classes and error contract

Fixed-window buckets use the shared limiter described in
[Service Protection](service-protection.md#shared-limiter), with the tracked
entry bound read live from auth's settings store on every hit. Concrete
setting keys, defaults, and ranges are owned by
[`services/auth-server/internal/settings/settings.go`](../services/auth-server/internal/settings/settings.go),
env seed names by
[`services/auth-server/internal/config/config.go`](../services/auth-server/internal/config/config.go),
and first-boot examples by [`deploy/compose/.env.auth.example`](../deploy/compose/.env.auth.example).

| Route class | Key scope | Clearing behavior |
|---|---|---|
| Login (`POST /sessions`) | Per resolved client IP for every attempt, plus per normalized identifier for failed attempts | Successful login resets the identifier failure bucket |
| Password change (`POST /change-password`) | Per resolved client IP plus per authenticated account for failed current-password checks | Successful change resets the account failure bucket |
| Password-reset request | Per normalized identifier | Single-use recovery tokens remain the authoritative control |
| Token confirmation | Per resolved client IP | Single-use tokens remain the authoritative control |
| Account management mutations | Per resolved client IP plus per target account | Admin management calls remain service-token authenticated |
| Access-token minting | Per session | — |
| Capability minting and introspection | Per service client (and purpose for minting) | — |

Password hash/verify routes also acquire the shared password-work gate after
request decode/authentication/field bounds and before caller rate buckets,
password-related DB lookups, or Argon2id work; the slot is released before DB
writes, audit, session creation, or response encoding. Its live
`password_concurrency` and `password_queue` settings read one snapshot per
acquisition. A full active-slot set and queue returns
`503 {"error":"password_busy"}` with `Cache-Control: no-store` and integer
`Retry-After: 1`; login rehash remains nonblocking and skips with a log entry
when saturated, and context cancellation is not mapped to busy. See
[Password handling](#password-handling).

Every caller-scoped refusal is `429 {"error":"rate_limited"}` with
`Cache-Control: no-store`, an integer `Retry-After` computed by rounding the
reset delay up with a minimum of one second, and no `RateLimit-*` quota
headers. Both `429 rate_limited` and `503 password_busy` emit `Retry-After`
through the single [`httpapi.writeError`](../services/auth-server/internal/httpapi/server.go)
owner using [`apierr.RetryAfter`](../services/auth-server/internal/apierr/apierr.go);
non-capacity errors omit it. Missing or malformed credentials and unknown
identifiers keep their generic error contract; the rate-limit response never
reveals whether an account exists. Successful login and password-change resets
clear only the failed-attempt bucket, not the per-IP flood bucket.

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
- **Keys fail closed.** Corrupt or non-canonical metadata, invalid/multiple/
  duplicate entries, thumbprint mismatches, missing required keys, orphan
  `.pem`/`.tmp` files, or open/symlink permissions stop startup rather than
  generating a replacement that invalidates outstanding tokens.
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
cd services/auth-server
GOWORK=off go run ./cmd/server          # or: GOWORK=off go build -o server ./cmd/server && ./server
GOWORK=off go vet ./...
GOWORK=off go test -race ./...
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
- Multi-replica coordination, OIDC/third-party clients, and MFA/passkeys are out
  of scope. MFA/passkeys add enrollment/recovery complexity (and, for passkeys,
  platform authenticator and mobile-app support) disproportionate to this
  framework today; the login-to-token-issuance seam is where a second factor
  would slot in if ever adopted. Backend verification/client primitives live in
  [`go-authkit`](go-authkit.md); a shared verification service is still out of
  scope.
