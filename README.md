# Web Deployment Environment

A version-controlled **infrastructure deployment toolkit** designed to be included as a **Git submodule** in web projects.

Rather than duplicating Docker configurations, Caddyfile reverse-proxy rules, and deployment scripts across multiple websites, `web-deploy-env` provides a centralized foundation for production-ready deployments.

The result is a consistent, secure, and easily maintainable deployment stack that evolves independently of the applications it hosts.

---

## Architecture

### Service Architecture

Four Docker services connected over two isolated networks:

```
                    Cloudflare Edge
                          |
                    Cloudflare Tunnel
                          |
                    ┌─────┘
              [frontend network]
                    |
          Caddy (security gateway — reverse proxy, security headers)
                    |
              [backend network] (internal, no internet)
                    |
          ┌─────────┴─────────┐
     webapp (:3000)      media (:8081)
          |                   |
   SQLite (prod.db)    SQLite (media.db) + media files
```

| Service | Image | Networks | Purpose |
|---------|-------|----------|---------|
| **tunnel** | `cloudflare/cloudflared:2026.12.0` | frontend only | Outbound-only connection to Cloudflare edge |
| **caddy** | `caddy:2.11.9-alpine` | frontend + backend | Security gateway — reverse proxy, security headers, network isolation |
| **webapp** | Build from `Dockerfile` | backend only | Application server (Next.js on :3000), isolated from internet |
| **media** | Build from `media-server/Dockerfile` | backend only | Media storage, image derivatives, tus uploads, signed private reads |

The **frontend** network has external access (for tunnel outbound). The **backend** network is `internal: true` — the webapp and media service have no internet connectivity, only caddy can reach them.

Caddy publishes **no host ports**: the Cloudflare Tunnel is the sole ingress. For local development, run your application's dev server outside the Docker stack; the Dockerized stack is reached through the tunnel hostname.

### Container Hardening

Every service in the compose template runs with:

- `no-new-privileges` and `cap_drop: ALL` (`caddy` keeps only `NET_BIND_SERVICE` to bind :80)
- no published host ports (tunnel-only ingress)
- `webapp` and `media` on a read-only root filesystem, with `tmpfs` for `/tmp` (and `/app/.next/cache` for the webapp)

Persistent data is bind-mounted from `${HOST_APP_DATA_DIR:-./data}` (webapp) and `${HOST_MEDIA_DATA_DIR:-./media}` (media service), owned by UID/GID 1000. `bootstrap.sh` sets that ownership; if your host user is not UID 1000 it prints the `sudo chown` command to run.

### Caddy's Role — Security Gateway, Not TLS Terminator

Caddy sits between the Cloudflare Tunnel and the application as a **security gateway**. It does not terminate TLS — Cloudflare handles that at the edge. Instead, Caddy provides defense-in-depth:

- **Network isolation** — The webapp is locked on the `backend` network (no internet access). Caddy bridges `frontend` and `backend`, so the tunnel can only reach the webapp through Caddy.
- **Security headers** — HSTS, CSP, X-Frame-Options, and others are injected at the proxy layer. Done here, they work regardless of what the application framework does.
- **Future flexibility** — The same setup works with any reverse proxy or CDN without application changes.

A typical project using this submodule looks like this:

```text
parent-project/
├── .dockerignore           # Symlinked from submodule (reduces build context)
├── Dockerfile              # Symlinked from submodule (multi-stage build)
├── data/                   # HOST_APP_DATA_DIR: webapp volume (./data:/app/data)
│   └── sqlite/             # Web app SQLite database
├── media/                  # HOST_MEDIA_DATA_DIR: media volume (./media:/app/media)
│   ├── db/                 # Media metadata SQLite database
│   ├── originals/          # Uploaded originals
│   └── derivatives/        # Generated image variants
├── backups/                # Backup snapshots (outside Docker volume)
├── .env                    # Compose interpolation + service env files (.env.app, .env.media)
├── docker-compose.yml      # Symlinked from submodule
├── Caddyfile               # Symlinked from submodule
├── deploy.sh               # Symlinked utility
├── down.sh                 # Symlinked utility
├── backup.sh               # Symlinked utility
│
└── web-deploy-env/         # Git submodule
    ├── templates/          # Source templates (Caddy, Docker, etc.)
    ├── scripts/            # Orchestration logic
    └── docs/               # Architecture & setup guides
```

