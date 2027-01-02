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

1. **`web-deploy-ts-base`**: The TypeScript/Node production runtime base (Debian 13 trixie, Node, UID 1000 `developer`; `NODE_VERSION` and the base tag are owned by `docker/Dockerfile.ts-base`). It serves Node/Next app runtime images. **`web-deploy-ts-build`** (`docker/Dockerfile.ts-build`) builds `FROM web-deploy-ts-base` and adds only build-only TypeScript/Node system dependencies; parent web-build stages consume it via `TS_BUILD_IMAGE` and it is never a runtime base.
2. **`web-deploy-go-base`**: The Go backend and Go app-server runtime: Debian 13 trixie slim (dated tag owned by this Dockerfile) + CA certificates + UID 1000 `developer`, with **no Node.js and no Go toolchain**. `docker/Dockerfile.ops-tools` inherits `web-deploy-go-base` and adds only its helper packages, so there is no second Debian tag literal. **`web-deploy-go-build`** (`docker/Dockerfile.go-build`) builds `FROM web-deploy-go-base`, owns `GO_VERSION` through an internal `golang:${GO_VERSION}-trixie` stage that copies `/usr/local/go`, and adds the shared Go/C/cgo build dependencies (C compiler, `pkg-config`, libvips/Opus headers, speech fetch tools). It is the single builder consumed via `GO_BUILD_IMAGE` by all Go service images, Go app-server stages, and remote-dev; it is never a runtime base and contains no Node.
3. **App build stages**: The selected Dockerfile template defines its own build stages — `web-build` in `templates/Dockerfile.vite-go` (Vue/Vite SPA build on `${IMAGE_REGISTRY}/${TS_BUILD_IMAGE}`) and `server-build` (Go app-server binary on `${IMAGE_REGISTRY}/${GO_BUILD_IMAGE}`), or `build` in `templates/Dockerfile.ts` (Node/Next build on `${IMAGE_REGISTRY}/${TS_BUILD_IMAGE}`). Build stages install project dependencies and compile artifacts; they do **not** include agent/dev tooling and are never shipped as runtime images.
4. **`project-repo` (`prod` app target)**: The parent selects a Dockerfile template (or owns a custom Dockerfile) implementing the app-service contract: `/app/start`, `/app/healthcheck`, `/app/seed`, run as UID 1000, listening on `APP_SERVER_PORT`. The Vue/Vite template ships only the static Go `app-server` on `web-deploy-go-base` (no Node); the Node template ships the Next standalone output on `web-deploy-ts-base`. Every project and mode uses the standardized seed stage: the Compose root always includes `services/seed.yml` and K3s always renders the app chart seed Job; `deploy.sh`/`k3s/deploy.sh` always execute `.env.seed` initialization (no seed-omission path). See [App Service Contract](app-service-contract.md).
5. **`project-repo` (`caddy` target)**: Built from the parent root `Dockerfile` target `caddy` using the pinned `CADDY_IMAGE` base. `deploy/service-catalog.json` owns external/base image references (`postgres`, `cloudflared`, and the Caddy base); Compose, Helm, templates, and remote-dev hold explicit derived literals checked by `scripts/checks/image-lineage.sh`. The Vue/Vite template bakes the built SPA at `/srv/app`; the Node template is a bare proxy-only Caddy image. No app runtime is installed.
6. **Go service images**: The auth and message services use the registry-relative `${IMAGE_REGISTRY}/${GO_BUILD_IMAGE}` builder stage and run on `web-deploy-go-base` (`docker/Dockerfile.go-service`; Compose selects the source directory with `SERVICE_DIR`). The cgo services use the shared `web-deploy-go-build` builder and run on `web-deploy-go-base`: media is built against libvips and carries `libvips42t64` plus `ffmpeg` in its runtime image (`services/media-server/Dockerfile`); speech is built against sherpa-onnx/Opus, bakes the pinned ASR/TTS models, and carries `libopus0`, `libstdc++6`, and `libgomp1` plus the sherpa shared libraries in its runtime image (`services/speech-server/Dockerfile`). Production builders never consume the development base.

Development (never deployed):

