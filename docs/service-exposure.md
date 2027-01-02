# Service Exposure Model

This is the single source of truth for how this deployment decides which
service APIs are reachable from a browser through Caddy and which stay on the
internal backend network. It defines the vocabulary, exposure classes, decision
criteria, constraints, and per-service classification. The service docs own
their exact route tables and protocol details; this document owns the reason
the boundary exists.

Client-IP trust is a separate topic owned by [`client-ip.md`](client-ip.md).
Protection layers, PostgreSQL-shared protection state, pod-local capacity gates, and the service
matrix are owned by [`service-protection.md`](service-protection.md). Image and
environment lineage is owned by [`deployment-strategy.md`](deployment-strategy.md).

## Why this exists

Route tables alone do not explain why a service is exposed. Without a shared
model, two mistakes recur:

1. **“Public” is confused with “unauthenticated.”** A route can be reachable
   through Caddy and still require a short-lived capability. A backend-only
   route can still require a service token.
2. **A new route has no review step.** The next author has to infer whether it
   belongs behind Caddy, behind the app BFF, or on the backend network only.

The model separates three independent questions:

| Question | Values |
|---|---|
| **Network reachability** | Edge-public through Caddy, or backend-only |
| **Credential** | Anonymous, session/BFF, short-lived capability, or service token |
| **Data/caching** | Public and immutable, private and `no-store`, or internal only |

“Private” alone is not a useful label. Use **backend-only** for network
reachability and **capability-gated** or **service-authenticated** for the
credential.

## Vocabulary

| Term | Meaning |
|---|---|
| **Edge-public** | Reachable from a browser through Caddy and the Cloudflare Tunnel. Edge-public does not mean anonymous. |
| **Anonymous-public** | Edge-public with no credential. Limited to immutable public media (per-asset URLs) and revalidated versioned client assets. |
| **Capability-gated** | Edge-public with a short-lived auth-issued JWT bound to audience, purpose, scope, and operation. The service verifies it. |
| **Backend-only** | No Caddy route; reachable only from the internal `backend` network. Not the same as unauthenticated. |
| **Service-authenticated** | Backend-only route protected by a service/management token or an internal service identity. |
| **App/BFF** | Browser-facing application tier with a session cookie, same-origin check, CSRF, and app-owned roles. It mints capabilities but stays out of media/audio byte paths. |
| **Host-published** | A Docker port bound on the host. This deployment uses none; Caddy is the sole ingress. |

## Exposure classes

| Class | Typical routes | Credential | Caching | Examples |
|---|---|---|---|---|
| `edge-anonymous` | Public reads, versioned assets | None | Immutable per-URL (public media, content-addressed assets) or revalidated public cache | `/media/public/*`, `/speech/client/v1/*` |
| `edge-capability` | Real-time media, private reads/uploads | Short-lived capability | `no-store` for private data; streaming flush | `/speech/recognition`, `/speech/synthesis`, `/media/private/*`, `/media/uploads*` |
| `edge-public-key` | Verification keys only | None | Short public cache | `/.well-known/jwks.json` |
| `backend-only` | Management, settings, health, refs, message inbox/admin APIs | Service/management token and/or verified capability | No public cache | `/auth/api/*`, `/media/api/*`, `/speech/api/*`, `/message/api/*`, service `/healthz` |
| `app/BFF` | Browser application and control plane | Session cookie + CSRF | App-owned | Parent `Caddyfile.app` routes (for example `/api/*` via the shared `(app_proxy)` snippet, `/assets/*`, SPA fallback) |

The shared `deploy/compose/Caddyfile` owns the edge boundary, active
media/speech/JWKS routes, the `(app_proxy)` header snippet, and
`import /etc/caddy/Caddyfile.app`. Bootstrap and K3s render a filtered
Caddyfile through `scripts/lib/compose_state.py` that imports only active route
snippets (core auth plus selected optional services); an omitted optional
service has no route and requests never proxy/dead-connect. The consumer-owned
`Caddyfile.app` owns application routes and must route them through the snippet
so the header contract does not drift. Optional service selection (`media`,
`message`, `speech`) may be empty (core-only); the exposure classes below
describe routes that exist when their owning service is selected.

Exact route paths and protocol behavior belong to the service docs:
[`auth-server.md`](auth-server.md), [`media-server.md`](media-server.md),
[`speech-server.md`](speech-server.md), and
[`message-server.md`](message-server.md).

## Decision framework

For a new service or route:

1. **Who is the caller?** Browser, app server, or another backend service.
2. **What transport does it need?** Request/response JSON, large bytes with
   `Range`, a WebSocket, or a streaming response. Browser-native media
   transports favor a direct data plane; small control operations favor the
   BFF.
3. **What credential bounds the operation?** Anonymous, session/BFF,
   short-lived capability, or service token. If the operation cannot be
   bounded by a narrow capability or service identity, keep it backend-only.
4. **Is the data public and immutable, user-specific, or secret?** Public and
   immutable may be anonymous and cacheable; user-specific should be
   capability-gated or BFF-only; secrets and management data stay backend-only.
5. **What is the blast radius?** Bytes, duration, compute, fan-out, and data
   sensitivity. Add rate, size, duration, and concurrency limits before
   exposure.
6. **Does the BFF add policy, transformation, or audit?** If it only proxies
   bytes, keep it out of the data path and expose the service directly with a
   capability.
7. **What happens when auth is unavailable?** Public immutable reads/assets may
   continue; capability and management paths fail closed unless a documented
   exception exists.
8. **Does exposure require CORS or a new origin?** Prefer same-origin through
   Caddy. A new origin needs an explicit allowlist and CSP change.
9. **What is logged or retained?** No tokens, transcripts, TTS text, audio, or
   user content. Retention is explicitly documented, defaulting to none.
10. **What proves it?** Service tests, route/header checks, and a host check
    where the route is browser-facing.

### Direct data plane versus app proxy

| Choose | When | Cost |
|---|---|---|
| **Direct edge data plane** | The browser needs WebSocket/streaming/Range behavior, the operation can be bound by a short-lived capability, and the service can enforce its own limits. | A larger edge surface and a credential-minting path; the service must validate tokens and resist abuse directly. |
| **App/BFF proxy** | The operation is small request/response JSON, needs app roles or session policy, or the service is not browser-safe. | The app handles every byte or request, adds latency and scaling work, and couples its deployment to the service protocol. |
| **Backend-only** | The operation manages credentials, settings, health, or data that must not leave the internal network. | The app must proxy legitimate browser actions, and app availability becomes part of those actions. |
| **Authenticating gateway** | The service must stay private but still needs edge reachability, and a gateway can validate the capability and apply limits. | A new policy surface to configure and test; do not add one without revalidating the capability contract. |

Direct edge exposure is standard for real-time media when the service issues or
verifies narrow, short-lived credentials. It is not appropriate without a
service-side token check, origin policy, and abuse limits.

## Non-negotiable rules

- Caddy is the sole ingress; no service publishes a host port.
- Optional services are deployed only when selected by the parent composition;
  omitted services have no container, route, listener budget, DB role, or
  backup artifact, and no service URL falls back to a hardcoded cluster host.
- Management, settings, metrics, and health routes are backend-only.
- Credentialed edge-public routes validate their own credential; anonymous
  routes are limited to immutable public data and revalidated client assets.
  No service trusts client-supplied identity headers. Follow
  [`client-ip.md`](client-ip.md).
- Capabilities are auth-issued, short-lived, audience/purpose-scoped, and
  operation-scoped. The app/BFF mints; the browser never holds a management or
  auth-session token.
