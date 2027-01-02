# Web Deployment Environment

A version-controlled **infrastructure deployment toolkit** designed to be included as a **Git submodule** in web projects.

Rather than duplicating Docker configurations, Caddyfile reverse-proxy rules, and deployment scripts across multiple websites, `web-deploy-env` provides a centralized foundation for production-ready deployments.

The result is a consistent, secure, and easily maintainable deployment toolkit that evolves independently of the applications it hosts.

## Used in Practice

This is a general-purpose deployment toolkit, not a component of any single
application. Consuming projects include it as a Git submodule and validate
their own complete host setup, bootstrap, deployment, and teardown flows
independently; this repository does not define or reference a specific parent
project.

---

## Quick Start

From the project root, with this repository present as `web-deploy-env/`:

```bash
./web-deploy-env/scripts/setup-host.sh
./web-deploy-env/scripts/bootstrap.sh
# bootstrap created .env, .env.app, .env.seed and env files for selected optional services (auth/app/seed are core; media/message/speech are optional and may be empty/core-only). Starter root selects all optional services.
# Set DOMAIN and TUNNEL_TOKEN in .env, then create the tunnel (docs/cloudflare-setup.md)
./deploy.sh   # validates .state/compose, derives identity, builds/starts active services, always runs the seed job, reconciles the host backup timer
```

