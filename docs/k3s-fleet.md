# K3s Fleet (opt-in, N >= 3 home Linux servers)

Single-server Docker Compose remains the primary default. This path is the
approved opt-in fleet deployment for three or more home Linux servers using
K3s, Helm, PostgreSQL (Crunchy Postgres Operator + pgBackRest), host kernel
NFSv4.1 exports, a pinned local OCI registry, and host systemd backup timers.
There is no cloud storage, S3/R2, NAS appliance, or disk partitioning.

## Host roles and declared topology

Roles are declared explicitly per hostname in `deploy/k3s/values/*.yaml`
(`hostRoles`); scripts apply only the current hostname's declared roles and
never infer roles. Supported roles:

| Role | Responsibility |
| --- | --- |
| `k3s-control-plane` | Embedded-etcd control plane; at least three required for quorum. |
| `k3s-agent` | Worker node; mutually exclusive with control-plane on one host. |
| `nfs-media-export` | Host kernel NFSv4.1 export of the shared media root (`data/` durable, `tmp/` scratch). |
| `nfs-backup-export` | Distinct host kernel NFSv4.1 export for pgBackRest, media/registry/key archives, manifests, and catalogs. |
| `oci-registry-host` | Pinned host OCI registry static pod and hostPath data directory; also supports no-restart read-only maintenance mode. |
| `auth-key-host` | Owner of `HOST_AUTH_KEY_DIR` (0700/0600 non-root), key-operation scripts, and key one-shot Jobs. |
| `backup-timer-host` | Runs the single host systemd backup timer/oneshot and `k3s-deploy.sh`. |

The illustrative placement maps control-plane hosts A/B/C with media/backup
exports on distinct hosts and key/registry/timer roles colocated only where
the role contract allows. `k3s-bootstrap.sh` fails if media and backup resolve
to the same host and writes resolved role metadata to
`.state/k3s-role-hosts.json`.

## Fleet commander (optional full-lifecycle orchestration)

`web-deploy-env/scripts/k3s-fleet.sh` is the optional single-commander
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
| `schema-reset` | admin | `k3s-deploy.sh --reset-schemas LIST`; requires `--reset-schemas LIST` and shell-inherited `RESET_SCHEMAS_CONFIRM` for `--execute` (see below). |
| `backup` | admin | Online backup; supports wrapper `--backup-dry-run` (forwards stage `--dry-run`, still requires `--execute`). |
| `down` | admin | Stops workload releases, retains data; no `.env` prerequisite. |
| `restore` | admin | `k3s-restore.sh`; requires explicit `--restore-backup TARGET` and `--yes` for `--execute`; supports `--restore-target-time TIME` (ISO-8601 UTC) and `--restore-accept-drift`. There is no implicit newest target and no `--drill`; the drill remains a host-local procedure. |

`k3s-fleet.sh --help` is the CLI option reference. Action classes are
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
  artifact, digest, key-archive, deployment-down, and marker flag-drift guards.
  A changed restore resume flag fails closed; completed restore rerun is a new
  explicit restore.
- Ambiguous transport outcomes (for example SSH exit 255 after the remote stage
  may have started or completed) are reported distinctly from stage failures as
  an unknown outcome. Inspect target run-state/marker/Secret before rerunning
  key mutations, restore, or schema-reset.
- INT/TERM reports the in-flight host/action and exits nonzero; a remote stage
  may continue or be partially applied. Cross-checkout or multi-machine
  concurrency is one-operator; the local lock serializes only the same checkout.
- Tool prerequisites (`docker`, `kubectl`, `helm`, `yq`, `python3`, `curl`,
  etc.) are stage-owned; a missing tool can fail after an earlier phase
  or host has changed. Remote script revision skew beyond the values hash is an
  operator responsibility: keep identical checkout commits on all targets.
- `k3s-bootstrap.sh` and the commander do not run the parent project's
  `.env.app`/`.env.seed` additive step. On parent projects that rely on
  parent-owned keys, ensure those keys are present or run the parent local
  `./setup.sh --k3s --stage bootstrap` step on the admin target where
  appropriate; copy all seven `.env*` files mode `600` to hosts that run
  lifecycle commands. `k3s-bootstrap.sh` creates missing env files on first run
  from the toolkit templates plus parent example guidance for `.env.app`/
  `.env.seed` when present and generates commented generated secrets/DSNs;
  required values (`DOMAIN`, `TUNNEL_TOKEN`) remain active and empty until the
  operator sets them. Existing env files are never overwritten.

