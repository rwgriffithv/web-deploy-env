# Backup & Restore

This document is the authoritative owner for backup/restore ordering, the
manifest and catalog shape, schedule/retention configuration and numeric
defaults, per-service RPO/RTO targets, restores/drills, and the reason behind
the online/no-outage design. Compose (`scripts/backup.sh`/`restore.sh`) and
K3s (`scripts/k3s-backup.sh`/`k3s-restore.sh`) implement the same contract.

## Principles

- **Online and no-outage.** Routine backup never stops, scales down, quiesces,
  or restarts application services. PostgreSQL stays online, media uploads and
  writes continue, and the registry keeps serving pulls.
- **Same-shape disaster recovery only.** A returned database is bootable only
  by the release that wrote its current shape. After a breaking schema change,
  earlier PITR/full points require redeploying the matching old release as
  disaster recovery, not upgrading it with the new release. Old SQLite archives
  are unsupported; no legacy-shape detection or migration branch exists.
- **No cloud storage dependency.** The primary backup repository is the local
  filesystem/NFS export owned by the deployment infrastructure (`BACKUP_DIR` on
  Compose, the distinct backup NFS export on K3s). Operators must copy backups
  off-cluster using encrypted transport/storage (for example an encrypted
  transport or encrypted destination). Database/media/registry/key archives are
  protected at rest by restrictive host permissions (mode `0600` files and
  `0700` directories) and NFS export allowlists; the auth-key archive is
  plaintext sensitive backup data under this same contract. Accepted risk:
  backup repository access equals signing-key access (including the ability to
  mint identities). Old `.tar.gz.age` auth-key archives are unsupported by the
  current release; there is no compatibility or migration path.
- **Single schedule/retention owner.** The host systemd oneshot+timer invokes
  the same `backup.sh`/`k3s-backup.sh` command an operator can run manually.
  PGO auto-scheduled base backups and expiration are disabled so
  `k3s-backup.sh` is the only owner of pgBackRest bases/WAL, media/registry/key
  archives, manifests, and catalog entries.

## Schedule and retention configuration

These are deployment-layer settings read by lifecycle scripts and the host
timer, never by service configuration. On Compose the keys below live in
`.env` with authoritative template comments in
[`deploy/compose/.env.example`](../deploy/compose/.env.example); on K3s the
period/retention/max-bytes keys come from the values file `backup` block
(`period`, `retentionDays`, `maxBytes`).

| Variable | Default | Contract |
| --- | --- | --- |
| `BACKUP_PERIOD` | `24h` | Simple positive duration `Nh` or `Nd` (for example `12h`, `7d`). Unset/empty uses `24h`. Literal `off` disables automatic backups and fleet WAL archiving (`archive_mode=off`), and removes/stops/disables the host timer. Zero/negative/unknown units/cron expressions are rejected. |
| `BACKUP_RETENTION_DAYS` | `7` | Positive integer age limit applied to complete base backup sets (database base/dump + co-captured media/registry/key archives, manifests, catalog entries). Key-operation entries are co-retained with their paired bases. |
| `BACKUP_MAX_BYTES` | `107374182400` (100 GiB) | Positive integer dedicated backup-space quota. Pre-capture and post-capture free-space checks are enforced by `scripts/lib/backup-state.sh` (formula below). The newest complete restorable set is never pruned; if the quota would require deleting it, backup fails loudly. |
| `BACKUP_DIR` | `./backups` | Compose host backup root. K3s uses the backup NFS export paths from values. |
| `BACKUP_DRY_RUN` | `false` | Compose dry run; writes nothing. |

`BACKUP_RETENTION_COUNT` does not exist; days plus maximum bytes are the only
retention limits. `BACKUP_PERIOD` accepts no calendar/cron expression. There is
no auth-key archive encryption recipient or restore identity configuration:
key archives are plaintext sensitive backup data protected by backup-repository
permissions and encrypted off-site copies.

