# App Service Contract

This document is the single owner of the interface between `web-deploy-env`
(the deployment toolkit) and a parent application. The toolkit owns the
Compose topology, shared edge security, shared backend services, and the
pinned base images; the parent owns its Dockerfile selection, app layout, and
application route policy.

## App Image Contract

The root `Dockerfile` must define two build targets:

| Target | Purpose | Requirements |
| --- | --- | --- |
| `prod` | Long-running app service image | Runs as UID/GID 1000 (`developer`); reads `APP_SERVER_PORT`; provides executable `/app/start` (long-running server), `/app/healthcheck` (exits 0 when healthy), and `/app/seed` (one-shot Tier 3 initialization, or omit the `seed` service when the app has no seed); defines no wrapper `ENTRYPOINT` that conflicts with Compose invocation. |
| `caddy` | Edge proxy image | Built from the pinned Caddy base (`CADDY_IMAGE`, default `caddy:2.11.9-alpine`); may bake built static assets (for example `/srv/app`); includes no application runtime such as Node or Go. |

A runtime image must not require a toolchain it does not use. For example, a
Go app-server `prod` image must not contain Node; a static SPA `caddy` image
must not contain Node or Go.

Compose builds both targets from the root `Dockerfile`:

- `app` builds target `prod`, invokes `command: ["/app/start"]`, and healthchecks
  with `/app/healthcheck`.
- `seed` uses the same app image with `entrypoint: ["/app/seed"]`.
- `caddy` builds target `caddy`, tags `<IMAGE_REGISTRY>/<DEPLOYMENT_NAME>-caddy:latest`,
  and mounts `./Caddyfile:/etc/caddy/Caddyfile:ro` plus
  `./Caddyfile.app:/etc/caddy/Caddyfile.app:ro`.

## Environment Contract

The toolkit-owned `.env` keys and defaults are documented in
[`templates/.env.example`](../templates/.env.example). The app contract keys
are:

| Key | Default | Meaning |
| --- | --- | --- |
| `APP_SERVER_PORT` | `3000` | Listening port passed to `app`/`caddy`; Caddy proxies to `app:${APP_SERVER_PORT}`. No `PORT`/`APP_PORT` aliases exist. |
| `APP_DEV_BASE_IMAGE` | `web-deploy-ts-base:latest` | Registry-relative build-stage base (parent Dockerfile consumes it). |
| `APP_PROD_BASE_IMAGE` | `web-deploy-go-base:latest` | Registry-relative `prod` runtime base. A Node/Next parent using `templates/Dockerfile.ts` must set `APP_PROD_BASE_IMAGE=web-deploy-ts-base:latest` in `.env`. |
| `GO_IMAGE` | `golang:1.27.5-trixie` | Full Go builder image reference passed to the app build. |
| `CADDY_IMAGE` | `caddy:2.11.9-alpine` | Full Caddy base image reference passed to the caddy build. |

Base image names are registry-relative only where noted; `IMAGE_REGISTRY`
remains the single registry prefix for toolkit-relative images. Toolkit base
pins live in `Dockerfile.ts-base`, `Dockerfile.go-base`, `Dockerfile.dev-base`,
and the Dockerfile templates; `setup-host.sh` pre-caches the Compose literal
images plus the template `CADDY_IMAGE` base.

## Caddy Contract

`templates/Caddyfile` (symlinked to the parent root `Caddyfile`) owns the
shared edge behavior:

- localhost `/healthz` health site;
- `@internal` 404 boundary (including `/api/health`);
- media, speech, JWKS, auth, and message routes;
- compression and security headers;
- the reusable `(app_proxy)` snippet, which owns the `CF-Connecting-IP` forwarding
  and `X-Client-IP`/`X-Forwarded-For` stripping;
- `import /etc/caddy/Caddyfile.app` for application route policy.

It contains no catch-all application route. The parent owns the regular
`Caddyfile.app` file (never generated or synced by bootstrap) and imports the
shared snippet for proxied app routes. Example for a Vue/Vite SPA backed by an
app server:

```caddyfile
handle /api/* {
	import app_proxy
}

handle /assets/* {
	root * /srv/app
	@missing not file {path}
	route {
		respond @missing 404
		header Cache-Control "public, max-age=31536000, immutable"
		file_server
	}
}

handle {
	root * /srv/app
	header Cache-Control "no-cache"
	try_files {path} /index.html
	file_server
}
```

A proxy-only Node/Next app owns a `Caddyfile.app` that routes to the app via
`import app_proxy` and uses the bare `caddy` target (no baked assets).

## Dockerfile Template Catalog

Templates in `templates/` are optional catalogs. A parent selects one by
committing its root `Dockerfile` as a symlink to that template (or owns a
regular Dockerfile implementing the contract, which may be a copy of a
template or fully custom).

| Template | Stack | Targets |
| --- | --- | --- |
| `templates/Dockerfile.vite-go` | Vue/Vite SPA + Go `server/` | `web-build`, `caddy` (dist at `/srv/app`), `server-build`, `prod` (Go runtime, `/app/server` + contract wrappers; no Node) |
| `templates/Dockerfile.ts` | Node/Next.js | `build`, `caddy` (bare), `prod` (Node runtime + contract wrappers; `/app/seed` only when `dist/scripts/seed.js` exists) |

`templates/Dockerfile.ts` retains a `web-deploy-ts-base` default for its
`APP_PROD_BASE_IMAGE` ARG; because Compose supplies its own default
(`web-deploy-go-base:latest`) to every app build, a Node parent must set
`APP_PROD_BASE_IMAGE=web-deploy-ts-base:latest` in `.env`.

### Selection and Bootstrap

`bootstrap.sh` symlinks `docker-compose.yml`, `Caddyfile`, `.dockerignore`, and
utility scripts, and builds the local base images. For `Dockerfile` it never
overwrites or removes an existing symlink or parent-owned regular file (even
with `--force`); it creates a default symlink to `templates/Dockerfile.ts`
(or copies it with `--copy`) only when no root `Dockerfile` exists. Select a
template by committing a tracked relative symlink such as:

```bash
ln -s web-deploy-env/templates/Dockerfile.vite-go Dockerfile
git add Dockerfile
```

`Caddyfile.app` is parent-owned and never managed by bootstrap.

## Adopting This Toolkit Version

Updating a parent to a `web-deploy-env` revision with this contract is a
breaking change; no compatibility aliases or branches are provided. A parent
must:

1. Commit a root `Dockerfile` (selected template symlink or custom file)
   implementing the `prod`/`caddy` targets and `/app/start`, `/app/healthcheck`,
   `/app/seed` contract (or select the updated `Dockerfile.ts` for Node/Next).
2. Commit a parent-owned `Caddyfile.app` that routes app traffic via
   `import app_proxy` (and any static/SPA policy).
3. Set `APP_SERVER_PORT` (replacing `PORT`/`APP_PORT`) and, when using the Node
   template, `APP_PROD_BASE_IMAGE=web-deploy-ts-base:latest`.
4. Keep the shared service set, networks, security options, and data paths
   unchanged.

## Shared Compose Boundaries

`templates/docker-compose.yml` intentionally contains no Node/Next or Go
application commands for the app, seed, or caddy services; it only invokes the
image contract executables/entrypoints. Toolkit services (`auth`, `media`,
`speech`, `message`) keep their own `/app/server healthcheck` probes. The
exact eight services (`app`, `seed`, `caddy`, `auth`, `media`, `speech`,
`message`, `tunnel`), networks, read-only roots, non-root users, and
no-host-ports rule remain unchanged.