The parent `./setup.sh --k3s --fleet ...` path scans raw arguments before
parent parsing, removes all exact `--k3s`/`--fleet` tokens, rejects parent-only
`--check`/`--deploy-only`, requires the `web-deploy-env` checkout and
executable `k3s-fleet.sh` to already be present (no submodule init/network in
this path), and `exec`s the commander with the remaining arguments unchanged.
The parent local `./setup.sh --k3s ...` path and `--check` remain available.

## Lifecycle (standard verbs only)

The K3s path is deploy-only and never requires `agent-dev-env` or a
devcontainer. The commander above orchestrates these same host-local scripts;
the manual host-local flow remains valid. Run host setup on each declared host
(from the project root checkout):

```bash
./web-deploy-env/scripts/k3s-setup-host.sh --values web-deploy-env/deploy/k3s/values/starter-values.yaml
```

A parent repository orchestrator can run the same deploy-only equivalents
without initializing `agent-dev-env`:

```bash
./setup.sh --k3s --values web-deploy-env/deploy/k3s/values/starter-values.yaml --stage setup-host
# after all declared hosts have joined the cluster:
./setup.sh --k3s --values web-deploy-env/deploy/k3s/values/starter-values.yaml --stage bootstrap
```

Then on any admin host with kubectl/helm and the declared key host:

```bash
./web-deploy-env/scripts/k3s-bootstrap.sh --values ...   # config/assets + folded preflight checks
./web-deploy-env/scripts/k3s-auth-keys-provision.sh --values ...  # on auth-key-host, before auth starts
./web-deploy-env/scripts/k3s-deploy.sh --values ...       # must run on backup-timer-host
./web-deploy-env/scripts/k3s-down.sh --values ...         # stops releases; data retained
./web-deploy-env/scripts/k3s-backup.sh --values ...       # online; same command as timer
./web-deploy-env/scripts/k3s-restore.sh --values ... [manifest-id] [--target-time T]
```

`k3s-bootstrap.sh` initializes the same `.env`, `.env.app`, `.env.seed`,
`.env.media`, `.env.auth`, `.env.speech`, and `.env.message` files from the
`deploy/compose/.env*.example` templates as Compose bootstrap (mode 600,
copy-on-create, generated secrets/DSNs), including parent `.env.example`/
`.env.seed.example` guidance for new `.env.app`/`.env.seed` files, and requires
`TUNNEL_TOKEN` in `.env` before applying Secrets. Provision identical env values
on hosts that run lifecycle commands; the parent `setup.sh` post-bootstrap
env-key step only appends missing parent-owned active keys to existing
`.env.app`/`.env.seed` files. `k3s-bootstrap.sh` and
`k3s-deploy.sh` build the toolkit bases in the local Docker daemon, so run them
on hosts with Docker, kubectl, helm, python3, and the declared role paths.

`k3s-setup-host.sh` configures the local host roles only: K3s install/join,
NFS exports (marked `/etc/exports` block, NFSv4.1, `root_squash`, configured
client CIDR), registry static pod/config (`K3S_REGISTRY_IMAGE` must be a
digest-pinned reference; it is preloaded into node containerd), node
`registries.yaml`, key/timer/admin-kubeconfig prerequisites. One-time upstream
images are acquired only from digest-pinned `K3S_PINNED_IMAGES` entries; after
bootstrap, runtime pulls use only the local registry. The approved pinned PGO
and pgBackRest deployment (CRD and images) must be installed before bootstrap;
bootstrap fails closed if the PGO CRD is absent. `K3S_PROBE_IMAGE` must be a
digest-pinned image used by the short-lived storage/registry/key host probe
Pods (no service-account token); the image must include `sh`, `bash`,
`timeout`, `stat`, `date`, `sync`, `touch`, and `rm` because the registry probe
uses bash `/dev/tcp` and the storage/key probes use GNU `stat -c`.

`k3s-bootstrap.sh` folds all former preflight checks into bootstrap: NFS
export/mount/fsync/ownership/UID/NTP checks from every declared node through
pinned probe Pods, clock skew <= 5 s, registry TCP reachability, key-host
permissions/node selector, role-host metadata, namespace/secrets/initdb
ConfigMap, static StorageClasses/PV, and host timer verification/installation
when run on `backup-timer-host`. It also builds the toolkit base images in
dependency order (`web-deploy-ts-base`, `web-deploy-go-toolchain`,
`web-deploy-go-base`, `web-deploy-dev-base`) into the local Docker daemon;
pass `--force` after pulling toolkit changes to rebuild existing bases. There is
no separate preflight or restore-drill script; lifecycle and helper libraries
own all checks.

