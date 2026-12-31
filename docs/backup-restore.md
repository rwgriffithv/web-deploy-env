# Backup & Restore

This document is the authoritative owner for backup/restore ordering, the
manifest and catalog shape, schedule/retention configuration and numeric
defaults, per-service RPO/RTO targets, restores/drills, and the reason behind
the online/no-outage design. Compose (`scripts/backup.sh`/`restore.sh`) and
K3s (`scripts/k3s-backup.sh`/`restore.sh`) implement the same contract.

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
  transport or encrypted destination). Database/media/registry archives are
  protected at rest by restrictive host permissions and NFS export allowlists;
  only the auth-key archive is additionally `age`-encrypted (approved A8=A).
- **Single schedule/retention owner.** The host systemd oneshot+timer invokes
  the same `backup.sh`/`k3s-backup.sh` command an operator can run manually.
  PGO auto-scheduled base backups and expiration are disabled so
  `k3s-backup.sh` is the only owner of pgBackRest bases/WAL, media/registry/key
  archives, manifests, and catalog entries.

## Schedule and retention configuration

These are deployment-layer settings read by lifecycle scripts and the host
timer, never by service configuration. Authoritative template comments live in
[`deploy/compose/.env.example`](../deploy/compose/.env.example).

| Variable | Default | Contract |
| --- | --- | --- |
| `BACKUP_PERIOD` | `24h` | Simple positive duration `Nh` or `Nd` (for example `12h`, `7d`). Unset/empty uses `24h`. Literal `off` disables automatic backups and fleet WAL archiving (`archive_mode=off`), and removes/stops/disables the host timer. Zero/negative/unknown units/cron expressions are rejected. |
| `BACKUP_RETENTION_DAYS` | `7` | Positive integer age limit applied to complete base backup sets (database base/dump + co-captured media/registry/key archives, manifests, catalog entries). Key-operation entries are co-retained with their paired bases. |
| `BACKUP_MAX_BYTES` | `107374182400` (100 GiB) | Positive integer dedicated backup-space quota. Free-space thresholds are also enforced before/after capture. The newest complete restorable set is never pruned; if the quota would require deleting it, backup fails loudly. |
| `BACKUP_DIR` | `./backups` | Compose host backup root. K3s uses the backup NFS export paths from values. |
| `BACKUP_DRY_RUN` | `false` | Compose dry run; writes nothing. |
| `AUTH_KEY_ARCHIVE_RECIPIENT` | unset | Offline `age` public recipient used to encrypt the auth signing-key archive. Required for auth key operations/backup. |
| `AGE_IDENTITY_FILE` | unset | Path to the operator-held offline `age` identity used by restore to decrypt the key archive. |

`BACKUP_RETENTION_COUNT` does not exist; days plus maximum bytes are the only
retention limits. `BACKUP_PERIOD` accepts no calendar/cron expression.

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

## Manifest and catalog model

Every full backup writes one immutable manifest atomically last under
`manifests/<backupId>.json`:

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
`kind`, `captureTime` from DB time, KIDs, checksum, `age` recipient public-key
fingerprint, `backupWindowId` linkage) even outside a full backup. The full
backup manifest references the latest key archive entry at/just before
capture.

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

1. Acquire the media destructive-cleanup hold via `docker compose exec media`.
2. Record the database capture baseline from PostgreSQL clock time.
3. Run online `pg_dump -Fc` for each present logical database (`auth`, `media`,
   `message`, `speech`, `app`), recording each database's start/end capture
   time. Five sequential dumps are not one cross-database transaction; the
   accepted design is per-database RPO with documented cross-service drift
   covered by post-restore reconciliation/sign-off (B2 approved).
4. Copy durable media `data/` online (`tar`/`rsync`); never `tmp/` or
   `tmp/tus/`. Uploads/derivatives may continue and produce extra files.
5. Capture the auth signing-key archive (`keys.json` + private key files)
   encrypted with `age` to `AUTH_KEY_ARCHIVE_RECIPIENT`; serialize with key
   mutations using the shared key-operation lock; re-validate metadata hash and
   marker absence before sealing.
6. Verify artifact checksums/sizes and resolve immutable image digests for the
   present release services.
7. Write the manifest atomically last, then the immutable catalog entry.
8. Release the media hold and apply retention.

### K3s (`scripts/k3s-backup.sh`)

`k3s-backup.sh` runs on an operator admin host with `kubectl`/`helm` but does
not need direct node filesystem/NFS mounts. File-plane steps execute in
short-lived one-shot helper Jobs from `deploy/k3s/jobs/` using the framework
built local `docker/Dockerfile.ops-tools` image (tar/rsync/sha256/age; no
Kubernetes client or DB credentials in the helper): static Retain PV/PVC mounts
for the media RWX volume and backup NFS export, and `hostPath` `type: Directory`
read-only mounts pinned by node selector for registry/key hosts. Key/restore
hostPath writes run only in a pinned helper Job after auth is stopped by the
script. Helper Jobs use `automountServiceAccountToken: false`, non-root,
read-only root filesystem, script-generated args/ConfigMap non-secret metadata
only, `backoffLimit: 0`, bounded `activeDeadlineSeconds`/script wait timeout,
and are deleted after log/result collection. The script verifies the rendered
Job spec pins the expected host/paths and has no service-account token.

Sequence:

1. Acquire media hold via media pod exec (600 s lease, 60 s renew).
2. Run online pgBackRest base backup through the PGO-managed pod/repository;
   record recovery label/T. WAL archiving continues for PITR.
