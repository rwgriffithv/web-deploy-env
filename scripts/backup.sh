#!/usr/bin/env bash
#
# scripts/backup.sh
#
# Creates a backup of the deployed web-app data.
# For SQLite, uses `sqlite3 .backup` when available to avoid inconsistent copies.
# Includes media and auth files and writes a SHA-256 checksum.
#
set -euo pipefail

# Backups contain credentials material (auth DB, private media). Keep the
# archive and its checksum private even on a shared host.
umask 077

# Resolve the real script directory so the committed helper is found when this
# script is invoked through the root symlink created by bootstrap.sh.
SCRIPT_DIR="$(cd -- "$(dirname -- "$(readlink -f "${BASH_SOURCE[0]}")")" && pwd)"
# Committed helper; CI runs plain shellcheck without -x.
# shellcheck source=lib/project-root.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/project-root.sh"
# shellcheck source=lib/env.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/env.sh"
# shellcheck source=lib/data-dir.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/data-dir.sh"

# Anchor relative paths (.env, data/, backups/) to the parent project root even
# when this script is invoked through a symlink or from another directory.
PROJECT_DIR="$(project_root "${BASH_SOURCE[0]}")"
pushd "$PROJECT_DIR" >/dev/null
trap 'popd >/dev/null 2>&1 || true' EXIT

# Load .env without overriding values already set in the shell.
load_env .env

########################################
# Configuration (overridable via env)
########################################

BACKUP_DIR="${BACKUP_DIR:-./backups}"
HOST_APP_DATA_DIR="${HOST_APP_DATA_DIR:-./data/app}"
HOST_MEDIA_DATA_DIR="${HOST_MEDIA_DATA_DIR:-./data/media}"
HOST_AUTH_DATA_DIR="${HOST_AUTH_DATA_DIR:-./data/auth}"
HOST_SPEECH_DATA_DIR="${HOST_SPEECH_DATA_DIR:-./data/speech}"
HOST_MESSAGE_DATA_DIR="${HOST_MESSAGE_DATA_DIR:-./data/message}"
ROTATION_KEEP="${BACKUP_ROTATION_KEEP:-7}"
DRY_RUN="${BACKUP_DRY_RUN:-false}"

########################################
# Logging
########################################

# Operational-tool exception to the shared logger: prefixed lines stay stable
# for cron and operator logs (scripting-standards.md §8).
log()   { printf "[backup] %s\n" "$*"; }
warn()  { printf "[backup] WARNING: %s\n" "$*"; }
fail()  { printf "[backup] ERROR: %s\n" "$*" >&2; exit 1; }

usage() {
    cat <<EOF
Usage: backup.sh

Creates a backup of the configured data directories. Takes no arguments.
Configure it with BACKUP_* environment variables (see docs/backup-restore.md).
EOF
}

while [[ $# -gt 0 ]]; do
    case "$1" in
        -h|--help)
            usage
            exit 0
            ;;
        *)
            fail "This script takes no arguments; configure it with BACKUP_* environment variables."
            ;;
    esac
done

########################################
# Pre-flight checks
########################################

# The same small, user-scoped validator as bootstrap/deploy/restore: a backup
# should not read or archive a path that a typo turned into the project root.
validate_or_fail() {
    local name="$1" value="$2"
    validate_data_dir "$value" "$PROJECT_DIR" "$name"
}
if ! HOST_APP_DATA_DIR="$(validate_or_fail HOST_APP_DATA_DIR "$HOST_APP_DATA_DIR")"; then
    fail "Refusing to use HOST_APP_DATA_DIR as a data directory."
fi
if ! HOST_MEDIA_DATA_DIR="$(validate_or_fail HOST_MEDIA_DATA_DIR "$HOST_MEDIA_DATA_DIR")"; then
    fail "Refusing to use HOST_MEDIA_DATA_DIR as a data directory."
fi
if ! HOST_AUTH_DATA_DIR="$(validate_or_fail HOST_AUTH_DATA_DIR "$HOST_AUTH_DATA_DIR")"; then
    fail "Refusing to use HOST_AUTH_DATA_DIR as a data directory."
