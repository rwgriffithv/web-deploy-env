# K3s Fleet (opt-in, N >= 3 home Linux servers)

Compose single-host deployment is the mandatory baseline for every project.
K3s is optional per project and is declared solely by the presence of the
canonical `<project-root>/k3s-values.yaml` file or symlink (no mode/capability
flag; K3s-only projects are unsupported). The K3s path is the approved opt-in
fleet deployment for three or more home Linux servers using K3s, Helm,
PostgreSQL (Crunchy Postgres Operator + pgBackRest), host kernel NFSv4.1
exports, a pinned local OCI registry, and per-deployment host systemd backup
timers. There is no cloud storage, S3/R2, NAS appliance, or disk partitioning.

## Prerequisites and values ownership

- **Canonical declaration:** every K3s project has
  `<project-root>/k3s-values.yaml` (file or symlink). Lifecycle scripts and
  `scripts/validators/k3s-parity.sh` use the shared resolver
  `scripts/lib/k3s-runtime.sh:k3s_resolve_values_path`; an explicit
  `--values FILE` or shell `K3S_VALUES_FILE` may select alternate content but
  the canonical declaration must still exist. `K3S_VALUES_FILE` is
  shell/fleet-only and never read from `.env`. This repository's root
  `k3s-values.yaml` symlinks `deploy/k3s/values/starter-values.yaml`.
- **Mandatory `yq`:** K3s values parsing/serialization requires `yq`
  (version owned by `docker/Dockerfile.dev-base`, inherited by the
  devcontainer; no awk fallback). `k3s-config.sh` and `k3s/setup-host.sh`
  require it to be present; CI copies are checked against the owner by
  `image-lineage.sh`. Compose-only projects never require `yq` or Helm.
- **Strict documented YAML subset:** `scripts/lib/k3s-config.sh` pre-scans with
  a repo-owned python3 lexical check rejecting duplicate keys and anchors/aliases/
  merge keys/tags before invoking `yq`, then validates shape and catalog facts.
- **Current-shape values fields:** top-level values-file `publicOrigin` and
  `backup` are not part of the current schema and are rejected with actionable
  errors naming `.env DOMAIN` and `.env BACKUP_*`. `PUBLIC_ORIGIN=https://${DOMAIN}`
  is derived from the shared project `.env DOMAIN`; backup
  period/retention/max-bytes come from shared `.env`
  `BACKUP_PERIOD`/`BACKUP_RETENTION_DAYS`/`BACKUP_MAX_BYTES` validated by
  `scripts/lib/backup-config.sh`. There is no values fallback.

## Host roles and declared topology

Roles are declared explicitly per hostname in the values `hostRoles` map
(bare `[A-Za-z0-9][A-Za-z0-9._-]*` keys; quoted/out-of-grammar/duplicate keys
fail closed). Scripts apply only the current hostname's declared roles and
never auto-detect roles. Supported roles (authority:
`deploy/service-catalog.json`):

| Role | Responsibility |
| --- | --- |
| `k3s-control-plane` | Embedded-etcd control plane; at least three required for quorum. |
| `k3s-agent` | Worker node; mutually exclusive with control-plane on one host. |
| `nfs-media-export` | Host kernel NFSv4.1 export of the shared media root (`data/` durable, `tmp/` scratch); required only when media is selected. |
| `nfs-backup-export` | Distinct host kernel NFSv4.1 export for pgBackRest, media/key archives, manifests, and catalogs. |
| `oci-registry-host` | Pinned host OCI registry static pod and hostPath data directory; cluster image infrastructure, never backed up. |
| `auth-key-host` | Owner of `HOST_AUTH_KEY_DIR` (`0700`/`0600` non-root), key-operation scripts, and key one-shot Jobs. |
| `backup-timer-host` | Runs the per-deployment host systemd backup timer/oneshot and `k3s/deploy.sh`. |

Topology validation (`k3s_validate_values_shape`/declaration validation) checks:

- all roles are catalog-allowed, control-plane/agent are not combined, and at
  least three control-plane hosts exist;
- singleton roles required by the active composition are present;
- when media is selected, `nfs-media-export` and `nfs-backup-export` resolve to
  distinct hosts;
- `exportHosts.*` (`media`, `backup`, `registry`, `authKeys`, `backupTimer`)
  must be present for active roles and agree with `hostRoles`;
- `hostPaths.{mediaExport,backupExport,registryData,authKeys}` must be absolute
  paths for active infrastructure (`mediaExport` only when media is selected);
- `uidGid.{media,backup,registry,authKeys}` must be `UID:GID` for active
  infrastructure (starter values include `authKeys`).

`k3s/bootstrap.sh` writes resolved role metadata to
`<web-deploy-env>/.state/k3s-role-hosts.json` after node/key/probe/timer checks
and fails if media/backup resolve to the same host. The illustrative placement
maps control-plane hosts A/B/C with media/backup exports on distinct hosts and
key/registry/timer roles colocated only where the role contract allows.

## Shared `.env` and environment initialization