3. Copy durable media `data/` online via helper Job; uploads continue.
4. Put the pinned local registry in no-restart read-only maintenance mode
   (writes/push/delete/GC disabled, pulls continue), verify no in-flight
   mutation, archive the registry hostPath data directory via pinned helper
   Job, verify catalog/blob completeness, then restore read-write mode.
5. Create the encrypted key archive/catalog entry under the shared key lock
   via pinned helper Job while no auth maintenance is pending.
6. Verify checksums, write the manifest last via final helper Job on the backup
   export, release the media hold, and apply single-owner retention.

## Restore

Restore is same-shape disaster recovery only. Both restore scripts require the
deployment to be stopped for live restore, verify the manifest and every
artifact checksum/size, and print/enforce the recorded release/image-digest
pairing before starting workloads. A target marker is written before touching
targets; a rerun after interruption detects the marker, clears/replaces all
target databases/media/keys for the same manifest, and removes the marker only
after success.

### Deterministic PITR selection (K3s)

For target time `T`: choose pgBackRest target `T`; choose the newest full
manifest with `captureTime <= T` for media and registry artifacts; choose the
newest key archive catalog entry with `captureTime <= T`; choose the release
digests recorded by that full manifest; verify all checksums. The default
coherent joint restore point is a full-manifest capture time `C` with
PostgreSQL restored to `T <= C` so media blobs, registry, keys, and DB state
align. PITR to `T > C` (deeper DB recovery up to the ≤10 min archive window)
is supported only with a reconciliation report and explicit operator sign-off
for missing media, and does not change the coherent joint RPO claim. If no key
archive `<= T`, a required KID is missing, or release pairing is absent,
restore fails. Restoring to `T` reverts key rotations/revocations after `T`;
re-run emergency rotation when policy requires it.

### Ordering

1. Verify manifest, schema/service inventory, artifact checksums, key archive
   decryptability (wrong recipient identity fails clearly), and release/digest
   pairing.
2. Compose: start PostgreSQL, run the single `docker/initdb` owner, drop and
   recreate all five target logical databases, then `pg_restore` each present
   dump (`--role=<service>_app`).
   K3s: stop/disable the live registry and verify no writers; stage the
   registry data-directory archive into a sibling directory on the same
   filesystem, fsync, atomically swap, restart registry, verify every required
   digest exists; then restore PostgreSQL (pgBackRest PITR) and media.
3. Restore durable media `data/` only into a clean target (never `tmp/`).
4. Restore auth keys into a clean target with mode `0700` / files `0600`.
5. Start auth, verify, then start dependent services in the normal deploy
   order. Compose invokes `deploy.sh --skip-build`; K3s resumes through
   `k3s-deploy.sh`.
6. Run report-only `media-server reconcile --report` and
   `scripts/reconcile-refs.sh` cross-service reference reconciliation. A
   non-empty report requires explicit operator sign-off (`--accept-drift` or
   interactive confirmation) before exposing traffic. Reconcile never deletes
   or repairs.

`media-server reconcile --report` streams hashes of durable `data/` files and
compares size/hash/missing/orphan state with PostgreSQL metadata, printing
JSON drift records plus a summary and exiting 0 clean / 1 drift.

`scripts/reconcile-refs.sh` is read-only and compares non-empty
auth-subject references (`auth_sub` and `*_auth_sub` columns) in app, message,
and media databases against `auth.users.sub`, reporting drift and exiting 1
when drift exists.

### K3s isolated restore drills

`k3s-restore.sh --drill` uses a separate namespace, separate PVC/backup target
paths, and a separate registry instance/data dir/port. It refuses any target
that equals live data or the live pinned registry hostPath. Drills verify
registry digests, health/smoke, report-only media reconcile (including
same-size hash drift) and cross-service reference reconcile, key pairing
(wrong recipient fails), coherent joint restore `T <= media capture`,
retention/space pruning with multi-version floor, online backup no-outage,
media hold gate/expiry/multi-hold, RTO/RPO recording, PITR across a key
rotation and a release boundary, and that old-shape backups are rejected.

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
- **Key archive always `age`-encrypted, other archives permission-protected.**
  Signing keys can mint identities, so they are always encrypted to an
  operator-held offline recipient and captured at every key operation and
  full backup. Extra `age` encryption of DB/media/registry archives was
  rejected (A8=A): it forces an offline identity into every restore while
  off-cluster encrypted copies remain required anyway; restrictive host/NFS
  permissions cover at-rest access on the backup export.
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

- Copy completed backups off-site encrypted; keep the offline `age` identity
  separate from the host.
- `BACKUP_PERIOD=off` removes the host timer and (fleet) disables PGO WAL
  archiving through the guarded deploy path; existing artifacts/WAL stay until
  manually pruned.
- On Compose, install `age` and `flock` on the host. `setup-host.sh`/`bootstrap.sh`/`deploy.sh`
  install/render the host timer when systemd unit access is available (root, a writable
  `WEB_DEPLOY_SYSTEMD_DIR`, or `SYSTEMCTL_BIN`). Non-root `./setup.sh` runs skip timer
  installation with a warning; scheduled backups stay disabled until the timer is installed
  from a root/systemd-capable invocation or the unit directory override is provided.
- On K3s, the host timer is installed only on the declared `backup-timer-host`.
  If that host is down, no automatic run occurs until it returns or the
  operator runs `k3s-backup.sh` manually from another admin host; stale
  last-success checks alert on this.