fi
if ! HOST_SPEECH_DATA_DIR="$(validate_or_fail HOST_SPEECH_DATA_DIR "$HOST_SPEECH_DATA_DIR")"; then
    fail "Refusing to use HOST_SPEECH_DATA_DIR as a data directory."
fi
if ! HOST_MESSAGE_DATA_DIR="$(validate_or_fail HOST_MESSAGE_DATA_DIR "$HOST_MESSAGE_DATA_DIR")"; then
    fail "Refusing to use HOST_MESSAGE_DATA_DIR as a data directory."
fi

if [[ ! -d "$HOST_APP_DATA_DIR" && ! -d "$HOST_MEDIA_DATA_DIR" && ! -d "$HOST_AUTH_DATA_DIR" && ! -d "$HOST_SPEECH_DATA_DIR" && ! -d "$HOST_MESSAGE_DATA_DIR" ]]; then
    fail "None of '$HOST_APP_DATA_DIR', '$HOST_MEDIA_DATA_DIR', '$HOST_AUTH_DATA_DIR', '$HOST_SPEECH_DATA_DIR', or '$HOST_MESSAGE_DATA_DIR' exists. Nothing to back up."
fi

TIMESTAMP=$(date +"%Y%m%d_%H%M%S_%N")
BACKUP_FILE="${BACKUP_DIR}/db_backup_${TIMESTAMP}.tar.gz"
STAGING_DIR=""