`scripts/lib/k3s-runtime.sh` auto-sources the shared identity/origin logic.
Every K3s lifecycle script recomputes deployment identity read-only from the
physical project-directory basename and effective `.env DOMAIN` using
`scripts/lib/deployment-name.sh` (`DEPLOYMENT_NAME`,
`K3S_RESOURCE_NAME`, `NAMESPACE=K3S_RESOURCE_NAME`, identity digest,
`PUBLIC_ORIGIN`). Only `k3s/bootstrap.sh` persists the derived
`.env DEPLOYMENT_NAME` cache; stale cached values are ignored by other K3s
scripts. See [Deployment identity](deployment-identity.md).

All K3s state lives under `<web-deploy-env>/.state` (shared host role metadata,
runtime scratch `.state/k3s/runtime/<invocation>/`, locks, reports, markers);
per-deployment data lives under derived child paths:

- backup export: `<hostPaths.backupExport>/<K3S_RESOURCE_NAME>` (remote root
  `/backup/<K3S_BACKUP_REL_ROOT>` with default `backups`);
- auth keys: `<hostPaths.authKeys>/<K3S_RESOURCE_NAME>`;
- media (when selected): `<hostPaths.mediaExport>/<K3S_RESOURCE_NAME>`;
- cluster PVs: `backup-pv-<K3S_RESOURCE_NAME>` and (when media is selected)
  `media-pv-<K3S_RESOURCE_NAME>`;
- image repository prefix: `<imageRegistry>/<K3S_RESOURCE_NAME>` where
  `imageRegistry` defaults to `REGISTRY_HOST:5000/web-deploy`.

`k3s/bootstrap.sh` initializes `.env`, `.env.app`, `.env.seed`, `.env.auth`,
and for selected optional services `.env.media`/`.env.message`/`.env.speech`
(and required tokens/DSNs/message content key/cursor key) from the shared
`deploy/compose/.env*.example` templates using the shared
`scripts/lib/env-init.sh` initializer: mode `600`, copy-on-create, atomic,
verbatim parent `.env.app`/`.env.seed` guidance, generated secrets only for
selected services, and never overwriting existing files. Auth and seed are core
and always initialized/used; optional service files are absent/preserved when
not selected. Required values (`DOMAIN`, `TUNNEL_TOKEN`) remain active and
empty until the operator sets them. Existing env files are never overwritten,
merged, or migrated. `k3s/bootstrap.sh` and the fleet commander do not run the
parent project's additive `.env.app`/`.env.seed` key step; parent projects
relying on parent-owned keys run the parent local `./setup.sh --k3s --stage
bootstrap` on the admin target where appropriate. `k3s bootstrap` persists the
derived `.env DEPLOYMENT_NAME`.

