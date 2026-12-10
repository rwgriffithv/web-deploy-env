# Auth Server

The shared identity service for every site deployed with `web-deploy-env`. One container (`auth`), built from `auth-server/`, that owns user accounts, password login, and token issuance/revocation. It answers **"who is calling?"** — each web app still answers **"what may they do here?"** by owning its own roles, user→role assignments, and permission checks.

## Quick start

1. Bootstrap creates the deployment symlinks and data directories, and generates `AUTH_API_TOKEN` in `.env` and `AUTH_SIGNING_SECRET` in `.env.auth` if they are missing:

   ```bash
   ./web-deploy-env/scripts/bootstrap.sh
   ```

2. Set `DOMAIN` and `TUNNEL_TOKEN` in `.env`, then deploy:

   ```bash
   ./deploy.sh
   ```

   `deploy.sh` starts auth first, runs the app image's one-shot `seed` service, then starts the rest of the stack. The seed creates or reconciles only the env-configured account through the management API; it never writes the auth database directly. Create additional accounts via the management API from a container on the backend network (the auth port is not published on the host).

3. From the web app (server-side), validate a login:

   ```bash
   curl -s -X POST http://auth:${AUTH_PORT:-8082}/auth/api/v1/login \
     -H "Content-Type: application/json" \
     -d '{"identifier":"alice","password":"…"}'
   curl -s http://auth:${AUTH_PORT:-8082}/auth/api/v1/me -H "Authorization: Bearer <accessToken>"
   ```

The auth service is **backend-only**: Caddy answers 404 for every public `/auth/*` path. Browsers never talk to it directly; the web app proxies login/refresh/logout from its own server actions and route handlers, exactly like media upload grants.

## Architecture

```
Cloudflare Tunnel → Caddy → app:${APP_PORT:-3000} ──(backend network)──→ auth:${AUTH_PORT:-8082}
                              │  login / refresh / logout / introspect
                              └── app stores only the auth `sub` + its own roles
```

- `auth` joins only the `backend` network (no internet access, no published ports, no Caddy route).
- One process: Go (`net/http`) + SQLite (pure-Go driver). No Redis, no worker, no JWT library — access tokens are HMAC-signed claims (same pattern as media upload grants), refresh tokens are opaque and hashed at rest.
- Runs as the `developer` user (UID 1000), like the other containers.

## Storage layout

All under the auth storage root (`HOST_AUTH_DATA_DIR`, default `./data/auth`, mounted at `/app/data/auth`):

```
auth/
  db/auth.db    # users + refresh_tokens (WAL)
```

