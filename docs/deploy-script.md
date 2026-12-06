# Deploy Script Walkthrough

The `deploy.sh` script orchestrates the multi-stage Docker build and service startup. It is symlinked to the project root by `bootstrap.sh`.

## Stages

| # | Stage | Lines | What It Does |
|---|-------|-------|--------------|
| 1 | Env Validation | early | Checks `DOMAIN` and `TUNNEL_TOKEN` are set |
| 2 | Compose Detection | early | Verifies Docker daemon + picks `docker compose` (plugin) or `docker-compose` (standalone) |
| 3 | Build | mid | Runs `docker compose build` (supports `--pull`, `--no-cache`; skipped with `--skip-build`) |
| 4 | Start Services | mid | Runs `docker compose up -d` |
| 5 | Health Check | late | Sleeps 5s, checks service status/health and prints diagnostics on failure |
| 6 | Summary | end | Prints success or exits non-zero with troubleshooting hints |

## Options

| Flag | Effect |
|------|--------|
| `--skip-build` | Skip Docker build, restart existing images |
| `--pull` | Pull newer base images before build |
| `--no-cache` | Build without Docker cache |

## Stage Details

### 1. Env Validation
Required variables: `DOMAIN`, `TUNNEL_TOKEN`. If either is missing, the script exits with a warning listing which variables are unset. Define them in `.env` at the project root.

> Environment files are split by ownership: Compose reads `.env` for interpolation, the `webapp` loads `.env` + `.env.app`, the `media` service loads `.env` + `.env.media`, and the `auth` service loads `.env` + `.env.auth` (see `env_file` in `docker-compose.yml`). Application-level vars like `ADMIN_USERNAME` and `ADMIN_PASSWORD` belong in `.env.app` and need no compose changes; auth/media signing secrets live in their own service files. See the Configuration section of the README.

### 2. Compose Detection
Prefer `docker compose` (v2 plugin). Falls back to `docker-compose` (v1 standalone). If neither is found, exits with an install prompt.

### 3. Build
Runs `docker compose build --build-arg BUILDKIT_INLINE_CACHE=1`. The `BUILDKIT_INLINE_CACHE=1` arg embeds cache metadata into the image for faster subsequent builds. Pass `--skip-build` to reuse existing images (useful after config changes or crashes). Use `--pull` after base-image/security updates.

### 4. Start Services
Runs `docker compose up -d`. Containers start in dependency order: `webapp`, `media`, and `auth` → `caddy` → `tunnel`.

### 5. Health Check
After a 5-second settling period, the script enumerates all services and checks each for an `Up` status. Unhealthy/non-running services are flagged and cause a non-zero exit. Internal healthchecks must not be exposed on the public domain.

### 6. Summary
- **All services Up** → "Deployment complete."
- **Some services not running** → "Deployment finished but some services are not running." with a hint to run `docker compose logs <service>`.

## Exit Codes

| Code | Meaning |
|------|---------|
| 0 | All services running |
| 1 | Missing env vars, Docker Compose not found, or services started but unhealthy |

## Common Failure Modes

| Symptom | Likely Cause | Fix |
|---------|--------------|-----|
| `Required env var 'X' not set` | Missing `.env` or variable | Add to `.env` at project root |
| `Docker Compose not found` | Docker Compose not installed | Install Docker Compose v2 plugin |
| Tunnel shows `Connected` but site returns 502 | Caddy not running or health check failing | `docker compose logs caddy` |
| Redirect loop (too many redirects) | Caddyfile uses `{$DOMAIN}` instead of `http://{$DOMAIN}` | Run `bootstrap.sh` to refresh the template |
| Build fails on `npm install` | Network issue or package lock conflict | Check network, try `npm install` locally first |
