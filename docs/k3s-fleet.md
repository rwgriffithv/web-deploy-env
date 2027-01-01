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

## Lifecycle (standard verbs only)

The K3s path is deploy-only and never requires `agent-dev-env` or a
devcontainer. Run host setup on each declared host (from the project root
checkout):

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
copy-on-create, generated secrets/DSNs) and requires `TUNNEL_TOKEN` in `.env`
before applying Secrets. Provision identical env values on hosts that run
lifecycle commands; the parent `setup.sh` post-bootstrap env-key step appends
parent-owned `.env.app`/`.env.seed` keys. `k3s-bootstrap.sh` and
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
-> serialize and `age`-encrypt the auth key archive -> verify artifact
checksums -> atomically write catalog entries and manifest last -> release hold
-> apply retention/space policy. A crash leaves an in-progress state file; the
next run discards partial artifacts without a manifest.

Fleet backup configuration comes from the values file `backup` block
(`period`, `retentionDays`, `maxBytes`) and is validated by
`scripts/lib/backup-config.sh`; `period` accepts only positive `Nh`/`Nd` or
`off`, while `BACKUP_DRY_RUN` and `AUTH_KEY_ARCHIVE_RECIPIENT` stay in `.env`. `BACKUP_RETENTION_COUNT` does not exist. Retention deletes oldest
complete sets first using tombstone/order and refuses to prune the newest
complete set; pgBackRest is expired only when repository base labels exactly
match retained manifests (mismatch retains safely). Off-cluster copies of the
database/media/registry/key exports are operator-managed and must be encrypted
outside these paths (no extra `age` layer for DB/media/registry archives; key
archives remain `age`-encrypted). Host timer units own `systemctl` lifecycle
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
