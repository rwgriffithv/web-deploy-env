# Backup & Restore

## Creating a Backup

```bash
./backup.sh
```

`backup.sh` resolves the parent project root, so it can be run from any directory (including cron). This creates a compressed tarball of the app data, media storage, auth storage, speech config, and message data at `./backups/` with a timestamped filename:

```
backups/
├── db_backup_20260629_120000_123456789.tar.gz
├── db_backup_20260629_120000_123456789.tar.gz.sha256
└── ...
```

Backups are stored **outside** the Docker volumes (`./backups/`) and are written with mode `600` because they contain credentials material and private media. Copy them off-host for disk-failure recovery.

The archive mirrors the host layout:

- `data/app/` → `HOST_APP_DATA_DIR` (SQLite databases under `sqlite/`, plus any other app files)
- `data/media/` → `HOST_MEDIA_DATA_DIR` (media files plus a consistent `db/media.db`; `tmp/` excluded)
- `data/auth/` → `HOST_AUTH_DATA_DIR` (a consistent `db/auth.db` plus the `keys/` signing-key directory)
- `data/speech/` → `HOST_SPEECH_DATA_DIR` (a consistent `db/speech.db` holding only settings and phrase-profile configuration; no audio, transcripts, or TTS text is stored). Included only when the directory exists, so backups from deployments without the speech service still restore.
- `data/message/` → `HOST_MESSAGE_DATA_DIR` (a consistent `db/message.db` holding opaque message envelopes and route metadata, deliveries, durable groups/memberships, flat threads, explicit-audience/seal state, fan-out jobs, notification addresses/preferences, email jobs, settings, and idempotency tombstones). Included only when the directory exists, so backups from deployments without the message service still restore. Envelopes and addresses purged from the live DB remain in backups until rotation (see [Message Server](message-server.md#reset-rollback-and-deletion-limitations)).

Auth signing keys are credentials material: losing them invalidates outstanding access and capability tokens, and leaking them lets an attacker mint tokens. They are included in the archive and restored with the key directory at mode `0700` and private files at `0600`; the auth service refuses to start if those permissions are wrong.

Each backup is accompanied by a SHA-256 checksum for integrity verification. Backups older than 7 days are automatically rotated (deleted).

### Configuration

`backup.sh` reads the host data paths and backup settings from `.env` using the same keys as `bootstrap.sh`, `deploy.sh`, and `restore.sh`. The authoritative names, defaults, and comments live in [`templates/.env.example`](../templates/.env.example); this runbook does not keep a second table. The settings cover the host data roots, the backup directory, rotation retention, and the dry-run switch.

### Dry Run

```bash
BACKUP_DRY_RUN=true ./backup.sh
```

Shows what would be backed up and rotated without writing any files.

## Listing Backups

Backup files are stored as plain `.tar.gz` files in `./backups/`. List them with:

```bash
ls -lh ./backups/
```

Each backup pair consists of:
- `db_backup_YYYYMMDD_HHMMSS_NNNNNNNNN.tar.gz` — the compressed data (nanoseconds keep same-second backups distinct)
- `db_backup_YYYYMMDD_HHMMSS_NNNNNNNNN.tar.gz.sha256` — integrity checksum

## Verifying Backup Integrity

```bash
sha256sum -c ./backups/db_backup_20260629_120000_123456789.tar.gz.sha256
```

This recomputes the SHA-256 of the backup file and compares it against the stored checksum.

## Restoring from a Backup

`restore.sh` only moves data: it does not stop services, move old data aside, or
restart anything. The Compose commands below use the `DEPLOYMENT_NAME` written
to `.env` by `deploy.sh`; run them from the project root.

1. **Stop the running services** to prevent data corruption:

   ```bash
   ./down.sh
   ```

2. **Move or empty the configured data directories**. `restore.sh` refuses to
   run if `HOST_APP_DATA_DIR`, `HOST_MEDIA_DATA_DIR`, `HOST_AUTH_DATA_DIR`,
   `HOST_SPEECH_DATA_DIR`, or `HOST_MESSAGE_DATA_DIR` exists and is non-empty,
   so keep the old data until the restore is verified. A backup that contains
   no `data/speech` skips the speech directory check and leaves it untouched;
   the same applies to `data/message`.
   With the default layout:

   ```bash
   mv ./data ./data.before-restore
   ```

   If you overrode `HOST_APP_DATA_DIR`, `HOST_MEDIA_DATA_DIR`,
   `HOST_AUTH_DATA_DIR`, `HOST_SPEECH_DATA_DIR`, or `HOST_MESSAGE_DATA_DIR`,
   move those directories instead.

3. **Restore** the newest backup, or pass a specific file. A relative path is
   resolved against the directory you run the command from:

   ```bash
   ./restore.sh
   # or: ./restore.sh ./backups/db_backup_20260629_120000_123456789.tar.gz
   # non-interactive: ./restore.sh --yes
   ```

   The script requires Docker and fails if the daemon is unavailable, requires
   and verifies the `.sha256` checksum (a backup without one cannot be
   verified), checks that no containers for `DEPLOYMENT_NAME` are running, and
   extracts `data/{app,media,auth}` (plus `data/speech` and `data/message` when
   present) into the configured `HOST_*_DATA_DIR` paths. When `sqlite3` is available, it also runs `PRAGMA integrity_check` on
   every restored database and fails on anything other than `ok`.

   If the script cannot chown the restored files to UID 1000, run
   `sudo chown -R 1000:1000` on the configured data directories.

4. **Start the services**:

   ```bash
   ./deploy.sh
   ```

5. **Verify the data** is accessible (the app has no published host port):

   ```bash
   docker compose exec app node -e "fetch('http://127.0.0.1:'+(process.env.PORT||3000)+'/api/health').then(r=>process.exit(r.ok?0:1)).catch(()=>process.exit(1))"
   ```

   `/api/health` only proves the app can query the database. Check the restored
   databases directly when `sqlite3` is available:

   ```bash
   sqlite3 ./data/app/sqlite/prod.db "PRAGMA integrity_check;"
   sqlite3 ./data/media/db/media.db "PRAGMA integrity_check;"
   sqlite3 ./data/auth/db/auth.db "PRAGMA integrity_check;"
   sqlite3 ./data/speech/db/speech.db "PRAGMA integrity_check;"
   sqlite3 ./data/message/db/message.db "PRAGMA integrity_check;"
   ```

   Each must print `ok`.

6. **Clean up** the old data directory once the restore is verified:

   ```bash
   rm -rf ./data.before-restore
   ```

## Notes

- Backups include every SQLite database under `HOST_APP_DATA_DIR/sqlite`, `HOST_MEDIA_DATA_DIR/db`, `HOST_AUTH_DATA_DIR/db`, `HOST_SPEECH_DATA_DIR/db`, and `HOST_MESSAGE_DATA_DIR/db` using `sqlite3 .backup` when available, plus media files and other app data. The speech database holds configuration only; no audio, transcript, or TTS text is persisted.
- The message database holds private opaque message envelopes, route metadata, recipients, notification addresses/preferences, and email job metadata. Live GC purges rows according to `soft_delete_retention_days`, optional `delivery_max_age_days`, email/fan-out/group-membership/audience retention, and tombstone expiry, but backups retain purged rows until `BACKUP_ROTATION_KEEP` removes the archive. Choose backup rotation and off-host retention to match your data-retention policy.
- The message schema is validated exactly as fresh overwritten version 1 (14 tables) with no migration path, so an older message backup cannot be restored into newer binaries; the destructive auth/message/app-keyed reset in [Message Server](message-server.md#reset-rollback-and-deletion-limitations) applies instead. `MESSAGE_CONTENT_KEY` (app-only managed-content key) and `MESSAGE_CURSOR_KEY` are environment secrets not stored in backups, and E2EE private keys/backups are browser- and app-held; a restored app/message pair needs the matching `MESSAGE_CONTENT_KEY` to decode managed envelopes, while E2EE data requires the user's recovery-backed identity and wraps.
- `HOST_MEDIA_DATA_DIR/tmp` (in-progress uploads) is intentionally excluded.
- Store `./backups/` off-host (encrypted) for disaster recovery.
- Backups and restore are same-shape disaster recovery only; never restore an outdated backup or use restore as a migration or rollback path (see `agent-dev-env/rules/migration-standards.md`).
- Test restore periodically; a backup that has never been restored is untrusted.
- If you add new persistent data paths, confirm they are included in the backup script.
