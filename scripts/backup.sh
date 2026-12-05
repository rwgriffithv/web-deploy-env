#!/usr/bin/env bash
#
# scripts/backup.sh
#
# Creates a backup of the deployed web-app data.
# For SQLite, uses `sqlite3 .backup` when available to avoid inconsistent copies.
# Includes media files and writes a SHA-256 checksum.
#
set -euo pipefail

# Load .env file if it exists
set -a; [ -f .env ] && . .env; set +a

########################################
# Configuration (overridable via env)
########################################

BACKUP_DIR="${BACKUP_DIR:-./backups}"
DATA_DIR="${DATA_DIR:-./data}"
SQLITE_DB_PATH="${SQLITE_DB_PATH:-${DATA_DIR}/sqlite/prod.db}"
MEDIA_DIR="${MEDIA_DIR:-${DATA_DIR}/media}"
ROTATION_KEEP="${BACKUP_ROTATION_KEEP:-7}"
DRY_RUN="${BACKUP_DRY_RUN:-false}"

########################################
# Logging
########################################

log()   { printf "[backup] %s\n" "$*"; }
warn()  { printf "[backup] WARNING: %s\n" "$*"; }
fail()  { printf "[backup] ERROR: %s\n" "$*"; exit 1; }

########################################
# Pre-flight checks
########################################

if [[ ! -d "$DATA_DIR" ]]; then
    fail "Data directory '$DATA_DIR' not found. Nothing to back up."
fi

mkdir -p "$BACKUP_DIR"

TIMESTAMP=$(date +"%Y%m%d_%H%M%S")
BACKUP_FILE="${BACKUP_DIR}/db_backup_${TIMESTAMP}.tar.gz"
STAGING_DIR=""

cleanup() {
    if [[ -n "$STAGING_DIR" && -d "$STAGING_DIR" ]]; then
        rm -rf "$STAGING_DIR"
    fi
}
trap cleanup EXIT

########################################
# Dry-run mode
########################################

if [[ "$DRY_RUN" == "true" ]]; then
    log "[DRY-RUN] Would create: $BACKUP_FILE"
    log "[DRY-RUN] Data dir: $DATA_DIR"
    log "[DRY-RUN] SQLite DB: $SQLITE_DB_PATH"
    log "[DRY-RUN] Media dir: $MEDIA_DIR"
    log "[DRY-RUN] Would rotate backups older than $ROTATION_KEEP days"
    exit 0
fi

########################################
# Stage backup contents
########################################

STAGING_DIR="$(mktemp -d "${TMPDIR:-/tmp}/webapp-backup.XXXXXX")"
mkdir -p "$STAGING_DIR/data"

# Backup SQLite DB consistently when present.
if [[ -f "$SQLITE_DB_PATH" ]]; then
    mkdir -p "$STAGING_DIR/data/sqlite"
    db_name="$(basename "$SQLITE_DB_PATH")"
    if command -v sqlite3 >/dev/null 2>&1; then
        log "Creating consistent SQLite backup via sqlite3 .backup..."
        sqlite3 "$SQLITE_DB_PATH" ".backup '$STAGING_DIR/data/sqlite/$db_name'"
    else
        warn "sqlite3 not found; falling back to file copy (may be inconsistent if DB is being written)."
        cp -a "$SQLITE_DB_PATH" "$STAGING_DIR/data/sqlite/$db_name"
        [[ -f "${SQLITE_DB_PATH}-wal" ]] && cp -a "${SQLITE_DB_PATH}-wal" "$STAGING_DIR/data/sqlite/${db_name}-wal"
        [[ -f "${SQLITE_DB_PATH}-shm" ]] && cp -a "${SQLITE_DB_PATH}-shm" "$STAGING_DIR/data/sqlite/${db_name}-shm"
    fi
else
    warn "SQLite DB not found at '$SQLITE_DB_PATH'; continuing with media/data files only."
fi

# Copy media directory if present.
if [[ -d "$MEDIA_DIR" ]]; then
    mkdir -p "$STAGING_DIR/data/media"
    cp -a "$MEDIA_DIR/." "$STAGING_DIR/data/media/" 2>/dev/null || true
fi

# Include any other top-level data files/dirs except sqlite/media already handled.
for entry in "$DATA_DIR"/*; do
    [[ -e "$entry" ]] || continue
    base="$(basename "$entry")"
    if [[ "$base" == "sqlite" || "$base" == "media" ]]; then
        continue
    fi
    cp -a "$entry" "$STAGING_DIR/data/"
done

########################################
# Create backup
########################################

log "Backing up staged data → $BACKUP_FILE..."
tar -czf "$BACKUP_FILE" -C "$STAGING_DIR" data

########################################
# Integrity check
########################################

sha256sum "$BACKUP_FILE" > "${BACKUP_FILE}.sha256"
log "Checksum written: ${BACKUP_FILE}.sha256"

if sha256sum -c "${BACKUP_FILE}.sha256" --quiet; then
    log "Integrity check passed."
else
    fail "Integrity check FAILED for $BACKUP_FILE"
fi

########################################
# Rotation — remove backups older than KEEP days
########################################

find "$BACKUP_DIR" -name "db_backup_*.tar.gz" -mtime +"$ROTATION_KEEP" -delete 2>/dev/null || true
find "$BACKUP_DIR" -name "db_backup_*.tar.gz.sha256" -mtime +"$ROTATION_KEEP" -delete 2>/dev/null || true
log "Rotation removed backups older than $ROTATION_KEEP days."

log "Backup complete: $BACKUP_FILE"