cleanup() {
    popd >/dev/null 2>&1 || true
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
    log "[DRY-RUN] App data dir: $HOST_APP_DATA_DIR"
    log "[DRY-RUN] Media storage dir: $HOST_MEDIA_DATA_DIR"
    log "[DRY-RUN] Auth storage dir: $HOST_AUTH_DATA_DIR"
    log "[DRY-RUN] Speech config dir: $HOST_SPEECH_DATA_DIR"
    log "[DRY-RUN] Message storage dir: $HOST_MESSAGE_DATA_DIR"
    log "[DRY-RUN] Would rotate backups older than $ROTATION_KEEP days"
    exit 0
fi

mkdir -p "$BACKUP_DIR"

########################################
# Stage backup contents
########################################

STAGING_DIR="$(mktemp -d "${TMPDIR:-/tmp}/app-backup.XXXXXX")"
mkdir -p "$STAGING_DIR/data/app/sqlite" "$STAGING_DIR/data/media" "$STAGING_DIR/data/auth"
if [[ -d "$HOST_SPEECH_DATA_DIR" ]]; then
    mkdir -p "$STAGING_DIR/data/speech"
fi
if [[ -d "$HOST_MESSAGE_DATA_DIR" ]]; then
    mkdir -p "$STAGING_DIR/data/message"
fi

backup_sqlite_db() {
    local db_file="$1" dest_dir="$2" db_name dest_sql
    db_name="$(basename "$db_file")"
    if [[ ! "$db_name" =~ ^[A-Za-z0-9._-]+$ ]]; then
        fail "Unsupported SQLite filename '${db_name}' (allowed: letters, digits, dot, underscore, hyphen)."
    fi
    mkdir -p "$dest_dir"
    if command -v sqlite3 >/dev/null 2>&1; then
        log "Creating consistent SQLite backup of ${db_name} via sqlite3 .backup..."
        # .backup takes a SQL string literal; escape single quotes even though
        # the filename check above already excludes them.
        dest_sql="${dest_dir}/${db_name}"
        dest_sql="${dest_sql//\'/\'\'}"
        sqlite3 "$db_file" ".backup '${dest_sql}'"
    else
        warn "sqlite3 not found; falling back to file copy of ${db_name} (may be inconsistent if DB is being written)."
        cp -a "$db_file" "$dest_dir/$db_name"
        [[ -f "${db_file}-wal" ]] && cp -a "${db_file}-wal" "$dest_dir/${db_name}-wal"
        [[ -f "${db_file}-shm" ]] && cp -a "${db_file}-shm" "$dest_dir/${db_name}-shm"
    fi
}

# App-owned SQLite databases.
shopt -s nullglob
app_dbs=("$HOST_APP_DATA_DIR"/sqlite/*.db)
shopt -u nullglob
if (( ${#app_dbs[@]} > 0 )); then
    for db_file in "${app_dbs[@]}"; do
        backup_sqlite_db "$db_file" "$STAGING_DIR/data/app/sqlite"
    done
else
    warn "No SQLite DBs found in '$HOST_APP_DATA_DIR/sqlite'."
fi

# Other app-owned files (everything except the SQLite dir).
if [[ -d "$HOST_APP_DATA_DIR" ]]; then
    for entry in "$HOST_APP_DATA_DIR"/*; do
        [[ -e "$entry" ]] || continue
        [[ "$(basename "$entry")" == "sqlite" ]] && continue
        cp -a "$entry" "$STAGING_DIR/data/app/"
    done
fi

# Media service state: files first, then consistent DB copies.
if [[ -d "$HOST_MEDIA_DATA_DIR" ]]; then
    for entry in "$HOST_MEDIA_DATA_DIR"/*; do
        [[ -e "$entry" ]] || continue
        case "$(basename "$entry")" in
            db|tmp) continue ;; # DBs backed up consistently below; tmp is transient
            *) cp -a "$entry" "$STAGING_DIR/data/media/" ;;
        esac
    done

    shopt -s nullglob
    media_dbs=("$HOST_MEDIA_DATA_DIR"/db/*.db)
    shopt -u nullglob
    for db_file in "${media_dbs[@]}"; do
        backup_sqlite_db "$db_file" "$STAGING_DIR/data/media/db"
    done
else
    warn "Media storage dir '$HOST_MEDIA_DATA_DIR' not found; skipping media."
fi

# Auth service state: consistent DB copies plus the signing key directory.
if [[ -d "$HOST_AUTH_DATA_DIR" ]]; then
    if [[ -d "$HOST_AUTH_DATA_DIR/keys" ]]; then
        mkdir -p "$STAGING_DIR/data/auth/keys"
        cp -a "$HOST_AUTH_DATA_DIR/keys/." "$STAGING_DIR/data/auth/keys/"
    fi
    shopt -s nullglob
    auth_dbs=("$HOST_AUTH_DATA_DIR"/db/*.db)
    shopt -u nullglob
    for db_file in "${auth_dbs[@]}"; do
        backup_sqlite_db "$db_file" "$STAGING_DIR/data/auth/db"
    done
else
    warn "Auth storage dir '$HOST_AUTH_DATA_DIR' not found; skipping auth."
fi

# Message service state: messages, deliveries, addresses, email jobs, and
# settings in one SQLite DB.
if [[ -d "$HOST_MESSAGE_DATA_DIR" ]]; then
    shopt -s nullglob
    message_dbs=("$HOST_MESSAGE_DATA_DIR"/db/*.db)
    shopt -u nullglob
    for db_file in "${message_dbs[@]}"; do
        backup_sqlite_db "$db_file" "$STAGING_DIR/data/message/db"
    done
else
    warn "Message storage dir '$HOST_MESSAGE_DATA_DIR' not found; skipping message."
fi

# Speech config state: one settings/profile DB, no audio or transcripts.
if [[ -d "$HOST_SPEECH_DATA_DIR" ]]; then
    shopt -s nullglob
    speech_dbs=("$HOST_SPEECH_DATA_DIR"/db/*.db)
    shopt -u nullglob
    for db_file in "${speech_dbs[@]}"; do
        backup_sqlite_db "$db_file" "$STAGING_DIR/data/speech/db"
    done
else
    warn "Speech config dir '$HOST_SPEECH_DATA_DIR' not found; skipping speech."
fi

########################################
# Create backup
########################################

log "Backing up staged data → $BACKUP_FILE..."
tar -czf "$BACKUP_FILE" -C "$STAGING_DIR" data

########################################
# Integrity check
########################################

sha256sum "$BACKUP_FILE" > "${BACKUP_FILE}.sha256"
chmod 600 "$BACKUP_FILE" "${BACKUP_FILE}.sha256"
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