WAL retention on K3s is separate from `BACKUP_RETENTION_DAYS`: keep (a) WAL
required to make every retained base consistent (pgBackRest protects it until
that base expires) and (b) continuous PITR WAL from the newest successfully
completed base forward to now. Older continuous WAL is expired only after a
new base completes successfully, so the continuous PITR window is the latest
base interval (bounded by `archive_timeout=600s`). Older retained bases remain
daily restore points at their capture times and are not PITR-forwardable once
their WAL expires. A failed backup retains old WAL. With `BACKUP_PERIOD=off`,
WAL archiving is disabled, no new WAL accumulates, existing artifacts/WAL
remain untouched until manually deleted, and PITR forward stops at the disable
point.

The host timer uses `OnBootSec` catch-up and `OnUnitActiveSec` rendered from
`BACKUP_PERIOD`; a host `flock` serializes scheduled and manual runs. A
scheduled trigger that finds a run active logs and skips; a manual invocation
reports a clear already-running error. `off` stops/disables/removes the units.

### Free-space formula

Both Compose `backup.sh` and K3s `k3s-backup.sh` call the same
`scripts/lib/backup-state.sh` helper before and after capture; the K3s helper Job
only reports free bytes and durable media size. `K3S_BACKUP_MIN_FREE_BYTES` was
removed (there is one 1 GiB reserve owner).

- `estimated_new_set_bytes` is the newest complete backup set size when one
  exists (manifest artifact sizes plus referenced key-archive/catalog and
  manifest metadata), or otherwise the sum of live `pg_database_size` for the
  selected databases plus durable media `data/` size plus 64 MiB manifest/key
  overhead.
- Pre-capture: fail closed before any capture when
  `estimated_new_set_bytes > BACKUP_MAX_BYTES`, or when
  `free_bytes < estimated_new_set_bytes + 1 GiB`.
- Post-capture: fail closed before writing the manifest when
  `free_bytes < 1 GiB`; the incomplete set is discarded on rerun.
- The check runs before the media destructive-cleanup hold and before any
  artifact capture. Tests may stub the filesystem or use the helper directly;
  constrained targets fail fast without producing a manifest.

## Manifest and catalog model

Every full backup writes one immutable manifest atomically last under
`manifests/<backupId>.json`. Manifests are current-shape only; `serviceInventory`
and `schemaInventory` must contain unique service IDs (no duplicates), match
each other, and contain only services selected by the deployment. Pre-fix
duplicate-manifest backups are explicitly unsupported (breaking; no
compatibility parse/normalizer). Subset backups capture/restore only selected
services: K3s still captures the core registry archive needed by the release,
while media/key artifacts follow the selected services.

- `backupId`, `windowId`, `captureTime` (from PostgreSQL clock time),
  `startedAt`, `completedAt`;
- `writingRelease` and `imageDigests` for the recorded release pair;
- `schemaInventory` and `serviceInventory` (database-owning services);
- database snapshot/recovery-point label and per-database capture
  start/end times;
- media hold lease ID and copy start/end;
- registry read-only snapshot window (K3s);
- key archive catalog entry reference;
- artifact entries with relative path, SHA-256, and size.

Catalog entries are append-only per-entry immutable files under
`catalog/entries/<entryId>.json` created with temp+rename; there is no shared
mutable `catalog.json`. Every key operation (provision/rotate/prune/emergency)
also writes a key-operation catalog entry (`keyArchiveId`, `operationId`,
`kind`, `captureTime` from DB time, KIDs, artifact path/checksum/size,
`backupWindowId` linkage) even outside a full backup. The full backup manifest
references the latest key archive entry at/just before capture. Catalog entries
and manifests from the old `age`-encrypted archive shape (`.tar.gz.age`,
`ageRecipientFingerprint`) are unsupported by the current release.

