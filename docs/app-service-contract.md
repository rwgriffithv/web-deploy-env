# App Service Contract

This document is the single owner of the interface between `web-deploy-env`
(the deployment toolkit) and a consuming application. The toolkit owns the
Compose topology, shared edge security, shared backend services, and the
pinned base images; the parent owns its Dockerfile selection, app layout, and
application route policy.

## App Image Contract

The root `Dockerfile` must define two build targets:

| Target | Purpose | Requirements |
| --- | --- | --- |
| `prod` | Long-running app service image | Runs as UID/GID 1000 (`developer`); reads `APP_SERVER_PORT`; provides executable `/app/start` (long-running server), `/app/healthcheck` (exits 0 when healthy), and `/app/seed` (one-shot Tier 3 initialization). The standardized seed stage is mandatory for every project and mode: Compose roots always include `services/seed.yml`, `.env.seed` is always created/used, and `deploy.sh`/K3s always run it; there is no seed-omission path. Defines no wrapper `ENTRYPOINT` that conflicts with Compose invocation. |
| `caddy` | Edge proxy image | Built from the pinned Caddy base (`CADDY_IMAGE`; defaults and comments are owned by [`deploy/compose/.env.example`](../deploy/compose/.env.example)); may bake built static assets (for example `/srv/app`); includes no application runtime such as Node or Go. |

A runtime image must not require a toolchain it does not use. For example, a
Go app-server `prod` image must not contain Node; a static SPA `caddy` image
must not contain Node or Go.

Compose builds both targets from the root `Dockerfile`:

- `app` builds target `prod`, invokes `command: ["/app/start"]`, and healthchecks
  with `/app/healthcheck`.
- `seed` uses the same app image with `entrypoint: ["/app/seed"]` and always
  runs in `deploy.sh` after active backend health waits and before the new app
  release starts. `.env.seed` is always created and loaded only by the seed job.
- `caddy` builds target `caddy`, tags `<IMAGE_REGISTRY>/<DEPLOYMENT_NAME>-caddy:latest`,
  mounts the bootstrap-rendered `.state/compose/Caddyfile` at
  `/etc/caddy/Caddyfile` (shared filtered renderer output for the active
  selection; shared source `deploy/compose/Caddyfile`), plus
  `./Caddyfile.app:/etc/caddy/Caddyfile.app:ro`, the active route snippets, and
  the shared edge-policy snippet.

## Environment Contract

The toolkit-owned `.env` keys and defaults are documented in
[`deploy/compose/.env.example`](../deploy/compose/.env.example). The app contract keys
are:

| Key | Meaning |
| --- | --- |
| `APP_SERVER_PORT` | Listening port passed to `app`/`caddy`; Caddy proxies to `app:${APP_SERVER_PORT}`. No `PORT`/`APP_PORT` aliases exist. |
| `TS_BUILD_IMAGE` | Registry-relative TypeScript/Node build-stage base (`web-deploy-ts-build:latest` by default), prefixed by `IMAGE_REGISTRY`; parent Dockerfiles consume it for build-only dependencies on top of `web-deploy-ts-base`. |
| `APP_PROD_BASE_IMAGE` | Registry-relative `prod` runtime base. Compose's default targets the Go runtime base, so a Node/Next parent using `templates/Dockerfile.ts` must override it to the TypeScript base documented in [`deploy/compose/.env.example`](../deploy/compose/.env.example). |
| `GO_BUILD_IMAGE` | Registry-relative Go build image (`web-deploy-go-build:latest` by default), prefixed by `IMAGE_REGISTRY` in Go build stages. It owns `GO_VERSION` and shared C/cgo build dependencies on top of `web-deploy-go-base`, and runs as the non-root `developer` user; Go build stages must create developer-owned build directories and copy sources with `--chown=developer:developer` so Go can update module metadata and write caches. A parent needing a different Go toolchain overrides this with its own registry-relative build image or owns its Dockerfile/base and pins. |
| `CADDY_IMAGE` | Full Caddy base image reference passed to the caddy build; its default is owned by `deploy/service-catalog.json`. |

