# Service Protection

This document owns the deployment's protection architecture: layer
responsibilities, process-state assumptions, PostgreSQL-shared protection and
capability verification references, container resource-cap policy, per-service matrix, and
operator verification checklist.

Cross-service HTTP status/header semantics are owned by
[Resource Protection Standards](../../agent-dev-env/rules/resource-protection.md).
Each service doc owns its published route classes, error codes, special cases,
and links to the code and template owners of its concrete setting keys,
defaults, and ranges. Those value tables live in the owning service's settings
definitions, config package, and `.env.*.example` template, not here.

## Layer responsibilities

| Layer | Responsibility | Not the authority for |
|---|---|---|
| Cloudflare edge | Optional caching, WAF, and edge shedding configured in the dashboard. See [Cloudflare setup](cloudflare-setup.md). | Application quotas, identity, or service capacity; optional edge rules supplement but never replace service-side enforcement. |
| Caddy | Sole ingress, route hiding, stream flushing, and header policy. | Rate limits or business quotas. |
| App/BFF | Authenticates browser users, enforces app roles, mints scoped capabilities, and may apply app-level per-user quotas. | Service-side admission, concurrency, queue, or storage protection. |
| Service | Enforces its own server-side protection from live policy and process state: edge per-IP flood buckets before handler work, verified-principal/subject/JTI quotas and lease budgets, and shared concurrency, queue, or capacity gates. | Caller-controlled forwarding headers, capability claims as a ceiling replacement, or edge rules. |

Every service returns protection refusals through its documented JSON error
envelope with `Cache-Control: no-store`. The shared rule owns when `Retry-After`
is present, its integer ceiling semantics, and the absence of non-contract quota
headers; each service doc states which of its routes and error codes produce
those outcomes.

## Shared PostgreSQL protection state

There is one protection model across deployment services: each service owns
its current-shape PostgreSQL limiter, capability-claim, lease, and quota tables
and executes its checks transactionally against database time. Shared
fixed-window bucket mechanics live in each service's PostgreSQL store rather
than a shared process-local Go limiter package:

- Auth stores its rate buckets and capability state in the auth database and
  uses PostgreSQL transactions for live settings and refusal decisions.
- Media stores its route-class rate limits, upload leases/chunks/byte-rate
  accounting, derivative/deletion claims, backup holds, and maintenance leader
  state in the media database.
- Speech stores class-prefixed per-IP buckets, per-subject synthesis rates,
  per-JTI synthesis lease budgets, and recognition session/capability claims
  in the speech database. `store.ChargeSynthesis` atomically checks subject
  rate and JTI budget; `store.ClaimSession` atomically enforces global and
  per-subject session caps and unique JTI claims.
- Message stores its principal/global request buckets, cooldowns, and durable
  fan-out/email job leases in the message database.

Live policy settings are read in or with the same PostgreSQL transaction,
database time is authoritative for windows, expiry, and leases, and replicas
share the resulting decisions. Each service's store package owns its concrete
SQL; callers own key composition, policy mapping, and response envelopes.

## Shared capability verification

Capability-gated services delegate issuer discovery, JWKS cache refresh and
failure cooldown, purpose/identity/claim-schema validation, optional
per-purpose introspection, and invalid-versus-unavailable classification to
[`services/go-authkit/verifier`](../services/go-authkit/verifier/verifier.go). HTTP `Authorization`
credentials use [`services/go-authkit/httpauth`](../services/go-authkit/httpauth/httpauth.go), and
principal encoding follows [`services/go-authkit/capability`](../services/go-authkit/capability/identity.go).
Services retain only their purpose allowlists, grant extraction, principal-kind
policy, and route error envelopes. Verification fails closed: auth/JWKS/
introspection outages map to the service's unavailable class with no
`Retry-After`, and expired keys are never served. API, error-class, and test
contracts live in [go-authkit.md](go-authkit.md); service docs own route
envelopes.

## Container resource caps

Every long-running service in
[`deploy/compose/docker-compose.yml`](../deploy/compose/docker-compose.yml) sets both
`mem_limit` and `cpus` through the standard optional interpolation form
`${<SERVICE>_MEM_LIMIT:-<default>}` and `${<SERVICE>_CPUS:-<default>}`: app,
auth, media, message, speech, caddy, and tunnel. The one-shot `seed` job is
excluded. Exact expressions and defaults live in the Compose template and are
documented as optional commented keys in
[`deploy/compose/.env.example`](../deploy/compose/.env.example); this runbook does not
copy a second value table.

Empty or unset keys use the template default; per-host tuning belongs in `.env`
(or a shell override for one command). Compose owns value-syntax validation, so
invalid values fail configuration/startup. The cap keys are never placed in a
service runtime env file or forwarded into a container. Defaults derive from
each service's default-concurrency envelope; raising a live concurrency,
transform, upload, or password-work setting beyond that envelope (for example
auth password slots, media transform/stream concurrency, or speech TTS
concurrency/queue) requires reviewing and raising the matching `.env` cap.
Enforcement is the container runtime's (OOM kill/throttling), so host
verification must record effective runtime limits for both template defaults
and an overridden `.env`, plus a default-concurrency load smoke; in-process
tests do not prove container caps.

