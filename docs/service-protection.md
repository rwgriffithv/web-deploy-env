# Service Protection

This document owns the deployment's protection architecture: layer
responsibilities, process-state assumptions, the shared limiter location, the
per-service matrix, and the operator verification checklist.

Cross-service HTTP status/header semantics are owned by
[Resource Protection Standards](../../agent-dev-env/rules/resource-protection-standards.md).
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
is present, its integer ceiling semantics, and the absence of legacy quota
headers; each service doc states which of its routes and error codes produce
those outcomes.

## Shared limiter

[`go-authkit/ratelimit`](../go-authkit/ratelimit/ratelimit.go) owns the
process-local fixed-window bucket mechanics used across services:

- callers provide the key, limit, window, live max-entries bound, and timestamp;
- `Result` exposes only `Allowed` and `ResetAt`, so callers cannot accidentally
  publish legacy quota values;
- `Reset` drops a bucket when a service clears it after a successful action;
- inputs are normalized defensively, the sweep clock starts on the first hit,
  and all time comes from the caller;
- inserting at capacity removes expired entries first and then evicts other
  entries while never evicting the caller's current bucket.

Auth, media, and message use it for their rate buckets. Speech uses it for its
edge per-IP buckets and keeps its synthesis gate domain-owned because that gate
atomically combines subject rate, per-JTI lease budget, token expiry, and
synthesis admission. The shared limiter owns bucket mechanics only; callers own
key composition, policy, and live settings reads.

## Service matrix

| Service | Exposure and protection | Published behavior and value owners |
|---|---|---|
| [Auth server](auth-server.md) | Backend-only control plane plus the public JWKS document. Per-IP and per-identifier login limits, authenticated-mutation limits, per-client mint limits, a live tracked-entry bound, and a shared password-work gate (bounded active Argon2id slots and strict-FIFO wait queue) returning `503 password_busy` when capacity is full. | [Auth server](auth-server.md) for routes, error codes, admission order, gate semantics, and trust rules; settings definitions in [`auth-server/internal/settings`](../auth-server/internal/settings/settings.go), env mapping in [`auth-server/internal/config`](../auth-server/internal/config/config.go), and seeds in [`templates/.env.auth.example`](../templates/.env.auth.example). |
| [Media server](media-server.md) | Edge-facing public/private/upload routes plus backend-only management. Per-IP route-class flood buckets, per-subject upload session/byte/concurrency caps, and shared transform/transcode queue caps. | [Media server](media-server.md) for route classes, error codes, backoff behavior, and cache rules; settings definitions in [`media-server/internal/settings`](../media-server/internal/settings/settings.go), env mapping in [`media-server/internal/config`](../media-server/internal/config/config.go), and seeds in [`templates/.env.media.example`](../templates/.env.media.example). |
| [Speech server](speech-server.md) | Edge-facing recognition, synthesis, and client assets plus backend-only management/health. Class-prefixed per-IP flood buckets on the three edge route families, pre-upgrade recognition rejection, per-subject synthesis rate, per-JTI lease budget clamped by the live server ceiling, and synthesis concurrency/queue plus recognition session caps. | [Speech server](speech-server.md) for routes, error codes, pre/post-upgrade boundaries, and stale-seed behavior; settings definitions in [`speech-server/internal/settings`](../speech-server/internal/settings/definitions.go), env mapping in [`speech-server/internal/config`](../speech-server/internal/config/config.go), and seeds in [`templates/.env.speech.example`](../templates/.env.speech.example). |
| [Message server](message-server.md) | Backend-only capability and service-token API. Fixed-window principal/global request buckets, resend cooldown, per-principal and shared fan-out admission limits, and audience quota. | [Message server](message-server.md) for routes, error codes, and fan-out status split; settings definitions in [`message-server/internal/settings`](../message-server/internal/settings/settings.go), env mapping in [`message-server/internal/config`](../message-server/internal/config/config.go), and seeds in [`templates/.env.message.example`](../templates/.env.message.example). |

## Process state and reset behavior

- One instance of each service is assumed. Fixed-window rate buckets, login
  failure tracking, synthesis lease budgets, per-connection claims, upload
  stream slots/pacing, and in-memory concurrency/queue gates live in process
  memory; they reset on restart and are not shared across replicas.
- Durable SQLite state persists across restart: policy settings, auth
  sessions/keys, media upload-session caps, derivative queues and deletion
  outbox, and message fan-out jobs/deliveries, email jobs, and verification
  cooldown. Protection checks against those durable caps and queues continue
  after restart; each service's startup recovery reclaims or fails interrupted
  in-flight work as documented.
- No distributed limiter, shared cache, or cross-replica quota guarantee is
  claimed. Scaling a service horizontally would require a separate design for
  global state and shared capacity.
- Expiry/eviction bounds each in-memory map as documented by the owning service
  so a stream of distinct keys cannot grow process memory without limit.

## Operator verification checklist

- Run the shared limiter tests from `go-authkit/`: `GOWORK=off go test -race ./...`.
- Run `GOWORK=off go test -race ./...` and, where established, `GOWORK=off go vet ./...`
  in each changed service.
- Verify each changed service's documented allowed/refused boundaries, status
  codes, `Retry-After` presence/absence, `Cache-Control: no-store`, and absence
  of legacy quota headers in its tests.
- Verify client-IP trust changes against [client-ip.md](client-ip.md), including
  private-peer resolution, invalid values, public peers, and rejected
  forwarding headers.
- For edge routes, verify the service's own protection behavior separately
  from optional Cloudflare rules. Host checks cover real tunnel, edge, load,
  and resource-profile behavior that unit tests cannot prove locally.
- After changing settings definitions or seeds, keep the settings definitions,
  config env mapping, `.env.*.example` template, and service docs consistent.