Backup writes an in-progress state file before touching data. A rerun that
finds an incomplete backup (no manifest) discards partial artifacts, releases
or lets expire the media hold, removes any partial catalog entry, and starts a
new backup. A complete manifest clears state.

Retention runs only after a successful new backup, oldest eligible first, in
crash-safe order: tombstone/unlink the manifest first, delete artifacts, then
remove unreferenced catalog entries. A crash leaves only cleanly unlisted/orphan
files that a later prune reaps. No artifact is pruned while referenced by a
retained manifest, base consistency, or active PITR range. Every deletion is
logged.

## Online backup sequence

### Media destructive-cleanup hold

Media durable files are content-addressed and immutable once published;
deletes go through the durable deletion outbox. The media image exposes a
deployment-agnostic CLI:

```bash
media-server backup-hold acquire --hold-id ID --owner OWNER [--ttl SECONDS]
media-server backup-hold renew   --hold-id ID --owner OWNER [--ttl SECONDS]
media-server backup-hold release --hold-id ID --owner OWNER
```

It owns PostgreSQL `backup_holds` lease rows (`hold_id`, `owner`,
`acquired_at`, `expires_at`) with default 600 s TTL. Multiple concurrent holds
are allowed; release deletes only the caller's hold row. Acquisition takes an
exclusive cleanup-gate advisory lock, waits for in-flight unlink batches to
finish/commit, inserts the hold row, and commits before the backup records the
database recovery point `T`. GC/deletion unlink batches hold the shared gate
lock and re-check for any unexpired hold inside the deletion-claim
transaction, so no batch can unlink a file referenced at `T` after
acquisition. The backup script renews every 60 s while copying, aborts and
discards the incomplete set if renewal fails, and releases on completion/trap.
If the script is killed, lease expiry restores normal cleanup within 600 s and
a rerun discards or restarts cleanly. This preserves every file referenced at
`T` without stopping services and without filesystem/NFS snapshots.

### Compose (`scripts/backup.sh`)

0. Acquire the shared per-deployment lifecycle lock and enforce the pre-capture
   free-space formula before acquiring the media hold or writing artifacts.
1. Acquire the media destructive-cleanup hold via `docker compose exec media`.
2. Record the database capture baseline from PostgreSQL clock time.
3. Run online `pg_dump -Fc` for each present logical database (`auth`, `media`,
   `message`, `speech`, `app`), recording each database's start/end capture
   time. Five sequential dumps are not one cross-database transaction; the
   accepted design is per-database RPO with documented cross-service drift
   covered by post-restore reconciliation/sign-off (B2 approved).
4. Copy durable media `data/` online (`tar`/`rsync`); never scratch `tmp/`.
   Uploads/derivatives may continue and produce extra token-named files that
   reconciliation reports after restore.
5. Capture the plaintext sensitive auth signing-key archive
   (`artifacts/keys/key_archive_<id>.tar.gz`: `keys.json` + private key files,
   mode `0600`) and its catalog entry; serialize with key mutations using the
   shared key-operation lock; re-validate metadata hash and marker absence
   before sealing. The backup export permissions and encrypted off-site copies
   are the protection boundary (backup repository access equals signing-key
   access).
6. Verify artifact checksums/sizes and resolve immutable image digests for the
   present release services.
7. Write the manifest atomically last, then the immutable catalog entry.
8. Release the media hold and apply retention.

A guarded schema reset invokes the same backup script in an offline pre-reset
checkpoint mode (`BACKUP_PRERESET=true BACKUP_OFFLINE=true`) while application
workloads are stopped: it skips the media hold (no writers), captures the same
selected DB/media/key artifacts and manifest, and aborts the reset on any
failure. Routine backups remain online/no-outage.

### K3s (`scripts/k3s-backup.sh`)

