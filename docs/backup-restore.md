# Backup & Restore

This document is the authoritative owner for backup/restore ordering, the
manifest and catalog shape, schedule/retention configuration and numeric
defaults, per-service RPO/RTO targets, restores/drills, and the reason behind
the online/no-outage design. Compose (`scripts/backup.sh`/`restore.sh`) and
K3s (`scripts/k3s/backup.sh`/`k3s/restore.sh`) implement the same data-only
contract. Compose single-host is the mandatory baseline; K3s is optional per
project. Each deployment selects one mode and keeps backups within that mode;
cross-mode restore is unsupported.

## Principles

- **Data-only and online/no-outage.** Routine backup never stops, scales down,
  quiesces, or restarts application services. PostgreSQL stays online, media
  uploads and writes continue, and a K3s registry keeps serving pulls.
  Captured data is PostgreSQL (Compose per-database dumps; K3s PGO
  pgBackRest base/WAL), durable media `data/` when media is selected, the
  auth signing-key archive always (auth is core), and manifest/catalog
  metadata. Images, OCI registry data, containers, build caches, deployment
  identity/domain/directory/namespace metadata, and infrastructure config are
  never backed up or restored.
- **Mode boundary and portability.** Backups are portable within a mode across
  deployments, domains, directories, and namespaces through explicit operator
  placement. Manifests carry no deployment/domain/path/namespace field.
  Compose manifests/artifacts are logical dumps with `databases`; K3s
  manifests/artifacts are pgBackRest/chart-version based with
  `databaseSnapshot`. Each restore script rejects the other mode's manifest
  before mutation.
- **Same-shape disaster recovery only.** A returned database is bootable only
  by the release that wrote its current shape. After a breaking schema change,
  earlier PITR/full points require redeploying the matching old release as
  disaster recovery, not upgrading it with the new release. Old SQLite and
  `.tar.gz.age` auth-key archives are unsupported; no legacy-shape detection or
  migration branch exists.
- **No cloud storage dependency.** The primary backup repository is the local
  filesystem/NFS export owned by the deployment infrastructure (Compose
  `BACKUP_DIR`; K3s backup NFS export at `hostPaths.backupExport` with
  per-deployment derived path `<backupExport>/<K3S_RESOURCE_NAME>`). Operators
  copy backups off-cluster using encrypted transport/storage. Artifacts are
  protected at rest by restrictive host permissions (mode `0600` files and
  `0700` directories) and NFS export allowlists; the auth-key archive is
  plaintext sensitive backup data under this same contract. Accepted risk:
  backup repository access equals signing-key access (including the ability to
  mint identities).
- **Single schedule/retention owner.** The per-deployment host systemd
  oneshot+timer invokes the same `backup.sh`/`k3s/backup.sh` command an
  operator can run manually. PGO auto-scheduled base backups and expiration are
  disabled so `k3s/backup.sh` is the only owner of pgBackRest bases/WAL,
  media/key archives, manifests, and catalog entries.
- **Lifecycle ownership.** Bootstrap/stable setup creates data directories,
  secrets/selection state, and (K3s) namespaces/PVs/bootstrap stamp. Compose
  `deploy.sh` and K3s `deploy.sh` own runtime state and reconcile the
  per-deployment host backup timer last. Backup/restore verify bootstrap-owned
  state read-only and fail closed when it is missing or stale.

## Schedule and retention configuration

These are deployment-layer settings read by lifecycle scripts and the host
timer, never by service configuration. **Both modes** read the policy from
the project `.env` (`BACKUP_PERIOD`, `BACKUP_RETENTION_DAYS`,
`BACKUP_MAX_BYTES`, and `BACKUP_DIR` for Compose/backup host output);
authoritative template comments are in
[`deploy/compose/.env.example`](../deploy/compose/.env.example). K3s values
files no longer carry a `backup` block and top-level `backup`/`publicOrigin`
keys are rejected. Validation and defaults are owned by
[`scripts/lib/backup-config.sh`](../scripts/lib/backup-config.sh), which
enforces the plain systemd `EnvironmentFile` intersection grammar for
`BACKUP_*` lines: plain `KEY=value`, value `[A-Za-z0-9]+` or empty, no leading
whitespace, `export`, quotes, escapes, spaces, inline comments, or
continuation; duplicates use last-wins. Both modes share the project env parser
(`scripts/lib/env.sh`).

