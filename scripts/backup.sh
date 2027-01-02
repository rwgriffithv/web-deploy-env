#!/usr/bin/env bash
#
# scripts/backup.sh
#
# Online, no-outage Compose backup. Never stops or quiesces application
# services. Sequence: acquire media destructive-cleanup hold -> record DB
# recovery point T -> online pg_dump for each present logical database ->
# online durable media data/ copy (tmp/ excluded) -> plaintext sensitive auth
# key archive/catalog entry (protected by restrictive permissions and encrypted
# off-site copies) -> checksums -> manifest/catalog written last ->
# release media hold -> apply configurable retention.
#
set -euo pipefail
umask 077

SCRIPT_DIR="$(cd -- "$(dirname -- "$(readlink -f "${BASH_SOURCE[0]}")")" && pwd)"
SUBMODULE_DIR="$(cd -- "${SCRIPT_DIR}/.." && pwd)"
CATALOG="${SUBMODULE_DIR}/deploy/service-catalog.json"
# shellcheck source=lib/project-root.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/project-root.sh"
# shellcheck source=lib/env.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/env.sh"
# shellcheck source=lib/deployment-name.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/deployment-name.sh"
# shellcheck source=lib/services.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/services.sh"
# shellcheck source=lib/catalog.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/catalog.sh"
# shellcheck source=lib/backup-config.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/backup-config.sh"
# shellcheck source=lib/key-ops.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/key-ops.sh"
# shellcheck source=lib/data-dir.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/data-dir.sh"
# shellcheck source=lib/state.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/state.sh"
# shellcheck source=lib/lifecycle-lock.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/lifecycle-lock.sh"
# shellcheck source=lib/backup-state.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/backup-state.sh"

PROJECT_DIR="$(project_root "${BASH_SOURCE[0]}")"
pushd "$PROJECT_DIR" >/dev/null
trap 'lifecycle_lock_release; popd >/dev/null 2>&1 || true' EXIT

load_env .env

BACKUP_DIR="${BACKUP_DIR:-./backups}"
HOST_MEDIA_DATA_DIR="${HOST_MEDIA_DATA_DIR:-./data/media}"
HOST_AUTH_KEY_DIR="${HOST_AUTH_KEY_DIR:-./data/auth-keys}"
DRY_RUN="${BACKUP_DRY_RUN:-false}"
BACKUP_OFFLINE="${BACKUP_OFFLINE:-false}"
BACKUP_PRERESET="${BACKUP_PRERESET:-false}"

# Documented scripting.md §8.1 exception: this operational tool keeps a
# prefixed local logger because cron/systemd consume its log output.
log()  { printf '[backup] %s\n' "$*"; }
warn() { printf '[backup] WARNING: %s\n' "$*" >&2; }
fail() { printf '[backup] ERROR: %s\n' "$*" >&2; exit 1; }

