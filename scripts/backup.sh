#!/usr/bin/env bash
#
# scripts/backup.sh
#
# Creates a backup of the deployed web-app data for the services in the
# current Compose model.
# For SQLite, uses `sqlite3 .backup` when available to avoid inconsistent copies.
# Writes a SHA-256 checksum.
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
# shellcheck source=lib/deployment-name.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/deployment-name.sh"
# shellcheck source=lib/services.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/services.sh"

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
# for cron and operator logs (scripting-standards.md §8.1).
log()   { printf "[backup] %s\n" "$*"; }
warn()  { printf "[backup] WARNING: %s\n" "$*" >&2; }
fail()  { printf "[backup] ERROR: %s\n" "$*" >&2; exit 1; }

usage() {
    cat <<EOF
Usage: backup.sh

Creates a backup of the configured data directories. Takes no arguments.
Requires Docker and the Compose v2 plugin to read the current Compose service
set. Configure it with BACKUP_* environment variables (see
docs/backup-restore.md).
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

if [[ -z "${DEPLOYMENT_NAME:-}" ]]; then
    backup_domain="$(env_value .env DOMAIN || true)"
    [[ -n "$backup_domain" ]] || fail "DEPLOYMENT_NAME is not set and DOMAIN is missing; cannot identify the deployment. Set DOMAIN in .env (or run ./deploy.sh once)."
    DEPLOYMENT_NAME="$(deployment_name "$(basename "$PROJECT_DIR")" "$backup_domain")" \
        || fail "Unable to derive DEPLOYMENT_NAME (sha256sum is required)."
    log "DEPLOYMENT_NAME is not set; derived '${DEPLOYMENT_NAME}' from the project directory and DOMAIN."
fi
export DEPLOYMENT_NAME

COMPOSE_FILE="${PROJECT_DIR}/docker-compose.yml"
ENV_FILE="${PROJECT_DIR}/.env"
[[ -f "$COMPOSE_FILE" ]] || fail "Missing ${COMPOSE_FILE}. Run ./web-deploy-env/scripts/bootstrap.sh first."
command -v docker >/dev/null 2>&1 || fail "Docker CLI is not available; it is required to read the Compose service set."
docker compose version >/dev/null 2>&1 || fail "Docker Compose v2 plugin not found. Install the 'docker compose' plugin."

compose_cmd=(
    docker compose
    -p "$DEPLOYMENT_NAME"
    -f "$COMPOSE_FILE"
    --project-directory "$PROJECT_DIR"
)
if [[ -f "$ENV_FILE" ]]; then
    compose_cmd+=(--env-file "$ENV_FILE")
fi

compose_services_output="$(compose_services "${compose_cmd[@]}")" \
    || fail "Unable to read the Compose services from ${COMPOSE_FILE}."

data_services=()
while IFS= read -r service; do
    [[ -n "$service" ]] || continue
    data_services+=("$service")
done <<<"$(present_data_services "$compose_services_output")"
(( ${#data_services[@]} > 0 )) \
    || fail "The Compose model defines no data-owning services (app, media, auth, speech, message)."

# Validate and require the data directory for every present data-owning
# service. Missing directories for absent services are ignored.
for service in "${data_services[@]}"; do
    data_dir_var="$(data_service_env_var "$service")"
    data_dir_value="${!data_dir_var:-$(data_service_default_dir "$service")}"
    if ! data_dir_resolved="$(validate_data_dir "$data_dir_value" "$PROJECT_DIR" "$data_dir_var")"; then
        fail "Refusing to use ${data_dir_var} as a data directory."
    fi
    if [[ ! -d "$data_dir_resolved" ]]; then
        fail "Data directory for service '${service}' (${data_dir_var}) does not exist: ${data_dir_resolved}. Nothing to back up for that service."
    fi
    printf -v "$data_dir_var" '%s' "$data_dir_resolved"
done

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
    for service in "${data_services[@]}"; do
        data_dir_var="$(data_service_env_var "$service")"
        log "[DRY-RUN] ${service} data dir (${data_dir_var}): ${!data_dir_var}"
    done
    log "[DRY-RUN] Would rotate backups older than $ROTATION_KEEP days"
    exit 0
fi

mkdir -p "$BACKUP_DIR"

########################################
# Stage backup contents
########################################

STAGING_DIR="$(mktemp -d "${TMPDIR:-/tmp}/app-backup.XXXXXX")"
for service in "${data_services[@]}"; do
    mkdir -p "$STAGING_DIR/data/$service"
done
if service_in_list app "$compose_services_output"; then
    mkdir -p "$STAGING_DIR/data/app/sqlite"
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

# App-owned SQLite databases and other files.
if service_in_list app "$compose_services_output"; then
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
    for entry in "$HOST_APP_DATA_DIR"/*; do
        [[ -e "$entry" ]] || continue
        [[ "$(basename "$entry")" == "sqlite" ]] && continue
        cp -a "$entry" "$STAGING_DIR/data/app/"
    done
fi

# Media service state: files first, then consistent DB copies.
if service_in_list media "$compose_services_output"; then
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
fi

# Auth service state: consistent DB copies plus the signing key directory.
if service_in_list auth "$compose_services_output"; then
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
fi

# Message service state: messages, deliveries, addresses, email jobs, and
# settings in one SQLite DB.
if service_in_list message "$compose_services_output"; then
    shopt -s nullglob
    message_dbs=("$HOST_MESSAGE_DATA_DIR"/db/*.db)
    shopt -u nullglob
    for db_file in "${message_dbs[@]}"; do
        backup_sqlite_db "$db_file" "$STAGING_DIR/data/message/db"
    done
fi

# Speech config state: one settings/profile DB, no audio or transcripts.
if service_in_list speech "$compose_services_output"; then
    shopt -s nullglob
    speech_dbs=("$HOST_SPEECH_DATA_DIR"/db/*.db)
    shopt -u nullglob
    for db_file in "${speech_dbs[@]}"; do
        backup_sqlite_db "$db_file" "$STAGING_DIR/data/speech/db"
    done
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