| Variable | Default | Contract |
| --- | --- | --- |
| `BACKUP_PERIOD` | `24h` | Simple positive duration `Nh` or `Nd` (for example `12h`, `7d`), bounded to `365d`/`31536000` seconds. Unset/empty uses `24h`. Literal `off` disables automatic backups and K3s WAL archiving (`archive_mode=off`), and removes/stops/disables the per-deployment host timer on the next deploy. Zero/negative/unknown units/cron expressions are rejected. |
| `BACKUP_RETENTION_DAYS` | `7` | Positive integer age limit (bounded to 36500) applied to complete base backup sets (database base/dump + co-captured media/key archives, manifests, catalog entries). Key-operation entries are co-retained with their paired bases. |
| `BACKUP_MAX_BYTES` | `107374182400` (100 GiB) | Positive integer dedicated backup-space quota. Pre/post-capture free-space checks are enforced by `scripts/lib/backup-state.sh` (formula below). The newest complete restorable set is never pruned; if the quota would require deleting it, backup fails loudly. |
| `BACKUP_DIR` | `./backups` | Host backup root. Compose uses it as the backup repository; K3s uses it as the admin-host copy/metadata root while the helper Jobs read/write `hostPaths.backupExport/<K3S_RESOURCE_NAME>/<K3S_BACKUP_REL_ROOT>` (default `backups`). |
| `BACKUP_DRY_RUN` | `false` | Dry run; writes nothing. K3s also accepts stage `--dry-run`. |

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
WAL archiving is disabled through the normal guarded deploy path, no new WAL
accumulates, existing artifacts/WAL remain untouched until manually deleted,
and PITR forward stops at the disable point.

The host timer uses `OnBootSec` catch-up and `OnUnitActiveSec` rendered from
`BACKUP_PERIOD`. Compose unit names are
`web-deploy-backup-<DEPLOYMENT_NAME>.{service,timer}`; K3s unit names are
`web-deploy-k3s-backup-<K3S_RESOURCE_NAME>.{service,timer}` on the declared
`backup-timer-host`, with the service `ExecStart` passing the exact canonical
`--values <file>` argument (shell `K3S_VALUES_FILE`/`.env` never changes the
scheduled run). Both units load `EnvironmentFile=<project>/.env` and run under
a host `flock`. A scheduled trigger that finds a run active logs and skips; a
manual invocation reports a clear already-running error.

Timer reconciliation is deploy-owned, not bootstrap/setup-host-owned, and runs
last after workload/rollout success. `BACKUP_PERIOD=off` stops/disables/removes
only that deployment's units. Timer/PGO reconciliation is not atomic with
deploy; rerun deploy to converge. Changing off→on requires a fresh base backup
for PITR. `down.sh` leaves the timer installed; change `BACKUP_PERIOD=off` and
rerun deploy (or disable the unit) to remove it.

### Free-space formula

Both Compose `backup.sh` and K3s `k3s/backup.sh` call the same
`scripts/lib/backup-state.sh` helper before and after capture; the K3s helper
Job only reports free bytes and durable media size. `K3S_BACKUP_MIN_FREE_BYTES`
was removed (there is one 1 GiB reserve owner).

