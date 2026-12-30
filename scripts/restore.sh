#!/usr/bin/env bash
#
# scripts/restore.sh
#
# Restores a backup created by backup.sh. This script only moves data: it does
# not stop services, move existing data aside, or restart anything. Stop the
# deployment and move or empty the configured data directories first.
#
set -euo pipefail

# Restored data contains credentials material (auth DB, private media).
umask 077

# Resolve the real script directory so the committed helper is found when this
# script is invoked through the root symlink created by bootstrap.sh.
SCRIPT_DIR="$(cd -- "$(dirname -- "$(readlink -f "${BASH_SOURCE[0]}")")" && pwd)"
# Committed helpers; CI runs plain shellcheck without -x.
# shellcheck source=lib/project-root.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/project-root.sh"
# shellcheck source=lib/env.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/env.sh"
# shellcheck source=lib/deployment-name.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/deployment-name.sh"
# shellcheck source=lib/data-dir.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/data-dir.sh"
# shellcheck source=lib/services.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/services.sh"

# Anchor relative paths (.env, data/, backups/) to the parent project root even
# when this script is invoked through a symlink or from another directory.
PROJECT_DIR="$(project_root "${BASH_SOURCE[0]}")"
ORIGINAL_DIR="$PWD"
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
ASSUME_YES=false

########################################
# Logging
########################################

# Operational-tool exception to the shared logger: prefixed lines stay stable
# for cron and operator logs (scripting-standards.md §8.1).
log()   { printf "[restore] %s\n" "$*"; }
warn()  { printf "[restore] WARNING: %s\n" "$*" >&2; }
fail()  { printf "[restore] ERROR: %s\n" "$*" >&2; exit 1; }

usage() {
    cat <<EOF
Usage: restore.sh [backup-file] [--yes]

Restores a backup created by backup.sh. With no file, the newest
$BACKUP_DIR/db_backup_*.tar.gz is used.

The script requires Docker and the Compose v2 plugin (to prove the deployment
is stopped and read the current Compose service set), requires the backup's
.sha256 checksum, and refuses to run while the deployment has running
containers. The backup must contain the data paths for the data-owning services
present in the current Compose model, and each of those target directories must
be absent or empty. Stop the deployment and move the old data aside before
restoring.

Options:
  --yes, -y   Do not prompt for confirmation
  --help, -h  Show this help
EOF
}

########################################
# Parse Arguments
########################################

BACKUP_FILE=""
while [[ $# -gt 0 ]]; do
    case "$1" in
        --yes|-y)
            ASSUME_YES=true
            shift
            ;;
        --help|-h)
            usage
            exit 0
            ;;
        -*)
            fail "Unknown option: $1"
            ;;
        *)
            [[ -n "$BACKUP_FILE" ]] && fail "Only one backup file may be given."
            BACKUP_FILE="$1"
            shift
            ;;
    esac
done