`k3s-backup.sh` runs on an operator admin host with `kubectl`/`helm` but does
not need direct node filesystem/NFS mounts. File-plane steps execute in
short-lived one-shot helper Jobs from `deploy/k3s/jobs/` using the framework
built local `docker/Dockerfile.ops-tools` image (tar/rsync/sha256; no
Kubernetes client or DB credentials in the helper): static Retain PV/PVC mounts
for the media RWX volume and backup NFS export, and `hostPath` `type: Directory`
read-only mounts pinned by node selector for registry/key hosts. Restore key
hostPath writes run only in a pinned helper Job against an already stopped
deployment (restore never stops auth); the script never starts workloads.
Helper Jobs use `automountServiceAccountToken: false`, non-root,
read-only root filesystem, script-generated args/ConfigMap non-secret metadata
only, `backoffLimit: 0`, bounded `activeDeadlineSeconds`/script wait timeout,
and are deleted after log/result collection. The script verifies the rendered
Job spec pins the expected host/paths and has no service-account token.

The pre-capture free-space formula runs before capture and the post-capture
reserve check runs before manifest metadata is written; these checks share the
same `scripts/lib/backup-state.sh` helper as Compose.

Sequence:

1. Acquire media hold via media pod exec (600 s lease, 60 s renew). In the
   guarded-reset offline pre-reset checkpoint mode the hold is skipped because
   application workloads are stopped (no writers).
2. Run online pgBackRest base backup through the PGO-managed pod/repository;
   record recovery label/T. WAL archiving continues for PITR.
3. Copy durable media `data/` online via helper Job; uploads continue.
4. Put the pinned local registry in no-restart read-only maintenance mode
   (writes/push/delete/GC disabled, pulls continue), verify no in-flight
   mutation, archive the registry hostPath data directory via pinned helper
   Job, verify catalog/blob completeness, then restore read-write mode.
5. Create the plaintext sensitive key archive (`keys/key_archive_<backupId>.tar.gz`)
   and catalog entry under the shared key lock via pinned helper Job while no
   auth maintenance is pending. The archive depends on backup-repository
   permissions and encrypted off-site copies rather than wrapper encryption.
6. Verify checksums, write the manifest last via final helper Job on the backup
   export, release the media hold, and apply single-owner retention.

## Restore

Restore is strictly **offline data-only replacement** (approved A13a). The
operator must first stop the target deployment and explicitly select an
existing backup manifest/backup ID on the command line; implicit newest
selection is not supported. `restore.sh` and `k3s-restore.sh` never
start/stop/scale/redeploy application workloads, never invoke deploy paths,
never run seed, never verify or expose public traffic/JWKS, and leave the
deployment down. Starting the stack afterward is a separate normal operator
action (`deploy.sh`/`k3s-deploy.sh`) with its own startup/seed semantics.

The scripts are minimal precondition + lock/marker + replacement steps:

1. Acquire the shared lifecycle lock (`lifecycle-<key>.lock`, mode 600) under
   the form's documented state root. Refuse on lock conflict.
2. Resolve the explicitly selected manifest and validate it strictly against
   `deploy/service-catalog.json`: current-shape JSON, unique
   `serviceInventory`/`schemaInventory` equality, matching `databases` entries
   (Compose), exact expected artifacts for the selected service set (no
   missing/extra/duplicate artifact paths), and required release/key fields.
   Pre-fix duplicate-manifest backups fail closed with no normalization.
3. Verify manifest sidecar checksum (if present), every artifact SHA-256/size,
   and reject any extra unlisted artifact in the backup set.
4. Refuse running targets: Compose refuses any running deployment container;
   K3s refuses any running application workload pod or existing application
   Deployment with `spec.replicas > 0` (including multi-replica targets).
   Restore never stops them.
5. Require deployment selection equality: the current deployment database-owning
   service set (derived from the Compose model or K3s `composition.services`
   plus core app) must exactly equal manifest `serviceInventory`; different
   selections and multi-replica targets are refused.
6. Verify release/digest pairing against the recorded release digests before
   touching targets (Compose local images; K3s recorded image digests).