Service URL keys follow `agent-dev-env/rules/env.md`: a required
`AUTH_SERVICE_URL` fails at consumer configuration when empty/absent; optional
`MEDIA_SERVICE_URL`, `MESSAGE_SERVICE_URL`, and `SPEECH_SERVICE_URL`
empty/unset mean absent/unconfigured (no hardcoded cluster-host defaults).
Optional service selection (`media`, `message`, `speech`) is parent-owned via
the Compose root include set and matching K3s `composition.services`; an empty
selection is core-only (`auth`, `app`, `seed`, `caddy`, `tunnel`, `postgres`).
Selection is never encoded as env feature flags.

`TS_BUILD_IMAGE`, `APP_PROD_BASE_IMAGE`, and `GO_BUILD_IMAGE` are
registry-relative; `IMAGE_REGISTRY` remains the single registry prefix for
toolkit-relative images. Toolkit version owners are `docker/Dockerfile.ts-base`
(Node `NODE_VERSION` and `web-deploy-ts-base:latest`), `docker/Dockerfile.go-build`
(Go `GO_VERSION` and `web-deploy-go-build:latest` on top of the runtime base),
`docker/Dockerfile.go-base` (Debian 13 trixie runtime), and
`docker/Dockerfile.dev-base` (inherits go-build, copies Node from ts-build, adds
PostgreSQL 17 server/client and pinned Helm/yq/Docker CLI+Compose tooling;
always development-only). `deploy/service-catalog.json` owns external/base
references (`postgres`, `cloudflared`, and the Caddy base); templates, Compose,
Helm, and remote-dev keep checked derived literals. There is no central
`versions.json`; `scripts/validators/image-lineage.sh` verifies owners,
lineage/copy stages, derived literals, build order, and CI tool pins. The only
`prod` runtime bases are `web-deploy-ts-base` (Node) and `web-deploy-go-base`
(Go); production builders never consume dev-base, and
`docker/Dockerfile.ops-tools` inherits `web-deploy-go-base`. `setup-host.sh`
pre-caches the Compose literal images plus the template `CADDY_IMAGE` base
after building the toolkit bases in dependency order.

## Caddy Contract

`deploy/compose/Caddyfile` is the shared source for the bootstrap/K3s filtered
renderer (`scripts/lib/compose_state.py`), which imports only active service
route snippets (core auth + selected optional). The shared source owns the edge
behavior:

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

`templates/Dockerfile.ts` defaults its `APP_PROD_BASE_IMAGE` ARG to the
TypeScript base, but Compose supplies its own default (the Go runtime base)
to every app build; a Node/Next parent must therefore override
`APP_PROD_BASE_IMAGE` in `.env` to the TypeScript base documented in
[`deploy/compose/.env.example`](../deploy/compose/.env.example).

### Selection and Bootstrap

`bootstrap.sh` validates the Compose root/selection, renders
`.state/compose/{selection.yml,Caddyfile,initdb.roles,stamp.json}` (stamp
last), symlinks `docker-compose.yml`, `.dockerignore`, and utility scripts, and
builds the production base images in dependency order (`web-deploy-ts-base`,
`web-deploy-go-base`, `web-deploy-ts-build`, `web-deploy-go-build`) and then
`web-deploy-dev-base`. For `Dockerfile` it never overwrites or removes an
existing symlink or parent-owned regular file (even with `--force`); it creates
a default symlink to `templates/Dockerfile.ts` (or copies it with `--copy`) only
when no root `Dockerfile` exists. Select a template by committing a tracked
relative symlink such as:

```bash
ln -s web-deploy-env/templates/Dockerfile.vite-go Dockerfile
git add Dockerfile
```

`Caddyfile.app` is parent-owned and never managed by bootstrap.

## Shared Compose Boundaries

`deploy/compose/docker-compose.yml` intentionally contains no Node/Next or Go
application commands for the app, seed, or caddy services; it only invokes the
image contract executables/entrypoints. Toolkit services (`auth`, `media`,
`speech`, `message`) keep their own `/app/server healthcheck` probes. The
active service set is derived from `deploy/service-catalog.json` and the
parent's Compose root selection: `postgres`, `app`, `seed`, `auth`, `caddy`,
and `tunnel` are core; `media`, `message`, and `speech` are optional and
included only when selected (core-only has zero optional workloads). Networks,
read-only roots, non-root users, and the no-host-ports rule apply to every
active service.