# A user-supplied relative path is relative to the caller, not the project root.
if [[ -n "$BACKUP_FILE" && "$BACKUP_FILE" != /* ]]; then
    BACKUP_FILE="${ORIGINAL_DIR}/${BACKUP_FILE}"
fi

if [[ -z "$BACKUP_FILE" ]]; then
    shopt -s nullglob
    candidates=("$BACKUP_DIR"/db_backup_*.tar.gz)
    shopt -u nullglob
    if (( ${#candidates[@]} == 0 )); then
        fail "No backups found in '$BACKUP_DIR'."
    fi
    latest=""
    # Backup names carry a nanosecond timestamp; sort by name so two archives
    # created in the same second still pick the newer one (mtime truncates).
    latest="$(printf '%s\n' "${candidates[@]}" | LC_ALL=C sort | tail -n 1)"
    BACKUP_FILE="$latest"
fi

[[ -f "$BACKUP_FILE" ]] || fail "Backup file '$BACKUP_FILE' not found."

########################################
# Pre-flight checks
########################################

[[ -f "${BACKUP_FILE}.sha256" ]] || fail "Checksum file '${BACKUP_FILE}.sha256' is missing. A backup without its checksum cannot be verified."
log "Verifying checksum..."
expected_checksum="$(head -1 "${BACKUP_FILE}.sha256" | cut -d' ' -f1)"
actual_checksum="$(sha256sum "$BACKUP_FILE" | cut -d' ' -f1)"
[[ -n "$expected_checksum" && "$actual_checksum" == "$expected_checksum" ]] \
    || fail "Checksum verification failed for '$BACKUP_FILE'."

command -v docker >/dev/null 2>&1 || fail "Docker is not available; cannot verify that the deployment is stopped. Install Docker and retry."
docker info >/dev/null 2>&1 || fail "Docker daemon is not reachable; cannot verify that the deployment is stopped."
if [[ -z "${DEPLOYMENT_NAME:-}" ]]; then
    # Restore must work on a fresh checkout, before deploy.sh has run and
    # written DEPLOYMENT_NAME. The derivation is deterministic from the
    # project directory and DOMAIN, so use it read-only for the check.
    restore_domain="$(env_value .env DOMAIN || true)"
    [[ -n "$restore_domain" ]] || fail "DEPLOYMENT_NAME is not set and DOMAIN is missing; cannot identify the deployment. Set DOMAIN in .env (or run ./deploy.sh once)."
    DEPLOYMENT_NAME="$(deployment_name "$(basename "$PROJECT_DIR")" "$restore_domain")" \
        || fail "Unable to derive DEPLOYMENT_NAME (sha256sum is required)."
    log "DEPLOYMENT_NAME is not set; derived '${DEPLOYMENT_NAME}' from the project directory and DOMAIN."
fi
running="$(docker ps --filter "label=com.web-deploy-env.deployment=${DEPLOYMENT_NAME}" --format '{{.Names}}')"
if [[ -n "$running" ]]; then
    fail "Deployment '${DEPLOYMENT_NAME}' still has running containers: ${running//$'\n'/, }. Stop it first with ./down.sh."
fi

check_empty() {
    local dir="$1" name="$2"
    if [[ -d "$dir" ]] && [[ -n "$(ls -A "$dir" 2>/dev/null)" ]]; then
        fail "$name '$dir' is not empty. Move it aside or empty it before restoring."
    fi
}

docker compose version >/dev/null 2>&1 || fail "Docker Compose v2 plugin not found. Install the 'docker compose' plugin."
export DEPLOYMENT_NAME

COMPOSE_FILE="${PROJECT_DIR}/docker-compose.yml"
ENV_FILE="${PROJECT_DIR}/.env"
[[ -f "$COMPOSE_FILE" ]] || fail "Missing ${COMPOSE_FILE}. Run ./web-deploy-env/scripts/bootstrap.sh first."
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

# Apply the same small, user-scoped data-dir rule before copying or chmodding,
# and require the target directory for every present data-owning service to be
# absent or empty.
declare -A SERVICE_DIRS=()
for service in "${data_services[@]}"; do
    data_dir_var="$(data_service_env_var "$service")"
    data_dir_value="${!data_dir_var:-$(data_service_default_dir "$service")}"
    if ! data_dir_resolved="$(validate_data_dir "$data_dir_value" "$PROJECT_DIR" "$data_dir_var")"; then
        fail "Refusing to use ${data_dir_var} as a data directory."
    fi
    printf -v "$data_dir_var" '%s' "$data_dir_resolved"
    SERVICE_DIRS[$service]="$data_dir_resolved"
    check_empty "$data_dir_resolved" "$data_dir_var"
done

########################################
# Extract and restore
########################################

STAGING_DIR="$(mktemp -d "${TMPDIR:-/tmp}/app-restore.XXXXXX")"
cleanup() {
    popd >/dev/null 2>&1 || true
    rm -rf "$STAGING_DIR"
}
trap cleanup EXIT

log "Validating archive paths..."
tar -tzf "$BACKUP_FILE" > "$STAGING_DIR/.entries" || fail "Could not list backup archive."
while IFS= read -r entry; do
    if [[ "$entry" == /* || "/$entry/" == *"/../"* ]]; then
        fail "Backup contains unsafe path: ${entry}"
    fi
done < "$STAGING_DIR/.entries"
rm -f "$STAGING_DIR/.entries"

log "Extracting $BACKUP_FILE..."
tar -xzf "$BACKUP_FILE" -C "$STAGING_DIR"

for service in "${data_services[@]}"; do
    [[ -d "$STAGING_DIR/data/$service" ]] \
        || fail "Backup is missing 'data/${service}' required by the current Compose service set."
done
while IFS= read -r entry; do
    [[ -n "$entry" ]] || continue
    name="$(basename "$entry")"
    if [[ -z "${SERVICE_DIRS[$name]:-}" ]]; then
        fail "Backup contains 'data/${name}', which is not part of the current Compose service set."
    fi
done < <(find "$STAGING_DIR/data" -mindepth 1 -maxdepth 1 -printf '%f\n' | LC_ALL=C sort)

if [[ "$ASSUME_YES" != true ]]; then
    printf 'Restore %s into:\n' "$BACKUP_FILE"
    for service in "${data_services[@]}"; do
        printf '  %s\n' "${SERVICE_DIRS[$service]}"
    done
    printf 'Continue? [y/N] '
    read -r reply || fail "No confirmation received; use --yes to run non-interactively."
    if [[ ! "$reply" =~ ^[Yy]$ ]]; then
        log "Aborted."
        exit 1
    fi
fi

set_data_permissions() {
    local dir
    for dir in "$@"; do
        find "$dir" -type d -exec chmod 770 {} +
        find "$dir" -type f -exec chmod 660 {} +
    done
}

restore_dir() {
    local source="$1" target="$2" name="$3"
    mkdir -p "$target"
    cp -a "$source"/. "$target"/
    if chown -R 1000:1000 "$target" 2>/dev/null; then
        set_data_permissions "$target"
    else
        warn "Could not chown '$target' to 1000:1000; run: sudo chown -R 1000:1000 '$target'"
        set_data_permissions "$target" 2>/dev/null || true
    fi
    log "Restored ${name} to ${target}."
}

# Signing keys require 0700/0600; the generic data permissions would fail the
# auth service's fail-closed key checks.
secure_auth_keys() {
    local key_dir="${SERVICE_DIRS[auth]}/keys"
    [[ -d "$key_dir" ]] || return 0
    chmod 700 "$key_dir"
    find "$key_dir" -type f -exec chmod 600 {} +
}

for service in "${data_services[@]}"; do
    restore_dir "$STAGING_DIR/data/$service" "${SERVICE_DIRS[$service]}" "${service} data"
done
if [[ -n "${SERVICE_DIRS[auth]:-}" ]]; then
    secure_auth_keys
fi

integrity_check() {
    local db="$1" result
    [[ -f "$db" ]] || return 0
    if ! command -v sqlite3 >/dev/null 2>&1; then
        warn "sqlite3 not found; cannot run PRAGMA integrity_check on '$db'."
        return 0
    fi
    result="$(sqlite3 "$db" "PRAGMA integrity_check;" 2>&1)" || fail "sqlite3 failed to read '$db': $result"
    if [[ "$result" != "ok" ]]; then
        fail "Integrity check failed for '$db': $result"
    fi
    log "Integrity check passed: $db"
}

log "Checking restored SQLite databases..."
shopt -s nullglob
restored_dbs=()
for service in "${data_services[@]}"; do
    if [[ "$service" == "app" ]]; then
        restored_dbs+=("${SERVICE_DIRS[$service]}"/sqlite/*.db)
    else
        restored_dbs+=("${SERVICE_DIRS[$service]}"/db/*.db)
    fi
done
shopt -u nullglob
if (( ${#restored_dbs[@]} > 0 )); then
    for db in "${restored_dbs[@]}"; do
        integrity_check "$db"
    done
fi

log "Restore complete. Start the deployment with: ./deploy.sh"