- `estimated_new_set_bytes` is the newest complete backup set size when one
  exists (manifest artifact sizes plus referenced key-archive/catalog and
  manifest metadata), or otherwise the sum of live `pg_database_size` for the
  selected databases plus durable media `data/` size when selected plus 64 MiB
  manifest/key overhead.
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
`manifests/<backupId>.json`. Manifests are current-shape only. Validation
(`scripts/lib/state_helper.py`) enforces an exact per-form top-level field
allowlist and rejects unknown or removed fields (including `registryCapture`
and deployment-binding fields) before restore mutation. `serviceInventory` and
`schemaInventory` must be non-empty, canonical sorted, unique, equal, and match
the canonical active database-owning inventory for the selected optional
services (`auth` + `app` + selected optional DB services). There is no
incremental/subset service capture: backups capture exactly the active set, and
restore requires the target deployment's selection to equal manifest
`serviceInventory`. Pre-fix duplicate-manifest or registry-bearing backups fail
closed with no compatibility reader.

Common manifest fields:

- `backupId`, `windowId`, `captureTime`, `startedAt`, `completedAt`;
- `writingRelease` — release-only metadata in both modes: Compose
  `compose:<release>`; K3s `k3s:platform-<ver>:app-<ver>` (no namespace,
  deployment name, domain, or path);
- `schemaInventory` and `serviceInventory` (active database-owning services);
- `imageDigests` keyed by exactly the active catalog image keys for the form
  and selection;
- `keyArchiveEntry` naming the key catalog entry (auth keys always captured);
- `artifacts` with exact expected relative path, SHA-256, and size:
  - Compose: `db/<service>.dump` for every active DB service;
  - K3s: `keys/key_archive_<backupId>.tar.gz` always;
  - both: `media/data.tar.gz` iff `media` is in `serviceInventory`;
- Compose-only fields: `databases` (`service`/`database` entries matching the
  active inventory) and `mediaCapture` (`holdId`, `copyStart`, `copyEnd`) iff
  media is active;
- K3s-only fields: `platformChartVersion`, `appChartVersion`,
  `databaseSnapshot` (`type`, `stanza`, `recoveryLabel`, `captureTime`,
  `captureStart`, `captureEnd`), and `mediaHold` (`holdId`, `leaseSeconds`) +
  `mediaCapture` (`copyStart`, `copyEnd`) iff media is active.

Media fields and `media/data.tar.gz` are absent when media is not selected.
No manifest carries deployment/domain/directory/namespace binding.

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
`T` without stopping services and without filesystem/NFS snapshots. The hold is
acquired only when media is selected; offline pre-reset backups skip it
because writers are stopped.

### Compose (`scripts/backup.sh`)

0. Acquire the shared per-deployment lifecycle lock and enforce the pre-capture
   free-space formula before acquiring the media hold or writing artifacts.
1. Acquire the media destructive-cleanup hold via `docker compose exec media`
   (only when media is selected).
2. Record the database capture baseline from PostgreSQL clock time.
3. Run online `pg_dump -Fc` for each active logical database derived from the
   validated `.state/compose` selection/catalog (`auth`, `app`, and selected
   optional `media`/`message`/`speech`), recording each database's start/end
   capture time. Sequential dumps are not one cross-database transaction; the
   accepted design is per-database RPO with documented cross-service drift
   covered by post-restore reconciliation/sign-off.
4. Copy durable media `data/` online (`tar`/`rsync`) when selected; never
   scratch `tmp/`. Uploads/derivatives may continue and produce extra
   token-named files that reconciliation reports after restore.
5. Capture the plaintext sensitive auth signing-key archive
   (`artifacts/keys/key_archive_<id>.tar.gz`: `keys.json` + private key files,
   mode `0600`) and its catalog entry; serialize with key mutations using the
   shared key-operation lock; re-validate metadata hash and marker absence
   before sealing. The backup export permissions and encrypted off-site copies
   are the protection boundary (backup repository access equals signing-key
   access).
6. Verify artifact checksums/sizes and resolve immutable image digests for the
   active release image keys.
7. Write the manifest atomically last, then the immutable catalog entry.
8. Release the media hold and apply retention.

A guarded schema reset invokes the same backup script in an offline pre-reset
checkpoint mode (`BACKUP_PRERESET=true BACKUP_OFFLINE=true`) while application
workloads are stopped: it skips the media hold (no writers), captures the same
active DB/media/key artifacts and manifest, and aborts the reset on any
failure. Routine backups remain online/no-outage.