7. **`web-deploy-dev-base`**: Builds `FROM web-deploy-go-build` (inheriting the Go toolchain, `/etc/profile.d/go.sh`, and shared C/cgo build dependencies without redeclaring `GO_VERSION` or reinstalling Go packages), copies the Node/npm distribution from `web-deploy-ts-build` (Node version ownership stays solely in `Dockerfile.ts-base`), and adds dev/test-only tooling: PostgreSQL 17 server/client, pinned Helm, `yq`, Docker CLI + Compose plugin, and local media runtime libraries (`ffmpeg`, libheif AV1 plugin, etc.). The tool pins live in `docker/Dockerfile.dev-base`, which is their single owner; it has no Docker daemon or socket. Built by bootstrap from `docker/Dockerfile.dev-base` with a fixed registry-relative name; the local image is `:latest` only and is rebuilt explicitly with `--force`. Parent-project development containers build on it; it is never a runtime base and no production builder consumes it.

Base-image build order is fixed: `web-deploy-ts-base`, `web-deploy-go-base`, `web-deploy-ts-build`, `web-deploy-go-build`, then `web-deploy-dev-base` (which consumes `go-build` and copies Node from `ts-build`). Compose `bootstrap.sh`/`setup-host.sh` build all five in that dependency order; K3s `deploy.sh` under the fleet registry builds/preloads only the production lineage (`ts-base`, `go-base`, `ts-build`, `go-build`) and never requires `web-deploy-dev-base`; CI builds in the same order; K3s `bootstrap.sh` provisions stable cluster state only. Local toolkit bases are `:latest` only; after pulling or changing an owner Dockerfile, rerun `bootstrap.sh --force` (or the matching `--force` lifecycle/K3s path) so existing images are rebuilt. `scripts/checks/image-lineage.sh` is the single checker for owners, inheritance/copy stages, registry-relative toolkit refs, derived external literals, build order, production/dev separation, and CI tool pins; there is no central `versions.json` or checker-constant mirror.

Docker images are single-parent, so the development base inherits the Go build base and copies Node from the TypeScript build base instead of inheriting both runtime bases; both runtime bases remain deployment-only. The Go toolchain lives in exactly one owner - `docker/Dockerfile.go-build` - and `docker/Dockerfile.go-service`, the app templates, the media/speech builders, and remote-dev consume that build image; it is discarded and never part of a runtime base.

> **Optional override:** Set `TS_BUILD_IMAGE` in `.env` to use a custom TypeScript/Node build base, `GO_BUILD_IMAGE` for a custom Go build base, and `APP_PROD_BASE_IMAGE` for a custom production runtime image instead of the images provided by this toolkit.

## 3. Implementation: Templates & Variable Injection

We use Docker `ARG` defaults for build-time configuration and runtime environment variables for configuration:

* **Build-time** — the Dockerfile templates declare registry-relative `ARG` defaults, so a build works without any `.env` values. `IMAGE_REGISTRY` is the single prefix for every base and final image; the per-image names and their defaults live in the Dockerfile templates and `deploy/compose/.env.example`.
* **Runtime** — each long-running service loads only its own `.env.<service>` file. The one-shot seed job loads `.env.app` plus `.env.seed`; the app service never loads `.env.seed`. The shared `.env` is Compose interpolation input (and the K3s shared deployment policy input) and is never injected wholesale; Compose forwards the few shared values a service needs (such as a service token) explicitly under `environment:`. Service-only runtime values, including generic PostgreSQL pool/timing bounds and media `MEDIA_UPLOAD_*` bounds, stay in the owning service env template and are read from that file, not forwarded from `.env`. Optional service URLs empty/unset mean absent/unconfigured; required auth URLs fail at consumer config. A service therefore never receives another service's secrets or the tunnel token.
* **Container internals** — container-internal paths and service ports are fixed in `docker-compose.yml`; host paths and optional overrides are interpolated from `.env`.
* **Caddy** — reads the small set of runtime values it needs through its native `{$VAR:default}` syntax.

