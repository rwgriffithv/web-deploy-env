# Deployment & Environment Inheritance Strategy

This document outlines the architectural approach for maintaining parity between development and deployment environments while leveraging our modular `web-deploy-env` submodule.

## 1. Architectural Philosophy

Our platform follows a "Common Base → Agent-Enabled Dev → Project-Specific" lineage, managed through centralized templates.

* **Consistency:** Infrastructure is generated from a single source of truth, ensuring parity across all projects.
* **Maintainability:** Infrastructure logic is centralized in the submodule; updates propagate instantly to all parent repositories.
* **Efficiency:** Deployment images are automatically "stripped" of development-only tooling via multi-stage Docker builds.

## 2. The Lineage Hierarchy

Deployment and development images are separate lineages. Nothing built for development is part of a deployment.

Deployment (runtime only):

1. **`web-deploy-ts-base`**: The TypeScript/Node build/runtime base (Debian 13 trixie, Node 26, UID 1000 `developer`). Built by bootstrap from `Dockerfile.ts-base`; the local image is `:latest` only and is rebuilt explicitly with `--force`. It serves Node/Next app images and the toolkit's web-build stage.
2. **App build stages**: The selected Dockerfile template defines its own build stages — `web-build` in `templates/Dockerfile.vite-go` (Vue/Vite SPA build on `web-deploy-ts-base`) and `server-build` (Go app-server binary on `GO_IMAGE`), or `build` in `templates/Dockerfile.ts` (Node/Next build). Build stages install project dependencies and compile artifacts; they do **not** include agent/dev tooling and are never shipped as runtime images.
3. **`project-repo` (`prod` app target)**: The parent selects a Dockerfile template (or owns a custom Dockerfile) implementing the app-service contract: `/app/start`, `/app/healthcheck`, `/app/seed`, run as UID 1000, listening on `APP_SERVER_PORT`. The Vue/Vite template ships only the static Go `app-server` on `web-deploy-go-base` (no Node); the Node template ships the Next standalone output on `web-deploy-ts-base`. Apps without a seed remove the `seed` service from Compose; `deploy.sh` runs it whenever it is present. See [App Service Contract](app-service-contract.md).
4. **`project-repo` (`caddy` target)**: Built from the parent root `Dockerfile` target `caddy` using the pinned `CADDY_IMAGE` base (default `caddy:2.11.9-alpine`). The Vue/Vite template bakes the built SPA at `/srv/app`; the Node template is a bare proxy-only Caddy image. No app runtime is installed.
5. **`web-deploy-go-base`**: The Go backend and Go app-server runtime: Debian 13 trixie slim + CA certificates + UID 1000 `developer`, with **no Node.js and no Go toolchain**. Built by bootstrap from `Dockerfile.go-base`.
6. **Go service images**: The auth and message services use a `golang:1.27.5-trixie` builder stage and run on `web-deploy-go-base` (`templates/Dockerfile.go-service`; Compose selects the source directory with `SERVICE_DIR`). The cgo services use the shared development base as their builder: media is built against libvips and carries `libvips42t64` plus `ffmpeg` in its runtime image (`media-server/Dockerfile`); speech is built against sherpa-onnx/Opus, bakes the pinned ASR/TTS models, and carries `libopus0`, `libstdc++6`, and `libgomp1` plus the sherpa shared libraries in its runtime image (`speech-server/Dockerfile`).

Development (never deployed):

7. **`web-deploy-dev-base`**: Inherits `web-deploy-ts-base` and adds the Go toolchain plus native build and test dependencies (C compiler, `pkg-config`, libvips and Opus headers, ffmpeg). Built by bootstrap from `Dockerfile.dev-base` with a fixed registry-relative name; the local image is `:latest` only and is rebuilt explicitly with `--force`. It installs `/etc/profile.d/go.sh` so login shells keep the Go paths after Debian `/etc/profile` resets `PATH`. The media and speech services use it as their cgo builder, and parent-project development containers build on it; it is never a runtime base.

Docker images are single-parent, so the development base cannot inherit both runtime bases. It inherits the app base and layers the Go toolchain on top; the Go runtime base stays minimal and toolchain-free. The Go toolchain therefore lives in exactly one place - the development base - while both runtime bases remain deployment-only. `templates/Dockerfile.go-service` also has a `golang` *builder* stage that compiles the binary; it is discarded and never part of a runtime base.