### Caddy Configuration

The template `Caddyfile` (at project root, symlinked from `templates/Caddyfile`) configures:

| Setting | Value |
|---------|-------|
| TLS | None — Cloudflare terminates TLS at the edge. Traffic arrives at Caddy over HTTP through the tunnel. |
| Reverse proxy | `webapp:3000`; `/media/*` routes to `media:8081` (see [docs/media-server.md](docs/media-server.md)) |
| Client IP forwarding | Passes `CF-Connecting-IP` and `X-Forwarded-For` through to the app (see below) |
| Compression | `gzip` (skipped for media responses) |
| HSTS | `max-age=31536000; includeSubDomains; preload` |
| X-Content-Type-Options | `nosniff` |
| X-Frame-Options | `DENY` |
| Referrer-Policy | `strict-origin-when-cross-origin` |
| Permissions-Policy | `camera=(), microphone=(), geolocation=()` |
| CSP | See `templates/Caddyfile` (allows required Google Fonts/image/media sources used by starter apps; tighten per app) |

### Client IP Forwarding

Without explicit configuration, Caddy replaces proxy headers with the connecting client's IP. In this stack, the connecting client is the Cloudflare Tunnel container — a Docker-internal IP (`172.x.x.x`), not the real user. The application would see all traffic as coming from the same internal address.

The Caddyfile uses `header_up` to preserve the original headers from Cloudflare:

```
reverse_proxy webapp:3000 {
    header_up CF-Connecting-IP {http.request.header.CF-Connecting-IP}
    header_up X-Forwarded-For {http.request.header.X-Forwarded-For}
}
```

**How the headers work:**

| Header | Set by | Contains |
|--------|--------|----------|
| `CF-Connecting-IP` | Cloudflare edge | The real client IP (verified by Cloudflare, cannot be spoofed by clients) |
| `X-Forwarded-For` | Cloudflare edge | The real client IP; Caddy appends the tunnel IP, so the app sees `<real-ip>, <tunnel-ip>` |

**Accessing the client IP in your application:**

```typescript
// Next.js (App Router)
import { headers } from "next/headers";

const h = await headers();
const clientIp = h.get("cf-connecting-ip")           // preferred — verified by Cloudflare
  ?? h.get("x-forwarded-for")?.split(",")[0]?.trim() // fallback — first entry is the real IP
  ?? h.get("x-real-ip")
  ?? "127.0.0.1";
```

**Why this matters:**

- **Rate limiting** — Per-IP rate limits work correctly (each user gets their own bucket, not all sharing the tunnel IP).
- **IP banning** — Bans target the actual offending IP, not the Docker container.
- **Logging** — Server logs show real client IPs for debugging and audit trails.
- **Geo/restriction** — Applications that need geolocation or IP-based access control get accurate data.

### Health Checks

Each service has a Docker health check configured in `docker-compose.yml`:

- Caddy exposes `/healthz` **only on localhost inside the Caddy container** for Docker healthchecks.
- The public `{$DOMAIN}` site block explicitly returns 404 for `/healthz` to avoid exposing internal health endpoints via Cloudflare Tunnel.
- The webapp `/api/health` endpoint is an app route; keep it minimal (status only) and only expose publicly if you intentionally need external monitoring.

| Service | Test | Interval | Retries | Start Period |
|---------|------|----------|---------|-------------|
| **webapp** | Node check: `GET http://localhost:3000/api/health` → expect 200 | 30s | 3 | 15s |
| **media** | Node check: `GET http://localhost:8081/healthz` → expect 200 | 30s | 3 | 15s |
| **caddy** | `wget --spider http://localhost:80/healthz` (Caddy local health endpoint) | 30s | 3 | 10s |

