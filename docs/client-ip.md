# Client IP Handling

This is the single source of truth for how the client IP is resolved in this deployment. It records the concrete topology, headers, and per-service behavior; other documents reference this page instead of restating it.

The model is two-tier: **public traffic carries `CF-Connecting-IP` from the edge; internal traffic is authenticated by tokens.**

## Topology

```
browser
  → Cloudflare edge (TLS termination, sets CF-Connecting-IP)
  → Cloudflare Tunnel (cloudflared)
  → Caddy :80
      ├─ /media/*  → media:${MEDIA_PORT}   (edge-facing, backend network)
      ├─ /speech/* → speech:${SPEECH_PORT} (edge-facing, backend network)
      ├─ /auth/*    → 404         (backend-only; no public route)
      ├─ /message/* → 404         (backend-only; no public route)
      └─ app routes → app:${APP_SERVER_PORT} (consumer Caddyfile.app policy)
                       └─ X-Client-IP ─→ auth:${AUTH_PORT}  (backend-only)
```

The diagram shows Compose interpolation variables; port defaults are owned by
[`deploy/compose/.env.example`](../deploy/compose/.env.example).

## Trust table

| Header | Set by | Trusted | Never trusted |
|---|---|---|---|
| `CF-Connecting-IP` | Cloudflare edge (overwrites client values) | app via Caddy-only exposure (no socket peer check); media, auth, and speech only from a private peer — always a validated IP literal; speech uses it only for edge per-IP flood buckets, never for identity; message does not use it | any public peer |
| `X-Forwarded-For` | Proxies, append semantics | **nowhere** | everywhere |
| `X-Client-IP` | The app (app tier) | auth only — from a private peer, validated | app, media, speech, message, anything reaching Caddy |

Why `X-Forwarded-For` is never used: Cloudflare preserves an incoming value and appends to it, so its leftmost entry is client-controlled and can rotate rate-limit buckets. Why `X-Client-IP` is not an edge header: Cloudflare does not set it and a browser can send it, so only a service with no edge route may accept it from the app tier.

The app does not inspect the socket peer. Its trust in `CF-Connecting-IP` rests on the deployment boundary: the app port is not published, and Caddy is the only reachable client on the backend network. Do not expose the app port directly. If the topology changes, add an edge-injected assertion before relying on this header.

## Host and Origin headers (not identity)

The app's same-origin CSRF check compares the browser's `Origin` host to the request's public host. Neither value is used for client identity or authorization.

- `Host` is the browser's target host; Caddy passes it through unchanged.
- `X-Forwarded-Host` is Caddy's assertion of that same host. Caddy sets it from `Host` by default and ignores a client-supplied value unless the peer is configured as a trusted proxy; this deployment configures none. Do not add `trusted_proxies` without revalidating the app's Origin check.
- The app compares `X-Forwarded-Host`/`Host` rather than deriving the public host from its own request URL or listen address. The scheme is ignored because Cloudflare terminates TLS: the browser's Origin is `https://<host>` while the forwarding hop is HTTP.

A missing `Origin` is allowed for server-to-server callers; a foreign or `null` Origin is rejected. Rejection logs strip control characters and clamp each header value, and never include cookies, bodies, or query strings.

## Edge (Caddy)

`deploy/compose/Caddyfile` (and the consumer-owned `Caddyfile.app` mounted at
`/etc/caddy/Caddyfile.app` and imported by it):

- preserves `CF-Connecting-IP` for the app (via the shared `(app_proxy)`
  snippet imported by `Caddyfile.app`), media, and speech (Caddy passes headers
  through by default); speech resolves it only as a per-IP flood-bucket input,
  never for identity;
- removes `X-Forwarded-For` on every public route (`header_up -X-Forwarded-For`), so neither a client-supplied chain nor Caddy's default peer entry reaches any service — it is never trusted as identity or used for rate limiting;
- deletes `X-Client-IP` on every public route (`header_up -X-Client-IP`), for the app, media, and speech routes;
- answers `404` for `/auth/*`, except the exact public `/.well-known/jwks.json`
  verification-keys path, and for `/message/*`;

## Services