### K3s (`scripts/k3s/backup.sh`)

`k3s/backup.sh` runs on the declared `backup-timer-host` with `kubectl`/`helm`
and does not need direct node filesystem/NFS mounts. It never backs up or
mutates the shared OCI registry or cluster images. File-plane steps execute in
short-lived one-shot helper Jobs from `deploy/k3s/jobs/` using the framework
built local `docker/Dockerfile.ops-tools` image (tar/rsync/sha256; no
Kubernetes client or DB credentials in the helper). Helper mounts use explicit
modes: `with_media` only for media-reading/writing operations and `backup_only`
otherwise; a `with_media` Job fails closed when media is not selected, and a
`backup_only` Job must not render media volumes/mounts. Backup Jobs mount the
backup NFS export and (for media) media RWX volume; auth-key Jobs use a pinned
hostPath `Directory` mount on `auth-key-host`. Helper Jobs use
`automountServiceAccountToken: false`, non-root, read-only root filesystem,
script-generated args/ConfigMap non-secret metadata only, `backoffLimit: 0`,
bounded `activeDeadlineSeconds`/script wait timeout, and are deleted after
log/result collection. The script verifies the rendered Job spec pins the
expected host/paths and has no service-account token.

The pre-capture free-space formula runs before capture and the post-capture
reserve check runs before manifest metadata is written; these checks share the
same `scripts/lib/backup-state.sh` helper as Compose.

Sequence:

1. Acquire the media hold via media pod exec (600 s lease, 60 s renew) only
   when media is selected. In the guarded-reset offline pre-reset checkpoint
   mode the hold is skipped because application workloads are stopped.
2. Run online pgBackRest base backup through the PGO-managed pod/repository;
   record recovery label/capture time. WAL archiving continues for PITR.
3. Copy durable media `data/` online via `with_media` helper Job when media is
   selected; uploads continue. When media is omitted, skip this step and omit
   media manifest fields/artifact.
4. Create the plaintext sensitive key archive
   (`keys/key_archive_<backupId>.tar.gz`) and catalog entry under the shared
   key lock via pinned helper Job while no auth maintenance is pending. Auth is
   core, so the archive is always captured. The archive depends on
   backup-repository permissions and encrypted off-site copies rather than
   wrapper encryption.
5. Verify checksums, write the manifest last via final helper Job on the backup
   export, copy metadata to the admin-host `BACKUP_DIR`, release the media
   hold, and apply single-owner retention.

## Restore

Restore is strictly **offline data-only replacement**. The operator must first
stop the target deployment and explicitly select an existing backup
manifest/backup ID on the command line; implicit newest selection is not
supported. `restore.sh` and `k3s/restore.sh` never start/stop/scale/redeploy
application workloads, never invoke deploy paths, never run seed, never verify
or expose public traffic/JWKS, and leave the deployment down. Starting the
stack afterward is a separate normal operator action
(`deploy.sh`/`k3s/deploy.sh`) with its own startup/seed semantics. Cross-mode
restore (Compose↔K3s) is rejected by the form-specific manifest validator
before mutation.

The scripts are minimal precondition + lock/marker + replacement steps:

1. Acquire the shared lifecycle lock (`lifecycle-<key>.lock`, mode 600) under
   the form's documented state root. Refuse on lock conflict.
2. Resolve the explicitly selected manifest and validate it strictly against
   `deploy/service-catalog.json`: current-shape JSON with exact field
   allowlist, canonical unique `serviceInventory`/`schemaInventory` equality,
   matching `databases` entries (Compose), exact expected artifacts for the
   active service set (no missing/extra/duplicate artifact paths), and
   required release/key fields. Pre-fix duplicate or registry-bearing backups
   fail closed with no normalization.
3. Verify manifest sidecar checksum (if present), every artifact SHA-256/size,
   and reject any extra unlisted artifact in the backup set.