Check health status at any time:

```bash
docker compose ps                    # See overall status
docker inspect --format='{{json .State.Health}}' $(docker compose ps -q webapp)  # JSON health details
docker compose logs webapp           # Review application logs
```

The deploy script also waits briefly and reports unhealthy services with a non-zero exit code.

**Security note:** do not add debug/metrics endpoints to the public Caddy site. If external monitoring is required, prefer a separate authenticated endpoint, Cloudflare health checks to a dedicated non-sensitive path, or an internal-only listener.

---

## What This Repository Provides

| Component | Purpose |
| --- | --- |
| **Configuration** | Setup the host with dependencies and bootstrap project configs. |
| **Templates** | Standardized `Caddyfile`, `docker-compose.yml`, `Dockerfile`, and `.dockerignore`. |
| **Media service** | Shared media file server (`media-server/`): content-addressed storage, image derivatives, tus uploads, signed private reads. |
| **Deployment** | Multi-stage build and container orchestration logic. |
| **Backup** | Automated snapshots with rotation and integrity verification. |

Because these components live in a shared repository, improvements can be rolled out across multiple projects simply by updating the Git submodule.

---

## Installing into a Project

Add the submodule to your repository:

```bash
git submodule add <repository-url> web-deploy-env
git submodule update --init --recursive
```

### 1. Configuration

Configuration is split across three files, all created by `bootstrap.sh` (mode 600):

| File | Loaded by | Contents |
|---|---|---|
| `.env` | Compose interpolation + both services | `DOMAIN`, `TUNNEL_TOKEN`, `HOST_*_DIR`, `MEDIA_API_TOKEN`, `MEDIA_MAX_UPLOAD_MB` |
| `.env.app` | `webapp` only | admin credentials, `SESSION_SECRET`, `APP_NAME`, upload-grant limits |
| `.env.media` | `media` only | `MEDIA_SIGNING_SECRET`, image/private-media tuning |

Examples live in [`templates/.env.example`](templates/.env.example), [`templates/.env.app.example`](templates/.env.app.example), and [`templates/.env.media.example`](templates/.env.media.example).

**Convention:** required values are uncommented; optional values are commented out with their default noted; generated secrets are created by `bootstrap.sh` when missing. The same convention applies to the parent project's `.env.example`.

Required variables:

```text
DOMAIN=yourdomain.com
TUNNEL_TOKEN=your_cloudflare_tunnel_token
```

Application variables (admin credentials, etc.) belong in `.env.app`; the parent project's `.env.example` documents them.

`bootstrap.sh` generates `SESSION_SECRET`, `MEDIA_API_TOKEN`, and `MEDIA_SIGNING_SECRET` if they are missing. Media behavior is described in [docs/media-server.md](docs/media-server.md) (API, storage layout, private-media model, limits).

Application variables can be added and forwarded to the container via `env_file` without touching `docker-compose.yml`.

> **How it works:** `docker-compose.yml` declares `env_file` for both services: `webapp` loads `.env` + `.env.app`, while `media` loads `.env` + `.env.media`. Container-internal paths (`DATABASE_URL`, `MEDIA_DATA_DIR`, `MEDIA_DB_PATH`, `MEDIA_TUS_DIR`) are fixed in the compose file. Host-side locations are controlled by `HOST_APP_DATA_DIR` (default `./data`, mounted into the webapp) and `HOST_MEDIA_DATA_DIR` (default `./media`, mounted into the media service), which are interpolated into the volume mounts. Note that Docker Compose gives `environment:` precedence over `env_file`, so setting `DATABASE_URL` in `.env` does not override the container's value.