The authoritative list of variable names, defaults, and comments is the `.env.example` family ([`deploy/compose/.env.example`](../deploy/compose/.env.example), [`.env.app.example`](../deploy/compose/.env.app.example), [`.env.seed.example`](../deploy/compose/.env.seed.example), [`.env.media.example`](../deploy/compose/.env.media.example), [`.env.auth.example`](../deploy/compose/.env.auth.example), [`.env.speech.example`](../deploy/compose/.env.speech.example), [`.env.message.example`](../deploy/compose/.env.message.example)) plus the Dockerfile and Compose templates. This document describes the ownership and injection model, not a second copy of that list.

| Template | Configuration method |
|---|---|
| `Dockerfile.vite-go` | Docker `ARG` defaults for `IMAGE_REGISTRY`, `TS_BUILD_IMAGE`, `APP_PROD_BASE_IMAGE`, `GO_BUILD_IMAGE`, and `CADDY_IMAGE`; targets `web-build`, `caddy`, `server-build`, `prod` |
| `Dockerfile.ts` | Docker `ARG` defaults for `IMAGE_REGISTRY`, `TS_BUILD_IMAGE`, `APP_PROD_BASE_IMAGE`, and `CADDY_IMAGE`; targets `build`, `caddy`, `prod`; Node parents override `APP_PROD_BASE_IMAGE` because Compose defaults to the Go prod base |
| `Dockerfile.go-service` | Docker `ARG` defaults for the registry prefix, builder image, and main package |
| `.dockerignore` | Static exclusion list |
| `docker-compose.yml` | Build args from `.env`, app-service contract commands (`/app/start`, `/app/healthcheck`, `/app/seed`), per-service `env_file`, explicit shared `environment:` values, and volume/port interpolation |
| `Caddyfile` | Caddy native `{$VAR:default}` for the domain, ports, and upload cap; shared `(app_proxy)` snippet and `import /etc/caddy/Caddyfile.app` (parent-owned route policy) |

The root `Dockerfile` selection and `Caddyfile.app` are parent-owned. See
[App Service Contract](app-service-contract.md) for the parent/toolkit interface,
template catalog, selection, and adoption notes. Selection is owned by the
parent Compose root include set and, when K3s support is declared, matching K3s
`composition.services`; the catalog owns service metadata and optional-service
closure. Service selection is never encoded as env feature flags.

### Deployment Identity

The shared Compose/K3s identity derivation, its `.env` persistence, the design
assumptions, aliasing, namespacing, and identity-change lifecycle live in
[deployment-identity.md](deployment-identity.md).

`IMAGE_REGISTRY` prefixes both the base images and the final deployment-scoped
service images. Set it in `.env` (or export it) before deploying; Compose uses the same value for the `args:` and `image:` fields:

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
`TS_BUILD_IMAGE`, `APP_PROD_BASE_IMAGE`, and `GO_BUILD_IMAGE` are
**registry-relative names**; `IMAGE_REGISTRY` is always prefixed by the
Dockerfile. A parent needing a different Go toolchain overrides
`GO_BUILD_IMAGE` with its own registry-relative build image or owns its
Dockerfile and pins; the previous Go toolchain image and argument names have
no compatibility aliases. `CADDY_IMAGE` is a full image reference whose
default is owned by `deploy/service-catalog.json`.
The example file owns the available names and their defaults:

```env
# .env — use a different build base in the same registry
TS_BUILD_IMAGE=my-ts-build:latest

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
  → app (HTTP on APP_SERVER_PORT, sees CF-Connecting-IP: 203.0.113.42)
```

Client-IP handling (which headers are trusted, and by which service) is documented in [client-ip.md](client-ip.md). The app sees the real client IP from `CF-Connecting-IP`; `X-Forwarded-For` is never trusted.

Which routes are edge-public, capability-gated, or backend-only — and why — is
owned by the [Service Exposure Model](service-exposure.md). Network topology
and routing here; exposure decisions there.

## 5. Deployment Interface

The `web-deploy-env` submodule acts as a toolkit for your project:

* **`scripts/bootstrap.sh`**: Stable-state owner for Compose (shared implementation in `scripts/lib/env-init.sh`, `catalog.sh`, and `compose_state.py`). It validates the Compose root/selection, initializes env files (`bootstrap` is the only env-init writer), renders bounded stable `.state/compose/{selection.yml,Caddyfile,initdb.roles,stamp.json}`, creates host data directories, builds base images, symlinks (default) or copies (`--copy`) declarative shared artifacts, always symlinks utility scripts, preserves an existing parent-selected `Dockerfile`, and never manages `Caddyfile.app`. It does not derive identity or install backup timers.
* **`scripts/deploy.sh`**: Symlinked to the project root. Runtime owner: validates `.state/compose`, requires non-empty `DOMAIN`, derives/persists `DEPLOYMENT_NAME`, builds and starts the stack, always runs the standardized seed stage, waits for health, and reconciles the per-deployment host backup timer last. It never runs env-init or regenerates `.state/compose`.
* **`scripts/backup.sh`**: Symlinked to the project root. Online/no-outage data-only same-shape backup of active PostgreSQL logical databases (`pg_dump`), durable media `data/` when selected, and the plaintext sensitive auth key archive under a media destructive-cleanup hold when media is active, with strict manifest/catalog, shared `.env` policy validation, retention, and checksum verification (see [Backup & Restore](backup-restore.md)).
* **`scripts/restore.sh`**: Symlinked to the project root. Strict offline data-only replacement: verifies manifest/checksums/release pairing and restores active PostgreSQL/media/keys to clean targets while the deployment is stopped; it never starts/stops/scales workloads, never invokes deploy/seed, and leaves the deployment down with report-only reconciliation (see [Backup & Restore](backup-restore.md)).
* **Auth key operation scripts**: `scripts/auth-keys-{provision,rotate,emergency-rotate,prune}.sh` run the auth image's deployment-agnostic `keys` CLI in a one-shot Compose maintenance-window operation with shared script-level locking, run-state rerun handling, and key-archive capture. K3s wrappers (`scripts/k3s/auth-keys-*.sh`) use the same CLI through a pinned one-shot Job.
* **Opt-in K3s scripts**: `scripts/k3s/{setup-host,bootstrap,deploy,down,backup,restore}.sh` plus `scripts/k3s/auth-keys-*.sh` mirror the standard verbs for `N >= 3` K3s hosts; K3s bootstrap owns stable env/secrets/selection/namespace/PV/dir state and deploy owns runtime images/PGO/Helm/workloads/timer. The optional full-lifecycle commander `scripts/k3s/fleet.sh` delegates to them over strict SSH or explicit local transport (dry-run/local-validation by default, `--execute` required). See [K3s Fleet](k3s-fleet.md), the single published commander and bounded idempotency contract owner.
* **Split checks**: `scripts/checks/compose-deploy.sh` is the mandatory Compose baseline gate for every project (no Helm/yq/K3s values requirement); `scripts/checks/k3s-parity.sh` is the full K3s parity gate for projects declaring canonical `<project-root>/k3s-values.yaml`; `scripts/checks/deploy-contract.sh` always runs Compose baseline and conditionally runs K3s parity; `scripts/checks/caddy-policy.sh` and `scripts/checks/image-lineage.sh` own current-state edge-policy and image-lineage invariants. Committed checks are current-state-only (no stale-reference or obsolete-identifier repository scans).

## 6. Deployment layout and ownership

`web-deploy-env/` owns:

```text
services/       go-authkit, auth-server, media-server, message-server, speech-server
docker/         base/service Dockerfiles, Dockerfile.ops-tools, initdb/
deploy/compose/ docker-compose.yml, services/*.yml fragments, Caddyfile,
                caddy/services/*.caddy snippets, .env*.example
deploy/k3s/     charts/{platform,app}, jobs/, postgres/, values/
deploy/host/    host systemd backup oneshot/timer templates
templates/      parent app image templates (Dockerfile.vite-go, Dockerfile.ts, .dockerignore)
scripts/        standard lifecycle + k3s/ + auth-keys-* + checks/ + lib/ + tests/
docs/           authoritative contracts and runbooks
```

Path mapping (parent root symlinks are maintained by `bootstrap.sh`; no other
old-path compatibility aliases exist):