## Service matrix

| Service | Exposure and protection | Published behavior and value owners |
|---|---|---|
| [Auth server](auth-server.md) | Backend-only control plane plus the public JWKS document. Per-IP and per-identifier login limits, authenticated-mutation limits, per-client mint limits, a live tracked-entry bound, and a shared password-work gate (bounded active Argon2id slots and strict-FIFO wait queue) returning `503 password_busy` when capacity is full. | [Auth server](auth-server.md) for routes, error codes, admission order, gate semantics, and trust rules; settings definitions in [`services/auth-server/internal/settings`](../services/auth-server/internal/settings/settings.go), env mapping in [`services/auth-server/internal/config`](../services/auth-server/internal/config/config.go), and seeds in [`deploy/compose/.env.auth.example`](../deploy/compose/.env.auth.example). |
| [Media server](media-server.md) | Edge-facing public/private/upload routes plus backend-only management. Per-IP route-class flood buckets, per-subject upload session/byte/concurrency caps, and shared transform/transcode queue caps. | [Media server](media-server.md) for route classes, error codes, backoff behavior, and cache rules; settings definitions in [`services/media-server/internal/settings`](../services/media-server/internal/settings/settings.go), env mapping in [`services/media-server/internal/config`](../services/media-server/internal/config/config.go), and seeds in [`deploy/compose/.env.media.example`](../deploy/compose/.env.media.example). |
| [Speech server](speech-server.md) | Edge-facing recognition, synthesis, and client assets plus backend-only management/health. Class-prefixed per-IP flood buckets on the three edge route families, pre-upgrade recognition rejection, per-subject synthesis rate, per-JTI lease budget clamped by the live server ceiling, and synthesis concurrency/queue plus recognition session caps. | [Speech server](speech-server.md) for routes, error codes, pre/post-upgrade boundaries, and stale-seed behavior; settings definitions in [`services/speech-server/internal/settings`](../services/speech-server/internal/settings/definitions.go), env mapping in [`services/speech-server/internal/config`](../services/speech-server/internal/config/config.go), and seeds in [`deploy/compose/.env.speech.example`](../deploy/compose/.env.speech.example). |
| [Message server](message-server.md) | Backend-only capability and service-token API. Fixed-window principal/global request buckets, resend cooldown, per-principal and shared fan-out admission limits, and audience quota. | [Message server](message-server.md) for routes, error codes, and fan-out status split; settings definitions in [`services/message-server/internal/settings`](../services/message-server/internal/settings/settings.go), env mapping in [`services/message-server/internal/config`](../services/message-server/internal/config/config.go), and seeds in [`deploy/compose/.env.message.example`](../deploy/compose/.env.message.example). |

## Process state and reset behavior

- **Shared correctness state is PostgreSQL-owned.** Policy settings, fixed-window
  rate buckets, login failure tracking, capability claims and session caps,
  synthesis lease budgets, media upload leases/chunks/byte-rate accounting,
  derivative/deletion claims, backup holds, and maintenance leader leases
  persist across restarts and coordinate replicas using PostgreSQL time.
  Restarting a replica does not reset these limits or claims; each service's
  startup and maintenance paths reclaim or expire interrupted work as documented.
- **Pod-local gates are capacity controls only.** Auth's password-work gate,
  media's transform/transcode semaphores and queues plus stream slots/read
  pacing buffers, speech's synthesis slot/queue and recognition engine/session
  objects, and message worker concurrency are process-local. They reset on
  restart, do not coordinate correctness across replicas, and multiply by the
  rendered replica count: effective cluster capacity is
  `rendered replicas × per-pod capacity`. The service catalog classifies each
  gate as shared or pod-local and parity checks the replica-derived capacity
  and connection-budget formulas.
- **No silent cross-replica guarantee for pod-local capacity.** Horizontal
  scaling increases aggregate local capacity rather than sharing it; live
  concurrency or queue settings are bounded per pod. Shared durable limits
  remain authoritative regardless of replica count.
- Expiry/eviction and batch cleanup bounds live in each service's PostgreSQL
  store so a stream of distinct keys cannot grow durable state without limit.

## Operator verification checklist

- Run `GOWORK=off go test -race ./...` and, where established, `GOWORK=off go vet ./...`
  in each changed service.
- Verify each changed service's documented allowed/refused boundaries, status
  codes, `Retry-After` presence/absence, `Cache-Control: no-store`, and absence
  of `RateLimit-*`/quota headers in its tests.
- Verify client-IP trust changes against [client-ip.md](client-ip.md), including
  private-peer resolution, invalid values, public peers, and rejected
  forwarding headers.
- For edge routes, verify the service's own protection behavior separately
  from optional Cloudflare rules. Host checks cover real tunnel, edge, load,
  and resource-profile behavior that unit tests cannot prove locally.
- For container caps, confirm `docker inspect` reports the expected effective
  `mem_limit`/`cpus` for template defaults and for an overridden `.env` value
  on every long-running service, then run the documented default-concurrency
  host load smoke and review OOM/throttling evidence before tuning.
- After changing settings definitions or seeds, keep the settings definitions,
  config env mapping, `.env.*.example` template, and service docs consistent.