`bootstrap.sh` runs `chown -R 1000:1000` on those host directories, so it refuses paths outside the project root unless `ALLOW_EXTERNAL_DATA_DIRS=true` is set (for data on a separate volume).

### 2. Cloudflare Setup

Before deploying, you need to configure Cloudflare:

1. [Create a tunnel](docs/cloudflare-setup.md#1-create-a-tunnel) and copy the tunnel token.
2. Point the tunnel's public hostname to `http://caddy:80`.

See [docs/cloudflare-setup.md](docs/cloudflare-setup.md) for detailed instructions.

### 3. Setup and Bootstrap

Run these two scripts in order **on the host machine** (not inside a devcontainer):

```bash
./web-deploy-env/scripts/setup-host.sh
./web-deploy-env/scripts/bootstrap.sh
```

Both scripts are idempotent — running them multiple times is safe.

#### `setup-host.sh`

| Step | Action |
|------|--------|
| 1 | **OS check** — Requires Debian or Ubuntu |
| 2 | **Verify Docker** — Checks `docker` is installed; exits if missing |
| 3 | **Cache images** — Pre-pulls `caddy:2.11.9-alpine` and `cloudflare/cloudflared:2026.12.0` for faster deploys |

#### `bootstrap.sh`

| Step | Action |
|------|--------|
| 1 | **Path validation** — Ensures script is run from the parent repo, not the submodule |
| 2 | **Build default base image** — Builds `web-deploy-base:latest` from `Dockerfile.base` (skips if already exists, unless `--force`) |
| 3 | **Create `data/` directories** — Ensures `HOST_APP_DATA_DIR/sqlite` and `HOST_MEDIA_DATA_DIR` exist and are owned by UID/GID 1000 |
| 4 | **Generate secrets** — Adds `SESSION_SECRET` (`.env.app`), `MEDIA_API_TOKEN` (`.env`) and `MEDIA_SIGNING_SECRET` (`.env.media`) if missing (idempotent) |
| 5 | **Symlink infrastructure templates** — Links `Dockerfile`, `.dockerignore`, `docker-compose.yml`, `Caddyfile` to project root |
| 6 | **Link utility scripts** — Symlinks `deploy.sh`, `down.sh`, and `backup.sh` to project root |

> **Important:** These scripts run on the **host machine**, not inside a devcontainer.
> They install system packages, pull Docker images, build base images, and symlink
> infrastructure templates — all operations that belong on the host. If you attempt
> to run them inside a devcontainer, they will abort with a clear error message.
>
> Container initialization is handled by the project's own build and runtime
> configuration (e.g., `Dockerfile`, `docker-compose.yml`, devcontainer
> `postCreateCommand`).

### 4. Deploy

```bash
./deploy.sh
```

---

## Deployment Checklist

Before deploying, verify these items:

1. **DOMAIN** and **TUNNEL_TOKEN** are set in `.env`
2. **Ports 80** is not in use on the host
3. **Docker Compose** is available (`docker compose version`)
4. **Base images** are built (run `bootstrap.sh` if not)
5. **Cloudflare tunnel** is created and pointing to `caddy:80` (HTTP)
6. **DNS** resolves the domain to Cloudflare (nameservers or proxied DNS)
7. **Backup** of existing data has been created (`./backup.sh`)

---

## Operation

Day-to-day commands for managing the deployment:

```bash
# View all service statuses
docker compose ps

# Follow all logs
docker compose logs -f

# Follow logs for a specific service
docker compose logs -f caddy

# Check health status
docker compose ps --format 'table {{.Name}}\t{{.Status}}\t{{.Health}}'

# Execute a command inside a running container
docker compose exec webapp ls /app/data

# Restart a single service
docker compose restart caddy

# Rebuild and restart a single service
docker compose build --no-cache webapp && docker compose up -d webapp

# Stop all services
docker compose down

# Stop all services and remove volumes (destructive)
docker compose down -v
```

### Running Commands Inside the Container

The production image includes Node.js and your application's installed dependencies. Use `docker compose run` to execute one-off commands or scripts inside the container, with full access to the mounted database volume:

```bash
# Run an ad-hoc Node.js command
docker compose run --rm webapp node -e "
  const db = require('better-sqlite3')('/app/data/sqlite/prod.db');
  const row = db.prepare('SELECT COUNT(*) as count FROM users').get();
  console.log('User count:', row.count);
"

# Run a local script by mounting it at runtime (no need to rebuild the image)
docker compose run --rm \
  -v "$(pwd)/path/to/script.ts:/tmp/script.ts" \
  webapp npx tsx /tmp/script.ts
```

`docker compose run` creates a temporary container linked to the same networks and volumes as the service. The `--rm` flag cleans it up automatically. The working directory is `/app`, and `node_modules` is available at `/app/node_modules`.

---

## Maintenance Workflow

The deployment environment acts as a "Toolkit" that projects consume to remain up to date.

### Updating Infrastructure

When you improve the `web-deploy-env` (e.g., adding security headers to the `Caddyfile` or optimizing the `Dockerfile`), update the submodule in your project:

```bash
git submodule update --remote
./web-deploy-env/scripts/bootstrap.sh
```

This non-destructive update refreshes your infrastructure symlinks while leaving your project-specific data and `.env` configuration untouched.

### Image Version Policy

Infrastructure images (`caddy`, `cloudflare/cloudflared`) are pinned to specific version tags in `templates/docker-compose.yml`. They do not auto-update. To update them:

1. Check the latest stable tags on Docker Hub.
2. Update the tag in `templates/docker-compose.yml`.
3. Update the matching `pull_image` entries in `scripts/setup-host.sh` so the pre-cache step stays aligned.
4. Update the version table and any version references in this README/docs.
5. Run `./deploy.sh` to pull and deploy the new versions.

**Template change checklist** — whenever `templates/` changes, keep these in sync:

- `templates/docker-compose.yml` ↔ `scripts/setup-host.sh` (image tags pre-cached)
- `templates/Caddyfile` ↔ this README's **Caddy Configuration** table (CSP, security headers)
- `templates/Dockerfile` / `templates/.dockerignore` ↔ deployment architecture docs
- `media-server/` changes ↔ `docs/media-server.md` and the media env vars in `templates/.env.example`
- New/changed runtime behavior ↔ `docs/` runbooks and the parent app's maintenance notes

Run `shellcheck` on `scripts/` (CI enforces this) and `./deploy.sh` on a host before committing template changes.

### Deployment & Backups

The toolkit exposes standard commands to the project root:

* **Deploy:** `./deploy.sh` (Builds the app and starts the containers)
* **Down:** `./down.sh` (Stops the containers)
* **Backup:** `./backup.sh` (Snapshots your data volume to `./backups/`)
* **Restore:** See [docs/backup-restore.md](docs/backup-restore.md) (decompress backup, stop services, restore data, redeploy)

---

## Design Philosophy

`web-deploy-env` separates **infrastructure plumbing** from **application logic**.

* **Parent Repo:** Owns the application source code and business logic.
* **`web-deploy-env`:** Owns the "how-to-deploy" standard — ensuring that all your projects are equally secure, consistently proxied, and easily backed up.

This separation ensures that when you learn a "better way" to deploy (e.g., adding advanced rate-limiting or automated offsite backups), you update the submodule once, and every project you manage instantly gains those capabilities.

---

## Documentation

* **`docs/deployment-strategy.md`**: Architectural lineage and template injection strategy.
* **`docs/media-server.md`**: Media service API, storage layout, uploads, and private-media access.
* **`docs/cloudflare-setup.md`**: Step-by-step Cloudflare configuration guide.
* **`docs/deploy-script.md`**: Detailed walkthrough of the `deploy.sh` script stages, exit codes, and troubleshooting.
* **`docs/backup-restore.md`**: Creating backups, listing snapshots, verifying integrity, and restoring from a backup.