4. Refuse running targets: Compose refuses any running deployment container;
   K3s refuses any running application workload pod or existing application
   Deployment with `spec.replicas > 0` (including multi-replica targets).
   Restore never stops them.
5. Require deployment selection equality: the current deployment database-owning
   service set (derived from the validated Compose model or K3s
   `composition.services` plus core) must exactly equal manifest
   `serviceInventory`; different selections and multi-replica targets are
   refused. An empty optional selection is valid when the manifest inventory is
   auth+app only.
6. Verify release/digest pairing against the recorded release digests before
   touching targets (Compose local images; K3s recorded current deployment image
   digests). This is a code-version compatibility guard, not identity binding;
   deploy the matching release before restoring a same-shape backup.
7. Verify key archive era/KIDs before touching data: auth is core, so the
   referenced key catalog entry and key archive checksum/size must verify, the
   plaintext archive must extract safely to `keys.json` plus referenced private
   key files, extracted `keys.json` must have one active KID, and every
   captured expected KID must be present with its matching private key file.
   K3s selects the newest key catalog entry at/before the restore target time
   and verifies archive structure/KIDs in a pinned helper Job; the same helper
   verifies target placement before any destructive step. Corrupt archive/missing
   KID/unexpected file fails closed. Old `.tar.gz.age` archive sets are
   rejected as unsupported.
8. Confirm the selected manifest (Compose `--yes` or interactive `y/N`; K3s
   `--yes` or interactive `y/N`), then write the mode-600 restore report in
   progress under the documented state root and write/verify the target
   marker. A marker for a different backup/target conflicts and fails closed.
9. Replace only the manifest's selected targets under the marker:
   - Compose provisions only the PostgreSQL target temporarily, runs the single
     current-shape `docker/initdb` owner, drops/recreates each selected logical
     database, restores its `pg_restore` dump as the catalog-owned role, then
     stops PostgreSQL before exit. Application services
     (auth/media/speech/message/app/caddy/tunnel) are never started.
   - K3s restores PostgreSQL offline through PGO pgBackRest to the manifest
     capture time (or explicit `--target-time`, with `--accept-drift` required
     for `T > capture`), then runs the pinned current-shape initdb Job from the
     bootstrap-owned `initdb-owner` ConfigMap. Initdb provisions target
     roles/passwords from target secrets so a restored database works with the
     target deployment's credentials.
   - Durable media `data/` is replaced via a `with_media` helper Job only when
     `media` is in the manifest/target selection (scratch `tmp/` recreated
     empty, never restored). Auth keys are always replaced (auth is core) with
     mode `0700` directories / `0600` files, at the selected key archive era/
     KIDs. No registry hostPath is restored or mutated.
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

### Cross-deployment restore placement (Compose and K3s)

Manifests have no deployment identity binding; restoring a backup from another
deployment/domain/directory is allowed after explicit placement.

- **Compose:** pass the manifest path (artifacts root inferred from
  `<root>/manifests/` when the manifest is under `manifests/`, otherwise
  `BACKUP_DIR`) or backup ID under `BACKUP_DIR`. Copy the whole source
  backup tree (`manifests/`, `artifacts/`, `catalog/`) into `BACKUP_DIR`; do
  not mix a source manifest with stale target artifacts.
- **K3s:** the explicit manifest path/ID selects metadata locally on the admin
  host, but the pgBackRest repository and `backups/manifests`,
  `backups/artifacts`, `backups/catalog` must be present in the **target**
  deployment's backup storage (`hostPaths.backupExport/<K3S_RESOURCE_NAME>`)
  because PGO/helper Jobs read the target backup PV. No path flag is added.
  Copy the entire source `BACKUP_EXPORT_DIR` tree as one unit into the target
  storage, and copy the pgBackRest repository into the location expected by
  the target's `K3S_PGBACKREST_REPO_PATH` (path parity or rename is operator
  placement). Prefer an empty target backup storage or verify backup IDs are
  disjoint (IDs are not globally unique across deployments).