`k3s/deploy.sh` never runs env-init or regenerates bootstrap state. It verifies
the bootstrap-owned `web-deploy-bootstrap-state` stamp and stable objects
read-only before any build/push/PGO/Helm/timer mutation. The stamp records
catalog SHA, selected optional IDs, values selection digest, active initdb
roles hash, and expected key sets for stable Secrets/ConfigMaps
(`app-db-credentials`, `postgres-app-secrets`, `platform-service-tokens`,
`app-runtime-secrets`, `tunnel-secrets`, `app-seed-secrets`, `initdb-owner`).
The `app-runtime-secrets` key set includes its selected app-content projection
keys, including optional rotation keys when non-empty (see
[Lifecycle Scripts](lifecycle-scripts.md#env-initialization)). Any
catalog/selection/env drift requires `k3s/bootstrap.sh` then `k3s/deploy.sh`;
missing/stale/mismatched state fails closed.

## Compose/K3s selection parity and validators

Optional services (`media`, `message`, `speech`) may be omitted, including an
empty selection (core-only: `auth`, `app`, `seed`, `caddy`, `tunnel`,
`postgres`). Auth is core. Parent-owned selection is the Compose root include
set (`docker-compose.yml` always includes core files,
`services/auth-keys.yml`, `services/seed.yml`, plus selected optional fragments
and route snippets). K3s values `composition.services` (missing or `[]` means
core-only) must match the Compose root optional selection exactly. There are no
service-enabled env flags or generated chart specs.

- `scripts/lib/k3s-config.sh` exposes the shared lightweight declaration
  validator `k3s_validate_lifecycle_declaration` (canonical declaration, strict
  shape/subset, optional selection/seed parity against the Compose root; no
  Docker/Helm). `k3s/bootstrap.sh`, `k3s/deploy.sh`, `k3s/restore.sh`, and
  `k3s/fleet.sh` call it directly before mutation.
- `scripts/validators/compose-deploy.sh` is the mandatory Compose baseline gate
  (Docker Compose + python3; no Helm/yq).
- `scripts/validators/k3s-parity.sh` is the full real-render K3s gate (Docker
  Compose, Helm, mandatory `yq`, python3) and runs only when the
  canonical `k3s-values.yaml` declaration exists. It validates selected-set
  parity, direct service-ID chart rendering, DNS/port, mounts, probes/grace,
  env/URL/issuer contracts, connection budget, initdb/Caddy/backup contracts.
- `scripts/validators/deploy-contract.sh` always runs Compose baseline and
  conditionally runs K3s parity.
- `scripts/validators/caddy-policy.sh` and `scripts/validators/image-lineage.sh` own
  current-state edge-policy and image/tool lineage invariants (including the
  single yq owner/inheritance and CI pin checks).
- Validators are current-state-only and never scan the repository, docs, tests,
  or history for obsolete identifiers/old references; regression suites for
  scripts, libraries, and validators live in `scripts/tests/`.

## Fleet commander (optional full-lifecycle orchestration)

`web-deploy-env/scripts/k3s/fleet.sh` is the optional single-commander
entrypoint. It delegates every action to the authoritative host-local scripts
above; it does not duplicate K3s, NFS, registry, key, deploy, backup, restore,
or schema-reset logic. The parent demo entrypoint delegates to it with
`./setup.sh --k3s --fleet <fleet args...>`.

The commander runs from one machine (a declared host using explicit
`ADDRESS=local`, or an undeclared external dispatcher over SSH). The fleet
admin target is pinned to the declared `backup-timer-host`; there is no
admin-host override key. Change the host that owns admin/stateful actions by
changing the declared roles/topology in the values file.

### Actions and flags

| Stage | Target | Behavior / flags |
| --- | --- | --- |
| `all` (default) | all declared hosts, then auth-key target and admin | `setup-host` on all hosts (first control-plane first, token to joiners) -> readiness barrier -> `bootstrap` on admin -> `auth-keys-provision` on auth-key-host -> `deploy` on admin. Supports `--force` (setup-host/bootstrap only) and `--skip-build` (deploy only). |
| `setup-host` | all declared hosts | Host setup/join (first control-plane first), then readiness barrier. Supports `--force`. |
| `bootstrap` | admin | Readiness barrier then bootstrap. Supports `--force`. |
| `auth-keys-provision` | auth-key-host | Convergent provision no-op/Secret heal; run before auth starts. |
| `auth-keys-rotate` / `auth-keys-prune` / `auth-keys-emergency-rotate` | auth-key-host | Maintenance-window key mutations; completed runs are explicit new operations. |
| `deploy` | admin | Deploy on `backup-timer-host`; supports `--skip-build`. |
| `schema-reset` | admin | `k3s/deploy.sh --reset-schemas LIST`; requires `--reset-schemas LIST` and shell-inherited `RESET_SCHEMAS_CONFIRM` for `--execute`. |
| `backup` | admin | Online backup; supports wrapper `--backup-dry-run` (forwards stage `--dry-run`, still requires `--execute`). |
| `down` | admin | Stops workload releases, retains data; no `.env` prerequisite. |
| `restore` | admin | `k3s/restore.sh`; requires explicit `--restore-backup TARGET` and `--yes` for `--execute`; supports `--restore-target-time TIME` (ISO-8601 UTC) and `--restore-accept-drift`. There is no implicit newest target and no `--drill`; the drill remains a host-local procedure. |

`k3s/fleet.sh --help` is the CLI option reference. Action classes are
convergent (`setup-host`, `bootstrap`, `auth-keys-provision`, `deploy
--skip-build`, `down`), rebuild-convergent (`deploy` without `--skip-build`),
explicit-new-operation (`backup`, completed key mutations), maintenance-window
(key mutations), and destructive-guarded (`schema-reset`, `restore`). `all`
never includes backup, down, restore, schema-reset, or key mutations.

### Profile, precedence, and dry-run

The real connection/profile file is the gitignored project-root
`.env.k3s-fleet` (regular non-symlink file, mode `600`); the tracked
authoritative key list and comments are
[`deploy/k3s/.env.k3s-fleet.example`](../deploy/k3s/.env.k3s-fleet.example).
The profile is parsed with the shared env parser, never sourced. Precedence is
CLI > shell > profile, with per-host values beating global values. Per-host
keys are normalized from declared hostnames; unknown keys, keys that collide
after normalization, secret/token/confirmation values, and invalid field shapes
fail closed. The commander never reads `.env*` contents; preflight checks only
presence/mode where required. Relative `--values`/`--config`/default profile
paths resolve from the project root. Advanced SSH options belong in
`~/.ssh/config`; the profile supports only validated user, port, identity file,
proxy jump, address, project directory, and kubeconfig fields.

Remote project directories are **optional**: when no per-host/global
`K3S_FLEET_REMOTE_DIR`/`PROJECT_DIR` or `--remote-dir` is given, the commander
uses its own resolved local physical project directory (`LOCAL_PROJECT_DIR`)
on every declared node (no `/opt` default or per-host path rewriting). Target
directories must contain `.env` and the `web-deploy-env` checkout at the same
relative path.

Stage-env forwarding is an explicit non-secret allowlist per stage group
mirrored in `.env.k3s-fleet.example`; secrets and `.env`-owned keys (tokens,
passwords, DSNs, `DEPLOYMENT_NAME`/`PUBLIC_ORIGIN`, `.env` `DOMAIN`,
`BACKUP_*` policy values, `K3S_TOKEN`, `RESET_SCHEMAS_CONFIRM`, `KUBECONFIG`,
`.env`/live paths, resolved host names, `K3S_VALUES_FILE`, drill-only
`K3S_LIVE_PROJECT_DIR`/`K3S_LIVE_VALUES_FILE`, etc.) are excluded or rejected
and are never forwarded. Backup PV/PVC/media override keys are not part of the
fleet profile or stage allowlist. Drill live context must be set in the invoking
shell on the target host, not in the profile.

Dry-run is the default (and `--execute` is required for any network or stage
mutation). Dry-run is **local validation only, not preflight**: it validates
local inputs, topology, profile, and delegated script availability, prints the
ordered plan with roles, pinned targets, transports, forwarded stage-env key
names, action classes, side-effect summaries, and guard presence, and exits 0
without SSH, token fetch, stage execution, run-state mutation, or execute lock.
`--execute` with `--dry-run` is rejected.

### Execute safety, transport, and guards

- `--execute` takes a local `flock` under the toolkit checkout
  (`web-deploy-env/.state/k3s-fleet.lock`), runs read-only phase preflight
  checks owned by `lib/k3s-fleet.sh` (SSH/local connectivity, target identity,
  absolute project directory, delegated script containment/executable, values
  file SHA-256, phase-specific sudo/kubeconfig/`.env` mode checks), then executes
  the selected ordered plan. One bad target blocks that phase before its first
  mutation; earlier completed phases in `all` may remain applied. Stops at the
  first stage or transport failure with the host/action/exit status; never auto
  retries or clears stage state.
- SSH uses array argv with `ssh -T -o BatchMode=yes -o
  StrictHostKeyChecking=yes` and only validated `-i`/`-p`/`-l`/`-J`/`-o
  HostName=...` fields, then the declared host alias and `bash -s`. No
  passwords, `sshpass`, `accept-new`, or arbitrary `-o` options. Generated
  stdin scripts export only resolved non-secret stage-env values and script
  arguments with shell quoting, `cd` into the target project directory, and
  finish with `exec bash <relative-script> ... < /dev/null` so stages cannot
  read script stdin.
- `ADDRESS=local` is explicit and allowed for at most one declared host; the
  local identity (`K3S_HOSTNAME` or `hostname -s`) must match the declared
  host before any local stage. Normal remote preflight checks bare
  `hostname -s`. Do not set `.env` `K3S_HOSTNAME` on normal fleet hosts: the
  commander never reads `.env`, so that target-side override can misidentify a
  stage.
- Setup-host/all fetches the cluster token from the first control plane after
  its setup-host succeeds when joiners exist. It polls for a non-empty
  single-line token (missing/empty is retryable; unreadable/permission error or
  whitespace/multiline fails fast), keeps it only in shell memory, and passes
  it only to joiners via stdin script/local environment. Token values never
  appear in argv, logs, or local state. The wrapper refuses xtrace.
- Schema-reset requires the shell-inherited `RESET_SCHEMAS_CONFIRM` environment
  value before any target contact for `--execute`, for example
  `RESET_SCHEMAS_CONFIRM='reset auth media' ./setup.sh --k3s --fleet
  --values FILE --stage schema-reset --reset-schemas auth,media --execute`.
  Unexported shell variables are invisible, `.env`/profile values are ignored,
  and the wrapper never prints, stores, or logs the value. The stage still owns
  exact-phrase validation, stopped-workload guard, pre-reset backup, and reset
  record.
- Restore requires explicit `--restore-backup TARGET` and `--yes` before SSH
  for `--execute`; the wrapper validates target/time shapes and passes flags
  verbatim. The target namespace and marker path are stage
  `.env`/state-owned (not read by the wrapper); the stage owns manifest,
  artifact, digest, key-archive, deployment-down, placement, and marker
  flag-drift guards. A changed restore resume flag fails closed; completed
  restore rerun is a new explicit restore.
- Ambiguous transport outcomes (for example SSH exit 255 after the remote stage
  may have started or completed) are reported distinctly from stage failures as
  an unknown outcome. Inspect target run-state/marker/Secret before rerunning
  key mutations, restore, or schema-reset.
- INT/TERM reports the in-flight host/action and exits nonzero; a remote stage
  may continue or be partially applied. Cross-checkout or multi-machine
  concurrency is one-operator; the local lock serializes only the same checkout.
- Tool prerequisites (`docker`, `kubectl`, `helm`, `yq`, `python3`,
  `curl`, etc.) are stage-owned; a missing tool can fail after an earlier phase
  or host has changed. Remote script revision skew beyond the values hash is an
  operator responsibility: keep identical checkout commits on all targets.

The parent `./setup.sh --k3s --fleet ...` path scans raw arguments before
parent parsing, removes all exact `--k3s`/`--fleet` tokens, rejects parent-only
`--check`/`--deploy-only`, requires the `web-deploy-env` checkout and
executable `k3s/fleet.sh` to already be present (no submodule init/network in
this path), and `exec`s the commander with the remaining arguments unchanged.
The parent local `./setup.sh --k3s ...` path and parent `setup.sh --check`
remain available.

## Lifecycle (standard verbs only)

The K3s path is deploy-only and never requires `agent-dev-env` or a
devcontainer. The commander above orchestrates these same host-local scripts;
the manual host-local flow remains valid. Run host setup on each declared host
(from the project root checkout):

```bash
./web-deploy-env/scripts/k3s/setup-host.sh --values web-deploy-env/deploy/k3s/values/starter-values.yaml
```

A parent repository orchestrator can run the same deploy-only equivalents
without initializing `agent-dev-env`:

```bash
./setup.sh --k3s --values web-deploy-env/deploy/k3s/values/starter-values.yaml --stage setup-host
# after all declared hosts have joined the cluster:
./setup.sh --k3s --values web-deploy-env/deploy/k3s/values/starter-values.yaml --stage bootstrap
```

Then on any admin host with kubectl/helm/`yq` and the declared key host:

```bash
./web-deploy-env/scripts/k3s/bootstrap.sh --values ...   # stable env/secrets/selection/namespace/PV/dir + preflight + bootstrap stamp
./web-deploy-env/scripts/k3s/auth-keys-provision.sh --values ...  # on auth-key-host, before auth starts
./web-deploy-env/scripts/k3s/deploy.sh --values ...       # must run on backup-timer-host; runtime images/PGO/Helm/seed/timer last
./web-deploy-env/scripts/k3s/down.sh --values ...         # stops releases; data/timer retained
./web-deploy-env/scripts/k3s/backup.sh --values ...       # online data-only; same command as timer
./web-deploy-env/scripts/k3s/restore.sh --values ... <manifest-or-backup-id> [--target-time T] [--yes] [--accept-drift]
```

`k3s/setup-host.sh` configures the local host roles only: K3s install/join,
NFS exports (marked `/etc/exports` block, NFSv4.1, `root_squash`, configured
client CIDR), registry static pod/config (`K3S_REGISTRY_IMAGE` must be a
digest-pinned reference; it is preloaded into node containerd), node
`registries.yaml`, key/timer/admin-kubeconfig prerequisites, and verifies that
`yq` is available (version owned by `docker/Dockerfile.dev-base`). One-time upstream images are acquired only from
digest-pinned `K3S_PINNED_IMAGES` entries; after bootstrap, runtime pulls use
only the local registry. The approved pinned PGO and pgBackRest deployment
(CRD and images) must be installed before bootstrap; bootstrap fails closed if
the PGO CRD is absent. `K3S_PROBE_IMAGE` must be a digest-pinned image used by
the short-lived storage/registry/key host probe Pods (no service-account
token); the image must include `sh`, `bash`, `timeout`, `stat`, `date`, `sync`,
`touch`, and `rm` because the registry probe uses bash `/dev/tcp` and the
storage/key probes use GNU `stat -c`.

**Bootstrap vs deploy ownership:** `k3s/bootstrap.sh` owns stable state:
canonical declaration/selection validation, env initialization (only writer),
namespace/PV/dir creation with identity collision markers, bootstrap-owned
Secrets/ConfigMaps (exact reconcile/prune) including `initdb-owner` roles and
`auth-signing-keys` presence verification, NFS export/mount/fsync/ownership/UID/
NTP and clock-skew <= 5 s probes, registry TCP reachability, key-host
permissions, role-host metadata, and the bootstrap-state stamp written last.
It does not build images, deploy workloads, or install timers.

`k3s/deploy.sh` owns runtime state: it validates the bootstrap stamp/stable
objects and timer paths read-only, builds/pushes toolkit bases
(`web-deploy-ts-base`, `web-deploy-go-base`, `web-deploy-ts-build`,
`web-deploy-go-build` in dependency order under the fleet `imageRegistry`;
`--force` rebuilds existing production bases; the development-only
`web-deploy-dev-base` is neither required nor built) and active
service/app/caddy/ops-tools images, resolves digest-pinned image references, applies PGO `PostgresCluster`
+ pgBackRest NFS repository (script is single schedule/retention owner; PGO
auto-schedule/expire disabled; `BACKUP_PERIOD=off` renders `archive_mode=off`),
runs the DB/role-only initdb Job from `docker/initdb/01-provision.sh` using the
bootstrap-owned roles ConfigMap, rolls out the `platform` release with only
selected `composition.services`, requires the parent `Caddyfile.app`, rolls out
the `app` release (app/caddy/tunnel plus standardized always-rendered seed Job)
with shared filtered Caddy ConfigMaps, verifies rollout readiness, and
reconciles the per-deployment host systemd backup timer
`web-deploy-k3s-backup-<K3S_RESOURCE_NAME>.{service,timer}` last (the service
passes the canonical `--values` file explicitly). Breaking schema changes use
`k3s/deploy.sh --reset-schemas <list>` with stopped workloads and explicit
confirmation; there is no migration or compatibility path.

## Storage, database, registry, keys

- Active logical databases/roles derive from the catalog and selection: auth
  and app are core; `media`, `message`, `speech` are optional and may be
  absent/empty selection. `docker/initdb/01-provision.sh` is the single owner of
  DB/role provisioning, consuming the bootstrap-rendered active roles file.
- Shared media root (when media is selected) is a static Retain RWX NFS PV
  `media-pv-<K3S_RESOURCE_NAME>` mounted at `/var/lib/media` with sibling
  durable `data/` and scratch `tmp/`; scratch `tmp/` is excluded from backups
  and never wiped on rollout. The rendered PV mounts with
  `nfsvers=4.1,hard,timeo=600,retrans=2,actimeo=0,lookupcache=none` (no soft
  mount or pod-local cache fallback). Every media pod checks observed mount
  options, runs a token-unique same-filesystem create/fsync/rename/fsync-dir/
  unlink probe across `tmp/` and `data/`, and compares DB time to probe mtime
  within 5 s before becoming ready; any mismatch fails closed and the pod
  neither serves nor mutates media. A hard mount can block filesystem syscalls
  during an NFS server outage; readiness, PostgreSQL lease/token fencing, and
  operator recovery are the safety path. `k3s/bootstrap.sh` also runs concurrent
  pinned probe Pods on every declared node that publish and cross-read
  token-unique files on active NFS exports and clean up only their own token
  files; any missing peer file, collision, owner mismatch, or clock skew > 5 s
  fails rollout.
- The local pinned registry serves every deployment image by exact digest. It
  is cluster infrastructure with shared hostPath data and is **never backed up
  or restored**; losing it is recovered by rebuilding/deploying images from git.
  Missing digest fails deploy closed. Multi-deployment image repository prefixes
  are `<imageRegistry>/<K3S_RESOURCE_NAME>`.
- Auth signing keys live in the auth-key-host hostPath `0700` directory
  (`0600` files) under the per-deployment derived child path
  `<hostPaths.authKeys>/<K3S_RESOURCE_NAME>`, packaged to the per-namespace
  `auth-signing-keys` Secret for read-only auth pods (init container copies
  Secret symlinks into `emptyDir`). Key mutations are quiesced
  maintenance-window one-shot Jobs pinned to the key host with no
  service-account token; wrappers are `scripts/k3s/auth-keys-*.sh` (scripts run
  only on that host, verify hostname/run state/sentinel, and package/verify the
  Secret once). All key mutation runs through offline deployment scripts, not
  HTTP endpoints. See [auth-server.md](auth-server.md).

## Backups, retention, and restore

`k3s/backup.sh` is online/no-outage data-only backup and runs on the declared
`backup-timer-host` under a host `flock`; the same command runs from the
per-deployment systemd timer or manually. Ordering: acquire media
destructive-cleanup hold (only when media is selected) -> online pgBackRest
base backup and DB-time capture point -> copy durable media `data/` through a
`with_media` helper Job when selected (omitted otherwise) -> capture the
plaintext sensitive auth key archive (auth is core, always) -> verify artifact
checksums -> atomically write catalog entries and manifest last -> release hold
-> apply retention/space policy. No registry archive or read-only maintenance
is captured, and manifests validate the current data-only schema. A crash leaves
an in-progress state file; the next run discards partial artifacts without a
manifest. See [Backup & Restore](backup-restore.md) for the shared manifest
schema, artifact matrix, retention/space formula, and placement rules.

Fleet backup configuration comes from shared project `.env`
(`BACKUP_PERIOD`, `BACKUP_RETENTION_DAYS`, `BACKUP_MAX_BYTES`, optionally
`BACKUP_DRY_RUN`; validation owned by `scripts/lib/backup-config.sh` and shared
`env.sh`). `period` accepts only positive `Nh`/`Nd` or `off`;
`BACKUP_RETENTION_COUNT` does not exist. Retention deletes oldest complete sets
first using tombstone order and refuses to prune the newest complete set;
pgBackRest is expired only when repository base labels exactly match retained
manifests (mismatch retains safely). Off-cluster copies of the
database/media/key exports are operator-managed and must be encrypted outside
these paths. All archives, including the plaintext auth-key archive, are
protected at rest by restrictive host/NFS permissions; backup repository access
equals signing-key access (accepted risk). Only current-shape plaintext key
archives are supported. Host timer units (`web-deploy-k3s-backup-
<K3S_RESOURCE_NAME>.{service,timer}`) own `systemctl` lifecycle and stale
last-success checks; only `k3s/deploy.sh` on the timer host reconciles them
last.

`k3s/restore.sh` is strict offline data-only replacement: target must already
be down, an existing manifest/backup ID is required explicitly (no implicit
newest), and it never starts/stops/scales workloads, runs seed, or touches the
registry. It validates manifest/inventory/artifacts/keys, verifies target
placement (manifest SHA, catalog parity, exact artifacts/sizes/checksums, key
archive, pgBackRest repo recovery label/path parity), then replaces active
PostgreSQL via offline PGO pgBackRest + bootstrap initdb roles, durable media
`data/` only when selected (`tmp/` recreated empty, never restored), and auth
keys under lock+marker, records report-only reconciliation, and leaves the
deployment down. `--target-time` requires `--accept-drift` for `T > capture`.
Restore has no namespace override input; the target namespace derives from the
target project directory + `.env DOMAIN`.

`--drill` requires a **separate deployment project directory** (own values
file, namespace, stopped workloads, and no active backup timer — for example
`.env BACKUP_PERIOD=off`) plus explicit host-local live context
`K3S_LIVE_PROJECT_DIR` and `K3S_LIVE_VALUES_FILE` (relative resolves against the
live project dir; live `.env` needs non-empty `DOMAIN`). It compares canonical
paths and requires distinct target/live project dirs, derived
deployment/namespace/digest, values path, and effective media/backup/auth-key
paths; raw export roots may match live because derived child paths differ.
`--drill` never installs/removes timers. See
[Backup & Restore](backup-restore.md#k3s-isolated-restore-drills).

## Idempotency contract (bounded)

This section is the single published owner for the bounded idempotency contract
of the K3s lifecycle scripts; other docs link here instead of restating it.

### Command classes and honest boundaries

- **Convergent:** `k3s/setup-host.sh`, `k3s/bootstrap.sh`,
  `k3s/auth-keys-provision.sh`, `k3s/down.sh`, the commander wrapper, parent
  local `setup.sh --k3s` stages, and `k3s/deploy.sh --skip-build`. Rerunning an
  unchanged converged command exits 0, preserves data, and avoids unnecessary
  file writes, service/timer restarts/reloads, Secret/ConfigMap/role-metadata
  churn, and duplicate resources, firewall rules, or export entries.
  `--force` explicitly requests reapply/restart/rebuild.
- **Rebuild-convergent (`k3s/deploy.sh` without `--skip-build`):** rebuilds
  toolkit bases and service images and pushes them every run by design, so it
  is not a no-op rerun; Kubernetes state/Helm/PGO/initdb/timer still converge.
  Use `--skip-build` when only recovery/convergence without image rebuild is
  intended.
- **Explicit new operations / guarded:** `k3s/backup.sh` creates a new backup
  each run (with crash cleanup, locks, and atomic manifests); completed key
  `rotate`/`prune`/`emergency-rotate` runs are new explicit operations; a
  completed `k3s/restore.sh` rerun is a new explicit restore; a completed
  `k3s/deploy.sh --reset-schemas` rerun is an explicit guarded reset.
  Interrupted operations resume or fail closed through their stage-owned
  run-state/sentinel/marker/locks. The commander never auto-retries or clears
  stage state.

### Per-write convergence owners

| Site | Owner | Compare predicate and action |
| --- | --- | --- |
| Generic files / atomic replace | `lib/k3s-idempotency.sh` | Byte `cmp` plus mode/uid/gid compare; render temp, set metadata, atomic rename only when different. Unchanged = no write; secret-bearing temps use umask 077 and traps. |
| Owned Kubernetes Secret/ConfigMap | `lib/k3s-ops.sh` | Desired env-file key set/values vs current `.data` base64 (ignoring last-applied annotation; exact key set so extra keys are drift). Equal = skip apply; differ = one apply/replace mutation; temp files mode 600; no data values logged. |
| Role metadata JSON | `lib/k3s-ops.sh` | Byte/mode compare; written atomically mode 600 only when changed and only near the end of successful bootstrap, after node/key/probe/PGO/timer checks, so failed checks leave no metadata mutation. |
| Host systemd timer units | `lib/host-timer.sh` | Per-deployment Compose/K3s renderers share unit write/compare/restart/remove primitives; literal canonicalized K3s paths/values argument; changed = write + `daemon-reload` + restart timer; unchanged active = no write/reload/restart; inactive/disabled = enable/start; period off = stop/disable/remove only what exists, reload only if changed. |
| `/etc/rancher/k3s/registries.yaml` | `k3s/setup-host.sh` | Content/mode compare; write atomically only when different and avoid double service restarts with the installer decision. |
| `/etc/exports` export block | `k3s/setup-host.sh` | Rendered marked block vs existing content and active export check via `exportfs -v`; unchanged active = verify only (no reload); differ = atomic write plus `exportfs -ra`; ownership/mode changes and firewall rules are added only when missing/mismatched. |
| Registry `config.yml` and static pod manifest | `k3s/setup-host.sh` | Content/mode/owner compare; write temp with metadata then atomic rename only when different. |
| Pinned/registry images in containerd | `k3s/setup-host.sh` | Exact digest-pinned reference present in `k3s ctr images ls -q`; present without `--force` = verify/no pull; missing or `--force` = pull and verify. |
| Admin kubeconfig copy | `k3s/setup-host.sh` | Byte/mode 600/owner compare, not path inequality; copy atomically only when different. |
| Key directory/files | `k3s/setup-host.sh` | Create only when missing; chmod only entries with wrong mode; protocol paths guarded by role/host checks. |
| Packages, firewall | `k3s/setup-host.sh` | Install packages only when commands are absent; add firewall rules only when absent. |
| Probe Pods and media markers | `k3s/bootstrap.sh` | Deterministic per-run pod names; cleanup trap best-effort deletes run pods and current-run markers without masking the original exit; stale `.media-bootstrap-probe-*` markers from prior interrupted runs are cleaned in the cleanup phase. |
| Image digest file | `k3s/deploy.sh` | Byte compare temp vs existing; atomic replace only when changed. |

### Setup-host convergence and repair

`k3s/setup-host.sh` records non-secret install state in
`/etc/web-deploy/k3s-install-state.json` (root-owned, directory `0700`, file
`0600`, atomic temp+rename) scoped only to the K3s install/join block: role,
node name, desired config hash (role, server URL, server/agent args, node
name; never the token), service-file SHA-256, and env-file SHA-256. Other role
sections converge independently every run.

Observed state requires an executable working `k3s` binary, the role-correct
unit and env file with expected mode/content (server URL for joiners), unit
enabled and active, and marker file hashes matching when a marker exists. On a
healthy matching host the command is a no-op (no installer, no token, no
restart). A healthy pre-existing host without a marker is adopted by atomically
writing the marker without installer/restart. A matching but stopped/disabled
unit is enabled/started without the installer or token; if start fails, the
command fails closed naming `--force`/recovery. Missing, partial, or drifted
state reruns the official installer (joiner requires `K3S_TOKEN` before
mutation; cached binary download only when the existing binary passes
`k3s --version`; force restart only with `--force`) and rewrites the marker
after verifying the unit is active. The commander conservatively fetches the
token for joiners even when a host-local rerun would be a no-op.

### Key provision no-op and Secret healing

Under the shared key-operation lock, before creating a new operation/run state,
`k3s/auth-keys-provision.sh` checks the valid completed-key shape: `keys.json`
regular non-symlink mode `0600`, parseable with exactly one active key and
referenced `.pem` files regular non-symlink mode `0600`, no
`pending-operation.json`, no leftover operation sentinel, no run state, and no
unexpected files/symlinks/directories in the key directory. When valid, it
ensures the `auth-signing-keys` Secret matches the host key files using the
shared compare/apply-if-changed owner; if the Secret already matches it logs a
no-op and exits 0 without a new operation or archive; missing/drifted Secret is
repackaged from host keys only without generation; invalid keys or conflicting
state fail closed. A missing key archive is not healed by provision; take a new
backup or perform an explicit rotation. Completed rotations/prunes/emergency
rotations remain explicit new operations; interrupted ones resume or fail
closed through run-state/sentinel/Job adoption.

### Restore marker shape

`k3s/restore.sh` records the requested target time and drift acceptance in the
target marker alongside the target identity (`backupId`, `target`,
`targetTime`, `startedAt`, `acceptDrift`). Resume with changed values fails
closed with a named marker error instead of mixing options; resume with
identical flags continues and preserves preflight before mutation. Completed
restore rerun is a fresh explicit restore. Restore accepts only the current
marker shape and current key archive format and fails closed before mutation on
any other shape.

## Multi-deployment, outage, and security model

One project directory is one deployment; identity derives from physical
project-directory basename + effective `.env DOMAIN` in both Compose and K3s.
Multiple K3s deployments share host export roots/registry/PVs safely through
derived namespaces, PVs, child directories, image repository prefixes, and
per-deployment backup timers. Namespace/PV collision markers carrying the full
identity digest reject adoption of unmarked/foreign objects. An identity change
is a full teardown/re-setup/re-bootstrap/re-deploy lifecycle. See
[Deployment identity](deployment-identity.md) and
[Multiple deployments on one host](host-multi-deployment.md).

Cloudflare Tunnel + Caddy remains the only perimeter; backend services have no
host ports, NodePorts, or LoadBalancers, and `CF-Connecting-IP` is the only
trusted edge header. Loss of the registry host prevents new pulls/restarts
while running containers continue; loss of the backup export host blocks
backups until restored; loss of a control-plane host preserves quorum with
three control planes; loss of an export host blocks/hangs dependent I/O until
that host returns (explicit availability dependency, no automatic failover).

## Current-shape configuration notes and verification

Current configuration shape: canonical `<project-root>/k3s-values.yaml` is
required; `deployment-identity` projection derives per-deployment namespaces/PVs/
dirs/repos/timers; manifests are data-only with a closed current schema; drill
requires a separate project directory plus live context env vars; `yq` is
mandatory and its version is owned by `docker/Dockerfile.dev-base`. Values-file
`publicOrigin`/`backup` blocks and backup PV/PVC/media override keys are not part
of the current schema. Compose env ownership places generic `DATABASE_MAX_*`/
connection-timing and `MEDIA_UPLOAD_*` bounds in service-owned `.env.<service>`
templates, while K3s charts still inject values/chart defaults for those keys;
`starter-values.yaml` remains the K3s sizing owner.

Verification: `scripts/tests/` owns local regression suites including
`compose_check_test.sh`, `k3s_parity_test.sh`, `deploy_contract_test.sh`,
`k3s_fleet_setup_test.sh`, `k3s_idempotency_test.sh`, `k3s_config_test.sh`,
`k3s_runtime_test.sh`, `image_lineage_test.sh`, and lifecycle tests; parent
`scripts/tests/` covers lifecycle/fixture parity. ShellCheck (`-x`), docs,
`caddy-policy.sh`, `image-lineage.sh`, and `deploy-contract.sh` run in CI.
Operator-run three-server verification evidence (full lifecycle, rerun
convergence, partial repair, failure recovery, schema-reset interruption,
restore flag-drift/drill/placement, ambiguous transport) belongs to the
host-testing checklist and remains mandatory for real SSH/K3s/NFS/registry/
systemd/Docker/Helm/yq behavior.