7. Verify key archive era/KIDs before touching data: the referenced key catalog
   entry and key archive checksum/size must verify, the plaintext archive must
   extract safely to `keys.json` plus referenced private key files, extracted
   `keys.json` must have one active KID, and every captured expected KID must be
   present with its matching private key file. K3s selects the newest key
   catalog entry at/before the restore target time and verifies archive
   structure/KIDs in a pinned helper Job before any target write. Corrupt
   archive/missing KID/unexpected file fails closed. Old `.tar.gz.age` archive
   sets are rejected as unsupported.
8. Confirm the selected manifest (Compose `--yes` or interactive `y/N`; K3s
   `--yes` or interactive `y/N`), then write the mode-600 restore report in
   progress under the documented state root and write/verify the target
   marker. A marker for a different backup/target conflicts and fails closed.
9. Replace only the manifest's selected targets under the marker:
   - Compose provisions only the PostgreSQL target temporarily, runs the single
     current-shape `docker/initdb` owner, drops/recreates each selected logical
     database, restores its `pg_restore` dump as the catalog-owned role, then
     stops PostgreSQL before exit. Application services (auth/media/speech/
     message/app/caddy/tunnel) are never started.
   - K3s restores PostgreSQL offline through PGO pgBackRest to the manifest
     capture time (or explicit `--target-time`, with `--accept-drift` required
     for `T > capture`), then runs the pinned current-shape initdb Job. It does
     not quiesce/restart the registry static pod or replace registry data;
     the registry archive is verified as part of manifest integrity and release
     digest pairing is checked against the current recorded release.
   - Durable media `data/` is replaced only when `media` is selected; scratch
     `tmp/` is never restored. Auth keys are replaced only when `auth` is
     selected, with mode `0700` directories / `0600` files, at the selected key
     archive era/KIDs.
10. Run report-only reconciliation (`media-server reconcile --report` and
    `scripts/reconcile-refs.sh` for selected services). Results are recorded in
    the restore report; drift never gates a start path, never mutates restored
    data, and never starts services. `--accept-drift` records operator
    acknowledgement in the report.
11. Remove the target marker only after all selected data replacement and
    report-only reconcile have completed. The final report is mode 600. On any
    precondition failure, running target, lock/marker conflict, checksum/key/
    digest mismatch, or destructive step failure the script exits nonzero,
    fails closed without best-effort success, keeps the marker and failed report
    for rerun, and leaves application workloads down. A rerun with the same
    manifest replaces the same selected targets idempotently (Compose drops/
    recreates selected DBs; K3s repeats PGO/initdb/media/key replacement).

### Restore preconditions matrix

| Precondition | Compose | K3s |
| --- | --- | --- |
| Deployment already down | No running labeled containers | No running app workload pods; no app Deployment with replicas > 0 |
| Existing backup explicitly selected | Manifest path or backup ID argument required | Manifest path or backup ID argument required |
| Deployment selection equality | Compose DB services == manifest `serviceInventory` | values selection + app == manifest `serviceInventory`; different selection/multi-replica refused |
| Manifest/inventory | Unique inventory; current-shape; `databases` matches | Unique inventory; current-shape; physical PGO snapshot field present |
| Artifacts | Exact expected dump + media set; SHA/size; no extra | Exact expected registry + selected media + key archive set; SHA/size; no extra |
| Key era/KIDs | Referenced entry/archive SHA/size, plaintext archive structure, expected KIDs + active KID | Deterministic newest key entry <= target, preflight helper extraction verifies expected KIDs + active KID |
| Release/digest pairing | Local image digest matches manifest | Recorded current digest matches manifest (registry archive verified, registry not restarted) |
| Lock/marker | Per-deployment lifecycle lock + marker | Per-namespace lifecycle lock + marker |
| Running target | Refuse | Refuse |

### Restore state, report, and lock contract

Compose state root is `<project>/.state`; K3s state root is
`<web-deploy-env>/.state`. All records are mode 600 atomic JSON; lock files are
mode 600 and acquired with `flock`.

