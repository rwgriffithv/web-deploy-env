# Multiple Deployments on One Host

Run more than one deployment on the same host without sharing Compose projects,
networks, containers, deployment-scoped images, data, or tunnels.

Each deployment is a separate trust domain; service-local scoping inside one
deployment is not a security boundary between mutually untrusted apps (see
[Deployment identity](deployment-identity.md#trust-domain)). All steps run on
the host machine, not inside a devcontainer. Each deployment is a separate
directory with its own `DOMAIN`, `TUNNEL_TOKEN`, `data/`, and `backups/`; see
[Deployment identity](deployment-identity.md) for the shared Compose/K3s naming
formula, isolation, aliasing, and direct-Compose contract.

Compose `deploy.sh` is the only Compose script that derives identity (physical
project-directory basename + effective `.env DOMAIN`), persists
`.env DEPLOYMENT_NAME`, and reconciles the per-deployment host backup timer;
`bootstrap.sh` owns stable env files/data/selection state and never derives
identity or installs timers. Auxiliary scripts consume the cached identity.
Backup schedule/retention/space policy lives in the shared project `.env`
(`BACKUP_PERIOD`, `BACKUP_RETENTION_DAYS`, `BACKUP_MAX_BYTES`) for both Compose
and K3s; validation is owned by `scripts/lib/backup-config.sh` and the shared
`env.sh` parser, with details in [Backup & Restore](backup-restore.md).

## Quick Start

Prerequisites:

- Host setup already ran (`./web-deploy-env/scripts/setup-host.sh`) and the
  primary deployment is bootstrapped and running.
- A second domain and a second Cloudflare tunnel token, or the willingness to
  create a tunnel (see [Cloudflare setup](cloudflare-setup.md)).

Run these from the primary checkout. The examples use `my-app` for the primary
directory and `my-app-dup` for the second; substitute your own names.

```bash
# 1. Second checkout
git worktree add ../my-app-dup -b test/dup-deployment
cd ../my-app-dup
git submodule update --init --recursive

# 2. Copy and edit the env files
cp ../my-app/.env ../my-app/.env.app ../my-app/.env.seed ../my-app/.env.media ../my-app/.env.auth ../my-app/.env.speech ../my-app/.env.message .
chmod 600 .env .env.app .env.seed .env.media .env.auth .env.speech .env.message
sed -i '/^DEPLOYMENT_NAME=/d' .env
${EDITOR:-vi} .env    # set DOMAIN and TUNNEL_TOKEN

# 3. Bootstrap and deploy
./web-deploy-env/scripts/bootstrap.sh
./deploy.sh
```

`DOMAIN` plus the physical directory basename determine the deployment name; see
[Deployment identity](deployment-identity.md). Keep the project basename or
`DOMAIN` different from the primary deployment: identity intentionally aliases
two directories with the same basename and domain (no full-path encoding).

---

## 1. Create the Second Checkout

### Worktree (recommended)

A worktree is the same commit in a second directory, ideal for testing or running
a duplicate deployment alongside the primary.

```bash
cd ~/src/my-app
git worktree add ../my-app-dup -b test/dup-deployment
cd ../my-app-dup
git submodule update --init --recursive
git submodule status
```

Compare the submodule SHAs with the primary:

```bash
(cd ../my-app && git submodule status)
```

Keep both checkouts on the same submodule commits. Use a clone instead when the
two deployments must track different branches or submodule versions.

### Clone (alternative)

```bash
git clone https://example.com/org/my-app.git ~/src/my-app-dup
cd ~/src/my-app-dup
git submodule update --init --recursive
```

---

## 2. Configure the Environment

`.env*` is gitignored, so a new checkout starts without it. Copy the primary's
files, then adjust the values that must differ. (If you run bootstrap first, it
creates missing env files verbatim from the examples with required active
values empty; the copy procedure below remains the way to inherit the primary's
settings.)

```bash
cp ../my-app/.env ../my-app/.env.app ../my-app/.env.seed ../my-app/.env.media ../my-app/.env.auth ../my-app/.env.speech ../my-app/.env.message .
chmod 600 .env .env.app .env.seed .env.media .env.auth .env.speech .env.message
sed -i '/^DEPLOYMENT_NAME=/d' .env
```

> **Critical:** delete or update `DEPLOYMENT_NAME` before running auxiliary
> commands. Compose `deploy.sh` recomputes and overwrites it, but `down.sh`,
> `backup.sh`, `restore.sh`, and `docker compose` consume the cached value; with
> the primary's value, `./down.sh` or `docker compose down` in the new directory
> would tear down the **primary**. Shell overrides (`DOMAIN`/`DEPLOYMENT_NAME`)
> are per-invocation operator responsibility with no stale-export detection.

Edit `.env`:

```env
DOMAIN=<the second public hostname>
TUNNEL_TOKEN=<the second tunnel token>
```

Use real values. `DOMAIN` must be non-empty for `deploy.sh` (and K3s lifecycle
scripts) to derive the deployment identity; there is no other script-side
domain format validation, and invalid domain or tunnel token values are reported
by the consuming process (Caddy/Helm/app/message/speech or cloudflared).
Canonical spelling is one lowercase hostname with no scheme, path, or trailing
slash. Placeholder strings are not special-cased by the scripts.

Edit the service files only if the two deployments need different behavior. The
variable names and defaults live in the `.env*.example` templates; see
[Configuration](../README.md#1-configuration).

Check for absolute host paths that would make the deployments share storage:

```bash
grep -nE '^(HOST_(POSTGRES|MEDIA|AUTH_KEY)_DIR|BACKUP_DIR)=' .env
```

If any are set to absolute paths, point them inside the new directory or comment
them out to use the `./data/...` and `./backups` defaults.

---

## 3. Obtain a Second Tunnel

Each deployment needs its own tunnel token and public hostname.

- **Already have a second tunnel?** Confirm it belongs to a different tunnel than
  the primary (different name/ID and public hostname), and use its token.
- **Need to create one?** Follow [Cloudflare setup](cloudflare-setup.md). The
  route's service URL is always `http://caddy:80`.

Key rules:

- Use a **different hostname** from the primary; each hostname resolves to one
  tunnel.
- Use a **different token**. Reusing the primary's token joins both `cloudflared`
  containers to the same tunnel and load-balances traffic between deployments.
- The public hostname must match `DOMAIN` exactly, with no scheme or trailing
  slash.

---

## 4. Choose the Registry Prefix

Optional. `IMAGE_REGISTRY` defaults to `local` and prefixes both the shared base
images and the deployment-scoped service images; see
[Deployment identity](deployment-identity.md#what-is-namespaced) for the mapping.
Leaving it at `local` is fine unless you want a distinct namespace, a shared
cache you plan to push, or an explicit registry-path test.

Set it **before bootstrap**, because bootstrap builds the base images under that
prefix:

```env
# .env
IMAGE_REGISTRY=testreg
```

- `testreg` does not have to be a reachable registry; bootstrap tags the base
  images locally. Use a real namespace (e.g. `ghcr.io/org`) only if you also plan
  to push.
- An exported `IMAGE_REGISTRY` in the shell overrides `.env`; unset it if you
  want the file to win.
- Changing the prefix later requires rerunning bootstrap so the bases exist under
  the new prefix.

See [Deployment strategy](deployment-strategy.md) for the image lineage.

---

## 5. Bootstrap and Deploy

```bash
./web-deploy-env/scripts/bootstrap.sh
./deploy.sh
```

Bootstrap validates the Compose root/selection, creates host data directories,
generates missing env files/secrets/DSNs for selected services, renders the
bounded `.state/compose` selection files, builds base images under
`IMAGE_REGISTRY`, and links infrastructure templates; see
[Setup and bootstrap](../README.md#3-setup-and-bootstrap) for details and
`--copy` versus symlinks.

If bootstrap warns that it could not `chown` the data directories to `1000:1000`,
run the `sudo chown -R ...` command it prints.

`deploy.sh` validates `.state/compose`, derives and persists
`DEPLOYMENT_NAME`, builds active service images, always runs the standardized
seed stage, starts this deployment, waits for health, and reconciles this
deployment's host backup timer last. Selection or stable env/secret changes
require rerunning bootstrap before deploy. The deployment name and its
derivation are in [Deployment identity](deployment-identity.md); the deploy
stages are in the [deploy script walkthrough](deploy-script.md).

---

## 6. Verify Isolation

```bash
docker compose ls
docker ps --format 'table {{.Names}}\t{{.Label "com.web-deploy-env.deployment"}}\t{{.Status}}'
docker network ls | grep my-app
grep '^DEPLOYMENT_NAME=' .env
(cd ../my-app && grep '^DEPLOYMENT_NAME=' .env)
```

Expected:

- Two Compose projects with distinct names.
- Active long-running containers per deployment (all-optional starter has seven;
  core-only has core services only), each labelled with its own deployment name.
- Three networks per deployment (`_frontend`, `_backend`, `_egress`).
- Distinct `DEPLOYMENT_NAME` values.

- **Two deployments are separate trust domains:** verify the distinct
  `DEPLOYMENT_NAME` values, project/network sets, and tunnel tokens above. Data
  isolation inside one deployment (for example `source_app` or media
  namespaces) is not a security boundary between co-hosted apps; only separate
  deployments provide that.

Verify the registry prefix. Substitute your own prefix for `testreg`, or
`local` if you skipped step 4:

```bash
docker images --filter 'reference=testreg/web-deploy-*'
docker images --filter 'reference=testreg/my-app-dup-*'
docker compose config | grep -E 'image:|IMAGE_REGISTRY'
(cd ../my-app && docker images --filter 'reference=local/web-deploy-*')
```

Expected:

- The base images under the chosen prefix.
- The deployment-scoped service images under the chosen prefix.
- `docker compose config` resolves the same `IMAGE_REGISTRY`.
- The primary keeps its own prefix and images.

> `docker compose config` prints secrets. Filter the output as above; do not paste
> it unfiltered.

Verify the tunnels:

```bash
docker compose logs --tail=20 tunnel
```

Each tunnel should show **Healthy** with **1 connector** in the Cloudflare
dashboard. Two connectors on one tunnel means both deployments share a token.

Verify data isolation by creating content (for example a media upload or a
setting) in one deployment and confirming it does not appear in the other.

---

## 7. Operate and Tear Down

```bash
cd ~/src/my-app-dup
./down.sh
docker compose ls
```

`down.sh` stops only this deployment's project using the cached
`DEPLOYMENT_NAME`; `data/`, `.env*`, `backups/`, and the installed per-deployment
host backup timer (`web-deploy-backup-<deployment>.{service,timer}`) are
untouched. Disable scheduled backups with `BACKUP_PERIOD=off` in `.env` and
rerun deploy retainer reconciliation (or `systemctl disable --now` the unit);
backup timer behavior is owned by [Backup & Restore](backup-restore.md).

Remove the worktree after stopping the deployment:

```bash
cd ~/src/my-app
git worktree remove my-app-dup --force
git branch -D test/dup-deployment
git worktree list
```

> `git worktree remove --force` deletes the directory including `.env*`, `data/`,
> and `backups/`. Run `./backup.sh` first if you want to keep anything.

Remove the deployment-scoped images if you want the disk back. Substitute the
actual registry prefix and deployment name:

```bash
docker images --filter 'reference=testreg/my-app-dup-*'
```

Base images under a custom registry prefix are shared by any deployment using
that prefix; remove them only when no deployment needs them.

A clone is removed by deleting its directory.

---

## Troubleshooting

| Symptom | Check |
|---|---|
| **502 from the tunnel** | The route's service URL must be HTTP → `http://caddy:80`; `docker compose ps` should show `caddy` healthy. |
| **Redirect loop** | Do not edit the Caddyfile's `http://{$DOMAIN}`; it must stay HTTP behind the tunnel. |
| **Tunnel inactive** | `docker compose logs tunnel`; verify `TUNNEL_TOKEN` matches the second tunnel. |
| **Both domains serve the same site** | Both tunnels use the same token, or DNS points at the wrong tunnel. Each deployment needs its own token and hostname. |
| **`down.sh` stops the wrong deployment** | A stale `DEPLOYMENT_NAME` copied from the primary's `.env`. Delete it (or rerun this deployment's `deploy.sh`) and rerun. |
| **Identity collision/alias** | Same physical directory basename and same `DOMAIN` in two directories intentionally alias to the same identity (no full-path encoding). Give one a distinct basename or `DOMAIN`. |
| **Base image not found** | `IMAGE_REGISTRY` was set after bootstrap. Set it in `.env` and rerun `bootstrap.sh`. |
| **Port conflicts** | None expected: the template publishes no host ports; each Caddy binds `:80` inside its own network. |
| **Host load** | `docker stats --no-stream`; the media service is the heavy one. |
| **Token leakage** | `docker inspect` exposes `TUNNEL_TOKEN`; do not paste `docker inspect` or `docker compose config` output. |

---

## Related

- [Deployment identity](deployment-identity.md) — naming, assumptions, aliasing, namespacing, identity-change lifecycle
- [Backup & Restore](backup-restore.md) — shared `.env` policy, host timer controls, restore/drill rules
- [Lifecycle Scripts](lifecycle-scripts.md) — bootstrap/deploy ownership split and shared parser contract
- [Cloudflare setup](cloudflare-setup.md) — tunnel creation and routing
- [Deployment strategy](deployment-strategy.md) — image lineage and configuration
  injection
- [README](../README.md) — service architecture and operation