- Before dropping databases, preflight verifies target backup storage contains
  the selected manifest (exact SHA-256), catalog parity/entry consistency, exact
  expected artifact files/sizes/checksums, selected key archive, and pgBackRest
  repository recovery label/path parity. Missing/mixed/duplicate placement
  fails closed before destructive changes.

### Restore preconditions matrix

| Precondition | Compose | K3s |
| --- | --- | --- |
| Deployment already down | No running labeled containers | No running app workload pods; no app Deployment with replicas > 0 |
| Existing backup explicitly selected | Manifest path or backup ID argument required | Manifest path or backup ID argument required |
| Deployment selection equality | Compose DB services == manifest `serviceInventory` | values selection + core == manifest `serviceInventory`; different selection/multi-replica refused |
| Manifest/inventory | Exact per-form allowlist; canonical unique inventory; `databases` matches; conditional media fields | Exact per-form allowlist; canonical unique inventory; `databaseSnapshot`; conditional media fields |
| Artifacts | Exact expected active `db/` dump set + `media/` iff active; SHA/size; no extra | Exact expected key archive always + `media/` iff active; SHA/size; no extra |
| Key era/KIDs | Referenced entry/archive SHA/size, plaintext archive structure, expected KIDs + active KID | Deterministic newest key entry <= target, preflight helper extraction verifies expected KIDs + active KID |
| Release/digest pairing | Local image digest matches manifest | Recorded current digest matches manifest |
| Placement | Manifest/artifacts/catalog root coherent; no extra artifacts | Manifest SHA/catalog/artifacts/key archive present in target backup storage; pgBackRest repo recovery label/path parity |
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
  `target`, `targetTime`, `startedAt`, `acceptDrift` (K3s).
- Restore report: `<state-root>/restore-report-<key>-<backupId>.json` with
  `deployment`, `form`, `backupId`, `selectedServices`, `started_at`, `status`
  (`in-progress|failed|complete`), `failed_at`, `error`, `reconcile`
  (`media`, `refs`, `gating:false`), `driftAccepted`, `keyArchive`, `release`,
  `recorded_at`. Failed/partial reports and markers remain for rerun/audit.

### K3s isolated restore drills

`k3s/restore.sh --drill` uses a **separate deployment project directory** with
its own values file, `.env` `DOMAIN`, and pre-provisioned stopped namespace/
workloads; a second values file in the same project directory cannot produce a
distinct identity (identity comes from physical project directory basename +
`.env DOMAIN`). Drill provisioning must leave the target with no active backup
timer (for example `.env BACKUP_PERIOD=off`); `--drill` never installs or
removes timers. Removed `--namespace` and `K3S_NAMESPACE` are not accepted.

Drills require explicit host-local live context:

- `K3S_LIVE_PROJECT_DIR` — live deployment project directory (required, no
  default), canonicalized with `realpath`;
- `K3S_LIVE_VALUES_FILE` — live values file (required, no default); relative
  paths resolve against `K3S_LIVE_PROJECT_DIR`; canonicalized with `realpath`;
- live `.env` is read with the shared parser (never sourced) and must contain a
  non-empty `DOMAIN`; missing/unreadable live directory, `.env`, `DOMAIN`, or
  values file fails closed with a named error.

The drill derives target identity from the current physical project directory +
target `.env DOMAIN` and live identity from the live project directory + live
`.env DOMAIN`. It compares canonical paths and requires distinct target/live
project dirs, derived deployment/namespace/digest, target values file, and
distinct effective media/backup/auth-key deployment paths (raw export roots/hosts
may match live because derived child paths differ; a base export path differing
only because media is inactive on one side is compared when both sides are
active). Target namespace/PV markers are verified by the collision guard before
restore; operator trust in the supplied live path remains an explicit residual.

Drills verify target placement/manifest integrity (no registry archive), key
pairing (corrupt archive, unexpected file, or missing KID fails before target
writes), selected-service restore (including core-only with media omitted),
coherent joint restore `T <= media capture` when media is active, report-only
reconcile recorded without gating, failed/interrupted rerun under marker, and
that the deployment remains down and old-shape/registry-bearing/duplicate-
manifest backups are rejected.