`k3s-deploy.sh` must run on the declared `backup-timer-host`. It builds the
toolkit bases in dependency order under the fleet `imageRegistry` (then only
the selected platform service images plus ops-tools, app, and caddy images
consume those registry-relative bases and push their digests), resolves
digest-pinned image references from the local registry,
applies the PGO
`PostgresCluster` + pgBackRest NFS repository (script is the single schedule
and retention owner; PGO auto-schedule/expire is disabled), runs the
DB/role-only initdb Job from `docker/initdb/01-provision.sh`, rolls out the
`platform` release (selected `composition.services`, including speech for
`web-starter-app`), requires the parent `Caddyfile.app`, rolls out the `app`
release (app/seed hook/caddy/tunnel) with generated Caddy ConfigMaps from the
single route owners, verifies rollout readiness, and installs/removes the host
systemd backup timer according to `BACKUP_PERIOD` (`off` renders PGO
`archive_mode=off`). Breaking schema changes use
`k3s-deploy.sh --reset-schemas <list>` with stopped workloads and explicit
confirmation; there is no migration or compatibility path.

## Storage, database, registry, keys

- PostgreSQL logical databases `auth`, `media`, `message`, `speech`, `app`
  with roles `auth_app`, `media_app`, `message_app`, `speech_app`, `app_app`.
  `docker/initdb/01-provision.sh` is the single owner of DB/role provisioning.
- Shared media root is a static Retain RWX NFS PV mounted at `/var/lib/media`
  with sibling durable `data/` and scratch `tmp/`; scratch `tmp/` (including
  token upload work directories) is excluded from backups and never wiped on
  rollout. The rendered PV must mount with
  `nfsvers=4.1,hard,timeo=600,retrans=2,actimeo=0,lookupcache=none` (no soft
  mount or pod-local cache fallback). Every media pod checks the observed
  mount options, runs a token-unique same-filesystem
  create/fsync/rename/fsync-dir/unlink probe across `tmp/` and `data/`, and
  compares DB time to the probe mtime within 5 s before becoming ready; any
  mismatch fails closed and the pod neither serves nor mutates media. A hard
  mount can block filesystem syscalls during an NFS server outage; readiness,
  PostgreSQL lease/token fencing, and operator recovery are the safety path.
  `k3s-bootstrap.sh` also runs concurrent pinned probe Pods on every declared
  node that publish and cross-read token-unique files on both NFS exports and
  clean up only their own token files; any missing peer file, collision, owner
  mismatch, or clock skew >5 s fails rollout.
- The local pinned registry serves every deployment image by exact digest;
  registry hostPath data is archived during backup with the registry in
  no-restart read-only maintenance mode and restored by quiesce -> staged
  atomic swap -> resume -> exact digest verification. Missing digest fails
  closed.
- Auth signing keys live on the auth-key-host hostPath `0700` directory
  (`0600` files), packaged to the `auth-signing-keys` Secret for read-only auth
  pods (init container copies Secret symlinks into `emptyDir`). Key mutations
  are quiesced maintenance-window one-shot Jobs pinned to the key host with no
  service-account token; scripts run only on that host, verify hostname/run
  state/sentinel, and package/verify the Secret once. HTTP rotate endpoints are
  retired. See [auth-server.md](auth-server.md).

## Backups, retention, and restore

`k3s-backup.sh` is online/no-outage and runs under a host `flock`; the same
command runs from the systemd timer or manually. Ordering: acquire media
destructive-cleanup hold (renew every 60 s) -> online pgBackRest base backup
and DB-time capture point -> copy durable media `data/` through a pinned helper
Job (no SA token) -> put registry read-only and archive its hostPath data dir
-> serialize and capture the plaintext sensitive auth key archive (mode `0600`)
-> verify artifact checksums -> atomically write catalog entries and manifest
last -> release hold
-> apply retention/space policy. A crash leaves an in-progress state file; the
next run discards partial artifacts without a manifest.