- Lock: `<state-root>/lifecycle-<key>.lock` where the key is `DEPLOYMENT_NAME`
  (Compose) or `NAMESPACE` (K3s). Deploy, schema reset, backup, and restore all
  acquire this shared lock.
- Reset state record: `<state-root>/reset-schemas-<UTC-timestamp>.json` with
  fields `deployment`, `targets`, `databases`, `started_at`, `status`
  (`in-progress|failed|complete`), `failed_at`, `error`, `recorded_at`. It is
  written `in-progress` before any drop, updated `failed` on failure/signal,
  and updated `complete` on success; partial reruns are idempotent.
- Restore target marker: `<state-root>/restore-target.json` (Compose) or
  `<state-root>/restore-target-<namespace>.json` (K3s) with `backupId`,
  `target`, `targetTime`, `startedAt`.
- Restore report: `<state-root>/restore-report-<key>-<backupId>.json` with
  `deployment`, `form`, `backupId`, `selectedServices`, `started_at`, `status`
  (`in-progress|failed|complete`), `failed_at`, `error`, `reconcile`
  (`media`, `refs`, `gating:false`), `driftAccepted`, `keyArchive`, `release`,
  `recorded_at`. Failed/partial reports and markers remain for rerun/audit.

### Fleet §6.8 delta (A13a)

The approved fleet blueprint §6.8 described restore orchestration that stopped
and restarted Kubernetes workloads and verified traffic/JWKS before exposure.
This implementation supersedes that delta: restore is offline data-only.
Target deployments must already be down and an existing backup explicitly
selected; no service start/scale/redeploy, deploy invocation, seed run, JWKS/
public-traffic check, or registry static-pod quiesce/restart occurs. Startup
after restore is a separate operator action with normal deploy/seed semantics;
restored media scratch/status/leases are reconciled report-only and the
startup runbook owns any required scratch/expiry reconciliation before first
start.

### K3s isolated restore drills

`k3s-restore.sh --drill` uses a separate namespace, separate PVC/backup target
paths, and separate registry instance/data dir/port. It refuses any target
that equals live data or the live pinned registry hostPath. Drills verify
manifest/artifact integrity (registry archive included), key pairing (corrupt
archive, unexpected file, or missing KID fails before target writes),
selected-service subset restore,
coherent joint restore `T <= media capture`, report-only reconcile recorded
without gating, failed/interrupted rerun under marker, and that the deployment
remains down and old-shape/duplicate-manifest backups are rejected.

## Per-service RPO/RTO targets

| Data/service | Compose RPO / RTO | Fleet RPO / RTO |
| --- | --- | --- |
| auth DB + keys | 24 h / 30 min | DB PITR ≤10 min since latest successful base; daily base points retained 7 days; key ops RPO 0 (captured per operation); coherent full backup ≤24 h / RTO 30 min |
| media DB + blobs | 24 h / 30 min (online DB dumps + online media copy under destructive-cleanup hold) | coherent joint RPO ≤24 h (daily media capture; DB PITR ≤10 min only since latest base and for T ≤ media capture; deeper/older-base T requires reconcile report/sign-off) / RTO 60 min |
| message DB | 24 h / 30 min | DB PITR ≤10 min since latest successful base; daily base points retained 7 days / 30 min |
| speech DB | 24 h / 30 min | DB PITR ≤10 min since latest successful base; daily base points retained 7 days / 30 min |
| app DB | 24 h / 30 min | DB PITR ≤10 min since latest successful base; daily base points retained 7 days / 30 min |
| local registry data | n/a | daily archive retained 7 days (≤24 h RPO) / 30 min restore-before-app |

Fleet PGO streaming replication is asynchronous; failover has a documented
recent-commit lost-write window. Coherent joint RPO for media-linked data is
the daily media capture cadence (≤24 h), with DB PITR up to ≤10 min only since
the latest successful base and within the media capture point.

