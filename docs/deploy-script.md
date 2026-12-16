# Deploy Script Walkthrough

The `deploy.sh` script orchestrates the multi-stage Docker build, one-shot account initialization, and service startup. It is symlinked to the project root by `bootstrap.sh`, which also creates `.env` from `templates/.env.example` when absent. Required values (`DOMAIN`, `TUNNEL_TOKEN`) start empty and must be set before deploy.

Every Compose call uses one pinned array: `-p "$DEPLOYMENT_NAME"`, absolute `-f`, `--project-directory`, and `--env-file`. `-p` is the single project identity; `COMPOSE_PROJECT_NAME` is not exported.

Direct Compose commands work after `deploy.sh` has written `DEPLOYMENT_NAME` to `.env`; see [Deployment identity](deployment-identity.md#direct-compose-commands).

## Stages

| # | Stage | Lines | What It Does |
|---|-------|-------|--------------|
| 1 | Env Validation | early | Checks `DOMAIN` and `TUNNEL_TOKEN` are set and not known example placeholders |
| 2 | Deployment Identity | early | Derives `<directory-slug>-<domain-slug>-<hash8>` and writes `DEPLOYMENT_NAME` to `.env` |
| 3 | Compose Detection | early | Verifies Docker daemon + requires the `docker compose` v2 plugin |
| 4 | Build | mid | Runs `docker compose build` (supports `--pull`, `--no-cache`; skipped with `--skip-build`) |
| 5 | Auth + Media + Speech + Seed | mid | When the model has a `seed` service: starts `auth`, `media`, and `speech` with `up -d --wait --wait-timeout 300`, then runs `docker compose --profile seed run --rm seed`. A seed failure stops the new app release; a previously running release keeps serving |
| 6 | Start Services | mid | Runs `docker compose up -d` for the long-running services |
| 7 | Health Check | late | Polls `docker compose ps --all` for up to 300 seconds; healthchecked services must be `healthy`, others `running`; a stopped or exited service fails the wait; prints diagnostics on failure |
| 8 | Summary | end | Prints success or exits non-zero with troubleshooting hints |

## Options

| Flag | Effect |
|------|--------|
| `--skip-build` | Skip Docker build, restart existing images. When the `seed` service is present, the image must already contain `dist/scripts/seed.js`; rebuild without this flag after adding the seed entrypoint |
| `--pull` | Pull newer base images before build |
| `--no-cache` | Build without Docker cache |
| `-h`, `--help` | Show usage and exit |

## Stage Details

### 1. Env Validation
Required variables: `DOMAIN`, `TUNNEL_TOKEN`. If either is missing or still a known example placeholder, the script exits with a warning listing which variables are unusable. They live in `.env` at the project root, which `bootstrap.sh` creates from the example on first run; they are empty until set.

> Environment files are split by ownership: Compose reads `.env` for interpolation, and each long-running service loads only its own file (`.env.app`, `.env.media`, `.env.auth`, or `.env.speech`; see `env_file` in `docker-compose.yml`). The one-shot seed job also loads `.env.seed`; the app service never does. Shared values that more than one service needs are forwarded explicitly under `environment:`. Application-level vars belong in `.env.app` and need no compose changes; service-only secrets and settings live in their own files. A shell export is not forwarded to a service's `env_file`; set a secret in the file that owns it. Auth signing keys are generated under `data/auth/keys`, not supplied as an env secret. See the Configuration section of the README.

### 2. Deployment Identity
`deploy.sh` derives the deployment name from the project directory basename and `DOMAIN`, writes it to `.env` as `DEPLOYMENT_NAME`, and exports it for the Compose commands in this run. The stored value lets later `docker compose` commands from any host shell target the same project. See [Deployment identity](deployment-identity.md).

### 3. Compose Detection
Requires the Docker Compose v2 plugin (`docker compose`). The standalone Python `docker-compose` v1 tool is not supported. If the plugin is missing, the script exits with an install prompt.

### 4. Build
Runs `docker compose build --build-arg BUILDKIT_INLINE_CACHE=1`. The `BUILDKIT_INLINE_CACHE=1` arg embeds cache metadata into the image for faster subsequent builds. Pass `--skip-build` to reuse existing images (useful after config changes or crashes), but only after an image built with the current `seed` entrypoint exists; an older image has no `dist/scripts/seed.js` and the seed stage will fail. Use `--pull` after base-image/security updates.

### 5. Auth + Media + Speech + Seed
When `docker compose --profile seed config --services` includes `seed`, `deploy.sh` starts `auth`, `media`, and `speech` and waits for their healthchecks, then runs the one-shot seed service with `run --rm`. The seed uses the app image and reuses the app's reconciliation code to register the first-party auth client, create or enforce the env-configured account, write its app-owned role, fetch the media- and speech-owned capability contracts, register missing purposes (including `speech_phrases` when the speech contract exposes it), verify the configured interrupt phrase profile, and union this app plus configured clients into the minter sets. It exits before the new app release starts; a non-zero exit stops the deploy (fail closed) and leaves any previously running release serving. Projects that removed the `seed` service skip this stage and keep the old `up -d` flow.

The template ships the `seed` service because the starter app defines `build:seed`. A downstream app without a seed entrypoint must remove the service from `docker-compose.yml`; the Dockerfile's `build:seed --if-present` still produces an empty `dist/`, but `deploy.sh` runs the service whenever it is present, so leaving it in place fails the deploy at `node dist/scripts/seed.js`.

### 6. Start Services
Runs `docker compose up -d`. With the provided compose template, `app` waits for `auth` to be healthy; `caddy` waits for `app` to be healthy and for `media`, `auth`, and `speech` to be started; and `tunnel` waits for `caddy` to be healthy. A parent project that copies and edits the compose file can change that order or add/remove services. Direct `docker compose up` bypasses the seed stage, so use `deploy.sh` for a production start.

### 7. Health Check
The script polls `docker compose ps --all --format` for up to 300 seconds. `--all` is deliberate: without it Compose omits stopped containers, so a service that crashes immediately would disappear from the check and the wait could report success with a dead service. Services that define a healthcheck must reach `healthy`; services without one (for example the third-party `cloudflared` tunnel) only need to be `running`. Anything still starting, unhealthy, or not running (including `created` and `exited`) at the timeout is reported and causes a non-zero exit.

Run one-shot jobs with `docker compose run --rm` before the health wait. A completed job left in the project is a stopped container and will correctly fail the wait; it is not a long-running service. Internal healthchecks must not be exposed on the public domain.

The shared helper is [`scripts/lib/health.sh`](../scripts/lib/health.sh); `deploy.sh` and `agent-dev-env`'s `remote-dev.sh` use it so both stacks apply the same rule.

### 8. Summary
- **All services ready** → "Deployment complete."
- **Some services not ready** → "Deployment finished but some services are not healthy/running." The script prints `docker compose ps --all` (including stopped containers) and a hint to check `docker compose logs <service>`.

## Down

`down.sh` loads `.env` and uses the `DEPLOYMENT_NAME` written by `deploy.sh`. On a fresh checkout it derives the same name from the project directory and `DOMAIN`, so it stops the same deployment from any host shell. Data directories and backups are untouched.

## Restore

`restore.sh` restores a backup created by `backup.sh` (newest by default, or an explicit file). It requires Docker (to prove the deployment is stopped), requires the `.sha256` checksum and verifies it, refuses to run while containers for `DEPLOYMENT_NAME` are running, and requires the configured data directories to be absent or empty. After extracting, it runs `PRAGMA integrity_check` on each restored SQLite database when `sqlite3` is available. It only moves data: stop the deployment with `./down.sh`, move the old data aside, run `./restore.sh`, then `./deploy.sh`. See [Backup & Restore](backup-restore.md).

## Exit Codes

| Code | Meaning |
|------|---------|
| 0 | All services ready (healthchecks passing; services without a healthcheck running) |
| 1 | Unknown argument, missing env vars, Docker/daemon unavailable, Compose v2 plugin missing, missing data directories, a failed seed job, or services not ready after the health-check timeout |

## Common Failure Modes

| Symptom | Likely Cause | Fix |
|---------|--------------|-----|
| `Required environment variable 'X' is not set` | Missing `.env` or variable | Add to `.env` at project root |
| `Docker Compose v2 plugin not found` | Compose v2 plugin not installed | Install the `docker compose` plugin |
| Tunnel shows `Connected` but site returns 502 | Caddy not running or health check failing | `docker compose logs caddy` |
| Redirect loop (too many redirects) | Caddyfile uses `{$DOMAIN}` instead of `http://{$DOMAIN}` | Run `bootstrap.sh` to refresh the template |
| Build fails on `npm ci` | Network issue or package lock conflict | Check network, try `npm ci` locally first |