- Public assets are same-origin and served without auth or CORS headers. A
  public URL is immutable for the bytes it serves: either the URL changes with
  the content (content-addressed or versioned static assets) or the service
  assigns a new URL when content changes (public media creates a new asset id
  and repoints references; asset visibility is fixed at ingest). Cache
  immutably only when the URL changes with the bytes; otherwise send
  validators and revalidate. See
  [media-server.md](media-server.md#visibility-and-public-media-updates).
- Public immutable reads may be cached; private and user-specific responses use
  `no-store`.
- Streaming routes get explicit edge flushing, compression exclusion,
  body-size limits, and timeouts; no accidental buffering.
- Every edge-public route has rate, size, duration, and concurrency limits
  appropriate to its cost; protection follows
  [`service-protection.md`](service-protection.md) and the shared protection
  rule.
- A new edge-public route requires an exposure review recorded in the service
  doc, with the class, credential, limits, failure mode, and test evidence.

## Service classifications

| Service | Class | Why | Trade-off |
|---|---|---|---|
| **auth** | `backend-only` control plane, plus `edge-public-key` for JWKS | Owns credentials, sessions, management, and signing keys; browsers must never call it directly. Verifiers need public keys for local JWT validation. | The app is the only path for login/session actions, adding an app hop and coupling to app availability; in exchange auth has no public API or CORS surface. |
| **media** (optional) | `edge-anonymous` public reads; `edge-capability` private reads/uploads; `backend-only` management | Public media needs CDN caching, `Range`, `HEAD`, and immutable per-asset URLs. Private media needs scoped access without the app proxying bytes. Management, references, and settings stay internal. | The public namespace is inherently public and larger than an app-only route; asset visibility is fixed at ingest, so public-content changes upload a new asset and repoint references. Private access relies on capability TTL/scope and `no-store`. The app stays out of the byte path; auth remains the only signer. |
| **speech** (optional) | `edge-capability` recognition/synthesis; `edge-anonymous` versioned client assets; `backend-only` management/health | Browser WebCodecs/WebSocket audio needs a direct, low-latency data path; the service owns the shared browser client. Management and health must stay internal. | Public WebSocket/POST and static assets broaden the edge surface; short-lived session-bound capabilities, origin checks, size/duration/rate caps, no content retention, and hidden management routes bound it. This is not a multi-tenant public API. |
| **message** (optional) | `backend-only` capability-gated user routes and service-token admin/system routes; `/message/*` edge block returns 404 | Opaque message envelopes, inbox/outbox deliveries, durable groups/threads, send-time explicit audiences, notification addresses/preferences, fan-out jobs, and email jobs are private user data with no browser-native transport need. The service stores no content key and never renders content; app-layer E2EE/managed/plaintext codecs stay in the consuming app. The app BFF calls message over the backend network and mints narrow `message_box` (`box` + optional `group_scope` `member`/`all`), unified `message_send` (`max_recipients`; immediate, group/thread, and staged explicit-audience preparation/send), `message_notifications` (`action: "manage"`), `message_moderation` (`action: "status"`/`"acknowledge"`; self-only warnings/ban status and acknowledgement), and `message_group_manage` (`scope: "owned"` + `max_members`) capabilities. Service-token routes cover admin settings/stats/GC/email list+retry, read-only fan-out discovery, and moderation lexicon/directory/user summaries/detail/warnings/bans/audit events; failed-fanout retry is sender-only under `message_box`. No CORS or browser client exists. A message-only non-internal `egress` network with no published ports provides outbound SMTP connectivity without exposing any route. | The app is the only browser path, adding an app hop for inbox/admin actions. In exchange the service has no edge surface; capabilities bound user operations per subject and source app, the service token is admin-only and required at startup, auth outage fails closed, and fixed-window principal rate limits, body limits, backlog admission, delivery-filtered reads, and sealed route-bound cursors bound abuse. A future edge route requires a new exposure review. |
| **app** | `app/BFF` | Owns roles, session cookies, CSRF, and capability minting; it is the browser's trusted origin and the only place that should hold service tokens. | A control-plane hop for login and capability minting; the app is not in media/audio byte paths. Availability matters for those control actions. |
| **caddy** | Edge gateway, not an application service | Sole ingress; Cloudflare terminates TLS, while Caddy routes, applies header policy, and hides internal paths. | A misroute or header mistake affects every service; route changes need the exposure checklist. |
| **tunnel** | Edge transport, not an application service | Outbound-only connection from the host to Cloudflare; no inbound host port. | The tunnel is the only ingress, so its health and route target are deployment-critical. |

## Change checklist

Before adding or changing an edge-public route:

- [ ] Classify it with one of the classes above.
- [ ] Name the caller and the credential; confirm the service validates it.
- [ ] Add rate, size, duration, and concurrency limits as described in
      [Service Protection](service-protection.md); document any new route class
      and its stable error contract in the service doc.
- [ ] Define the origin/CORS/CSP behavior; prefer same-origin.
- [ ] Define caching: immutable public, `no-store` private, none for management.
- [ ] Define the failure mode when auth or the service is unavailable.
- [ ] Confirm logs and storage contain no tokens, transcripts, TTS text, audio,
      or user content.
- [ ] Update the service doc's route table and exposure section.
- [ ] Add tests or host checks for the route, headers, and hidden paths.
- [ ] If the service is new, add it to the classification table.

## Related documents

- [`service-protection.md`](service-protection.md) — protection layers, shared
  limiter, process-state limits, and the service protection matrix.
- [`client-ip.md`](client-ip.md) — header trust and client-IP resolution.
- [`deployment-strategy.md`](deployment-strategy.md) — image, env, and network
  lineage.
- [`cloudflare-setup.md`](cloudflare-setup.md) — tunnel, TLS, and edge setup.
- [`auth-server.md`](auth-server.md), [`media-server.md`](media-server.md),
  [`speech-server.md`](speech-server.md), [`message-server.md`](message-server.md)
  — service-specific routes, protocols, limits, and exposure rationale.