| Service | Exposure | Resolution (source) | Consequence |
|---|---|---|---|
| **app** | edge-facing, no published host port | reads `CF-Connecting-IP` only for identity, validates it as an IP, and asserts it as `X-Client-IP` through its client-IP helper on auth session login and other browser-proxied flows with per-IP limits; reads `X-Forwarded-Host`/`Host` only for the same-origin CSRF check; private-peer trust is supplied by the Caddy-only network boundary, not a socket check | never reads `X-Forwarded-For` or `X-Client-IP` |
| **auth** | backend-only | `X-Client-IP`, then `CF-Connecting-IP`, then socket; forwarded headers only from a private peer, each validated (`services/auth-server/internal/httpapi/server.go` `clientIP`) | per-IP buckets are per real client on the calls that assert the IP; audit metadata records that asserted IP (the container address otherwise) |
| **media** | edge-facing | `CF-Connecting-IP`, then socket; forwarded headers only from a private peer, validated (`services/media-server/internal/ratelimit/ratelimit.go` `ClientIP`) | never trusts `X-Client-IP`; internal API calls from the app share the app container's bucket, so the app's per-user grant limit is the meaningful per-user control |
| **speech** | edge-facing | `CF-Connecting-IP`, then socket; forwarded header only from a private peer, validated (`services/speech-server/internal/httpapi/client_ip.go` `ClientIP`) | edge per-IP flood buckets for client assets, recognition, and synthesis keyed by class plus resolved IP; never trusts `X-Client-IP` or `X-Forwarded-For`; capability/session identity remains the authorization authority (`services/speech-server/internal/httpapi/synthesis_limits.go`, `services/speech-server/internal/session`) |
| **message** | backend-only | does not read `CF-Connecting-IP`, `X-Client-IP`, `X-Forwarded-For`, or the socket; rate limits key on the verified principal (`user:<auth_sub>` or `service:<source_app>`) (`services/message-server/internal/httpapi/server.go`) | no per-IP buckets; capabilities, the service token, and fixed-window principal limits bound use; an edge route would need a new exposure review |

Auth's per-identifier login limit counts **failed** attempts only and is cleared by a successful login, so a known username cannot be locked out. Per-IP buckets remain the per-client control.

## Who must forward the client IP

The auth service **never requires** the header: it accepts `X-Client-IP` only from a private peer, then falls back to `CF-Connecting-IP`, then the socket. Forwarding is the app's responsibility exactly when all of these hold:

1. the request is made on behalf of a **browser user** (not an operator or service-to-service call);
2. the auth endpoint applies a **per-IP limit** (or uses the IP for abuse response);
3. the app is the only path to the auth service.

The principled minimum set today:

| Auth endpoint | Forward? | Why |
|---|---|---|
| `POST /sessions` (login) | **Always** | Always browser-originated; limits password guessing per source. |
| `POST /admin/account-tokens/confirm` | **When an app proxies it for a browser** | Per-IP token-confirmation limit; forward when a consuming app's browser verification flow proxies it. |
| `PATCH /me` | **When an app proxies it for a browser** | Per-IP account-mutation limit; forward when a consuming app's browser profile or display-name form proxies it. |
| `POST /password-reset/confirm` | **When an app proxies it for a browser** | Per-IP token-confirmation limit; required only when a consuming app proxies a browser reset-confirmation flow. |
| `POST /change-password` | **When an app proxies it for a browser** | Per-IP password-change limit; required only when a consuming app proxies a browser password-change flow. |

Not required:

- calls without a per-IP limit (`GET /sessions/current`, `GET /me`, session list/revoke, `DELETE /sessions/current` logout) — the session token identifies the caller;
- management/admin calls with the service token that act on another account — the end-user IP is not the caller's identity, except browser-proxied token confirmation listed above;
- `POST /capabilities` and introspection — service-client or session bearer credentials; mint limits are per client/purpose.

This table is the requirement set for consuming apps: an app BFF that proxies these browser flows should forward the client IP for browser-originated login, verification confirmation, profile/display-name updates, and any other proxied endpoint with a per-IP limit; it does not need to forward it for auth endpoints it does not proxy. The auth server records the asserted IP in audit metadata when present; other calls audit the calling container's address.

## Operationally

- Bans in the auth service are **account-level** (`banned_until` on an identity), not IP-level. Any app that adds an IP-based block list must key it on the IP resolved here, never on a raw header.
- Local development has no Cloudflare edge: no `CF-Connecting-IP` arrives, so auth buckets on the dev machine's address. Outside the deployed trust boundary, a local proxy may set forwarded headers; the services still only honor them from a private peer.
- Service-side resolution is pinned by unit tests: `services/auth-server/internal/httpapi/server_test.go` (`TestClientIP`), `services/media-server/internal/ratelimit/ratelimit_test.go` (`TestClientIP`), and `services/speech-server/internal/httpapi/client_ip_test.go` (`TestClientIP`). A consuming app that proxies browser flows should pin its own client-IP trust boundary with tests in its repository.

## Related

- [Service Exposure Model](service-exposure.md) — network reachability and
  credential classes; client-IP trust follows the route's exposure class.