Fleet backup configuration comes from the values file `backup` block
(`period`, `retentionDays`, `maxBytes`) and is validated by
`scripts/lib/backup-config.sh`; `period` accepts only positive `Nh`/`Nd` or
`off`, while `BACKUP_DRY_RUN` stays in `.env`. `BACKUP_RETENTION_COUNT` does not
exist. Retention deletes oldest complete sets first using tombstone/order and
refuses to prune the newest complete set; pgBackRest is expired only when
repository base labels exactly match retained manifests (mismatch retains
safely). Off-cluster copies of the database/media/registry/key exports are
operator-managed and must be encrypted outside these paths. All archives,
including the plaintext auth-key archive, are protected at rest by restrictive
host/NFS permissions; backup repository access equals signing-key access
(accepted risk). Old `.tar.gz.age` key archives are unsupported by this
release. Host timer units own `systemctl` lifecycle
and stale last-success checks; installation happens on `k3s-deploy.sh` on the
timer host.

`k3s-restore.sh` mirrors the Compose same-shape restore with target marker +
rerun safety: deterministic manifest/key-catalog selection at target time,
artifact checksums, release digest pairing, workload stop/replica preservation,
registry quiesce/staged swap/digest verification fail-closed, PGO pgBackRest
PITR to the manifest capture time or `--target-time`, media `data/` restore
(tmp preserved), key archive restoration with metadata/KID verification, then
report-only media/cross-service reconciliation and operator sign-off before
starting auth first and then dependents. `--drill` requires separate namespace,
paths, PVCs, registry manifest name/selector/port, and refuses live targets.

## Idempotency contract (bounded)

This section is the single published owner for the bounded idempotency contract
of the K3s lifecycle scripts; other docs link here instead of restating it.

### Command classes and honest boundaries

- **Convergent:** `k3s-setup-host.sh`, `k3s-bootstrap.sh`,
  `k3s-auth-keys-provision.sh`, `k3s-down.sh`, the commander wrapper, parent
  local `setup.sh --k3s` stages, and `k3s-deploy.sh --skip-build`. Rerunning an
  unchanged converged command exits 0, preserves data, and avoids unnecessary
  file writes, service/timer restarts/reloads, Secret/ConfigMap/role-metadata
  churn, and duplicate resources, firewall rules, or export entries.
  `--force` explicitly requests reapply/restart/rebuild.
- **Rebuild-convergent (`k3s-deploy.sh` without `--skip-build`):** rebuilds
  toolkit bases and service images and pushes them every run by design, so it
  is not a no-op rerun; Kubernetes state/Helm/PGO/initdb/timer still converge.
  Use `--skip-build` when only recovery/convergence without image rebuild is
  intended.
- **Explicit new operations / guarded:** `k3s-backup.sh` creates a new backup
  each run (with crash cleanup, locks, and atomic manifests); completed key
  `rotate`/`prune`/`emergency-rotate` runs are new explicit operations; a
  completed `k3s-restore.sh` rerun is a new explicit restore; a completed
  `k3s-deploy.sh --reset-schemas` rerun is an explicit guarded reset.
  Interrupted operations resume or fail closed through their stage-owned
  run-state/sentinel/marker/locks. The commander never auto-retries or clears
  stage state.

### Per-write convergence owners