usage() {
    cat <<'USAGE'
Usage: backup.sh

Online no-outage backup of the current Compose deployment. Configure with
BACKUP_DIR, BACKUP_PERIOD (Nh/Nd or off), BACKUP_RETENTION_DAYS, and
BACKUP_MAX_BYTES in .env (see docs/backup-restore.md). Runs under a host
flock; scheduled runs use BACKUP_SCHEDULED=true and skip when another run
already holds the lock.
USAGE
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

if ! backup_config_env_validate "${PROJECT_DIR}/.env"; then
    fail "Invalid backup configuration syntax."
fi
if ! backup_config_init; then
    fail "Invalid backup configuration."
fi
if [[ "$BACKUP_PERIOD" == "off" && "$BACKUP_PRERESET" != "true" ]]; then
    log "BACKUP_PERIOD=off; backups are disabled."
    exit 0
fi

python3 "${SCRIPT_DIR}/lib/compose_state.py" validate "$PROJECT_DIR" "$SUBMODULE_DIR" ||
    fail "Compose selection state is missing or stale; run bootstrap.sh then deploy.sh."
mapfile -t SELECTED_OPTIONAL < <(python3 "${SCRIPT_DIR}/lib/compose_state.py" selected-optional "$PROJECT_DIR" "$SUBMODULE_DIR") ||
    fail "Unable to resolve selected optional services from the Compose root."

if [[ -z "${DEPLOYMENT_NAME:-}" ]]; then
    fail "DEPLOYMENT_NAME is not set; run deploy.sh (or bootstrap then deploy) to derive and persist it."
fi
export DEPLOYMENT_NAME

COMPOSE_FILE="${PROJECT_DIR}/docker-compose.yml"
ENV_FILE="${PROJECT_DIR}/.env"
[[ -f "$COMPOSE_FILE" ]] || fail "Missing ${COMPOSE_FILE}. Run bootstrap.sh first."
command -v docker >/dev/null 2>&1 || fail "Docker CLI is not available."
docker compose version >/dev/null 2>&1 || fail "Docker Compose v2 plugin not found."
command -v flock >/dev/null 2>&1 || fail "flock is required for backup serialization."

compose_cmd=(
    docker compose
    -p "$DEPLOYMENT_NAME"
    -f "$COMPOSE_FILE"
    -f "${PROJECT_DIR}/.state/compose/selection.yml"
    --project-directory "$PROJECT_DIR"
)
if [[ -f "$ENV_FILE" ]]; then
    compose_cmd+=(--env-file "$ENV_FILE")
fi

# Shared per-deployment lifecycle lock serializes deploy/reset/backup/restore.
# Scheduled runs skip with a logged result; manual invocations fail clearly.
STATE_DIR="${PROJECT_DIR}/.state"
mkdir -p "$STATE_DIR"
chmod 700 "$STATE_DIR"
if ! lifecycle_lock_acquire "$STATE_DIR" "$DEPLOYMENT_NAME"; then
    if [[ "${BACKUP_SCHEDULED:-false}" == "true" ]]; then
        log "Another lifecycle operation is already running; scheduled backup skipped."
        exit 0
    fi
    fail "Another lifecycle operation is already running (lock: $(lifecycle_lock_path "$STATE_DIR" "$DEPLOYMENT_NAME"))."
fi

compose_services_output="$(compose_services "${compose_cmd[@]}")" ||
    fail "Unable to read the Compose services from ${COMPOSE_FILE}."
service_in_list postgres "$compose_services_output" ||
    fail "Compose model does not include the PostgreSQL service."

mapfile -t compose_service_list < <(printf '%s\n' "$compose_services_output" | sed '/^$/d')
mapfile -t present_db_services < <(backup_db_services "$CATALOG" "${compose_service_list[@]}") ||
    fail "Unable to derive database-owning services from catalog."
(( ${#present_db_services[@]} > 0 )) || fail "No database-owning services present in Compose model."

MEDIA_SELECTED=false
if service_in_list media "$compose_services_output"; then
    MEDIA_SELECTED=true
    if ! media_data_resolved="$(validate_data_dir "$HOST_MEDIA_DATA_DIR" "$PROJECT_DIR" HOST_MEDIA_DATA_DIR)"; then
        fail "Refusing to use HOST_MEDIA_DATA_DIR as a data directory."
    fi
    HOST_MEDIA_DATA_DIR="$media_data_resolved"
    [[ -d "${HOST_MEDIA_DATA_DIR}/data" ]] ||
        fail "Media durable data directory missing: ${HOST_MEDIA_DATA_DIR}/data"
fi
if ! auth_key_resolved="$(validate_data_dir "$HOST_AUTH_KEY_DIR" "$PROJECT_DIR" HOST_AUTH_KEY_DIR)"; then
    fail "Refusing to use HOST_AUTH_KEY_DIR as a key directory."
fi
HOST_AUTH_KEY_DIR="$auth_key_resolved"
[[ -d "$HOST_AUTH_KEY_DIR" ]] || fail "Auth key directory missing: ${HOST_AUTH_KEY_DIR}"

mkdir -p "$BACKUP_DIR" "${BACKUP_DIR}/manifests" "${BACKUP_DIR}/artifacts" \
    "${BACKUP_DIR}/catalog/entries"
chmod 700 "$BACKUP_DIR" 2>/dev/null || true

# Pre-capture free-space contract (docs/backup-restore.md): use the newest
# complete backup set size, or live DB + durable media + 64 MiB overhead when
# no prior complete set exists. Fail fast before acquiring the media hold or
# writing artifacts.
if backup_newest_manifest "$BACKUP_DIR" >/dev/null 2>&1; then
    estimated_new_set_bytes="$(backup_estimate_new_set_bytes "$BACKUP_DIR" 0)" ||
        fail "Could not estimate newest complete backup set size."
else
    db_name_sql=""
    for service in "${present_db_services[@]}"; do
        [[ -n "$db_name_sql" ]] && db_name_sql+=","
        db_name_sql+="'${service}'"
    done
    live_db_bytes="$("${compose_cmd[@]}" exec -T postgres psql -At -U "${POSTGRES_USER:-postgres}" -d postgres \
        -c "SELECT COALESCE(sum(pg_database_size(datname)),0) FROM pg_database WHERE datname IN (${db_name_sql})" 2>/dev/null |
        tr -d '\r' | head -n1 || true)"
    [[ "$live_db_bytes" =~ ^[0-9]+$ ]] || live_db_bytes=0
    live_media_bytes=0
    if service_in_list media "$compose_services_output"; then
        live_media_bytes="$(du -sb "${HOST_MEDIA_DATA_DIR}/data" 2>/dev/null | awk '{print $1}' || true)"
        [[ "$live_media_bytes" =~ ^[0-9]+$ ]] || live_media_bytes=0
    fi
    estimated_new_set_bytes="$(backup_estimate_new_set_bytes "$BACKUP_DIR" "$((live_db_bytes + live_media_bytes))")" ||
        fail "Could not estimate new backup set size."
fi
backup_check_pre_capture "$BACKUP_DIR" "$estimated_new_set_bytes" "$BACKUP_MAX_BYTES" ||
    fail "Pre-capture free-space check failed; no backup data was captured."

BACKUP_ID="full_$(date -u +%Y%m%dT%H%M%SZ)_$$"
WINDOW_ID="$BACKUP_ID"
ARTIFACT_DIR="${BACKUP_DIR}/artifacts/${BACKUP_ID}"
IN_PROGRESS_FILE="${BACKUP_DIR}/.in-progress.json"

# Crash-safe rerun: an incomplete backup with no manifest is discarded; its
# media hold lease expires (or is released by the script) and a new backup starts.
if [[ -f "$IN_PROGRESS_FILE" ]]; then
    prior_id="$(sed -nE 's/.*"backupId"[[:space:]]*:[[:space:]]*"([^"]+)".*/\1/p' "$IN_PROGRESS_FILE" | head -n1)"
    if [[ -n "$prior_id" && ! "$prior_id" =~ ^full_[A-Za-z0-9_]+$ ]]; then
        fail "Invalid prior backup id in ${IN_PROGRESS_FILE}; refusing to clean paths."
    fi
    if [[ -n "$prior_id" && ! -f "${BACKUP_DIR}/manifests/${prior_id}.json" ]]; then
        log "Discarding incomplete prior backup ${prior_id} (no manifest)."
        rm -rf "${BACKUP_DIR}/artifacts/${prior_id}"
        rm -f "${BACKUP_DIR}/catalog/entries/full-${prior_id}.json"
        rm -f "${BACKUP_DIR}/catalog/entries/${prior_id}-keys.json"
        rm -f "${BACKUP_DIR}/artifacts/keys/key_archive_${prior_id}-keys.tar.gz"
    fi
    rm -f "$IN_PROGRESS_FILE"
fi

if [[ "$DRY_RUN" == "true" ]]; then
    log "[DRY-RUN] Would create online backup ${BACKUP_ID} in ${BACKUP_DIR}"
    log "[DRY-RUN] Databases: ${present_db_services[*]}"
    if [[ "$MEDIA_SELECTED" == true ]]; then
        log "[DRY-RUN] Media durable data: ${HOST_MEDIA_DATA_DIR}/data (tmp excluded)"
    fi
    log "[DRY-RUN] Retention: ${BACKUP_RETENTION_DAYS} days, max ${BACKUP_MAX_BYTES} bytes, period ${BACKUP_PERIOD}"
    exit 0
fi

mkdir -p "$ARTIFACT_DIR"
chmod 700 "$ARTIFACT_DIR"
printf '{"backupId":"%s","windowId":"%s","state":"in-progress","startedAt":"%s"}\n' \
    "$BACKUP_ID" "$WINDOW_ID" "$(date -u +%Y-%m-%dT%H:%M:%SZ)" >"$IN_PROGRESS_FILE"
chmod 600 "$IN_PROGRESS_FILE"

MEDIA_HOLD_ID=""
MEDIA_HOLD_RENEW_PID=""
declare -A ARTIFACT_SHA=()
declare -A ARTIFACT_SIZE=()

record_artifact() {
    local rel="$1" sha size
    sha="$(sha256sum "${ARTIFACT_DIR}/${rel}" | cut -d' ' -f1)"
    size="$(stat -c '%s' "${ARTIFACT_DIR}/${rel}")"
    ARTIFACT_SHA["$rel"]="$sha"
    ARTIFACT_SIZE["$rel"]="$size"
}

stop_media_hold_renewal() {
    if [[ -n "$MEDIA_HOLD_RENEW_PID" ]]; then
        kill "$MEDIA_HOLD_RENEW_PID" 2>/dev/null || true
        wait "$MEDIA_HOLD_RENEW_PID" 2>/dev/null || true
        MEDIA_HOLD_RENEW_PID=""
    fi
}

media_hold_cmd() {
    local action="$1"
    "${compose_cmd[@]}" exec -T media /app/server backup-hold "$action" \
        --hold-id "$MEDIA_HOLD_ID" --owner "backup:${DEPLOYMENT_NAME}" --ttl 600
}

cleanup_backup() {
    stop_media_hold_renewal
    rm -f "${STATE_DIR}/backup-renew-failed.$$" 2>/dev/null || true
    if [[ -n "$MEDIA_HOLD_ID" ]]; then
        media_hold_cmd release >/dev/null 2>&1 || warn "Could not release media hold ${MEDIA_HOLD_ID}; it will expire after its lease."
        MEDIA_HOLD_ID=""
    fi
    lifecycle_lock_release
    popd >/dev/null 2>&1 || true
}
trap cleanup_backup EXIT
trap 'warn "Backup interrupted; incomplete set will be discarded on rerun."; exit 1' INT TERM

media_hold_start() {
    if [[ "$MEDIA_SELECTED" != true ]]; then
        return 0
    fi
    if [[ "$BACKUP_OFFLINE" == "true" ]]; then
        log "Offline pre-reset backup: application workloads are stopped; skipping media hold (no writers)."
        return 0
    fi
    MEDIA_HOLD_ID="backup-${BACKUP_ID}"
    log "Acquiring media destructive-cleanup hold ${MEDIA_HOLD_ID}..."
    media_hold_cmd acquire >/dev/null ||
        fail "Failed to acquire media backup hold; backup aborted without touching data."
    # Renew every 60s while copying; failure aborts the backup and discards set.
    (
        renewal_failed_file="${STATE_DIR}/backup-renew-failed.$$"
        rm -f "$renewal_failed_file"
        while sleep 60; do
            if ! media_hold_cmd renew >/dev/null 2>&1; then
                : >"$renewal_failed_file"
                kill -TERM "$PPID" 2>/dev/null || true
                exit 1
            fi
        done
    ) &
    MEDIA_HOLD_RENEW_PID=$!
    # The watcher only exists while MEDIA_HOLD_RENEW_PID is alive; long copies
    # check the renewal failure marker between stages.
}

# Acquire the media hold BEFORE recording the DB recovery point T.
media_hold_start

DB_BASELINE="$("${compose_cmd[@]}" exec -T postgres psql -At -U "${POSTGRES_USER:-postgres}" -d postgres \
    -c "SELECT to_char(clock_timestamp() AT TIME ZONE 'UTC','YYYY-MM-DD\"T\"HH24:MI:SS\"Z\"')" 2>/dev/null | tr -d '\r' || true)"
[[ -n "$DB_BASELINE" ]] || DB_BASELINE="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
log "Recording database capture baseline at ${DB_BASELINE}..."

DB_ENTRIES_FILE="${STATE_DIR}/backup-db-entries.$$"
: >"$DB_ENTRIES_FILE"
db_entry_sep=""
for service in "${present_db_services[@]}"; do
    dump_rel="db/${service}.dump"
    mkdir -p "${ARTIFACT_DIR}/db"
    log "Running online pg_dump for database ${service}..."
    "${compose_cmd[@]}" exec -T postgres pg_dump -Fc -U "${POSTGRES_USER:-postgres}" -d "$service" \
        >"${ARTIFACT_DIR}/${dump_rel}" ||
        fail "pg_dump failed for database ${service}."
    record_artifact "$dump_rel"
    printf '%s{"service":"%s","database":"%s"}\n' \
        "$db_entry_sep" "$service" "$service" >>"$DB_ENTRIES_FILE"
    db_entry_sep=","
done

# Online durable media data/ copy under the hold (never tmp/).
if [[ "$MEDIA_SELECTED" == true ]]; then
    media_rel="media/data.tar.gz"
    mkdir -p "${ARTIFACT_DIR}/media"
    log "Copying durable media data/ online (tmp excluded)..."
    media_start="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
    tar -C "$HOST_MEDIA_DATA_DIR" -czf "${ARTIFACT_DIR}/${media_rel}" data ||
        fail "Failed to copy durable media data/."
    media_end="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
    record_artifact "$media_rel"
fi

# Auth key archive/catalog entry: plaintext sensitive backup data protected by
# restrictive host/NFS permissions and encrypted off-site copies.
key_entry_file=""
log "Capturing auth key archive..."
key_entry_file="$(key_ops_capture_archive "${BACKUP_ID}-keys" "backup" "$WINDOW_ID")" ||
    fail "Failed to capture auth key archive."
[[ -n "$key_entry_file" ]] || fail "Auth key archive capture did not produce a catalog entry."

if [[ -f "${STATE_DIR}/backup-renew-failed.$$" ]]; then
    rm -f "${STATE_DIR}/backup-renew-failed.$$"
    fail "Media hold renewal failed during backup; incomplete set discarded."
fi
rm -f "${STATE_DIR}/backup-renew-failed.$$"

# Post-capture free-space contract: keep at least a 1 GiB reserve.
backup_check_post_capture "$BACKUP_DIR" ||
    fail "Post-capture free-space check failed; incomplete set discarded and manifest not written."

# Capture completion time from DB time when available; fall back to UTC now.
DB_NOW="$("${compose_cmd[@]}" exec -T postgres psql -At -U "${POSTGRES_USER:-postgres}" -d postgres \
    -c "SELECT to_char(clock_timestamp() AT TIME ZONE 'UTC','YYYY-MM-DD\"T\"HH24:MI:SS\"Z\"')" 2>/dev/null | tr -d '\r' || true)"
[[ -n "$DB_NOW" ]] || DB_NOW="$(date -u +%Y-%m-%dT%H:%M:%SZ)"

# Build artifact entries JSON.
artifact_entries_file="${STATE_DIR}/backup-artifacts.$$"
: >"$artifact_entries_file"
first=true
for rel in $(printf '%s\n' "${!ARTIFACT_SHA[@]}" | LC_ALL=C sort); do
    [[ "$first" == true ]] || printf ',\n' >>"$artifact_entries_file"
    first=false
    printf '{"path":"%s","sha256":"%s","size":%s}' "$rel" "${ARTIFACT_SHA[$rel]}" "${ARTIFACT_SIZE[$rel]}" >>"$artifact_entries_file"
done

# Compose image metadata/digests (identify required content; not a substitute
# for image bytes, which Compose retains locally).
image_digests_file="${STATE_DIR}/backup-digests.$$"
: >"$image_digests_file"
active_images_output="$(catalog_active_service_images "$CATALOG" "${SELECTED_OPTIONAL[@]}")" ||
    fail "Unable to derive active catalog image keys."
mapfile -t active_image_services <<<"$active_images_output"
(( ${#active_image_services[@]} > 0 )) || fail "No active catalog image keys resolved."
first=true
for service in "${active_image_services[@]}"; do
    [[ -n "$service" ]] || continue
    cid="$("${compose_cmd[@]}" ps -q "$service" 2>/dev/null | head -n1 || true)"
    digest="unknown"
    if [[ -n "$cid" ]]; then
        digest="$(docker inspect --format '{{.Image}}' "$cid" 2>/dev/null || true)"
    elif [[ "$BACKUP_OFFLINE" == "true" ]]; then
        if [[ "$service" == "tunnel" ]]; then
            tunnel_ref="$("${compose_cmd[@]}" config --images 2>/dev/null | grep -m1 'cloudflared' || true)"
            [[ -n "$tunnel_ref" ]] || fail "Could not resolve tunnel image reference for offline backup."
            digest="$(docker image inspect --format '{{.Id}}' "$tunnel_ref" 2>/dev/null || true)"
        else
            digest="$(docker image inspect --format '{{.Id}}' \
                "${IMAGE_REGISTRY:-local}/${DEPLOYMENT_NAME}-${service}:latest" 2>/dev/null || true)"
        fi
    fi
    [[ "$digest" =~ ^sha256:[0-9a-f]{64}$ ]] ||
        fail "Could not resolve the immutable image digest for service '${service}'."
    [[ "$first" == true ]] || printf ',\n' >>"$image_digests_file"
    first=false
    printf '"%s":"%s"' "$service" "$digest" >>"$image_digests_file"
done

# Write manifest atomically LAST, then the immutable catalog entry.
manifest_tmp="$(mktemp "${BACKUP_DIR}/manifests/${BACKUP_ID}.json.XXXXXX")"
{
    printf '{\n'
    printf '  "backupId":"%s",\n' "$BACKUP_ID"
    printf '  "windowId":"%s",\n' "$WINDOW_ID"
    printf '  "captureTime":"%s",\n' "$DB_NOW"
    printf '  "startedAt":"%s",\n' "$DB_BASELINE"
    printf '  "completedAt":"%s",\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)"
    printf '  "writingRelease":"compose:%s",\n' "${COMPOSE_CONTRACT_RELEASE:-1}"
    printf '  "schemaInventory":['
    schema_sep=""
    for service in "${present_db_services[@]}"; do
        printf '%s"%s"' "$schema_sep" "$service"
        schema_sep=","
    done
    printf '],\n'
    printf '  "serviceInventory":['
    sep=""
    for service in "${present_db_services[@]}"; do
        printf '%s"%s"' "$sep" "$service"; sep=","
    done
    printf '],\n'
    printf '  "imageDigests":{\n'
    cat "$image_digests_file"
    printf '\n  },\n'
    printf '  "databases":[\n'
    cat "$DB_ENTRIES_FILE"
    printf '  ],\n'
    if [[ "$MEDIA_SELECTED" == true ]]; then
        printf '  "mediaCapture":{"holdId":"%s","copyStart":"%s","copyEnd":"%s"},\n' \
            "${MEDIA_HOLD_ID:-}" "${media_start:-}" "${media_end:-}"
    fi
    printf '  "keyArchiveEntry":"%s",\n' "$(basename "$key_entry_file")"
    printf '  "artifacts":[\n'
    cat "$artifact_entries_file"
    printf '\n  ]\n'
    printf '}\n'
} >"$manifest_tmp"
chmod 600 "$manifest_tmp"
mv -f "$manifest_tmp" "${BACKUP_DIR}/manifests/${BACKUP_ID}.json"

full_entry_tmp="$(mktemp "${BACKUP_DIR}/catalog/entries/full-${BACKUP_ID}.json.XXXXXX")"
printf '{"entryType":"full-backup","backupId":"%s","windowId":"%s","manifest":"manifests/%s.json","captureTime":"%s","completedAt":"%s"}\n' \
    "$BACKUP_ID" "$WINDOW_ID" "$BACKUP_ID" "$DB_NOW" "$(date -u +%Y-%m-%dT%H:%M:%SZ)" >"$full_entry_tmp"
chmod 600 "$full_entry_tmp"
mv -f "$full_entry_tmp" "${BACKUP_DIR}/catalog/entries/full-${BACKUP_ID}.json"

# Release the media hold now that the manifest is durable.
stop_media_hold_renewal
if [[ -n "$MEDIA_HOLD_ID" ]]; then
    media_hold_cmd release >/dev/null 2>&1 || warn "Could not release media hold ${MEDIA_HOLD_ID}."
    MEDIA_HOLD_ID=""
fi
rm -f "$IN_PROGRESS_FILE" "$DB_ENTRIES_FILE" "$artifact_entries_file" "$image_digests_file"

log "Manifest written: ${BACKUP_DIR}/manifests/${BACKUP_ID}.json"

# Reap tombstones/orphans left by a prune killed mid-step so quota accounting
# and retained sets converge on the next run.
reap_interrupted_prune() {
    local tombstone bid dir artifact_rel
    shopt -s nullglob
    local manifest_tombstones=("${BACKUP_DIR}/manifests"/full_*.json.pruned)
    shopt -u nullglob
    for tombstone in "${manifest_tombstones[@]}"; do
        bid="$(basename "$tombstone" .json.pruned)"
        [[ "$bid" =~ ^full_[A-Za-z0-9_]+$ ]] || continue
        rm -rf "${BACKUP_DIR}/artifacts/${bid}"
        rm -f "${BACKUP_DIR}/artifacts/keys/key_archive_${bid}-keys.tar.gz"
        rm -f "${BACKUP_DIR}/catalog/entries/full-${bid}.json" \
            "${BACKUP_DIR}/catalog/entries/${bid}-keys.json"
        rm -f "$tombstone"
        log "Reaped interrupted prune tombstone ${bid}."
    done
    shopt -s nullglob
    local catalog_tombstones=("${BACKUP_DIR}/catalog/entries"/*.json.pruned)
    shopt -u nullglob
    for tombstone in "${catalog_tombstones[@]}"; do
        artifact_rel="$(sed -nE 's/.*"artifact":\{[^}]*"path":"([^"]+)".*/\1/p' "$tombstone" | head -n1 || true)"
        if [[ -n "$artifact_rel" && "$artifact_rel" == artifacts/keys/* && "$artifact_rel" != *..* ]]; then
            rm -f "${BACKUP_DIR}/${artifact_rel}"
        fi
        rm -f "$tombstone"
        log "Reaped interrupted catalog prune tombstone $(basename "$tombstone")."
    done
    shopt -s nullglob
    local artifact_dirs=("${BACKUP_DIR}/artifacts"/full_*)
    shopt -u nullglob
    for dir in "${artifact_dirs[@]}"; do
        [[ -d "$dir" ]] || continue
        bid="$(basename "$dir")"
        [[ "$bid" =~ ^full_[A-Za-z0-9_]+$ ]] || continue
        if [[ ! -f "${BACKUP_DIR}/manifests/${bid}.json" ]]; then
            rm -rf "$dir"
            rm -f "${BACKUP_DIR}/artifacts/keys/key_archive_${bid}-keys.tar.gz"
            rm -f "${BACKUP_DIR}/catalog/entries/full-${bid}.json" \
                "${BACKUP_DIR}/catalog/entries/${bid}-keys.json"
            log "Reaped orphaned backup artifacts ${bid} (no manifest)."
        fi
    done
}

# Retention: newest complete restorable set is never pruned; oldest eligible
# manifests first in crash-safe order (tombstone manifest -> artifacts ->
# catalog entry). Space quota fails loudly if it would delete the newest set.
prune_backups() {
    local now_epoch cutoff_epoch max_bytes newest_manifest current_bytes
    reap_interrupted_prune
    now_epoch="$(date +%s)"
    cutoff_epoch=$((now_epoch - BACKUP_RETENTION_DAYS * 86400))
    max_bytes="$BACKUP_MAX_BYTES"
    newest_manifest="${BACKUP_DIR}/manifests/${BACKUP_ID}.json"
    shopt -s nullglob
    local manifests=("${BACKUP_DIR}/manifests"/full_*.json)
    shopt -u nullglob
    local ordered=()
    while IFS= read -r m; do ordered+=("$m"); done < <(printf '%s\n' "${manifests[@]}" | LC_ALL=C sort)
    current_bytes="$(du -sb "$BACKUP_DIR" | awk '{print $1}')"
    local m
    for m in "${ordered[@]}"; do
        [[ "$m" == "$newest_manifest" ]] && break
        local bid mtime bdir
        bid="$(basename "$m" .json)"
        mtime="$(stat -c '%Y' "$m")"
        if (( mtime >= cutoff_epoch && current_bytes <= max_bytes )); then
            continue
        fi
        bdir="${BACKUP_DIR}/artifacts/${bid}"
        log "Pruning old backup ${bid} (age cutoff=${cutoff_epoch}, current=${current_bytes}, max=${max_bytes})..."
        # Crash-safe prune order: tombstone manifest first, delete artifacts,
        # then catalog entries (including the co-captured key entry/archive).
        mv -f "$m" "${m}.pruned"
        rm -rf "$bdir"
        rm -f "${BACKUP_DIR}/artifacts/keys/key_archive_${bid}-keys.tar.gz"
        rm -f "${BACKUP_DIR}/catalog/entries/full-${bid}.json"
        rm -f "${BACKUP_DIR}/catalog/entries/${bid}-keys.json"
        rm -f "${m}.pruned"
        current_bytes="$(du -sb "$BACKUP_DIR" | awk '{print $1}')"
        log "Pruned backup ${bid}."
    done
    # Reap unreferenced catalog entries/artifacts (for example old key-operation
    # entries whose backup window is gone or entries older than the cutoff).
    shopt -s nullglob
    local entries=("${BACKUP_DIR}/catalog/entries"/*.json)
    shopt -u nullglob
    local entry base referenced artifact_rel
    for entry in "${entries[@]}"; do
        base="$(basename "$entry" .json)"
        referenced=false
        case "$base" in
            full_*)
                [[ -f "${BACKUP_DIR}/manifests/${base}.json" ]] && referenced=true ;;
            *-keys)
                local owner_id="${base%-keys}"
                [[ -f "${BACKUP_DIR}/manifests/${owner_id}.json" ]] && referenced=true ;;
        esac
        if [[ "$referenced" == false ]] && (( $(stat -c '%Y' "$entry") < cutoff_epoch )); then
            artifact_rel="$(sed -nE 's/.*"artifact":\{[^}]*"path":"([^"]+)".*/\1/p' "$entry" | head -n1 || true)"
            mv -f "$entry" "${entry}.pruned" || true
            if [[ -n "$artifact_rel" && "$artifact_rel" == artifacts/keys/* && "$artifact_rel" != *..* ]]; then
                rm -f "${BACKUP_DIR}/${artifact_rel}"
            fi
            rm -f "${entry}.pruned"
            log "Pruned unreferenced catalog entry ${base}."
        fi
    done
    current_bytes="$(du -sb "$BACKUP_DIR" | awk '{print $1}')"
    if (( current_bytes > max_bytes )); then
        warn "BACKUP_MAX_BYTES (${max_bytes}) is smaller than the remaining complete backup set (${current_bytes}); refusing to prune the newest complete restorable set. Increase BACKUP_MAX_BYTES."
        return 1
    fi
    log "Retention complete: kept backups matching last ${BACKUP_RETENTION_DAYS} days within ${BACKUP_MAX_BYTES} bytes."
    return 0
}

prune_backups || fail "Retention/space quota would delete the newest complete restorable set; adjust BACKUP_MAX_BYTES/retention."

log "Backup complete: ${BACKUP_ID}"
