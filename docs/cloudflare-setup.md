# Cloudflare Setup Guide

This document explains how to configure Cloudflare to work with the `web-deploy-env` deployment toolkit.

## Prerequisites

- A domain managed by Cloudflare (nameservers pointed to Cloudflare)
- A Cloudflare account

## Quick Start (Recommended — Tunnel Only)

Host setup and bootstrap must run first; see the [Quick Start](../README.md#quick-start) in the main README. The steps below cover only Cloudflare.

If you're using Cloudflare Tunnel (the default), you only need to create a tunnel and point it at Caddy:

1. [Create a tunnel](#1-create-a-tunnel) and copy the token.
2. Configure the tunnel's public hostname to `http://caddy:80`.
3. Add `DOMAIN` and `TUNNEL_TOKEN` to your `.env` file.
4. Run `./deploy.sh`.

No SSL/TLS configuration changes are needed — the tunnel encrypts traffic end-to-end. Cloudflare handles TLS at the edge; Caddy receives HTTP through the tunnel.

The deployment is **tunnel-only**: Caddy publishes no host ports, so the Cloudflare Tunnel is the sole ingress. Local development uses your application's dev server instead of the Dockerized deployment.

**One deployment per project directory, one tunnel per deployment.** Each deployment has
its own `DOMAIN` and `TUNNEL_TOKEN`; see [Deployment identity](deployment-identity.md) for
the naming and isolation rules. The tunnel's service URL is always `http://caddy:80` —
each cloudflared resolves `caddy` inside its own deployment's network.

---

## 1. Create a Tunnel

1. Log in to the [Cloudflare Zero Trust dashboard](https://one.dash.cloudflare.com/).
2. Navigate to **Networks** → **Tunnels**.
3. Click **Create a tunnel**.
4. Choose **Cloudflared** as the connector type.
5. Name your tunnel (e.g., `my-app-tunnel`).
6. Click **Save tunnel**.
7. Copy the tunnel token — you'll need it for `TUNNEL_TOKEN` in your `.env` file.

## 2. Configure the Tunnel

After creating the tunnel, configure its public hostname:

1. In the tunnel details page, click the **Public Hostname** tab.
2. Click **Add a public hostname**.
3. Enter your domain (e.g., `app.yourdomain.com`).
4. Set the **Service** type to `HTTP`.
5. Set the **URL** to `caddy:80` (the Caddy container on the internal Docker network).
6. Click **Save hostname**.

**Important:** The tunnel connects to Caddy on port **80** (HTTP). Caddy does not terminate TLS — it acts as a security gateway (reverse proxy, security headers, network isolation). Cloudflare handles TLS at the edge.

## 3. Configure Your .env File

Your project's `.env` file needs these variables:

```text
DOMAIN=app.yourdomain.com
TUNNEL_TOKEN=your_cloudflare_tunnel_token_here
```

Application-level variables (admin seed credentials, app name, etc.) go in `.env.app`. Each service loads only its own file; the shared `.env` is Compose interpolation input and is not loaded wholesale. See the [Configuration section](../README.md#1-configuration) in the main README. Any variable added to the matching file is available at runtime without touching compose, unless it is a shared value that Compose must forward explicitly. No Cloudflare rule is needed for auth: it has no public route (Caddy 404s `/auth/*`).

## 4. Deploy

```bash
./deploy.sh
```

## Troubleshooting

The commands below work after `./deploy.sh` has written `DEPLOYMENT_NAME` to `.env`.

### Tunnel shows "Connected" but site returns 502

- Verify the tunnel's public hostname points to `caddy:80` (HTTP, not HTTPS).
- Check that Caddy is running: `docker compose ps`.
- Check Caddy logs: `docker compose logs caddy`.

### Redirect loop (too many redirects)

- Make sure the Caddyfile uses `http://{$DOMAIN}` (not `{$DOMAIN}`). With `{$DOMAIN}`, Caddy's automatic HTTPS redirect creates a loop through the tunnel.
- See [deployment-strategy.md](deployment-strategy.md) for the traffic flow explanation.

### Caddy fails to start

- Validate the Caddyfile: `docker compose run --rm caddy caddy validate --config /etc/caddy/Caddyfile`.


## Security Notes

- Client-IP trust is documented in [client-ip.md](client-ip.md): `CF-Connecting-IP` is the only trusted edge header (validated, private peer only); `X-Forwarded-For` is never trusted.
- **Do not expose internal health endpoints publicly.** `/healthz` is served only on Caddy localhost for container healthchecks and is blocked on the public domain site block.
- Keep any public health endpoint minimal (status only). Do not expose debug/config/version details.
- Do not publish extra origins/ports; Cloudflare Tunnel should route only to `http://caddy:80`. The compose template publishes no host ports.

## Optional Edge Rules for Media Traffic

These are dashboard settings (they cannot live in the repo). The media service already sets cache headers and enforces per-IP/per-route limits, so treat these as optional edge tuning; [media-server.md](media-server.md) is the authoritative description of the service's caching and rate limiting.

### Cache Rule (optional)

- **Rule:** `URI Path starts with /media/public/` → **Cache eligibility: Eligible for cache**, Edge TTL e.g. 30 days.
- Public media is immutable and already sends long-lived cache headers, so this only matters for forcing caching of extensionless paths or overriding the TTL. Never include `/media/private/` or `/media/uploads`.
- Verify the default first: `curl -sI https://<domain>/media/public/<mediaId>/<file> | grep -i cf-cache-status`.

### Rate Limiting Rule (optional)

- The Free plan includes one rule. If you use it, target `/media/private/*`.
- The media server already enforces configurable per-IP limits per route class, so this only adds shedding at the edge, before traffic reaches the tunnel. See [media-server.md](media-server.md#abuse-resistance-and-limits).

### WAF (recommended)

- Enable the free managed WAF ruleset. This is the edge layer the framework does not implement.
- Under Attack Mode remains the manual emergency lever.

Request-size and large-file limits are documented in [media-server.md](media-server.md) under "Cloudflare limits".