## Design justification and rejected alternatives

- **Online base+WAL / online `pg_dump` instead of writer quiesce.** Stopping
  writers turns every backup into an outage and still does not make
  cross-database files/media atomic. pgBackRest online base+WAL gives fleet
  PITR; Compose accepts per-database online `pg_dump` drift (B2) and relies on
  deterministic media holds plus post-restore reconciliation/sign-off instead
  of adding a physical backup cluster or downtime.
- **Immutable media blobs + durable hold instead of filesystem snapshots.**
  Media content is immutable once published and deletes already flow through a
  durable outbox. A PostgreSQL-lease hold serialized with the deletion gate
  preserves every file referenced at `T` without snapshot dependencies,
  restarts, or writer quiesce; a crashed backup expires normally.
- **Registry read-only maintenance mode instead of stopping the registry.**
  Pulls must continue during backup. A read-only maintenance mode with
  verified no-mutation, powered by a pinned local registry, allows a complete
  data-directory archive without pausing Kubernetes workloads; restore stages
  atomically before verifying required digests.
- **Plaintext permission-protected backup repository for all archives,
  including auth keys.** Every archive (database/media/registry/key) relies on
  restrictive host/NFS permissions (mode `0600` artifacts, `0700` directories)
  and operator-managed encrypted off-site copies. The auth signing-key archive
  is captured at every key operation and full backup as `keys.json` +
  referenced `.pem` files under `artifacts/keys/`. Accepted risk: backup
  repository access equals signing-key access. A special `age` encryption
  wrapper for the key archive was rejected: it covered only export-only
  compromise (not live-host compromise), forced an offline identity into every
  restore and key-host rebuild, and added cross-cutting complexity. There is no
  optional `age` mode and no self-hosted KMS.
- **No PGO auto-prune.** PGO auto-scheduled backups/expiration would create a
  second retention owner and could prune artifacts still referenced by the
  media/registry/key manifest model. `k3s-backup.sh` owns schedule, WAL
  expiry, and crash-safe multi-version retention.
- **Per-entry catalog files instead of one mutable catalog.** Concurrent
  key-operation and backup writers cannot lose entries through read-modify-
  write races; temp+rename makes each entry atomic.
- **Same-shape restore only.** Schema-upgrade compatibility would complicate
  restore and hide schema drift. Breaking changes use the guarded
  `--reset-schemas` path; disaster recovery uses the matching release.

## Operator notes

- Copy completed backups off-site encrypted. Restrict backup repository and
  NFS access as signing-key access; the auth-key archive is plaintext sensitive
  data and old `.tar.gz.age` backups are unsupported by this release.
- `BACKUP_PERIOD=off` removes the host timer and (fleet) disables PGO WAL
  archiving through the guarded deploy path; existing artifacts/WAL stay until
  manually pruned.
- Install `python3` on hosts that run lifecycle scripts (`catalog.sh`/`state.sh`
  helpers); install `flock` for backup/restore. On Compose,
  `setup-host.sh`/`bootstrap.sh`/`deploy.sh`
  install/render the host timer when systemd unit access is available (root, a writable
  `WEB_DEPLOY_SYSTEMD_DIR`, or `SYSTEMCTL_BIN`). Non-root `./setup.sh` runs skip timer
  installation with a warning; scheduled backups stay disabled until the timer is installed
  from a root/systemd-capable invocation or the unit directory override is provided.
- On K3s, backup period/retention/max-bytes come from the values file `backup`
  block (`period`, `retentionDays`, `maxBytes`) and are validated by
  `scripts/lib/backup-config.sh`; `BACKUP_DRY_RUN` remains in `.env`. The host
  timer is installed
  only on the declared `backup-timer-host`. If that host is down, no automatic
  run occurs until it returns or the operator runs `k3s-backup.sh` manually
  from another admin host; stale last-success checks alert on this.