| Site | Owner | Compare predicate and action |
| --- | --- | --- |
| Generic files / atomic replace | `lib/k3s-idempotency.sh` | Byte `cmp` plus mode/uid/gid compare (caller supplies root helper); render temp, set metadata, atomic rename only when different. Unchanged = no write; secret-bearing temps use umask 077 and traps. |
| Owned Kubernetes Secret/ConfigMap | `lib/k3s-ops.sh` | Desired env-file key set/values vs current `.data` base64 (ignoring last-applied annotation; exact key set so extra keys are drift). Equal = skip apply; differ = one apply/replace mutation; temp files mode 600; no data values logged. |
| Role metadata JSON | `lib/k3s-ops.sh` | Byte/mode compare; written atomically mode 600 only when changed and only near the end of successful bootstrap, after node/key/probe/PGO/timer checks, so failed checks leave no metadata mutation. |
| Host systemd timer units | `lib/host-timer.sh` | Rendered content/mode/key files compared across writable/sudo paths. Changed = write + `daemon-reload` + restart timer; unchanged active = no write/reload/restart; inactive/disabled = enable/start; period off = stop/disable/remove only what exists, reload only if changed. |
| `/etc/rancher/k3s/registries.yaml` | `k3s-setup-host.sh` | Content/mode compare; write atomically only when different and avoid double service restarts with the installer decision. |
| `/etc/exports` export block | `k3s-setup-host.sh` | Rendered marked block vs existing content and active export check via `exportfs -v`; unchanged active = verify only (no reload); differ = atomic write plus `exportfs -ra`; ownership/mode changes and firewall rules are added only when missing/mismatched. |
| Registry `config.yml` and static pod manifest | `k3s-setup-host.sh` | Content/mode/owner compare; write temp with metadata then atomic rename only when different. |
| Pinned/registry images in containerd | `k3s-setup-host.sh` | Exact digest-pinned reference present in `k3s ctr images ls -q`; present without `--force` = verify/no pull; missing or `--force` = pull and verify. |
| Admin kubeconfig copy | `k3s-setup-host.sh` | Byte/mode 600/owner compare, not path inequality; copy atomically only when different. |
| Key directory/files | `k3s-setup-host.sh` | Create only when missing; chmod only entries with wrong mode; protocol paths guarded by role/host checks. |
| Packages, firewall | `k3s-setup-host.sh` | Install packages only when commands are absent; add firewall rules only when absent. |
| Probe Pods and media markers | `k3s-bootstrap.sh` | Deterministic per-run pod names; cleanup trap best-effort deletes run pods and current-run media markers without masking the original exit; stale `.media-bootstrap-probe-*` markers from prior interrupted runs are cleaned in the cleanup phase. |
| Image digest file | `k3s-deploy.sh` | Byte compare temp vs existing; atomic replace only when changed. |

### Setup-host convergence and repair

`k3s-setup-host.sh` records non-secret install state in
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
`k3s-auth-keys-provision.sh` checks the valid completed-key shape: `keys.json`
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

`k3s-restore.sh` records the requested target time and drift acceptance in the
target marker alongside the target identity (`backupId`, `target`,
`targetTime`, `startedAt`, `acceptDrift`). Resume with changed values fails
closed with a named marker error instead of mixing options; resume with
identical flags continues and preserves preflight before mutation. Completed
restore rerun is a fresh explicit restore. Old-shape markers (including ones
with a removed `ageIdentitySecret` field) and old `.tar.gz.age` key archives are
not migrated or compatibility-read; resolve the interrupted target under the
old shape before upgrading.

## Outage and security model

Cloudflare Tunnel + Caddy remains the only perimeter; backend services have no
host ports, NodePorts, or LoadBalancers, and `CF-Connecting-IP` is the only
trusted edge header. Loss of the registry host prevents new pulls/restarts
while running containers continue; loss of the backup export host blocks
backups until restored; loss of a control-plane host preserves quorum with
three control planes; loss of an export host blocks/hangs dependent I/O until
that host returns (explicit availability dependency, no automatic failover).
`check-deploy-parity.sh` is the single parity check owner; CI runs it and its
mutation tests in `scripts/tests/parity_test.sh`.

## Compatibility notes and verification

Current-shape breaking updates are recorded here with no migration/compat
machinery: declared `hostRoles` keys must be bare keys matching
`[A-Za-z0-9][A-Za-z0-9._-]*` (quoted keys, out-of-grammar keys, and duplicates
fail closed); `k3s-setup-host.sh` uses observed-state convergence/marker
adoption/repair instead of skipping solely on binary presence; K3s auth
provision reruns are convergent no-ops with Secret healing; and restore target
markers use the extended flag-drift shape above. Compose env ownership places
generic `DATABASE_MAX_*`/connection-timing and `MEDIA_UPLOAD_*` bounds in
service-owned `.env.<service>` templates, while K3s charts still inject their
values/chart defaults for those keys; `starter-values.yaml` remains the K3s
owner.

Verification: `scripts/tests/k3s_fleet_setup_test.sh`,
`scripts/tests/k3s_idempotency_test.sh`, `k3s_config_test.sh`,
`k3s_runtime_test.sh`, and existing lifecycle tests own the local regression
contract; ShellCheck, docs, parity, lineage, and caddy checks run in CI.
Operator-run three-server verification evidence (full lifecycle, rerun
convergence, partial repair, failure recovery, schema-reset interruption,
restore flag-drift/custom namespace, ambiguous transport) belongs to the
host-testing checklist and remains mandatory for real SSH/K3s/NFS/registry/
systemd/Docker/Helm behavior.