## Per-service RPO/RTO targets

| Data/service | Compose RPO / RTO | Fleet RPO / RTO |
| --- | --- | --- |
| auth DB + keys | 24 h / 30 min | DB PITR ≤10 min since latest successful base; daily base points retained 7 days; key ops RPO 0 (captured per operation); coherent full backup ≤24 h / RTO 30 min |
| media DB + blobs (when selected) | 24 h / 30 min (online DB dumps + online media copy under destructive-cleanup hold) | coherent joint RPO ≤24 h (daily media capture; DB PITR ≤10 min only since latest base and for T ≤ media capture; deeper/older-base T requires reconcile report/sign-off) / RTO 60 min |
| message DB (when selected) | 24 h / 30 min | DB PITR ≤10 min since latest successful base; daily base points retained 7 days / 30 min |
| speech DB (when selected) | 24 h / 30 min | DB PITR ≤10 min since latest successful base; daily base points retained 7 days / 30 min |
| app DB | 24 h / 30 min | DB PITR ≤10 min since latest successful base; daily base points retained 7 days / 30 min |

Fleet PGO streaming replication is asynchronous; failover has a documented
recent-commit lost-write window. Coherent joint RPO for media-linked data is
the daily media capture cadence (≤24 h), with DB PITR up to ≤10 min only since
the latest successful base and within the media capture point.

## Design justification and rejected alternatives

- **Online base+WAL / online `pg_dump` instead of writer quiesce.** Stopping
  writers turns every backup into an outage and still does not make
  cross-database files/media atomic. pgBackRest online base+WAL gives fleet
  PITR; Compose accepts per-database online `pg_dump` drift and relies on
  deterministic media holds plus post-restore reconciliation/sign-off instead
  of adding a physical backup cluster or downtime.
- **Immutable media blobs + durable hold instead of filesystem snapshots.**
  Media content is immutable once published and deletes already flow through a
  durable outbox. A PostgreSQL-lease hold serialized with the deletion gate
  preserves every file referenced at `T` without snapshot dependencies,
  restarts, or writer quiesce; a crashed backup expires normally.
- **Data-only backups with no registry capture.** Images and the shared OCI
  registry are cluster infrastructure, not per-deployment data. Capturing the
  shared registry duplicated cluster-wide state into every deployment backup,
  introduced cross-deployment mutation/lock coupling, and restore never used
  it. Losing the registry host is recovered by rebuilding/deploying images from
  git; backups stay portable per-deployment data.
- **Plaintext permission-protected backup repository for all archives,
  including auth keys.** Every archive (database/media/key) relies on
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
  media/key manifest model. `k3s/backup.sh` owns schedule, WAL expiry, and
  crash-safe multi-version retention.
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
- `BACKUP_PERIOD=off` removes the per-deployment host timer on the next deploy
  and (K3s) disables PGO WAL archiving through the guarded deploy path;
  existing artifacts/WAL stay until manually pruned.
- Install `python3` and `flock` on hosts that run lifecycle scripts. Compose
  `deploy.sh` (re)installs/removes/reconciles the per-deployment host timer
  last; `setup-host.sh`/`bootstrap.sh` never install timers. If a non-root
  invocation lacks systemd unit access, deploy warns/fails per its timer step
  and the operator installs from a root/systemd-capable invocation or provides
  `WEB_DEPLOY_SYSTEMD_DIR`/`SYSTEMCTL_BIN`. K3s `deploy.sh` must run on the
  declared `backup-timer-host`; the host timer passes its installed values file
  explicitly. If that host is down, no automatic run occurs until it returns or
  the operator runs `k3s/backup.sh` manually from that host; stale last-success
  checks alert on this.
- K3s lifecycle values and timer checks require `yq` to be present on `PATH`;
  its pinned version is owned by `docker/Dockerfile.dev-base` and inherited by
  the devcontainer, while CI installs checked copies of that pin.
