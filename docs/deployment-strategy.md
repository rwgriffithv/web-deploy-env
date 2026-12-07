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

1. **`web-deploy-ts-base`**: The TypeScript/Node webapp runtime (OS, Node.js, UID 1000 `developer`). Built by bootstrap from `Dockerfile.ts-base`.
2. **`project-repo` (build stage `dev-base`)**: Inherits from `web-deploy-ts-base`. Installs project dependencies and runs the build. Does **not** include agent/dev tooling.
3. **`project-repo` (prod stage)**: Copies only the build artifacts from `dev-base` into a fresh `web-deploy-ts-base` layer for the smallest possible production image and framework for extensibility.
4. **`web-deploy-go-base`**: The Go backend service runtime: Debian slim + CA certificates + UID 1000 `developer`, with **no Node.js and no Go toolchain**. Built by bootstrap from `Dockerfile.go-base`.
5. **Go service image**: A `golang` builder stage compiles each service binary. The auth service is static and runs on `web-deploy-go-base` (`templates/Dockerfile.go`); the media service is built with cgo against libvips and carries `libvips42` in its runtime image (`media-server/Dockerfile`).

Development (never deployed):

6. **`web-deploy-dev-base`**: Inherits `web-deploy-ts-base` and adds the Go toolchain plus native build dependencies (C compiler, `pkg-config`, libvips headers). Built by bootstrap from `Dockerfile.dev-base`. Parent-project development containers build on it.

Docker images are single-parent, so the development base cannot inherit both runtime bases. It inherits the webapp base and layers the Go toolchain on top; the Go runtime base stays minimal and toolchain-free. The Go toolchain therefore lives in exactly one place - the development base - while both runtime bases remain deployment-only.

> **Optional override:** Set `DEV_BASE_IMAGE` in `.env` to use a custom build base for including extra dependencies at build time. Set `PROD_BASE_IMAGE` in `.env` to use a custom production image instead of the image provided by this toolkit.

## 3. Implementation: Templates & Variable Injection

We use Docker `ARG` defaults for build-time configuration and runtime environment variables for configuration:

* **Dockerfile ARGs** — The `templates/Dockerfile.ts` is a static file symlinked to the project root `Dockerfile`. It declares `DEV_BASE_IMAGE` and `PROD_BASE_IMAGE` as `ARG`s with defaults, avoiding any template processing step.
* **Runtime environment variables** — The `webapp` service loads `.env` + `.env.app`; the `media` service loads `.env` + `.env.media`; the `auth` service loads `.env` + `.env.auth`, keeping each service's secrets out of the others. Container-internal paths (`DATABASE_URL`, `MEDIA_DATA_DIR`, `MEDIA_DB_PATH`, `MEDIA_TUS_DIR`, `AUTH_DATA_DIR`, `AUTH_DB_PATH`) are set as fixed `environment:` entries in docker-compose.yml. Host-side locations come from `HOST_APP_DATA_DIR`, `HOST_MEDIA_DATA_DIR`, and `HOST_AUTH_DATA_DIR`, which are interpolated into the volume mounts. `DOMAIN` and `TUNNEL_TOKEN` are used directly in the compose file for interpolation (e.g., `${DOMAIN}` in `Caddyfile`).

| Template | Configuration Method | Variables |
|---|---|---|
| `Dockerfile.ts` | Docker `ARG` defaults in template | `DEV_BASE_IMAGE`, `PROD_BASE_IMAGE` (both default to `${IMAGE_REGISTRY}/web-deploy-ts-base:latest`) |
| `Dockerfile.go` | Docker `ARG` defaults in template | `IMAGE_REGISTRY`, `GO_IMAGE` (builder), `MAIN_PACKAGE` (default `./cmd/server`); runtime is `${IMAGE_REGISTRY}/web-deploy-go-base:latest` |
| `.dockerignore` | Static exclusion list | — |
| `docker-compose.yml` | Build args (from `.env`) + `env_file` + fixed `environment:` paths + volume interpolation | `DEV_BASE_IMAGE`, `PROD_BASE_IMAGE` (build); `DATABASE_URL`, `MEDIA_*`, `AUTH_*` (container paths); `HOST_APP_DATA_DIR`, `HOST_MEDIA_DATA_DIR`, `HOST_AUTH_DATA_DIR` (host mounts); all `.env` vars forwarded via `env_file` |
| `Caddyfile` | Caddy native `{$DOMAIN}` | `DOMAIN` |

> **Why `env_file` instead of listing vars in `environment:`:** Application-level configuration (admin credentials, app name) varies per project. Listing each var individually in `docker-compose.yml` would require updating the template every time a project adds a new env var. With `env_file` (`.env` plus the per-service file), the template never needs to change — just add the var to the right file and it's available in the container. Container-internal paths (`DATABASE_URL`, `MEDIA_*`, `AUTH_*`) stay explicit because they must always resolve inside the mounted volumes; host locations are the `HOST_*_DATA_DIR` interpolations.

The `IMAGE_REGISTRY` ARG controls the registry prefix for all base images. Override at build time or in `.env`:

```bash
docker compose build --build-arg IMAGE_REGISTRY=ghcr.io/myorg
```

Defaults to `local` (for locally-built images). When set, the base image references resolve under that registry.

Individual base images can be overridden independently via `.env`:

```env
# .env — override the build base for the dev stage
DEV_BASE_IMAGE=local/my-build-base:latest
```

Because `docker-compose.yml` declares these as build args referencing `${VAR:-default}`, Docker Compose resolves them from `.env` automatically — no script changes needed.

## 4. Network Architecture

The Cloudflare Tunnel provides an encrypted channel from the Cloudflare edge to your server. Caddy receives plain HTTP from the tunnel on port 80.

**Traffic flow:**

```
User (203.0.113.42)
  → Cloudflare Edge (TLS termination, sets CF-Connecting-IP: 203.0.113.42)
  → Cloudflare Tunnel (encrypted)
  → cloudflared → Caddy (HTTP on :80)
  → webapp (HTTP on :3000, sees CF-Connecting-IP: 203.0.113.42)
```

Client-IP handling (which headers are trusted, and by which service) is documented in [client-ip.md](client-ip.md). The webapp sees the real client IP from `CF-Connecting-IP`; `X-Forwarded-For` is never trusted.

## 5. Deployment Interface

The `web-deploy-env` submodule acts as a toolkit for your project:

* **`scripts/bootstrap.sh`**: The master orchestrator. It generates infrastructure files and creates symlinks for configuration and utility scripts.
* **`scripts/deploy.sh`**: Symlinked to the project root. Handles the standardized multi-stage build and container orchestration.
* **`scripts/backup.sh`**: Symlinked to the project root. Handles disaster recovery by snapshotting the app data and media storage, with automatic rotation and integrity verification.

## 6. Maintenance Workflow

To keep environments synchronized:

* **New Dependency?** Update your project's Dockerfile logic within the `dev-base` stage.
* **Configuration Update?** Update your local `.env` file with new credentials or domain settings, then rerun `./web-deploy-env/scripts/bootstrap.sh`.
* **Upgrade Infrastructure?** Update the `web-deploy-env` submodule. Rerunning `bootstrap.sh` will refresh the symlinked templates and scripts to the latest standard defined in the submodule.