| Old path | New path |
| --- | --- |
| `go-authkit/`, `{auth,media,message,speech}-server/` | `services/go-authkit/`, `services/{auth,media,message,speech}-server/` |
| `Dockerfile.{dev-base,go-base,ts-base}` | `docker/Dockerfile.{dev-base,go-base,ts-base}` (`Dockerfile.ts-build`/`Dockerfile.go-build` are new toolkit build owners) |
| `templates/Dockerfile.go-service` | `docker/Dockerfile.go-service` |
| `templates/docker-compose.yml`, `templates/Caddyfile` | `deploy/compose/docker-compose.yml`, `deploy/compose/Caddyfile` |
| `templates/.env*.example` | `deploy/compose/.env*.example` |
| new `docker/initdb/`, `docker/Dockerfile.ops-tools` | DB/role-only provisioning + local backup/restore helper image |
| new `deploy/host/`, `deploy/compose/services/`, `deploy/compose/caddy/services/` | host timer units, Compose service fragments, Caddy route snippets |
| new `deploy/k3s/` | Helm charts, one-shot Job templates, PGO PostgresCluster/pgBackRest config, example values |
| parent `docker-compose.yml`, `Caddyfile`, root utility scripts | symlinks retargeted to new paths; `Dockerfile` stays `templates/*` |

## 7. Canonical service/database/role inventory

`docker/initdb/01-provision.sh` is the single generic owner of logical DB/role
provisioning, driven by a strict active-roles file (`role:database:passwordEnv`)
generated from catalog metadata for selected services; services connect only
with their dedicated login role and never the cluster superuser. Schemas are
owned by each service's embedded `schema.sql` (or Go schema string) and
initialize on a fresh/current-shape database under a startup advisory lock.
`auth` and `app` are core; `media`, `message`, and `speech` are optional and
selectable including an empty optional selection (core-only).

| Component | Compose / Helm owner | Logical DB | Login role | Durable filesystem state | Ephemeral state | Notes |
| --- | --- | --- | --- | --- | --- | --- |
| auth | Compose `auth` / `platform` chart | `auth` | `auth_app` | signing keys (key dir/Secret, read-only to replicas) | none | core; key lifecycle A5 |
| media | Compose `media` / `platform` chart | `media` | `media_app` | media `data/` (token-named originals/derivatives) on shared RWX root | media `tmp/` (`MEDIA_TMP_DIR` upload/scratch work; never backed up) | optional selectable service; shared storage A2 |
| message | Compose `message` / `platform` chart | `message` | `message_app` | none | none | optional selectable service; SMTP egress only |
| speech | Compose `speech` / `platform` chart | `speech` | `speech_app` | none (models baked in image) | per-connection sockets/model memory | optional selectable service |
| app | Compose `app` + `seed` / `app` chart | `app` | `app_app` | none in starter (DB only) | none | core |
| seed | Compose one-shot `seed` / app chart seed Job | `app` | `app_app` | none | none | standardized mandatory seed stage; runtime + seed secrets |
| caddy | Compose `caddy` / app chart | none | none | none (SPA assets baked in image) | tmpfs `/config`, `/data`, `/tmp` | shared perimeter |
| tunnel | Compose `tunnel` / app chart | none | none | none | none | outbound Cloudflare Tunnel |
| postgres | Compose `postgres` / PGO `PostgresCluster` | active service DBs | per-service roles | local PG data (Compose host volume / K3s volumes) | temp/WAL working files | superuser only for provisioning/ops |
| registry | n/a / pinned host `oci-registry-host` static pod | none | none | hostPath registry data dir | none | required for fleet release digests |

PostgreSQL connection/pool keys are generic service config:
`DATABASE_URL`, `DATABASE_MAX_OPEN_CONNS` (default 8),
`DATABASE_MAX_IDLE_CONNS` (default 2), `DATABASE_LOCK_MAX_CONNS` (default 8).
For Compose they live in each consuming service's `.env.<service>` template and
are read from that file (not forwarded from `.env`); for K3s the charts inject
their values/chart defaults. Media, message, and speech also read the optional
connection timing keys (`DATABASE_CONN_MAX_LIFETIME`,
`DATABASE_CONN_MAX_IDLE_TIME`, `DATABASE_HEALTH_CHECK_PERIOD`) from their service
env files. Services have no deployment-mode branches; Compose and K3s differ
only in deployment-owned values, mounts, Secrets, and charts.

