# Cloudflare Setup Guide

This document explains how to configure Cloudflare to work with the `web-deploy-env` deployment toolkit.

## Prerequisites

- A domain managed by Cloudflare (nameservers pointed to Cloudflare)
- A Cloudflare account

## Quick Start (Recommended — Tunnel Only)

Host setup and bootstrap must run first; see the [Quick Start](../README.md#quick-start) in the main README. The steps below cover only Cloudflare.

If you're using Cloudflare Tunnel (the default), you only need to create a tunnel and point it at Caddy.

**Already have a tunnel?** If you already have a tunnel token and a route to
`http://caddy:80` for this deployment, skip to step 3.

1. [Create a tunnel](#1-create-a-tunnel) and copy the token.
2. Configure the tunnel's published route to `http://caddy:80`.
3. Add `DOMAIN` and `TUNNEL_TOKEN` to your `.env` file.
4. Run `./deploy.sh`.

No SSL/TLS configuration changes are needed — the tunnel encrypts traffic end-to-end. Cloudflare handles TLS at the edge; Caddy receives HTTP through the tunnel.

The deployment is **tunnel-only**: Caddy publishes no host ports, so the Cloudflare Tunnel is the sole ingress. Local development uses your application's dev server instead of the Dockerized deployment.

**One deployment per project directory, one tunnel per deployment.** Each deployment has
its own `DOMAIN` and `TUNNEL_TOKEN`; see [Deployment identity](deployment-identity.md) for
the naming and isolation rules. The tunnel's service URL is always `http://caddy:80` —
each cloudflared resolves `caddy` inside its own deployment's network. For the
second-deployment procedure, see
[Multiple deployments on one host](host-multi-deployment.md).

---

## 1. Create a Tunnel

1. Log in to the [Cloudflare Zero Trust dashboard](https://one.dash.cloudflare.com/).
2. Navigate to **Networks** → **Tunnels**.
3. Click **Create a tunnel**.
4. Choose **Cloudflared** as the connector type.
5. Name your tunnel (e.g., `my-app-tunnel`).
6. Click **Save tunnel**.
7. Copy the tunnel token — you'll need it for `TUNNEL_TOKEN` in your `.env` file.

## 2. Configure the Tunnel Route

Cloudflare's dashboard labels change; the contract is a published route that
sends the public hostname to `http://caddy:80`. With the current dashboard:

1. Open the tunnel and go to the **Routes** tab.
2. Click **Add Route** → **Published Application**.
3. Enter the **Subdomain** and **Domain** (e.g. `app` + `yourdomain.com`); leave
   the path empty.
4. Set the **Service URL** to `http://caddy:80` (the Caddy container on the
   internal Docker network).
5. Click **Add Route**.

Older dashboards call this **Public Hostname** → **Add a public hostname**; if
that is what you see, use the same values: HTTP, `caddy:80`.

**Connector detection:** after creating the tunnel, the dashboard may wait for a
connector before it enables routes. Run the connector once locally to pass the
check, then stop it; the deployment's `cloudflared` container replaces it. The
generated token is the value for `TUNNEL_TOKEN`.

**Important:** The tunnel connects to Caddy on port **80** (HTTP). Caddy does not terminate TLS — it acts as a security gateway (reverse proxy, security headers, network isolation). Cloudflare handles TLS at the edge.

## 3. Configure Your .env File

Your project's `.env` file needs these variables:

```text
DOMAIN=
TUNNEL_TOKEN=
```

Set `DOMAIN` to the bare hostname you configured in Cloudflare and paste the
tunnel token into `TUNNEL_TOKEN`. Both stay empty until you set them.
`deploy.sh` does not preflight `TUNNEL_TOKEN` or service settings: cloudflared
reports a missing/invalid token, other consumers report their own invalid
configuration, and deploy's health wait surfaces the failed container. A missing
`DOMAIN` still fails early because `deploy.sh` needs it to derive the deployment
identity.

Application-level variables (app name, tuning, etc.) go in `.env.app`; first-admin and other seed-only credentials go in `.env.seed`. The app service loads only `.env.app`; the one-shot seed job loads both. Each long-running service loads only its own file; the shared `.env` is Compose interpolation input and is not loaded wholesale. See the [Configuration section](../README.md#1-configuration) in the main README. Any variable added to the matching file is available at runtime without touching compose, unless it is a shared value that Compose must forward explicitly. No Cloudflare rule is needed for auth: it has no public route (Caddy 404s `/auth/*`).

## 4. Deploy

```bash
./deploy.sh
```

## Troubleshooting

The commands below work after `./deploy.sh` has written `DEPLOYMENT_NAME` to `.env`.

### Tunnel shows "Connected" but site returns 502

- Verify the tunnel's published route points to `http://caddy:80` (HTTP, not HTTPS).
- Check the route under the tunnel's **Routes** tab (or **Public Hostname** on older dashboards).
- Check that Caddy is running: `docker compose ps`.
- Check Caddy logs: `docker compose logs caddy`.

### Redirect loop (too many redirects)

- Make sure the Caddyfile uses `http://{$DOMAIN}` (not `{$DOMAIN}`). With `{$DOMAIN}`, Caddy's automatic HTTPS redirect creates a loop through the tunnel.
- See [deployment-strategy.md](deployment-strategy.md) for the traffic flow explanation.

### Caddy fails to start

- Validate the Caddyfile: `docker compose run --rm caddy caddy validate --config /etc/caddy/Caddyfile`.


## Security Notes

- Client-IP trust is documented in [client-ip.md](client-ip.md): `CF-Connecting-IP` is the only trusted edge header (validated, private peer only); `X-Forwarded-For` is never trusted.
- Optional Cloudflare cache, rate-limit, and WAF rules are supplementary edge controls, never authoritative application protection; see [Service Protection](service-protection.md).
- **Do not expose internal health endpoints publicly.** `/healthz` is served only on Caddy localhost for container healthchecks and is blocked on the public domain site block.
- Keep any public health endpoint minimal (status only). Do not expose debug/config/version details.
- Do not publish extra origins/ports; Cloudflare Tunnel should route only to `http://caddy:80`. The compose template publishes no host ports.

## Browser Cache TTL

Set **Caching → Configuration → Browser Cache TTL** to **Respect Existing
Headers**. The default Browser Cache TTL overrides origin `Cache-Control`
values shorter than the setting (4 hours on this zone), so it rewrites the
speech client's `public, no-cache` to `public, max-age=14400` and delays client
fixes in browsers.

The origin policy is intentional:

- `/speech/client/*`: `public, no-cache` plus `ETag`; browsers revalidate.
- App and remote-dev HTML/APIs: `private`/`no-store`.
- Content-addressed static assets (for example `/assets/*` from a Vite SPA) and public media URLs (immutable per asset id): immutable.

This setting is zone-wide. If another hostname in the zone needs Cloudflare's
default, add a scoped Cache Rule instead: match the speech client and
remote-dev static paths, set **Browser TTL → Respect origin**, and leave the
zone setting alone. Do not add a 4-hour Browser TTL override for these paths.

Changing the setting does not clear browser copies already cached with the old
header; verify in a private window or hard reload. Purge Cloudflare's cache if
the edge still serves the old rewritten header.

Verify:

```bash
curl -sI https://<domain>/speech/client/v1/speech-client.js |
  grep -iE 'cache-control|etag|cf-cache-status'
```

Expected: `Cache-Control: public, no-cache` and an `ETag`.

## Optional Edge Rules for Media Traffic

These are dashboard settings (they cannot live in the repo). Optional edge
controls supplement but are never authoritative for application limits or
capacity: services enforce their own protection as described in
[Service Protection](service-protection.md). The media service already sets
cache headers and enforces its route-class protection, so treat these as
optional edge tuning; [media-server.md](media-server.md) owns the service's
published caching, limits, and refusals.

### Cache Rule (optional)

- **Rule:** `URI Path starts with /media/public/` → **Cache eligibility: Eligible for cache**, Edge TTL e.g. 30 days.
- Public media URLs are immutable per asset id and the origin already sends long-lived cache headers, so this only matters for forcing caching of extensionless paths or setting an edge TTL. Never include `/media/private/` or `/media/uploads`.
- Updating public media means uploading a new asset and repointing the app reference; the new asset gets a new URL, while the old URL can remain at the edge until its TTL expires or it is purged. Deleting or unreferencing the old asset makes the origin return 404, but cached edge copies can still be served until expiry or purge. Purging Cloudflare's cache does not clear browsers that already cached the old response with its one-year immutable header. Do not rely on an old public URL changing content.
- Verify the default first: `curl -sI https://<domain>/media/public/<mediaId>/<file> | grep -i cf-cache-status`.

### Never Cache Everything

Do not add a “Cache Everything” or broad edge-cache rule for `/api/*`,
`/login`, `/admin/*`, `/auth/*`, `/speech/*`, `/ws`, or `/`. These routes carry
session cookies, CSRF state, capabilities, or per-request identity. The app and
services send `private`/`no-store` headers, but an explicit edge rule can
override them and serve one user's response to another. Keep any cache rule
scoped to the public media namespace.

### Rate Limiting Rule (optional)

- The Free plan includes one rule. If you use it, target `/media/private/*`.
- The media server already enforces configurable per-IP limits per route class, so this only adds optional shedding at the edge, before traffic reaches the tunnel; it never replaces the service's own limits. See [Service Protection](service-protection.md) and [media-server.md](media-server.md#abuse-resistance-and-limits).

### WAF (recommended)

- Enable the free managed WAF ruleset. This is the edge layer the framework does not implement.
- Under Attack Mode remains the manual emergency lever.

Request-size and large-file limits are documented in [media-server.md](media-server.md) under "Cloudflare limits".