> **Optional override:** Set `APP_DEV_BASE_IMAGE` in `.env` to use a custom build base for including extra dependencies at build time. Set `APP_PROD_BASE_IMAGE` in `.env` to use a custom production image instead of the image provided by this toolkit.

## 3. Implementation: Templates & Variable Injection

We use Docker `ARG` defaults for build-time configuration and runtime environment variables for configuration:

* **Build-time** — the Dockerfile templates declare registry-relative `ARG` defaults, so a build works without any `.env` values. `IMAGE_REGISTRY` is the single prefix for every base and final image; the per-image names and their defaults live in the Dockerfile templates and `templates/.env.example`.
* **Runtime** — each long-running service loads only its own `.env.<service>` file. The one-shot seed job loads `.env.app` plus `.env.seed`; the app service never loads `.env.seed`. The shared `.env` is Compose interpolation input and is never injected wholesale; Compose forwards the few shared values a service needs (such as a service token) explicitly under `environment:`. A service therefore never receives another service's secrets or the tunnel token.
* **Container internals** — container-internal paths and service ports are fixed in `docker-compose.yml`; host paths and optional overrides are interpolated from `.env`.
* **Caddy** — reads the small set of runtime values it needs through its native `{$VAR:default}` syntax.

The authoritative list of variable names, defaults, and comments is the `.env.example` family ([`templates/.env.example`](../templates/.env.example), [`.env.app.example`](../templates/.env.app.example), [`.env.seed.example`](../templates/.env.seed.example), [`.env.media.example`](../templates/.env.media.example), [`.env.auth.example`](../templates/.env.auth.example), [`.env.speech.example`](../templates/.env.speech.example), [`.env.message.example`](../templates/.env.message.example)) plus the Dockerfile and Compose templates. This document describes the ownership and injection model, not a second copy of that list.

| Template | Configuration method |
|---|---|
| `Dockerfile.vite-go` | Docker `ARG` defaults for `IMAGE_REGISTRY`, `APP_DEV_BASE_IMAGE`, `APP_PROD_BASE_IMAGE`, `GO_IMAGE`, and `CADDY_IMAGE`; targets `web-build`, `caddy`, `server-build`, `prod` |
| `Dockerfile.ts` | Docker `ARG` defaults for `IMAGE_REGISTRY`, `APP_DEV_BASE_IMAGE`, `APP_PROD_BASE_IMAGE`, and `CADDY_IMAGE`; targets `build`, `caddy`, `prod`; Node parents set `APP_PROD_BASE_IMAGE=web-deploy-ts-base:latest` because Compose defaults to the Go prod base |
| `Dockerfile.go-service` | Docker `ARG` defaults for the registry prefix, builder image, and main package |
| `.dockerignore` | Static exclusion list |
| `docker-compose.yml` | Build args from `.env`, app-service contract commands (`/app/start`, `/app/healthcheck`, `/app/seed`), per-service `env_file`, explicit shared `environment:` values, and volume/port interpolation |
| `Caddyfile` | Caddy native `{$VAR:default}` for the domain, ports, and upload cap; shared `(app_proxy)` snippet and `import /etc/caddy/Caddyfile.app` (parent-owned route policy) |

The root `Dockerfile` selection and `Caddyfile.app` are parent-owned. See
[App Service Contract](app-service-contract.md) for the parent/toolkit interface,
template catalog, selection, and adoption notes.

> **Why `env_file` for service config:** application-level configuration (app credentials, app name, service tuning) varies per project. Listing each variable individually in `docker-compose.yml` would require editing the template every time a project adds one; with a per-service `env_file`, adding it to the right file is enough. Shared values that more than one service needs are the exception: they live once in `.env` and are forwarded explicitly. Container-internal paths stay explicit because they must always resolve inside the mounted volumes.

### Deployment Identity

The deployment name derivation, its `.env` persistence, the design assumptions, and the namespacing rules live in [deployment-identity.md](deployment-identity.md).