Breaking schema changes use the guarded operator reset owner:
`scripts/deploy.sh --reset-schemas <list>` or
`scripts/k3s/deploy.sh --reset-schemas <list>`. Services must be stopped, the
target list and confirmation are required, only named logical DBs are
dropped/recreated through `docker/initdb/01-provision.sh`, other
DBs/media/keys/backups are preserved, and a reset record is written. There is
no migration/compatibility path.

## 8. Parent-owned composition contract

Every project supports single-host Compose deployment as the mandatory
baseline. K3s support is optional and is declared solely by the presence of
the canonical `<project-root>/k3s-values.yaml` file or symlink; there is no
mode/capability flag and a K3s-only project is unsupported.

- **Compose baseline:** the parent root `docker-compose.yml` uses the
  documented block mapping `include:` form and includes the core files,
  `services/auth-keys.yml`, and `services/seed.yml` from the catalog plus only
  its selected optional service fragments and matching route snippets. Empty
  optional selection means core-only (`auth`, `app`, `seed`, `caddy`, `tunnel`,
  `postgres`). `scripts/checks/compose-deploy.sh` validates this current
  baseline; Compose lifecycle scripts are K3s-unaware.
- **K3s declaration:** `scripts/lib/compose_state.py` parses the same Compose
  root selection. `k3s-values.yaml` `composition.services` (missing or `[]`
  means core-only) must match the Compose root optional selection; the
  platform/app charts render only active services and use the shared filtered
  Caddyfile renderer. `k3s/bootstrap.sh`/`k3s/deploy.sh` call the shared
  lightweight `k3s-config.sh` declaration validator before mutation; full
  template/chart parity is owned by `scripts/checks/k3s-parity.sh`, which runs
  only for K3s-declared projects (Compose-only projects never require Helm or
  yq). `scripts/checks/deploy-contract.sh` dispatches both.
- **Standardized seed:** both modes always create and use `.env.seed` and run
  the seed stage; no seed-omission path exists.
- **Catalog ownership:** `deploy/service-catalog.json` and
  `scripts/lib/catalog.sh` own service metadata, selection closure, routes,
  roles, images, and topology facts; no service-enabled env flags or generated
  chart specs exist.

## 9. Declared K3s host-role model

The fleet path is opt-in for `N >= 3` home Linux servers. Role membership is
declared explicitly in the K3s values `hostRoles` map; scripts apply only the
local hostname's declared roles and never auto-detect roles. Supported roles:
`k3s-control-plane`, `k3s-agent`, `nfs-media-export`, `nfs-backup-export`,
`oci-registry-host`, `auth-key-host`, `backup-timer-host`. At least three
control-plane hosts are required; `nfs-media-export` and `nfs-backup-export`
must be distinct hosts when media is active. `exportHosts` must agree with
active roles and `hostPaths`/`uidGid` must provide absolute paths and valid
ownership for active infrastructure. `k3s/bootstrap.sh` writes role-host
metadata under `<web-deploy-env>/.state/`, creates cluster-scoped PVs and
derived deployment directories, and verifies storage/export/fsync/UID/NTP,
registry reachability, and key-host permissions. See [K3s Fleet](k3s-fleet.md)
for the illustrative three-host placement, outage impacts, and host-loss drills.

## 10. Maintenance Workflow

To keep environments synchronized:

* **New Dependency?** Add it to the project's own manifest and lockfile; the selected Dockerfile template installs it. If the build itself must change, select another toolkit template or own the root `Dockerfile`, and override `TS_BUILD_IMAGE`/`APP_PROD_BASE_IMAGE`/`GO_BUILD_IMAGE` (registry-relative) or `CADDY_IMAGE` (full image reference) as needed.
* **Configuration Update?** Edit your local `.env` (and the per-service files) with new credentials or domain settings. `bootstrap.sh` never overwrites or merges env files; rerun it only to refresh templates or generate a missing secret.
* **Stable selection/env/secret change?** Rerun bootstrap (to update `.state/compose` / K3s stable state), then deploy. Selection edits without bootstrap fail closed in deploy.
* **Upgrade Infrastructure?** Update the `web-deploy-env` submodule. Rerunning `bootstrap.sh` refreshes symlinked templates and scripts to the latest standard defined in the submodule. Copied templates (`--copy`) are project-owned and are not overwritten without `--force`.