See [Installing into a Project](#installing-into-a-project) for configuration,
[Cloudflare setup](docs/cloudflare-setup.md) for the tunnel, and
[Deployment identity](docs/deployment-identity.md) for running multiple
deployments on one host.

---

## Architecture

### Service Architecture

Core long-running services (`postgres`, `app`, `auth`, `caddy`, `tunnel`) plus the standardized one-shot `seed` job, with optional `media`, `message`, and `speech` services selected by the parent composition. The toolkit starter composition selects all optional services (seven long-running app/edge services plus `postgres` and `seed`); an empty optional selection is core-only. Services connect over three isolated networks:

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
     ┌─────────┬─────────┬─────────┬─────────┬─────────┐
     app         media         auth         speech         message     ──▶ [egress network]
          |              |              |              |              |             (outbound SMTP only)
          └──────────────┴───── PostgreSQL (5 logical DBs) ─┴──────────────┘
                         media shared root: data/ + tmp/
```

PostgreSQL is the single logical-cluster owner for the active service
databases (`auth` and `app` core; `media`, `message`, and `speech` when
selected) with one login role per active DB service (`*_app`).
`docker/initdb/01-provision.sh` is the only DB/role provisioning owner driven
by the active bootstrap-rendered roles file; media files stay on the shared
media root (`data/` durable, `tmp/` scratch) only when media is selected. There
is no SQLite database or per-service database file.

| Service | Image | Networks | Purpose |
|---------|-------|----------|---------|
| **tunnel** | `cloudflare/cloudflared` (external ref owned by `deploy/service-catalog.json`; derived literal in Compose) | frontend only | Outbound-only connection to Cloudflare edge |
| **caddy** | Build from `Dockerfile` target `caddy` (pinned `CADDY_IMAGE` base owned by `deploy/service-catalog.json`; derived default in [`deploy/compose/.env.example`](deploy/compose/.env.example)) | frontend + backend | Security gateway — shared edge routes, reverse proxy, security headers, network isolation; imports parent-owned `Caddyfile.app` |
| **app** | Build from `Dockerfile` target `prod` | backend only | Application server implementing the app-service contract (`/app/start`, `/app/healthcheck`, `/app/seed`) on `APP_SERVER_PORT`; isolated from the internet |
| **media** | Build from `services/media-server/Dockerfile` (Go, cgo/libvips + libheif AV1 plugin, ffmpeg) | backend only | Optional selectable service: media storage, image/video/audio derivatives (durable workers), manifest API, active-active chunk uploads, capability-gated private reads |
| **auth** | Build from `docker/Dockerfile.go-service` with context `web-deploy-env/` and `SERVICE_DIR=services/auth-server` (Go) | backend only | Identity: accounts, sessions, access/capability JWTs, JWKS, revocation (apps own roles) |
| **speech** | Build from `services/speech-server/Dockerfile` (Go, cgo/sherpa-onnx, Opus) | backend only | Optional selectable service: speech recognition STT, detection-only phrase matching on finalized text, ASR-based interrupt detection, and Piper/VITS text-to-speech (TTS); capability-gated WebSocket and synthesis endpoints |
| **message** | Build from `docker/Dockerfile.go-service` with context `web-deploy-env/` and `SERVICE_DIR=services/message-server` (Go) | backend + egress | Optional selectable service: opaque-envelope inbox/outbox, durable groups/flat threads with bounded fan-out, send-time explicit audiences and sealed cursor pagination, recipient notification preferences, optional metadata-only notification email with double opt-in address verification, durable email job queue, and backend-only capability/service-token API; no Caddy route, no content key. `egress` carries outbound SMTP only and is not published |
| **seed** | Same as `app` (one-shot, profile `seed`, entrypoint `/app/seed`) | backend only | Standardized mandatory seed stage: first-party client registration, first-account initialization, active-service capability-contract registration, and optional active interrupt profile seed; always run by `deploy.sh` after active backend services are healthy and before the app is (re)started. No seed-omission path exists. |

Each service port is configurable in `.env`; defaults are owned by [`deploy/compose/.env.example`](deploy/compose/.env.example) (see [Configuration](#1-configuration)).

The **frontend** network has external access (for tunnel outbound). The **backend** network is `internal: true` — the app, media, auth, speech, and message services have no inbound internet exposure, and only caddy can reach them (and message has no caddy route). The **egress** network is non-internal but private to `message`: it has no published ports and no other service joins it, giving only the message SMTP worker outbound access to Gmail SMTP while all other services remain without internet egress.

Caddy publishes **no host ports**: the Cloudflare Tunnel is the sole ingress. For local development, run your application's dev server outside the Dockerized deployment; the Dockerized deployment is reached through the tunnel hostname. The shared development base and parent devcontainer provide the Node, Go, native library, PostgreSQL 17 server/client, and pinned Helm, yq, Docker CLI, and Compose plugin tools for parent-owned local stacks, browser E2E suites, and config-only Compose/K3s checks to run natively without a Docker daemon or socket. Host setup, deployment, backup, restore, image builds, and daemon-required checks remain host/CI-only.

Which routes are edge-public, capability-gated, or backend-only — and why — is
documented once in [Service Exposure Model](docs/service-exposure.md). The
service docs link to it instead of restating the taxonomy. Protection layers,
PostgreSQL-shared protection state, pod-local capacity gates, and the service
protection matrix are documented once in
[Service Protection](docs/service-protection.md); service docs own their
published route classes and error contracts.

### Multiple Deployments on One Host

Each project directory is one deployment. Compose and K3s share one identity
formula from the physical project-directory basename and effective `.env
DOMAIN`. Compose `deploy.sh` is the only Compose script that derives that
identity, persists `.env DEPLOYMENT_NAME`, and reconciles the per-deployment
host backup timer; K3s `k3s/bootstrap.sh` persists the cache and other K3s
scripts recompute identity read-only. Compose project, networks, containers,
and images do not collide with another deployment on the same host. Each
deployment is a separate trust domain; within one deployment, auth clients and
service-local scoping are not a security boundary between mutually untrusted
applications. See [Deployment identity](docs/deployment-identity.md#trust-domain)
for the derivation, aliasing, namespacing, identity-change lifecycle, and
direct-Compose-command contract. For the step-by-step procedure (second
checkout, env copy, registry prefix, second tunnel, isolation checks), see
[Multiple deployments on one host](docs/host-multi-deployment.md).

### Container Hardening

Every service in the compose template runs with:

- `no-new-privileges` and `cap_drop: ALL` (`caddy` keeps only `NET_BIND_SERVICE` to bind :80)
- no published host ports (tunnel-only ingress)
- every active service (`app`, `auth`, `seed`, `caddy`, `tunnel`, and selected `media`/`speech`/`message`) on a read-only root filesystem, with `tmpfs` for `/tmp` (and `/config` + `/data` for Caddy)

Persistent state is PostgreSQL data under `${HOST_POSTGRES_DATA_DIR:-./data/postgres}`,
the shared media root `${HOST_MEDIA_DATA_DIR:-./data/media}` (sibling durable
`data/` and scratch `tmp/`, mounted at `/app/data/media`), and the auth signing
key directory `${HOST_AUTH_KEY_DIR:-./data/auth-keys}` mounted read-only at
`/app/data/auth/keys` (mode `0700` with `0600` key files). Auth replicas never
write or self-initialize keys; provision/rotate/prune/emergency operations run
through the one-shot `auth-keys` vehicle and the deployment scripts, with the
key directory as the host source of truth. Services have no persistent app,
speech, or message directory. `bootstrap.sh` creates these paths and enforces
`1000:1000` ownership/modes for PostgreSQL data (mode `0700`), media, and auth
keys. Compose runs PostgreSQL as `1000:1000` through the official image's
supported arbitrary-`--user` mode so the bind-mounted data directory remains
host-user-owned and removable with ordinary user permissions. PostgreSQL data
directories must be owned by `1000:1000`; bootstrap requires and enforces this
ownership. The non-root service containers use process
umask `007` for media scratch paths. Services reach each
other over the backend network only (message alone also joins the SMTP `egress`
network).

Every long-running service also has container memory/CPU caps through the standard optional Compose interpolation keys `<SERVICE>_MEM_LIMIT` and `<SERVICE>_CPUS` (`app`, `auth`, `media`, `message`, `speech`, `caddy`, and `tunnel`; the one-shot `seed` job is excluded). The template owns expressions and defaults, and [`deploy/compose/.env.example`](deploy/compose/.env.example) documents the optional keys; tune per host in `.env`. Raising a service's live concurrency, transform, upload, or password-work settings requires reviewing its cap; see [Service Protection](docs/service-protection.md#container-resource-caps).

### Data Initialization (Three Tiers)

Every service — auth, media, speech, message, and the consuming app alike — initializes its data in the same three layers:

| Tier | Owner | What happens |
|---|---|---|
| **1. Provision** | `bootstrap.sh` + `docker/initdb/01-provision.sh` | Creates missing `.env*` files for active services, host paths (PostgreSQL data, media `data/`+`tmp/` when selected, auth key directory), generated secrets/DSNs, syncs shared templates, and renders `.state/compose/{selection.yml,Caddyfile,initdb.roles,stamp.json}`. `docker/initdb` is the single owner of active logical databases and `*_app` roles driven by the generated active roles file; it creates roles/databases only, never tables or content. |
| **2. Self-initialize** | Each service, at startup | Creates its current schema with `IF NOT EXISTS` and default settings (env-seeded on first boot, PostgreSQL-authoritative after) under a startup advisory lock. A current-shape database is a valid empty state. |
| **3. Seed content** | The parent project | Application-meaningful initial data: first-party client/capability-contract registrations, first admin account + app roles from `.env.seed`, and optional active interrupt profile, created by the standardized one-shot seed job. `deploy.sh` runs active backends to health, always runs `seed`, then starts the app; a missing seed definition fails closed and a failed seed leaves the previous release serving. |

Each service owns its schema and initializes the current shape itself. There
is no migration framework or compatibility logic: breaking schema changes use
the guarded operator reset owner (`./deploy.sh --reset-schemas <list>` for
Compose and `k3s/deploy.sh --reset-schemas <list>` for K3s) with stopped
workloads and unified confirmation (interactive exact `reset <targets>` or
shell-only `RESET_SCHEMAS_CONFIRM="reset <targets>"`; non-TTY without it fails
closed and env-file values are ignored). Reset takes a pre-reset backup
(aborting if it fails), drops/recreates only the named logical databases via
the single initdb owner, preserves other DBs/media/keys/backups, and writes a
mode-600 state record under `.state/`. Restore only a backup that matches the
current shape and treats restore as offline data-only replacement: the
deployment must already be down, an existing backup must be selected
explicitly, and restore never starts/stops/scales services or runs seed.
Service-specific schema and breaking-change details live in each service doc:
[auth](docs/auth-server.md), [media](docs/media-server.md),
[speech](docs/speech-server.md), and [message](docs/message-server.md).

The symmetry is deliberate: the app follows the identical pattern — Tier 1
provisions `app`/`app_app` and the empty current-shape database, Tier 2 is the
app creating its schema on first DB connection (or its declared schema owner),
Tier 3 is the one-shot seed job bootstrapping the first-party client,
contracts, first admin/roles, and optional active profile from env. Parent
apps own their app schema and any additional persistent state; expected
behavior is **function from a current-shape empty database, keep all
persistent state inside owned mounts/DB, and expect no pre-seeded content**.
Within Tier 3, seeding must also be initialization, not migration: create only
when target state is missing, respect existing data untouched, and never run
schema/data transformations in the deploy lifecycle. Follow the parent
project's `agent-dev-env/rules/seeding.md` and `migration.md`.

### Caddy's Role — Security Gateway, Not TLS Terminator

Caddy sits between the Cloudflare Tunnel and the application as a **security gateway**. It does not terminate TLS — Cloudflare handles that at the edge. Instead, Caddy provides defense-in-depth:

- **Network isolation** — The app is locked on the `backend` network (no internet access). Caddy bridges `frontend` and `backend`, so the tunnel can only reach the app through Caddy.
- **Security headers** — HSTS, CSP, X-Frame-Options, and others are injected at the proxy layer. Done here, they work regardless of what the application framework does.
- **Future flexibility** — The same setup works with any reverse proxy or CDN without application changes.

A typical project using this submodule looks like this:

```text
parent-project/
├── .dockerignore           # Synced from submodule (reduces build context)
├── Dockerfile              # Parent-selected build (symlink to a toolkit template or custom file)
├── Caddyfile.app           # Parent-owned app route policy imported by Caddyfile
├── data/                   # Host state (gitignored)
│   ├── postgres/           # HOST_POSTGRES_DATA_DIR: PostgreSQL data volume
│   ├── media/              # HOST_MEDIA_DATA_DIR: shared root (./data/media:/app/data/media)
│   │   ├── data/           # MEDIA_DATA_DIR: durable originals/derivatives (backed up)
│   │   └── tmp/            # MEDIA_TMP_DIR: upload/scratch work (never backed up)
│   └── auth-keys/          # HOST_AUTH_KEY_DIR: Ed25519 keys (0700 dir, 0600 files)
├── backups/                # Backup snapshots (outside Docker volume)
├── .env                    # Compose interpolation + service env files (.env.app, .env.seed, .env.media, .env.auth, .env.speech, .env.message)
├── docker-compose.yml      # Synced from submodule (symlink or --copy)
├── Caddyfile               # Synced from submodule (symlink or --copy)
├── deploy.sh               # Symlinked utility
├── down.sh                 # Symlinked utility
├── backup.sh               # Symlinked utility
├── restore.sh              # Symlinked utility
│
└── web-deploy-env/         # Git submodule
    ├── deploy/compose/     # Compose, Caddy, service fragments, env examples
    ├── deploy/k3s/         # Opt-in fleet Helm charts, Jobs, PGO, values
    ├── deploy/host/        # Host systemd backup timer templates
    ├── docker/             # Runtime bases, service Dockerfiles, initdb, ops-tools
    ├── services/           # auth, media, message, speech, go-authkit
    ├── templates/          # Parent app Dockerfile templates/.dockerignore
    ├── scripts/            # Standard lifecycle + k3s/ + auth-keys-* + validators/ + lib/ + tests/
    └── docs/               # Architecture, contracts, runbooks (incl. k3s-fleet.md)
```

### Caddy Configuration

The template `Caddyfile` (at project root, symlinked from `deploy/compose/Caddyfile`) configures:

| Setting | Value |
|---------|-------|
| TLS | None — Cloudflare terminates TLS at the edge. Traffic arrives at Caddy over HTTP through the tunnel. |
| App route policy | The shared `Caddyfile` owns the localhost health site, `@internal` boundary, media/speech/JWKS/auth/message blocks, security headers, and the `(app_proxy)` snippet (upstream `app:${APP_SERVER_PORT}` and CF header rules), then `import /etc/caddy/Caddyfile.app`. The parent-owned `Caddyfile.app` routes app paths (for example `/api/*`, `/assets/*`, and the SPA fallback) with `import app_proxy`. `/media/*` routes to `media:${MEDIA_PORT}` (see [docs/media-server.md](docs/media-server.md)); `/speech/*` routes to `speech:${SPEECH_PORT}` (see [docs/speech-server.md](docs/speech-server.md)); `/auth/*` and `/message/*` return 404 (backend-only; see [docs/message-server.md](docs/message-server.md)). Port defaults live in [`deploy/compose/.env.example`](deploy/compose/.env.example) |
| Client IP forwarding | Preserves `CF-Connecting-IP`, strips `X-Client-IP` and `X-Forwarded-For` (see [docs/client-ip.md](docs/client-ip.md)) |
| Compression | `gzip` (skipped for media and speech responses) |
| HSTS | `max-age=31536000; includeSubDomains; preload` |
| X-Content-Type-Options | `nosniff` |
| X-Frame-Options | `DENY` |
| Referrer-Policy | `strict-origin-when-cross-origin` |
| Permissions-Policy | `camera=(), microphone=(self), geolocation=()` |
| CSP | See `deploy/compose/Caddyfile` (allows required Google Fonts/image/media sources used by consumer apps; tighten per app) |

### Client IP Forwarding

How the client IP is resolved — which header each service trusts, the Caddy header handling, and the per-service consequences — is documented once in [docs/client-ip.md](docs/client-ip.md).

In short: `CF-Connecting-IP` is the only trusted edge header; `X-Forwarded-For` is never used as identity; `X-Client-IP` is asserted by the app only for the backend-only auth service, and Caddy strips it from every public route.

### Health Checks

Each long-running service except the Cloudflare Tunnel has a Docker health
check configured in `docker-compose.yml` (the one-shot `seed` job has none; the
deploy script waits for it to exit successfully instead):

- Caddy exposes `/healthz` **only on localhost inside the Caddy container** for Docker healthchecks.
- The public `{$DOMAIN}` site block explicitly returns 404 for `/healthz` to avoid exposing internal health endpoints via Cloudflare Tunnel.
- The app `/api/health` endpoint is internal-only: Caddy returns 404 for it and the app publishes no host port. Keep it minimal (status only); use a separate authenticated endpoint for external monitoring.

| Service | Test |
|---------|------|
| **app** | Contract executable: `/app/healthcheck` → exits 0 when the app `/api/health` probe succeeds |
| **media** | Binary check: `/app/server healthcheck` → probes the configured `MEDIA_PORT` |
| **auth** | Binary check: `/app/server healthcheck` → probes the configured `AUTH_PORT` |
| **speech** | Binary check: `/app/server healthcheck` → probes the configured `SPEECH_PORT` |
| **message** | Binary check: `/app/server healthcheck` → probes the configured `MESSAGE_PORT` |
| **caddy** | `wget --spider http://localhost:80/healthz` (Caddy local health endpoint) |
| **tunnel** | None — the deploy script requires the container to be `running` |

Health-check intervals, retries, and start periods are owned by
`deploy/compose/docker-compose.yml`.

Check health status at any time (these commands require `DEPLOYMENT_NAME` in
`.env`; run `./deploy.sh` first — see [Deployment identity](docs/deployment-identity.md#direct-compose-commands)):

```bash
docker compose ps --all             # See overall status, including stopped containers
docker inspect --format='{{json .State.Health}}' $(docker compose ps -q app)  # JSON health details
docker compose logs app                                                      # Review application logs
```

The deploy script polls `docker compose ps --all` for up to 300 seconds;
healthchecked services must be `healthy` and services without a healthcheck must
be `running`. `--all` includes stopped containers, so a service that exited
immediately is reported instead of being omitted. Anything still not ready is
reported and causes a non-zero exit. The detailed contract, including one-shot
jobs, is in [Deploy Script](docs/deploy-script.md#7-health-check).

**Security note:** do not add debug/metrics endpoints to the public Caddy site. If external monitoring is required, prefer a separate authenticated endpoint, Cloudflare health checks to a dedicated non-sensitive path, or an internal-only listener.

---

## What This Repository Provides

| Component | Purpose |
| --- | --- |
| **Configuration** | Host setup/bootstrap, PostgreSQL DB/role provisioning, Compose default deployment, and opt-in K3s fleet (`docs/k3s-fleet.md`). |
| **Templates** | Stack-neutral `deploy/compose/Caddyfile` + route snippets, `deploy/compose/docker-compose.yml` + service fragments, consuming-app Dockerfile catalog (`templates/Dockerfile.ts`, `templates/Dockerfile.vite-go`, `docker/Dockerfile.go-service`), and `.dockerignore`. See [App Service Contract](docs/app-service-contract.md). |
| **Media service** | Shared media file server (`services/media-server/`): token-named content storage, image/video/audio derivatives with durable workers and manifest API, PostgreSQL-coordinated chunk uploads, capability-gated private reads. |
| **Auth service** | Shared identity server (`services/auth-server/`): accounts, password login, sessions, access/capability JWTs, JWKS, revocation, reset/verification tokens, audit log. Apps own roles/permissions. |
| **Auth library** | Shared Go backend library (`services/go-authkit/`): JWT/JWKS primitives, capability schemas, purpose contracts, and a bounded auth API client for services consuming `auth-server`. Service protection limits are owned by each service's PostgreSQL store. |
| **Speech service** | Shared speech server (`services/speech-server/`): streaming STT with detection-only phrase matching and ASR interrupt detection over WebSocket, Piper/VITS TTS over HTTP streaming, capability-gated edge data plane with backend-only management. |
| **Message service** | Shared message server (`services/message-server/`): backend-only opaque-envelope inbox/outbox, durable groups/flat threads, send-time explicit audiences, fan-out worker, recipient notification preferences, metadata-only notification email over optional verified SMTP, durable email job queue, sealed cursor pagination, normalized block-word moderation, manual warnings, and messaging-scoped bans with admin controls, and capability/service-token API (contract revision 3, five purposes: `message_box`, `message_send`, `message_notifications`, `message_group_manage`, `message_moderation`). |
| **Deployment** | Multi-stage build and container orchestration logic. |
| **Backup** | Online PostgreSQL/media/keys backup with configurable period/retention/space policy, manifest/checksum verification, and K3s fleet backup/restore. See [Backup & Restore](docs/backup-restore.md). |

Because these components live in a shared repository, improvements can be rolled out across multiple projects simply by updating the Git submodule.

The speech service provides streaming STT, detection-only phrase matching on
finalized STT text with a request-scoped profile (`speech_phrases`/`phrases`),
ASR interrupt detection, and Piper/VITS TTS (`speech_tts`). Host smoke
procedures and verification gates are in
[`docs/speech-server.md`](docs/speech-server.md).

---

## Installing into a Project

Add the submodule to your repository:

```bash
git submodule add <repository-url> web-deploy-env
git submodule update --init --recursive
```

### 1. Configuration

Configuration is split across `.env`, `.env.app`, `.env.seed`, and per-service files; `bootstrap.sh`/`k3s/bootstrap.sh` create `.env`, `.env.app`, and `.env.seed` always, and `.env.<service>` plus service-only secrets/DSNs only for selected optional services (mode 600, copy-on-create, existing files preserved):

| File | Loaded by | Ownership |
|---|---|---|
| `.env` | Compose interpolation and host-side scripts (and K3s shared deployment policy); never injected wholesale into a service | Single `DOMAIN` + derived `PUBLIC_ORIGIN`, required `TUNNEL_TOKEN`, derived `DEPLOYMENT_NAME` cache, generated database passwords/DSNs and shared service tokens for active services, shared backup policy (`BACKUP_PERIOD`, `BACKUP_RETENTION_DAYS`, `BACKUP_MAX_BYTES`), host paths, and the app-only managed content keys (`MESSAGE_CONTENT_KEY` plus optional operator-supplied rotation keys; Compose forwards them only to the app) |
| `.env.app` | `app` only | App runtime and application configuration |
| `.env.seed` | the one-shot `seed` job only (in addition to `.env.app`) | Seed-only credentials and one-time bootstrap values |
| `.env.media` | `media` only (created/populated when selected) | Media runtime and tuning |
| `.env.auth` | `auth` only (core) | Auth runtime, issuer, and tuning; signing keys are provisioned read-only under `HOST_AUTH_KEY_DIR` via the one-shot key scripts (see [auth-server.md](docs/auth-server.md)) |
| `.env.speech` | `speech` only (created/populated when selected) | Speech runtime, tuning, recognition/persona limits, and phrase-profile policy |
| `.env.message` | `message` only (created/populated when selected) | Message SMTP notification settings, required service-only `MESSAGE_CURSOR_KEY`, and first-boot rate-limit/retention/email/moderation seeds (no content key) |

The `.env*.example` files are the authoritative list of variable names, defaults, and comments: [`deploy/compose/.env.example`](deploy/compose/.env.example), [`deploy/compose/.env.app.example`](deploy/compose/.env.app.example), [`deploy/compose/.env.seed.example`](deploy/compose/.env.seed.example), [`deploy/compose/.env.media.example`](deploy/compose/.env.media.example), [`deploy/compose/.env.auth.example`](deploy/compose/.env.auth.example), [`deploy/compose/.env.speech.example`](deploy/compose/.env.speech.example), and [`deploy/compose/.env.message.example`](deploy/compose/.env.message.example). This README describes ownership and precedence, not a second copy of that list.

The shared configuration model and format-selection rules are in [`agent-dev-env/rules/config.md`](../agent-dev-env/rules/config.md). It explains when a value belongs in an env file, Compose, service code, or the database settings store. Lifecycle scripts and Compose do not preflight consumer-owned configuration: each application/service and cloudflared owns its validation and error messages, `deploy.sh` only requires a non-empty `DOMAIN` to derive the deployment identity, and `bootstrap.sh` warnings are informational.

`MEDIA_MAX_UPLOAD_MB` is intentionally present in two files with two scopes: `.env` is the Caddy edge cap, and `.env.media` is the media service cap. They are independent; the lower effective limit applies.

**Convention:** required values are uncommented and empty; optional values are commented out with their default noted; bootstrap-generated secrets, database passwords, and DSNs are commented with explicit generation markers (for example `# KEY=<openssl rand -hex 32>`) and created by `bootstrap.sh` when missing; optional operator-supplied secrets carry a commented generation command and are not auto-generated. The same convention applies to the parent project's `.env.example`/`.env.seed.example`.

Required deployment values (empty until set in `.env`):

```text
DOMAIN=
TUNNEL_TOKEN=
```

There is no auth-key archive encryption recipient or restore identity
configuration. The auth signing-key archive is plaintext sensitive backup data
protected like the other archives by restrictive host/NFS permissions and
encrypted off-site copies; backup repository access is accepted as equivalent
to signing-key access. Only the current plaintext key-archive format is
supported.

Application variables belong in `.env.app`; the parent project's `.env.example` documents them. Seed-only values belong in `.env.seed`; the parent project's `.env.seed.example` documents them. The app service never loads `.env.seed`, so the long-running process does not receive first-admin credentials. Do not repeat a key in both files: the seed job loads `.env.app` first and `.env.seed` second.

`bootstrap.sh` generates any missing shared token, database password, or database DSN for active services and writes it to the file that owns it (auth and selected optional service management tokens; PostgreSQL role passwords and DSNs in `.env`; `MESSAGE_CONTENT_KEY` in `.env` when message is selected; `MESSAGE_CURSOR_KEY` in `.env.message` when message is selected). Optional `MESSAGE_CONTENT_PREVIOUS_KEYS`/`MESSAGE_CONTENT_MAX_KEYS` values are operator-supplied and never generated; K3s bootstrap projects the active key and any non-empty optional rotation keys into its stable `app-runtime-secrets` Secret (see [Lifecycle Scripts](docs/lifecycle-scripts.md)). Optional service URLs (`MEDIA_SERVICE_URL`, `MESSAGE_SERVICE_URL`, `SPEECH_SERVICE_URL`) empty/unset mean absent/unconfigured with no hardcoded cluster-host defaults; required `AUTH_SERVICE_URL` fails at consumer config. Service-only runtime values (generic PostgreSQL pool/timing bounds and media upload protocol bounds) live in the owning `.env.<service>` template and are read from that file; Compose does not forward them from `.env`. There is no media signing secret: auth signs capabilities, and media verifies them through JWKS. Auth signing keys are not env secrets: the key CLI provisions an Ed25519 key set under `HOST_AUTH_KEY_DIR` before auth starts, and serving replicas load it read-only (`AUTH_KEY_DIR`). The deployment seed registers the active optional media/speech/message contracts in auth and adds the app as a minter; absent optional integrations skip and log. Media behavior is described in [docs/media-server.md](docs/media-server.md) (API, storage layout, capability contract, limits); identity behavior in [docs/auth-server.md](docs/auth-server.md) (accounts, session/JWKS/capability model, key rotation, app integration); speech behavior in [docs/speech-server.md](docs/speech-server.md) (recognition/synthesis protocols, phrase profiles, limits); message behavior in [docs/message-server.md](docs/message-server.md) (routes, credentials, opaque envelopes, notification email, retention, limits).

Application variables can be added to the owning service file and reach the container through `env_file` without touching `docker-compose.yml`.

> **How it works:** each long-running service loads only its own env file. The one-shot seed job loads `.env.app` plus `.env.seed`; the app service never loads `.env.seed`. The shared `.env` is Compose interpolation input and is never injected wholesale; Compose forwards the few shared values a service actually needs (such as a service token) explicitly under `environment:`. A service therefore never receives another service's private secrets or the tunnel token; shared service tokens go only to the services that need them. Container-internal paths, service ports, and host paths are owned by `docker-compose.yml` and the example files, not repeated here. Docker Compose gives `environment:` precedence over `env_file`.

`bootstrap.sh` sets ownership and permissions on the configured active host data directories and refuses a data path that is the filesystem root, `$HOME` or one of its ancestors, the project root or one of its ancestors, or a project-local path outside `data/`. Paths outside the project root are allowed, for example a mounted volume; subdirectories of `$HOME` are allowed. The guard is deliberately small and scoped to the host user (these scripts do not run as root); see `agent-dev-env/rules/scripting.md`.

### 2. Cloudflare Setup

Before deploying, you need to configure Cloudflare:

1. [Create a tunnel](docs/cloudflare-setup.md#1-create-a-tunnel) and copy the tunnel token.
2. Add a published route to `http://caddy:80`.

See [docs/cloudflare-setup.md](docs/cloudflare-setup.md) for detailed instructions.

### 3. Setup and Bootstrap

Run these two scripts in order **on the host machine** (not inside a devcontainer):

```bash
./web-deploy-env/scripts/setup-host.sh
./web-deploy-env/scripts/bootstrap.sh
```

Host prerequisites: Docker Engine with the Compose v2 plugin; `python3` for the
shared state/catalog helpers; and `flock` for backup/restore. Setup
runs directly from the toolkit path because bootstrap has not created the
project-root utility links yet.

Both scripts are idempotent — running them multiple times is safe. On first run
`bootstrap.sh` validates the Compose root selection and creates `.env`,
`.env.app`, `.env.seed`, and env files for selected optional services from the
matching `deploy/compose/.env*.example` files, with required values left empty
and generated secrets/DSNs filled in for active services. A new `.env.app` also
includes the parent `.env.example` guidance verbatim; a new `.env.seed` uses the
parent `.env.seed.example` verbatim when present, falling back to the toolkit
template. Existing env files are never overwritten, modified, merged, or
migrated; `--force` may replace project-owned templates and rebuild images,
but never touches an env file. Edit the real files in the project root, not
the examples.

Env files are not migrated or merged. If their layout changes, recreate them
from the current templates; do not add compatibility branches for old layouts.

Templates are symlinked by default, so submodule updates propagate. Run
`bootstrap.sh --copy` to replace the toolkit symlinks with copies of
`.dockerignore`, `docker-compose.yml`, and `Caddyfile` in the project. A copy is
project-owned: a later `--copy` or `--symlink` run does not overwrite it without
`--force`. The root `Dockerfile` is a parent-owned selection (a tracked symlink
to a toolkit template or a custom file): `bootstrap.sh` preserves an existing
`Dockerfile` even with `--force` and only creates a default symlink to
`templates/Dockerfile.ts` when none exists. `Caddyfile.app` is parent-owned and
is never created or modified by bootstrap. The utility scripts bootstrap links
into the project root (`deploy.sh`, `down.sh`, `backup.sh`, `restore.sh`), the
optional `remote-dev.sh`, and shared skills are always symlinked; never copy
them. `setup-host.sh` runs before bootstrap exists and is invoked directly from
the toolkit path (`./web-deploy-env/scripts/setup-host.sh`); it is not linked
into the project root. See
[App Service Contract](docs/app-service-contract.md) for the template catalog
and selection steps.

#### `setup-host.sh`

| Step | Action |
|------|--------|
| 1 | **OS check** — Requires Debian or Ubuntu |
| 2 | **Verify Docker and Compose** — Checks `docker`, the daemon, and the Compose v2 plugin; exits if missing |
| 3 | **Build toolkit bases** — Builds the production lineage (`web-deploy-ts-base`, `web-deploy-go-base`, `web-deploy-ts-build`, `web-deploy-go-build`) and then `web-deploy-dev-base` from the owner Dockerfiles in dependency order (`--force` rebuilds existing images) |
| 4 | **Cache images** — Pre-pulls the literal images declared in `deploy/compose/docker-compose.yml` (`caddy`, `cloudflared`, `postgres`) plus the pinned `CADDY_IMAGE` base from the Dockerfile template catalog for faster deploys (`--force` re-pulls them). Does not derive identity or install backup timers. |

#### `bootstrap.sh`

| Step | Action |
|------|--------|
| 1 | **Project-root resolution and selection validation** — Resolves project root; validates the current Compose root include set against `deploy/service-catalog.json` and optional selection closure (including empty core-only selection); preserves parent-owned Compose root/Caddyfile differences |
| 2 | **Build toolkit base images in dependency order** — Builds `web-deploy-ts-base` (Node runtime owner `Dockerfile.ts-base`), `web-deploy-go-base` (Debian runtime owner `Dockerfile.go-base`), `web-deploy-ts-build` (build-only Node dependencies), `web-deploy-go-build` (Go toolchain and shared C/cgo build dependencies; owns `GO_VERSION`), then `web-deploy-dev-base` (inherits go-build, copies Node from ts-build, adds PostgreSQL 17 server/client, pinned Helm/yq/Docker CLI+Compose plugin, and dev/test runtime libraries; used by devcontainers, never deployed or used as a production builder). All are `${IMAGE_REGISTRY:-local}/...:latest`; skips existing images unless `--force` is passed after owner/Dockerfile changes |
| 3 | **Create host state directories** — Ensures `HOST_POSTGRES_DATA_DIR` (mode `0700`, `1000:1000` ownership; Compose runs PostgreSQL as `1000:1000`), `HOST_MEDIA_DATA_DIR` (`data/` + `tmp/` when media is selected) and the mode-`0700` `HOST_AUTH_KEY_DIR` exist |
| 4 | **Create env files and render state** — Runs shared env-init (copy-on-create, mode 600, selected optional services only, never rewrites existing files), then renders bounded `.state/compose/{selection.yml,Caddyfile,initdb.roles,stamp.json}` (stamp last) via `scripts/lib/compose_state.py` using the shared filtered Caddyfile renderer. Does not derive identity or install timers |
| 5 | **Generate secrets/DSNs** — Creates any missing active service secret, PostgreSQL password, and per-service `DATABASE_URL` in the file that owns it (idempotent) |
| 6 | **Sync infrastructure templates** — Symlinks (default) or copies (`--copy`) declarative shared `.dockerignore`, `docker-compose.yml`, and `Caddyfile` to the project root; preserves an existing parent-selected `Dockerfile` and creates default template only when missing |
| 7 | **Link utility scripts** — Always symlinks `deploy.sh`, `down.sh`, `backup.sh`, `restore.sh`, auth-key wrappers, and optional shared skills to the project root |

> **Important:** These scripts run on the **host machine**, not inside a devcontainer.
> They verify Docker/Compose, pull and build images, and symlink infrastructure
> templates — all operations that belong on the host. If you attempt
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

Optional fleet path (`N >= 3` home Linux servers): K3s support is declared
solely by canonical `<project-root>/k3s-values.yaml`, and the deploy-only
lifecycle uses `web-deploy-env/scripts/k3s/{setup-host,bootstrap,deploy,down,backup,restore}.sh`
plus `scripts/k3s/auth-keys-*.sh` with declared host roles/topology,
PostgreSQL PGO/pgBackRest, host NFSv4.1 exports, a pinned local registry, and
per-deployment host systemd backup timers. K3s lifecycle requires the mandatory
`yq` prerequisite (version owned by `docker/Dockerfile.dev-base`, inherited by
the devcontainer); Compose-only projects never need Helm or `yq`. `k3s/setup-host.sh`
and `k3s/bootstrap.sh` are deploy-only equivalents that do not require
`agent-dev-env`; a parent orchestrator can run them with
`./setup.sh --k3s --values FILE --stage setup-host|bootstrap|all`.
The optional full-lifecycle commander `web-deploy-env/scripts/k3s/fleet.sh`
(or `./setup.sh --k3s --fleet ...`) runs `all`, `setup-host`, `bootstrap`,
`auth-keys-*`, `deploy`, `schema-reset`, `backup`, `down`, and `restore` from
one commander host over strict SSH or explicit `ADDRESS=local`, defaulting to a
local-validation-only dry-run. Its gitignored project-root profile is
`.env.k3s-fleet`, with the authoritative tracked template
[`deploy/k3s/.env.k3s-fleet.example`](deploy/k3s/.env.k3s-fleet.example).
See [docs/k3s-fleet.md](docs/k3s-fleet.md) for commander usage, safety guards,
and the single published bounded idempotency contract. Validators are split:
`scripts/validators/compose-deploy.sh` is the mandatory Compose baseline,
`scripts/validators/k3s-parity.sh` is the full K3s render parity gate (only for
K3s-declared projects), and `scripts/validators/deploy-contract.sh` dispatches
both; `scripts/validators/caddy-policy.sh` and `scripts/validators/image-lineage.sh`
own edge-policy and image/tool lineage invariants.

## Deployment Checklist

Before deploying, verify these items:

1. **DOMAIN** and **TUNNEL_TOKEN** are set in `.env`
2. **Docker Compose v2 plugin** is available (`docker compose version`)
3. **Base images** are built (run `bootstrap.sh` if not)
4. **Cloudflare tunnel** is created and pointing to `caddy:80` (HTTP)
5. **DNS** resolves the domain to Cloudflare (nameservers or proxied DNS)
6. **Backup** of existing data has been created (`./backup.sh`)
7. **App-specific seed credentials** are set in `.env.seed`; every Compose model includes the standardized `seed` service and `deploy.sh` always runs the one-shot seed job before the app is (re)started

---

## Operation

Day-to-day commands for managing the deployment. `deploy.sh` writes `DEPLOYMENT_NAME` to `.env`, so these commands work from any host shell after a deploy; see [Deployment identity](docs/deployment-identity.md#direct-compose-commands).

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
docker compose exec app ls /app

# Restart a single service
docker compose restart caddy

# Rebuild and restart a single service
docker compose build --no-cache app && docker compose up -d app

# Stop all services
docker compose down

# Stop all services and remove volumes (destructive)
docker compose down -v
```

### Running Commands Inside the Container

The app image implements the stack-neutral contract: `/app/start`,
`/app/healthcheck`, and `/app/seed`. The runtime toolchain inside the image
depends on the parent-selected Dockerfile template (for example the Vue/Vite
template's `prod` image is a Go runtime with no Node.js, while the Node template
ships Node.js). Use `docker compose exec` or `docker compose run --rm` with the
image's own tools:

```bash
# Run the contract healthcheck
docker compose exec app /app/healthcheck

# Open a shell in the running app container
docker compose exec app sh
```

The standardized seed is deploy-managed only: run `./deploy.sh` (or rerun deploy)
to execute the one-shot seed job with `.env.app` + `.env.seed` after active
backends are healthy. Direct `docker compose run seed` is unsupported.
`docker compose exec` opens commands in the active container, and
`docker compose run` creates a temporary container linked to the same networks
and volumes. The working directory is `/app`.

---

## Maintenance Workflow

The deployment environment acts as a "Toolkit" that projects consume to remain up to date.

### Updating Infrastructure

When you improve the `web-deploy-env` (e.g., adding security headers to the `Caddyfile` or optimizing the `Dockerfile`), update the submodule in your project:

```bash
git submodule update --remote
./web-deploy-env/scripts/bootstrap.sh --force
```

Local base images use `:latest` only; there are no image version tags and no
release process. Pulling an update is a manual operation: review what changed
and run `bootstrap.sh --force` so `web-deploy-ts-base`,
`web-deploy-go-base`, `web-deploy-ts-build`, `web-deploy-go-build`, and
`web-deploy-dev-base` are rebuilt from the current owner Dockerfiles in
dependency order. Without `--force`, existing images are reused and Dockerfile
changes do not take effect.

This non-destructive update refreshes your infrastructure symlinks while
leaving your project-specific data and `.env` configuration untouched.
Templates copied with `--copy` are project-owned and are only replaced with
`--force`.

### Dependency and Version Ownership

The shared audit and update workflow is owned by
[`agent-dev-env/skills/update-dependencies/SKILL.md`](../agent-dev-env/skills/update-dependencies/SKILL.md).
Image lineage follows `docs/deployment-strategy.md`: each toolchain version has
one owner at the Dockerfile/image that builds it, and external upstream images
have one owner in `deploy/service-catalog.json`. There is no central
`versions.json`; `scripts/validators/image-lineage.sh` (with source-mutation coverage
in `scripts/tests/image_lineage_test.sh`) verifies the owners, inheritance/copy
stages, registry-relative toolkit refs, derived literals, build order, and CI
tool pins.

- **Node:** `docker/Dockerfile.ts-base` owns `NODE_VERSION` and builds the
  `web-deploy-ts-base:latest` production runtime; `Dockerfile.ts-build` adds
  build-only dependencies on top of it and `Dockerfile.dev-base` copies Node
  from that build image. App/template build stages consume the registry-relative
  `TS_BUILD_IMAGE`, while runtime stages select `APP_PROD_BASE_IMAGE`.
- **Go:** `docker/Dockerfile.go-build` owns `GO_VERSION` (via an internal
  `golang` toolchain stage) and builds `web-deploy-go-build:latest` on top of
  the toolchain-free `web-deploy-go-base` runtime; `Dockerfile.dev-base`
  inherits go-build and all Go service/template/remote-dev builders consume
  registry-relative `GO_BUILD_IMAGE`. The Debian runtime tag stays owned by
  `docker/Dockerfile.go-base`; `Dockerfile.ops-tools` inherits it.
- **Pinned dev/CI tooling:** `docker/Dockerfile.dev-base` owns the pinned
  Helm, yq, Docker CLI, and Compose plugin downloads installed into
  `/usr/local/bin`; CI installs checked copies, and K3s lifecycle scripts use
  presence checks rather than exact-version comparisons.
- **External deployed images:** `deploy/service-catalog.json` owns `postgres`,
  `cloudflared`, and the Caddy base reference; Compose, Helm, templates, and
  remote-dev keep explicit derived literals checked against it.
- **Parent derived declarations:** a consuming project may derive its `.nvmrc`,
  package `engines.node`, `server/go.mod`, and CI Node/Go pins from these toolkit
  owners and verify them with its own toolchain check; a consuming project
  needing different versions owns its Dockerfile/base and pins (including
  registry-relative `TS_BUILD_IMAGE`/`GO_BUILD_IMAGE`).

Locally built bases (`web-deploy-ts-base`, `web-deploy-go-base`,
`web-deploy-ts-build`, `web-deploy-go-build`, `web-deploy-dev-base`) are
`:latest` only and do not self-update; build them in that dependency order. Run
`bootstrap.sh --force` after pulling changes or editing an owner Dockerfile.
`setup-host.sh` derives its pre-cache list from the Compose literal images plus
the template `CADDY_IMAGE` default. The devcontainer has no Docker daemon or
socket: image builds, deploys, and daemon-required host checks are operator/CI
run.

| Owner / class | Authoritative owner(s) | Derived declarations / checks | Agent audit / operator verification |
|---|---|---|---|
| Node/TypeScript toolchain | `docker/Dockerfile.ts-base` (`NODE_VERSION`); `Dockerfile.ts-build` (build-only dependencies) | App/template build stages consume `TS_BUILD_IMAGE`; `Dockerfile.dev-base` copies Node from ts-build; CI images verify the baked Node runtime; a consuming project may check its `.nvmrc`/`package.json`/CI as derived declarations | Run the consuming project's Node/toolchain checks in the devcontainer; operator rebuilds bases with `./web-deploy-env/scripts/bootstrap.sh --force` on the host and runs the deploy smoke. |
| Go toolchain | `docker/Dockerfile.go-build` (`GO_VERSION`, internal Go toolchain stage) | `Dockerfile.dev-base` inherits go-build; `Dockerfile.go-service`, app templates, service builders, and remote-dev consume `GO_BUILD_IMAGE`; CI pins its Go version from the owner | Run `gofmt -l .` plus `go vet`, `staticcheck`, `go test -race`, and `go build` per module with `GOWORK=off` (speech with its documented tags); operator rebuilds `web-deploy-go-build` and dependent images and runs host checks. |
| Go module dependencies | Service and `go-authkit` `go.mod`/`go.sum` files | Local `go-authkit` replace in each service `go.mod`; no committed workspace (see below) | Audit with `GOWORK=off go list -m -u all` and `govulncheck ./...` where available per module; run the Go checks per module in the devcontainer. Move shared versions and `go-authkit` consumers together. |
| Runtime/base images and native system packages | `docker/Dockerfile.go-base` (dated Debian runtime owner); `docker/Dockerfile.ts-base`; `docker/Dockerfile.ts-build`; `docker/Dockerfile.go-build`; `docker/Dockerfile.dev-base` (dev/test tooling and local runtime libraries); `docker/Dockerfile.ops-tools`; `templates/Dockerfile.ts` and `templates/Dockerfile.vite-go` (`TS_BUILD_IMAGE`, `GO_BUILD_IMAGE`, `APP_PROD_BASE_IMAGE`, `CADDY_IMAGE`); `services/media-server/Dockerfile`; `services/speech-server/Dockerfile` | `docs/deployment-strategy.md` (lineage catalog); `docs/app-service-contract.md`; `scripts/validators/image-lineage.sh`; CI `images` job builds in lineage order and verifies Node/Go/Debian versions | Run config/shell/Go/media/speech tests in the devcontainer; operator/CI builds the Docker images (`images` job) and operator runs host base rebuilds and deploy smoke. Keep the trixie lineage and UID contract; keep dev-deployment tooling out of production builders and images. |
| External deployed images | `deploy/service-catalog.json` (`postgres`, `cloudflared`, Caddy base) | Compose/Helm/templates/remote-dev derived literals; `scripts/validators/image-lineage.sh` verifies derived refs | Run Compose/shell tests in the devcontainer; operator on the host re-caches with `./web-deploy-env/scripts/setup-host.sh --force`, deploys with `./deploy.sh`, and verifies Caddy/Cloudflare edge behavior. |
| CI tools and actions | `.github/workflows/ci.yml` action tags, workflow `GO_VERSION`, `staticcheck`, and Helm/yq install pins (versions owned by `docker/Dockerfile.go-build` and `docker/Dockerfile.dev-base`) | `scripts/validators/image-lineage.sh` rejects floating installer/latest fetches and checks duplicated tool versions | Run the workflow's local equivalents (Go/shell/ShellCheck and config-only Compose/K3s checks) in the devcontainer; remote CI runs after operator push. |
| External data artifacts (speech models) | `services/speech-server/models.lock`; `services/speech-server/models/NOTICE-*` | `docs/speech-server.md`; Compose speech resource profile | **Report-only** in the dependency workflow: investigate and report candidates only; never edit here. An actual update requires a separate `design-change` with quality, checksum, license/NOTICE, resource-profile, and host voice evaluation. |
| Unpinned system packages | Runtime/base Dockerfiles (for example media/speech apt packages) and Debian bases | CI `images` job | Report as base-image refresh items only; do not add version pins. Verify via operator/CI image builds and host deploy smoke. |

#### Go modules and workspaces

`go-authkit` and each service (`auth-server`, `media-server`,
`message-server`, `speech-server`) are standalone Go modules with their own
`go.mod`/`go.sum`; each service resolves `go-authkit` through its local
`replace` directive. No `go.work` or `go.work.sum` is committed (local
workspace files are gitignored), so a developer workspace cannot hide missing
module requirements. Per the
[Go modules workspace guidance](https://go.dev/ref/mod#workspaces), CI, images,
and documented module checks set `GOWORK=off` and run from the owning module
directory.

**Template change checklist** — whenever `templates/` changes, keep these in sync:

- `deploy/compose/Caddyfile` ↔ this README's **Caddy Configuration** table (CSP, security headers)
- `templates/Dockerfile.ts` / `templates/Dockerfile.vite-go` / `templates/.dockerignore` ↔ deployment architecture docs and `docs/app-service-contract.md`
- `services/media-server/` changes ↔ `docs/media-server.md` and the media env vars in `deploy/compose/.env.media.example`
- `services/speech-server/` changes ↔ `docs/speech-server.md` and the speech env vars in `deploy/compose/.env.speech.example` / `deploy/compose/.env.example`
- `services/message-server/` changes ↔ `docs/message-server.md` and the message env vars in `deploy/compose/.env.message.example` / `deploy/compose/.env.example`
- `services/auth-server/` changes ↔ `docs/auth-server.md` and the auth env vars in `deploy/compose/.env.auth.example` / `deploy/compose/.env.example`
- New/changed runtime behavior or protection behavior ↔ `docs/` runbooks, [`docs/service-protection.md`](docs/service-protection.md), and the consuming project's maintenance notes

Run `shellcheck -x` on `scripts/` and the other shell scripts (CI enforces this) and `./deploy.sh` on a host before committing template changes.

### Deployment & Backups

The toolkit exposes standard commands to the project root:

* **Deploy:** `./deploy.sh` (Validates bootstrap `.state/compose`, derives/persists identity, builds/starts active services, always runs the standardized seed job, and reconciles the host backup timer last)
* **Down:** `./down.sh` (Stops the containers)
* **Backup:** `./backup.sh` (Online/no-outage data-only backup of active logical DBs, durable media `data/` when selected, and the always-present plaintext sensitive auth-key archive under a media hold when active; enforces the shared pre/post-capture free-space formula and `.env` policy `BACKUP_PERIOD`, `BACKUP_RETENTION_DAYS`, `BACKUP_MAX_BYTES`; see [docs/backup-restore.md](docs/backup-restore.md))
* **Restore:** `./restore.sh <manifest-or-backup-id>` (Strict offline data-only replacement requiring an already stopped deployment and explicit existing backup; verifies manifest/unique inventory/checksums/key era/release pairing, replaces only selected PostgreSQL/media/keys under lock+marker, records report-only reconciliation, never starts/stops/scales services or runs seed, and leaves the deployment down; see [docs/backup-restore.md](docs/backup-restore.md))

---

## Design Philosophy

`web-deploy-env` separates **infrastructure plumbing** from **application logic**.

* **Parent Repo:** Owns the application source code and business logic.
* **`web-deploy-env`:** Owns the "how-to-deploy" standard — ensuring that all your projects are equally secure, consistently proxied, and easily backed up.

This separation ensures that when you learn a "better way" to deploy (e.g., adding advanced rate-limiting or automated offsite backups), you update the submodule once, and every project you manage instantly gains those capabilities.

---

## Documentation

* **`docs/client-ip.md`**: The deployment's client-IP trust model (single source of truth for header handling across app, media, speech, message, auth, and Caddy).
* **`docs/service-exposure.md`**: The deployment's service-exposure model (single source of truth for public, capability-gated, and backend-only APIs, their credentials, per-service rationale, and the review checklist).
* **`docs/service-protection.md`**: The deployment's service-protection architecture (layer responsibilities, PostgreSQL-shared protection and capability-verification references, container resource-cap standard, pod-local capacity-gate semantics, per-service protection matrix, and operator verification checklist).
* **`docs/service-logging.md`**: Deployment wiring and concrete event names for the shared backend logging standards (service env files, remote-dev forwarding, retention, and HTTP/domain events).
* **`docs/client-assets.md`**: Which services ship browser JavaScript, the per-service decision, and the test for adding another.
* **`docs/deployment-strategy.md`**: Architectural lineage and template injection strategy.
* **`docs/lifecycle-scripts.md`**: Shared lifecycle contract: script shapes/layout, bootstrap vs deploy ownership, library layering, env initialization, validators/tests, and copy-vs-symlink.
* **`docs/deployment-identity.md`**: Deployment name derivation, one-deployment/one-trust-domain boundary, `.env` persistence, namespacing, assumptions, and direct Compose commands.
* **`docs/host-multi-deployment.md`**: Step-by-step procedure for running a second deployment on the same host (checkout, env, registry, tunnel, isolation checks, teardown).
* **`docs/api-response-contracts.md`**: Typed response envelopes shared by the Go services, the AST guard against map literals, and the storage-stat naming note.
* **`docs/media-server.md`**: Media service API (including manifests), storage/schema layout, derivative processing, uploads, and private-media access.
* **`docs/speech-server.md`**: Speech service API, recognition and synthesis protocols, phrase profiles, configuration and first-boot seeding contract, and limits.
* **`docs/message-server.md`**: Message service API, credentials, exposure, opaque envelopes/groups/threads, notification preferences/email queue, retention, rate limits, and failure modes.
* **`docs/auth-server.md`**: Auth service API, session/JWKS/capability model, key management, revocation, identity-vs-roles boundary, and app integration.
* **`docs/go-authkit.md`**: Shared Go backend library for services consuming `auth-server`: packages, public options/accessors, JWKS cache behavior, and backend-only scope.
* **`docs/cloudflare-setup.md`**: Step-by-step Cloudflare configuration guide.
* **`docs/deploy-script.md`**: Detailed walkthrough of the `deploy.sh` script stages, exit codes, and troubleshooting.
* **`docs/backup-restore.md`**: Creating backups, listing snapshots, verifying integrity, and restoring from a backup.