- `users`: `sub` (UUID), `username` (unique, case-insensitive — the only login identifier; email-shaped values are allowed), `name`, scrypt `password_hash`, `is_active`, `banned_until`/`ban_reason` (null or past = not banned; a past timestamp is a lapsed timed ban), `token_version`, timestamps, `deleted_at`. **There is no role column and no email column** — roles and contact/delivery details are the app's data.
- `refresh_tokens`: one row per issued refresh token with its SHA-256 digest, family id, expiry, replacement link, and revocation time. One family = one session.
- `account_tokens`: single-use account tokens for app-defined purposes (password reset, verification, invites, …), SHA-256-hashed, with purpose, expiry, and consumption time.
- `revoked_tokens`: single-token revocation denylist (`jti`, owning `sub`, the token's own expiry; pruned by GC).
- `audit_events`: append-only account lifecycle log (`sub` is nulled if the user is purged, so history survives anonymized), with a small JSON metadata payload and client IP when known. Never contains passwords or token values. Failed logins omit the submitted identifier entirely; a known account is attributable through `sub`, and an unknown attempt leaves `sub` null. Password-reset requests likewise rely on `sub` rather than duplicating the identifier.
- `settings`: runtime policy (TTLs, password minimum, rate limits, retention), seeded from env on first boot and DB-authoritative after that.
- `backup.sh` backs up `auth/db/*.db` consistently with the other databases.

## Configuration

The authoritative variable names, defaults, and comments are [`templates/.env.auth.example`](../templates/.env.auth.example) for service-only values and [`templates/.env.example`](../templates/.env.example) for shared values (the service token and port). Container-internal paths and the listen port are fixed or interpolated in [`templates/docker-compose.yml`](../templates/docker-compose.yml). This document describes behavior, not a second copy of that list.

Only the service token (`AUTH_API_TOKEN`, shared via `.env`), the signing secret (`AUTH_SIGNING_SECRET`, `.env.auth`), and listen/storage settings are deployment environment, changed by restart. Everything else — token TTLs, password minimum, rate limits, audit retention — is a **runtime setting** in the `settings` table, exactly like the media server: the env values only **seed first boot**, after which the database is authoritative and env changes do nothing. Read/write them via the management settings API (`GET`/`PATCH /auth/api/v1/settings`, service token) or an admin UI built on it; changes apply immediately to new tokens/limits (already-issued tokens keep their baked-in lifetimes).

The shared configuration layering and format-selection rules are in [`agent-dev-env/rules/config-standards.md`](../../agent-dev-env/rules/config-standards.md).

`AUTH_DATA_DIR` and `AUTH_DB_PATH` are independent settings (the DB path does not derive from the data dir) — set both together outside compose. Already-issued tokens keep the TTL they were minted with.

## API

### Session endpoints (called by the web app's server side)

```
GET  /auth/api/v1/config          (no credential) → {passwordMinLength, accessTtlSeconds, refreshTtlSeconds, tokenTtlSeconds}
POST /auth/api/v1/login           {identifier, password} → token pair + identity
POST /auth/api/v1/refresh         {refreshToken} → rotated token pair
POST /auth/api/v1/logout          {refreshToken} → revoke that token's family (idempotent)
GET  /auth/api/v1/me              Bearer <accessToken> → identity + expiry
PATCH /auth/api/v1/me             Bearer <accessToken> {name?, username?} → identity
POST /auth/api/v1/change-password Bearer <accessToken> {currentPassword, newPassword} → fresh pair
GET  /auth/api/v1/sessions        Bearer <accessToken> → your active sessions
DELETE /auth/api/v1/sessions/:familyId  Bearer <accessToken> → revoke one of your sessions
POST /auth/api/v1/revoke          Bearer <accessToken> → denylist this access token (session survives)
```

`GET /config` exists so apps can render forms against the service's actual policy instead of duplicating env defaults. `PATCH /me` changes name/username immediately (uniqueness enforced, 409 on clash). Revoking a session kills its refresh path and its access tokens at once: access tokens are family-bound (`fam` claim, required — there is no unbound token format) and validation re-checks that the family is still active.

Authenticated mutations are bounded too: `POST /change-password` has a per-IP request bucket and a per-account bucket that counts **failed current-password proofs** (a correct password clears it, so a legitimate change is not locked out); failures are audited as `password.change_failed`. `PATCH /me` and `POST /revoke` share a lower-priority per-IP/per-account volume bucket. All four limits are runtime settings (`change_password_rate_limit_*`, `account_mutation_rate_limit_*`) and return `429` with `Retry-After`.

- `identifier` is a username (case-insensitive; may be email-shaped). Unknown identifiers and wrong passwords return the same generic `401 invalid_credentials`, and unknown identifiers still pay a scrypt verification against a dummy hash. Failed-login events identify a known account by `sub`; they never store the submitted identifier, because a mistyped password can arrive in that field.
- **Refresh rotation:** every successful refresh consumes the presented token and issues a new one in the same family. Presenting an already-rotated token again returns `401 refresh_reuse_detected` and revokes the entire family — a leaked token kills the session it rode in on.
- **Revocation** has three granularities, kept separate on purpose: a single access token (its `jti` is denylisted via `POST /auth/api/v1/revoke` self-service or `POST /users/:sub/revoke-token` management — the session's refresh chain survives), one session (family revocation above — kills its refresh path and family-bound access tokens, other sessions unaffected), and the whole user (password reset/change and admin revoke-tokens bump `token_version`, invalidating every access token, which carries the version it was issued under, and revoke all refresh tokens). Deactivating (`isActive: false`) also invalidates immediately — login, refresh, `/me`, and introspection all re-check account state — as does soft-deleting. Note deactivation itself does not bump `token_version` or revoke refresh rows; the live state checks are what stop those tokens.

### Management API (Bearer `AUTH_API_TOKEN`, backend network only)

```
POST   /auth/api/v1/users                  {username, name, password} → 201 identity (never the hash)
GET    /auth/api/v1/users                  list (?limit=&offset=&q=&username=&deleted=true) → {items, total, limit, offset}
GET    /auth/api/v1/users/:sub             identity or 404
PATCH  /auth/api/v1/users/:sub             {username?, name?, isActive?}
DELETE /auth/api/v1/users/:sub             soft-delete + revoke all tokens (?purge=true hard-deletes, see below)
POST   /auth/api/v1/users/:sub/restore     undo a soft-delete (clears deleted_at, reactivates)
POST   /auth/api/v1/users/:sub/ban         {durationSeconds, reason?} → ban (timed)
POST   /auth/api/v1/users/:sub/unban       lift a ban
POST   /auth/api/v1/users/:sub/password    admin password reset (idempotent; revokes all tokens only when it changes)
POST   /auth/api/v1/users/:sub/revoke-tokens  bump token_version + revoke all refresh tokens
POST   /auth/api/v1/users/:sub/revoke-token   {jti, expiresAt} → denylist one access token
GET    /auth/api/v1/users/:sub/sessions    active sessions (refresh families) for the user
DELETE /auth/api/v1/users/:sub/sessions/:familyId  revoke one session
POST   /auth/api/v1/users/:sub/tokens      {purpose, ttlSeconds?} → issue an account token for the app to deliver
GET    /auth/api/v1/users/:sub/tokens      token metadata (?purpose=&limit=&offset=) → {items, limit, offset}
POST   /auth/api/v1/tokens/confirm         {token, purpose} → consume an app-defined token → {sub, username, purpose}
POST   /auth/api/v1/password-reset/request {identifier} → {found, token?, expiresAt?} (see Account tokens)
GET    /auth/api/v1/events                 audit log (?sub=&type=&limit=&offset=) → {items, total, limit, offset}
POST   /auth/api/v1/introspect             {accessToken} → {active, sub, username, name, expiresAt}
GET    /auth/api/v1/stats                  counters + account/token counts
GET    /auth/api/v1/settings               runtime settings + definitions
PATCH  /auth/api/v1/settings               update runtime settings (validated per definition)
POST   /auth/api/v1/maintenance/gc         prune expired refresh/account tokens and aged audit events
```

Creation rules: `username` is 3–254 chars (`[A-Za-z0-9._@+-]`, unique case-insensitively — email-shaped usernames are allowed and used as-is). A soft-deleted account is a tombstone that **keeps its username reserved**: creating an account with that name answers `409 {error: "username_reserved"}`. Releasing the name is a deliberate two-step: an operator permanently deletes the tombstone first (`DELETE /users/:sub?purge=true`), then creates the new account. `name` is 1–128 chars, and `password` must satisfy `AUTH_PASSWORD_MIN_LENGTH` (max 1024). List filters: `q` is a case-insensitive substring match over username/name; `username` is an exact match; they combine with `AND`. `total` counts matches excluding soft-deleted accounts unless `deleted=true` selects tombstones instead (each item then carries `deletedAt`). Soft-deleted accounts are invisible to `GET`/`PATCH`/`DELETE` (soft)/`password`/`revoke-tokens`/`sessions` (404), but can be restored with `/restore`. Purging is a deliberate two-step: soft-delete first, then `DELETE …?purge=true` hard-deletes (409 if not soft-deleted) — refresh/account tokens cascade, audit history survives with `sub` nulled and a `user.purged` event records the purged sub. Restore does not resurrect old tokens: refresh rows stay revoked and `token_version` was already bumped at deletion, so the user simply signs in again. Restore also does not clear an unexpired ban — a banned-then-deleted user comes back still banned until the ban lapses or is lifted via `/unban` (deletion + restore must not launder a ban). **Ban** is a third, distinct state (not deactivation, not deletion): `POST /users/:sub/ban {durationSeconds, reason?}` requires a duration in seconds (1–315360000; there is no permanent ban) and sets `banned_until` plus an optional reason (≤256 chars), exposed as `bannedUntil`/`banReason` on the identity. While `banned_until` is in the future, validation rejects the user everywhere (login answers `403 {error: "account_banned", bannedUntil}` only after correct password proof; refresh and `/me`/introspect fail live), but refresh rows are **preserved**: a ban lifts on its own when it expires and an unban (`POST /users/:sub/unban`) restores access immediately, including via a still-valid refresh token. Password-reset requests for banned users issue no token (`found: false`).

### Account tokens (password reset and app-defined purposes)

Account tokens are 256-bit random, single-use (consumed atomically on first successful confirm), stored only as SHA-256 digests, and expire after their TTL (default `token_ttl_seconds`, seeded from `AUTH_TOKEN_TTL_SECONDS`; a mint may request 60 s–7 days). Issuing a new token invalidates older unconsumed tokens **for the same user and purpose**, and any password change (self-service or admin) consumes outstanding password-reset tokens. The service has no delivery channel of its own — **your app delivers the token** out-of-band however it likes (in-app inbox, email, support channel, QR); build links from your own configured origin, never a request `Host` header.

Purposes are app-defined labels matching `[a-z][a-z0-9_]{2,63}` (for example `password_reset`, `verify`, `invite`). The service enforces the format and exact matching at confirm; it does not enforce what a purpose means.

Password reset (the service owns the effect):

```
POST /auth/api/v1/password-reset/request      (service token) {identifier} → {found, token?, expiresAt?}
POST /auth/api/v1/password-reset/confirm      {token, newPassword} → set password, bump token_version, revoke all sessions
POST /auth/api/v1/users/:sub/tokens           (service token) {purpose: "password_reset"} → {token, expiresAt, purpose}
```

Generic purposes (the app owns the effect):

```
POST /auth/api/v1/users/:sub/tokens   (service token) {purpose, ttlSeconds?} → {token, expiresAt, purpose}
GET  /auth/api/v1/users/:sub/tokens   (service token) ?purpose=&limit=&offset=
                                     → {items: [{jti, purpose, expiresAt, consumedAt, createdAt}], total, limit, offset}
POST /auth/api/v1/tokens/confirm      (service token) {token, purpose} → {sub, username, purpose}
```

`POST /tokens/confirm` proves the token was minted for exactly that purpose and consumes it once, returning the identity it belongs to; the app then applies its own effect. That is **at most once** — if the app fails after confirm, the token is gone — so app effects must be idempotent or re-mintable. `password_reset` is rejected there (`400 use_password_reset_confirm`) because its effect belongs to the service. Tokens for deleted, deactivated, or banned accounts fail the same generic `401 invalid_token`.

`password-reset/request` is rate-limited per identifier. Its response distinguishes found/not-found *for your server only* — render one generic message to browsers either way ("if an account exists, a link is on its way"), and only deliver a token when `found` is true. `identifier` is the username. Confirms are rate-limited per IP and answer one generic `401 invalid_token` for unknown/expired/consumed tokens. The service has no email field and no delivery: contact-address proofing is the app's, built on the generic token primitive if it wants one.

### Health

```
GET /healthz -> { "status": "ok" }   (503 { "status": "error" } if the database ping fails)
```

Every fixed-shape response envelope is a named Go type in
`auth-server/internal/httpapi/responses.go`, pinned by contract tests. See
[`api-response-contracts.md`](api-response-contracts.md) for the inventory,
the `settings` map exception, and how to change a response safely.

## Authentication model

Three credentials, each with a different holder and lifetime:

| Credential | Header / parameter | Holder | Lifetime | Reusable? |
|---|---|---|---|---|
| Service token | `Authorization: Bearer <AUTH_API_TOKEN>` | Your app's server process | Deployment | Yes |
| Access token | `Authorization: Bearer <token>` / app session cookie | The signed-in user (via your app) | Hours (`AUTH_ACCESS_TTL_SECONDS`) | Yes, until expiry/revocation |
| Refresh token | Request body / app refresh cookie | Your app's server side only | Days (`AUTH_REFRESH_TTL_SECONDS`) | No — rotates on every use |
| Account token | Email link corroborated by your app | The account holder | Minutes (`AUTH_TOKEN_TTL_SECONDS`) | No — single use, superseded by newer tokens |

- The **service token** authenticates your application to the management/introspection APIs. It is a deployment secret, not a user credential.
- The **access token** is an HMAC-signed claim set (`typ`, `sub`, `username`, `name`, `tv` — the token-version snapshot — `fam` — the session family it belongs to — `jti`, `iat`, `exp`) minted at login. `fam` is required: tokens without it are rejected, there is no unbound format. Apps should validate it through `/me` or `/introspect` rather than sharing `AUTH_SIGNING_SECRET` — that secret never leaves the auth container.
- The **refresh token** is opaque; only its SHA-256 digest is stored. Rotation + family reuse-detection make theft detectable and revocation immediate.
- An **account token** is also opaque and hashed, single-use, and short-lived; it is minted for password reset, delivered by your app out-of-band (any channel), and presenting it is the credential.

## Recommended web app integration

1. **Keep the service token and signing secret server-side.** `AUTH_API_TOKEN` never ships to the browser; `AUTH_SIGNING_SECRET` never leaves the auth container at all.
2. **Authorize roles in your app.** Store the auth `sub` alongside your own role assignments (for example a `user_roles(auth_sub, role)` table in your app database). Your admin/permission checks read the app's tables, never an auth-server field.
3. **Proxy login through your app, and assert the client IP.** The login form posts to your server-side handler, which calls auth login/refresh server-side, sets httpOnly cookies (access + refresh), and asserts the original client IP in `X-Client-IP` (see [client-ip.md](client-ip.md) for the trust model). This keeps the backend-only boundary and makes the auth service's per-IP limits per-client instead of per-app-container. Never forward `X-Forwarded-For` or a browser-supplied value.
4. **Validate on every request that matters.** Call `/me` (or introspect) when resolving the current user; a bumped `token_version` then logs the user out everywhere immediately.
5. **Refresh server-side.** Rotate via the refresh endpoint from server actions/route handlers and rewrite both cookies. Refresh cookies should be httpOnly, secure, and short-scoped (`SameSite=Lax` or `Strict`).
6. **Username 401/403/429 explicitly.** `invalid_credentials` is generic by design — show it verbatim. `account_disabled` only follows a correct password. `429` carries `Retry-After`.
7. **Bootstrap the first admin with a one-shot seed job.** The app image ships a small `seed` command (the starter app compiles `scripts/seed.ts` to `dist/scripts/seed.js`, reusing `src/lib/initial-admin.ts`). `deploy.sh` starts auth, waits for health, runs `docker compose --profile seed run --rm seed`, then starts (or restarts) the app. The job uses the management API to create the env-configured admin when auth has no accounts and enforce its password, then writes the app-owned role through the app's own database layer; it refuses to unban or restore a deliberately banned or soft-deleted account and never touches other accounts. Credentials come from the owning env file (never baked-in production defaults), and the long-running app does not receive the admin password. Local development may keep a dev-only startup fallback that runs the same reconciliation function; production uses the explicit job. Direct `docker compose up` bypasses the job, so deploy through `deploy.sh` (or run the `seed` service yourself).
8. **Offer a sessions screen.** List the signed-in user's sessions (`GET /sessions`) and let them revoke any of them (`DELETE /sessions/:familyId`); use management revoke-tokens for the nuclear option.
9. **Forgot password:** your form calls `password-reset/request` server-side, you deliver the returned token through your chosen channel (in-app inbox, email, support-assisted) as a link built from your configured origin, and the reset page posts it to `password-reset/confirm`. Show the same message whether or not `found` is true. Completing a reset ends every existing session.
10. **Treat audit metadata as sensitive.** Events contain account identifiers, IPs, and operation metadata (never passwords or tokens); failed-login events omit the submitted identifier because it may be a mistyped password. Restrict `GET /events` to your operators and prune with the GC endpoint's retention setting.
11. **App-defined one-time flows (invites, channel verification, …):** mint with `POST /users/:sub/tokens {purpose, ttlSeconds?}`, deliver the token yourself, and confirm server-side with `POST /tokens/confirm {token, purpose}` before applying your effect. Keep the token out of logs and third-party requests, render one generic error for any failure, and make the effect idempotent (confirm is at-most-once). Use `GET /users/:sub/tokens` to track outstanding tokens.

## Abuse resistance and limits

| Layer | Control |
|---|---|
| Network | Backend-only: no public route, no host ports; Caddy 404s `/auth/*` |
| Login | Per-IP **and** per-identifier fixed-window limits; generic errors; dummy scrypt verify for unknown identifiers |
| Authenticated mutations | Password changes: per-IP request limit plus per-account failed-proof limit and audit. `PATCH /me` / `revoke`: per-IP and per-account volume limits |
| Tokens | Short-lived access tokens; rotating refresh tokens with family reuse-detection; `token_version` revocation |
| Passwords | Scrypt (`salt:hash`, 64-byte key), configurable minimum length, per-user salts |
| Storage | Refresh/account tokens hashed (SHA-256) at rest; expired tokens pruned via the GC endpoint |
| Recovery | Account tokens single-use, ≤1h by guidance, superseded by newer ones; reset requests rate-limited per identifier with generic app-facing responses; completing a reset revokes all sessions |

Rate limiting keys on the client IP resolved as documented in [client-ip.md](client-ip.md) (this service is backend-only, so it accepts the app tier's `X-Client-IP` assertion from a private peer). The per-identifier login limit counts **failed** attempts only and is cleared by a successful login, so a known username cannot be locked out; per-IP buckets are per real client when the app forwards the IP (otherwise all users share the app container's bucket).

## Security model

- **No anonymous account creation:** accounts are made only through the service-token management API (including the one-shot seed job), never by a public sign-up endpoint in this framework or by tooling that writes the database directly.
- **No role data:** the auth DB cannot answer "is this user an admin here?" — that is unrepresentable by design, so a profile leak carries no privilege information.
- **Enumeration resistance:** one generic login error, case-insensitive username uniqueness enforced at the index level, and no password hashes in any response.
- **Revocation is real:** unlike a purely stateless JWT, every validation path re-checks account state and `token_version` in the database.
- **Recovery tokens are bearer credentials:** 256-bit random, hashed at rest, single-use, superseded by newer tokens, expired within `AUTH_TOKEN_TTL_SECONDS`, and their confirmations are rate-limited. Completing a password reset revokes all existing sessions and invalidates other outstanding reset tokens. Build reset links from your own configured origin, never from request headers.
- **Auditability:** mutating operations append events (creation, updates, deletion/restore/purge, password changes, token issuance, logins, revocations, reuse detection). Events never contain passwords or token values, and failed-login events do not store the submitted identifier at all — a mistyped password must not become an audit record.

## Design boundaries

Decisions other apps should plan around — these are deliberate, not oversights. Changing them needs explicit direction (see `TODO.md`):

- **Identity is username-only.** Every account has a required, unique `username` (the sole login identifier; email-shaped values are allowed when an app wants email-as-username) and a display `name`. There is no email field, no contact verification, and no delivery channel in this service: password-reset tokens are issued for the app to deliver however it chooses (in-app inbox, email, support-assisted), and contact details/proofing live in the app. This keeps kiosk-style deployments (no email at all) and future message-service deployments first-class rather than special cases.
- **Token format is service-specific (decision):** access tokens are this service's HMAC format, not JWTs — there is no JWKS or offline verification. Always validate through `/me` or `/introspect`, which are also the revocation-authoritative paths. Revisit only if external verifiers or an OIDC provider role become real requirements (see below). Tokens are family-bound (`fam` required); there is no unbound token format and no compatibility path for one.
- **Revocation granularities are separate (decision):** single-token, session, and global (`token_version`) revocation are three distinct operations with distinct scopes — revoking one token does not kill its session, and revoking one session does not sign the user out elsewhere. This keeps routine per-device hygiene from becoming global sign-out, and keeps incident response (password reset, revoke-tokens) an explicit, auditable act.
- **Deliberately not chosen, not missing:** MFA/passkeys, JWT/JWKS/OIDC provider flows, and external-IdP linking are out of scope for this design — future support remains an option if a deployment needs it (see below and `TODO.md`); nothing here promises or schedules it.

## Deliberately not chosen: MFA, passkeys, JWT/OIDC

TOTP MFA, WebAuthn passkeys, JWT/JWKS/OIDC provider flows, and external-IdP linking are **deliberately not chosen in this design for now** — a scope decision about this framework, not missing work and not a promise. Future support remains an option if a deployment's needs change the calculus:

- Both are more advanced auth features than password login. Passkeys in particular need browser/platform authenticator support, a registered origin/RP configuration per site, and a coherent mobile-app story before they feel finished rather than bolted on.
- Each adds enrollment, recovery, and support surface (lost authenticators, locked-out admins) that is disproportionate for a deployment starter whose sites mostly need "admins can sign in securely and sessions can be revoked."
- The boundary is chosen so they can be added later without redesign: session issuance already separates password verification (`POST /login`) from token minting (`issueTokenPair`), so a second factor would slot between the two, and refresh/management/revocation semantics would not change.

See `TODO.md`: these are recorded as not-chosen options requiring explicit direction, not as planned work. The same applies to JWT/JWKS/OIDC provider support — the current HMAC token format is the deliberate choice for this deployment shape (see Design boundaries), and a future deployment that needs external verification is where that decision would be revisited.

## Development

```bash
cd auth-server
go run ./cmd/server   # or: go build -o server ./cmd/server && ./server
go vet ./...
go test -race ./...
```