`IMAGE_REGISTRY` prefixes both the base images and the final deployment-scoped service images. Set it in `.env` (or export it) before deploying; Compose uses the same value for the `args:` and `image:` fields:

```bash
# .env
IMAGE_REGISTRY=ghcr.io/myorg
```

```bash
./deploy.sh
```

Passing `--build-arg IMAGE_REGISTRY=...` only changes the Dockerfile `ARG`; it does not change the `image:` tag. Defaults to `local` for locally-built images.

Direct Compose commands require the `DEPLOYMENT_NAME` written by `deploy.sh`; see [Direct Compose commands](deployment-identity.md#direct-compose-commands).

Individual build bases can be overridden independently via `.env`.
`APP_DEV_BASE_IMAGE` and `APP_PROD_BASE_IMAGE` are **registry-relative names**;
`IMAGE_REGISTRY` is always prefixed by the Dockerfile. `GO_IMAGE` and
`CADDY_IMAGE` are full image references. The example file owns the available
names and their defaults:

```env
# .env — use a different build base in the same registry
APP_DEV_BASE_IMAGE=my-build-base:latest

# full image references for Go builds and the Caddy image target
GO_IMAGE=golang:1.27.5-trixie
CADDY_IMAGE=caddy:2.11.9-alpine

# or point at a different registry namespace
IMAGE_REGISTRY=ghcr.io/myorg
```

Because `docker-compose.yml` declares the app/caddy bases as build args
referencing `${VAR:-default}`, Docker Compose resolves them from `.env`
automatically — no script changes needed.

## 4. Network Architecture

The Cloudflare Tunnel provides an encrypted channel from the Cloudflare edge to your server. Caddy receives plain HTTP from the tunnel on port 80.

**Traffic flow:**

```
User (203.0.113.42)
  → Cloudflare Edge (TLS termination, sets CF-Connecting-IP: 203.0.113.42)
  → Cloudflare Tunnel (encrypted)
  → cloudflared → Caddy (HTTP on :80)
  → app (HTTP on APP_SERVER_PORT, default :3000, sees CF-Connecting-IP: 203.0.113.42)
```

Client-IP handling (which headers are trusted, and by which service) is documented in [client-ip.md](client-ip.md). The app sees the real client IP from `CF-Connecting-IP`; `X-Forwarded-For` is never trusted.

Which routes are edge-public, capability-gated, or backend-only — and why — is
owned by the [Service Exposure Model](service-exposure.md). Network topology
and routing here; exposure decisions there.

## 5. Deployment Interface

The `web-deploy-env` submodule acts as a toolkit for your project:

* **`scripts/bootstrap.sh`**: The master orchestrator. It initializes env files and data directories, builds base images, symlinks (default) or copies (`--copy`) the shared toolkit templates and utility scripts, preserves an existing parent-selected `Dockerfile`, and never manages `Caddyfile.app`.
* **`scripts/deploy.sh`**: Symlinked to the project root. Handles the standardized multi-stage build and container orchestration.
* **`scripts/backup.sh`**: Symlinked to the project root. Handles disaster recovery by snapshotting the data directories for the data-owning services present in the current Compose model (the template defines app, media, auth, speech, and message), with automatic rotation and integrity verification.
* **`scripts/restore.sh`**: Symlinked to the project root. Restores a same-shape backup into the configured data directories after checking that services are stopped and the targets are empty.

## 6. Maintenance Workflow

To keep environments synchronized:

* **New Dependency?** Add it to the project's own manifest and lockfile; the selected Dockerfile template installs it. If the build itself must change, select another toolkit template or own the root `Dockerfile`, and override `APP_DEV_BASE_IMAGE`/`APP_PROD_BASE_IMAGE` (registry-relative) or `GO_IMAGE`/`CADDY_IMAGE` (full image references) as needed.
* **Configuration Update?** Edit your local `.env` (and the per-service files) with new credentials or domain settings. `bootstrap.sh` never overwrites or merges env files; rerun it only to refresh templates or generate a missing secret.
* **Upgrade Infrastructure?** Update the `web-deploy-env` submodule. Rerunning `bootstrap.sh` refreshes symlinked templates and scripts to the latest standard defined in the submodule. Copied templates (`--copy`) are project-owned and are not overwritten without `--force`.
