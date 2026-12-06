# Backup & Restore

## Creating a Backup

```bash
./backup.sh
```

This creates a compressed tarball of the app data, media storage, and auth storage at `./backups/` with a timestamped filename:

```
backups/
├── db_backup_20260629_120000.tar.gz
├── db_backup_20260629_120000.tar.gz.sha256
└── ...
```

Backups are stored **outside** the Docker volumes (`./backups/`). This means they survive `docker compose down -v` and are safe from disk failure scenarios that only affect the data directories.

The archive mirrors the host layout:

- `data/app/` → `HOST_APP_DATA_DIR` (SQLite databases under `sqlite/`, plus any other app files)
- `data/media/` → `HOST_MEDIA_DATA_DIR` (media files plus a consistent `db/media.db`; `tmp/` excluded)
- `data/auth/` → `HOST_AUTH_DATA_DIR` (a consistent `db/auth.db`)

Each backup is accompanied by a SHA-256 checksum for integrity verification. Backups older than 7 days are automatically rotated (deleted).

### Configuration

The script respects these environment variables (can be set in `.env`):

| Variable | Default | Description |
|----------|---------|-------------|
| `BACKUP_DIR` | `./backups` | Where backup files are stored (outside Docker volumes) |
| `HOST_APP_DATA_DIR` | `./data/app` | App data root (SQLite databases and app files) |
| `HOST_MEDIA_DATA_DIR` | `./data/media` | Media service root (media files and `db/media.db`) |
| `HOST_AUTH_DATA_DIR` | `./data/auth` | Auth service root (`db/auth.db`) |
| `BACKUP_ROTATION_KEEP` | `7` | Days of backups to retain |
| `BACKUP_DRY_RUN` | `false` | Set to `true` to preview without creating |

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
- `db_backup_YYYYMMDD_HHMMSS.tar.gz` — the compressed data
- `db_backup_YYYYMMDD_HHMMSS.tar.gz.sha256` — integrity checksum

## Verifying Backup Integrity

```bash
sha256sum -c ./backups/db_backup_20260629_120000.tar.gz.sha256
```

This recomputes the SHA-256 of the backup file and compares it against the stored checksum.

## Restoring from a Backup

1. **Stop the running services** to prevent data corruption:

   ```bash
   docker compose down
   ```

2. **Extract the backup to a temporary location**:

   ```bash
   mkdir -p /tmp/data-restore
   tar -xzf ./backups/db_backup_20260629_120000.tar.gz -C /tmp/data-restore
   ```

3. **Replace the current data directories**:

   ```bash
   cp -a /tmp/data-restore/data/. ./data/
   ```

4. **Start the services**:

   ```bash
   ./deploy.sh
   ```

5. **Verify the data** is accessible:

   ```bash
   docker compose exec webapp node -e "require('http').get('http://localhost:3000/api/health', r => process.exit(r.statusCode === 200 ? 0 : 1))"
   ```

6. **Clean up** the temporary directory:

   ```bash
   rm -rf /tmp/data-restore
   ```

## Notes

- Backups include every SQLite database under `HOST_APP_DATA_DIR/sqlite`, `HOST_MEDIA_DATA_DIR/db`, and `HOST_AUTH_DATA_DIR/db` using `sqlite3 .backup` when available, plus media files and other app data.
- `HOST_MEDIA_DATA_DIR/tmp` (in-progress uploads) is intentionally excluded.
- Store `./backups/` off-host (encrypted) for disaster recovery.
- Test restore periodically; a backup that has never been restored is untrusted.
- If you add new persistent data paths, confirm they are included in the backup script.
