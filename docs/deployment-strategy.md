# Deployment & Environment Inheritance Strategy

This document outlines the architectural approach for maintaining parity between development and deployment environments while leveraging our modular `web-deploy-env` submodule.

## 1. Architectural Philosophy

Our platform follows a "Common Base → Agent-Enabled Dev → Project-Specific" lineage, managed through centralized templates.

* **Consistency:** Infrastructure is generated from a single source of truth, ensuring parity across all projects.
* **Maintainability:** Infrastructure logic is centralized in the submodule; updates propagate instantly to all parent repositories.
* **Efficiency:** Deployment images are automatically "stripped" of agentic bloat via multi-stage Docker builds.

## 2. The Lineage Hierarchy

1. **`web-deploy-base`**: The foundational layer (OS, Node.js, system-level libs).
2. **`project-repo` (build stage `dev-base`)**: Inherits from `web-deploy-base`. Installs project dependencies and runs the build. Does **not** include agent/dev tooling — those are reserved for the separate `agent-dev-env` image.
3. **`project-repo` (prod stage)**: Copies only the build artifacts from `dev-base` into a fresh `web-deploy-base` layer for the smallest possible production image and framework for extensibility.

> **Optional override:** Set `DEV_BASE_IMAGE` in `.env` to use a custom build base for including extra dependencies at build time. Set `PROD_BASE_IMAGE` in `.env` to use a custom production image instead of the image provided by this toolkit.

## 3. Implementation: Templates & Variable Injection

We use Docker `ARG` defaults for build-time configuration and runtime environment variables for configuration:

* **Dockerfile ARGs** — The `templates/Dockerfile` is a static file symlinked to the project root `Dockerfile`. It declares `DEV_BASE_IMAGE` and `PROD_BASE_IMAGE` as `ARG`s with defaults, avoiding any template processing step.
* **Runtime environment variables** — The `webapp` service loads `.env` + `.env.app`; the `media` service loads `.env` + `.env.media`, keeping each service's secrets out of the other. Container-internal paths (`DATABASE_URL`, `MEDIA_DATA_DIR`, `MEDIA_DB_PATH`, `MEDIA_TUS_DIR`) are set as fixed `environment:` entries in docker-compose.yml. Host-side locations come from `HOST_APP_DATA_DIR` and `HOST_MEDIA_DATA_DIR`, which are interpolated into the volume mounts. `DOMAIN` and `TUNNEL_TOKEN` are used directly in the compose file for interpolation (e.g., `${DOMAIN}` in `Caddyfile`).

| Template | Configuration Method | Variables |
|---|---|---|
| `Dockerfile` | Docker `ARG` defaults in template | `DEV_BASE_IMAGE`, `PROD_BASE_IMAGE` (both default to `${IMAGE_REGISTRY}/web-deploy-base:latest`) |
| `.dockerignore` | Static exclusion list | — |
| `docker-compose.yml` | Build args (from `.env`) + `env_file` + fixed `environment:` paths + volume interpolation | `DEV_BASE_IMAGE`, `PROD_BASE_IMAGE` (build); `DATABASE_URL`, `MEDIA_*` (container paths); `HOST_APP_DATA_DIR`, `HOST_MEDIA_DATA_DIR` (host mounts); all `.env` vars forwarded via `env_file` |
| `Caddyfile` | Caddy native `{$DOMAIN}` | `DOMAIN` |

> **Why `env_file` instead of listing vars in `environment:`:** Application-level configuration (admin credentials, session secrets, app name) varies per project. Listing each var individually in `docker-compose.yml` would require updating the template every time a project adds a new env var. With `env_file` (`.env` plus the per-service file), the template never needs to change — just add the var to the right file and it's available in the container. Container-internal paths (`DATABASE_URL`, `MEDIA_*`) stay explicit because they must always resolve inside the mounted volumes; host locations are the `HOST_APP_DATA_DIR`/`HOST_MEDIA_DATA_DIR` interpolation.

The `IMAGE_REGISTRY` ARG controls the registry prefix for all base images. Override at build time or in `.env`:

```bash
docker compose build --build-arg IMAGE_REGISTRY=ghcr.io/myorg
```

Defaults to `local` (for locally-built images). When set, both `DEV_BASE_IMAGE` and `PROD_BASE_IMAGE` resolve under that registry.

Individual base images can be overridden independently via `.env`:

```env
# .env — override the build base for the dev stage
DEV_BASE_IMAGE=local/agent-dev-env:latest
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

Caddy's `header_up` directives preserve Cloudflare's `CF-Connecting-IP` and `X-Forwarded-For` headers. Without them, the webapp would see the Docker-internal tunnel IP (`172.x.x.x`) instead of the real client IP. See the [README](../README.md#client-ip-forwarding) for details on accessing the client IP in application code.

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
