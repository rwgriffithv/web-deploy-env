#!/usr/bin/env bash
#
# scripts/k3s-backup.sh
#
# Online, no-outage K3s fleet backup. Never scales workloads to zero and never
# quiesces writers. Sequence: under a host flock, acquire the media
# destructive-cleanup hold -> run an online pgBackRest base backup and record
# its recovery label/DB time -> copy durable media data/ with a pinned helper
# Job (tmp/ excluded) -> put the pinned registry into read-only maintenance
# mode and archive its hostPath data directory -> capture the age-encrypted
# auth key archive from the key host -> verify artifact checksums -> write the
# per-entry catalog records and manifest atomically last via a helper Job ->
# release the hold -> apply configurable retention/space policy.
#
# The script runs on an operator admin host with kubectl and does not need
# direct node filesystem/NFS mounts. PGO owns pgBackRest/WAL configuration;
# this script is the single backup schedule/retention/prune owner.
#
set -euo pipefail
umask 077

SCRIPT_DIR="$(cd -- "$(dirname -- "$(readlink -f "${BASH_SOURCE[0]}")")" && pwd)"
# shellcheck disable=SC2034
SUBMODULE_DIR="$(cd -- "${SCRIPT_DIR}/.." && pwd)"

# shellcheck source=lib/logging.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/logging.sh"
# shellcheck source=lib/project-root.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/env.sh"
# shellcheck source=lib/host-guard.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/host-guard.sh"
# shellcheck source=lib/k3s-config.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/k3s-config.sh"
# shellcheck source=lib/k3s-runtime.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/k3s-runtime.sh"
# shellcheck source=lib/k3s-idempotency.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/k3s-idempotency.sh"
# shellcheck source=lib/k3s-ops.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/k3s-ops.sh"
# shellcheck source=lib/k3s-registry.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/k3s-registry.sh"
# shellcheck source=lib/backup-config.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/backup-config.sh"
# shellcheck source=lib/key-ops.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/key-ops.sh"
# shellcheck source=lib/catalog.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/catalog.sh"
# shellcheck source=lib/state.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/state.sh"
# shellcheck source=lib/lifecycle-lock.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/lifecycle-lock.sh"
# shellcheck source=lib/backup-state.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/backup-state.sh"

usage() {
    cat <<'EOF'
Usage: k3s-backup.sh [--values FILE] [--dry-run]

Online no-outage backup of the K3s deployment described by the values file.
Backup period/retention/max-bytes come from the values file backup block
(validated by scripts/lib/backup-config.sh); BACKUP_DRY_RUN and
AUTH_KEY_ARCHIVE_RECIPIENT come from .env (see docs/backup-restore.md). Runs
under a host flock; scheduled runs use BACKUP_SCHEDULED=true and skip when
another run already holds the lock.
EOF
}

VALUES_ARG=""
DRY_RUN="${BACKUP_DRY_RUN:-false}"
BACKUP_OFFLINE="${BACKUP_OFFLINE:-false}"
BACKUP_PRERESET="${BACKUP_PRERESET:-false}"
while [[ $# -gt 0 ]]; do
    case "$1" in
        --values)
            [[ $# -ge 2 ]] || fail "--values requires a file path."
            VALUES_ARG="$2"
            shift
            ;;
        --dry-run) DRY_RUN=true ;;
        -h|--help) usage; exit 0 ;;
        *) fail "Unknown argument: $1" ;;
    esac
    shift
done

k3s_runtime_init "$VALUES_ARG"
k3s_ops_require_values
k3s_backup_config_init "$VALUES_FILE" || fail "Invalid fleet backup configuration in ${VALUES_FILE}."
if [[ "$BACKUP_PERIOD" == "off" && "$BACKUP_PRERESET" != "true" ]]; then
    log "BACKUP_PERIOD=off; fleet backups and WAL archiving are disabled."
    exit 0
fi

require_host "K3s backup"
command -v "$KUBECTL_BIN" >/dev/null 2>&1 || fail "kubectl not found (${KUBECTL_BIN})."
command -v sha256sum >/dev/null 2>&1 || fail "sha256sum is required."
command -v flock >/dev/null 2>&1 || fail "flock is required for backup serialization."

DEPLOYMENT_NAME="${DEPLOYMENT_NAME:-$(basename "$PROJECT_DIR")}"
export DEPLOYMENT_NAME
CATALOG="${SUBMODULE_DIR}/deploy/service-catalog.json"
mapfile -t SELECTED_SERVICES < <(k3s_composition_services "$VALUES_FILE")
(( ${#SELECTED_SERVICES[@]} > 0 )) || fail "composition.services is empty in ${VALUES_FILE}."
catalog_validate_selection "$CATALOG" "${SELECTED_SERVICES[@]}" ||
    fail "composition.services in ${VALUES_FILE} is invalid."
declare -A SERVICE_SELECTED=()
for svc in "${SELECTED_SERVICES[@]}"; do
    case "$svc" in
        auth|media|message|speech) SERVICE_SELECTED["$svc"]=1 ;;
        *) fail "Unsupported composition service '${svc}' in ${VALUES_FILE}." ;;
    esac
done
mapfile -t BACKUP_DB_SERVICES < <(backup_db_services "$CATALOG" app "${SELECTED_SERVICES[@]}")
(( ${#BACKUP_DB_SERVICES[@]} > 0 )) || fail "No database-owning services selected in ${VALUES_FILE}."
BACKUP_REL_ROOT="${K3S_BACKUP_REL_ROOT:-backups}"
BACKUP_REMOTE_ROOT="/backup/${BACKUP_REL_ROOT}"
BACKUP_DIR="${BACKUP_DIR:-${PROJECT_DIR}/backups}"

mkdir -p "$BACKUP_DIR" "${STATE_DIR}/k3s/backups"
chmod 700 "$BACKUP_DIR" "${STATE_DIR}/k3s/backups"

# Shared per-deployment lifecycle lock serializes deploy/reset/backup/restore.
# Scheduled triggers skip with a logged result; manual invocations fail.
if ! lifecycle_lock_acquire "$STATE_DIR" "$NAMESPACE"; then
    if [[ "${BACKUP_SCHEDULED:-false}" == "true" ]]; then
        log "Another lifecycle operation is already running; scheduled backup skipped."
        exit 0
    fi
    fail "Another lifecycle operation is already running (lock: $(lifecycle_lock_path "$STATE_DIR" "$NAMESPACE"))."
fi

"$KUBECTL_BIN" -n "$NAMESPACE" get namespace "$NAMESPACE" >/dev/null 2>&1 ||
    fail "Namespace ${NAMESPACE} is missing. Run k3s-bootstrap.sh and k3s-deploy.sh first."
[[ -n "$AUTH_KEY_HOST" ]] || fail "auth-key-host is not resolved from ${VALUES_FILE}."
[[ -n "$REGISTRY_HOST" ]] || fail "oci-registry-host is not resolved from ${VALUES_FILE}."
[[ -n "$REGISTRY_DATA_DIR" ]] || fail "hostPaths.registryData is missing in ${VALUES_FILE}."
[[ -n "$HOST_AUTH_KEY_DIR" ]] || fail "hostPaths.authKeys is missing in ${VALUES_FILE}."

RECIPIENT="${AUTH_KEY_ARCHIVE_RECIPIENT:-${AGE_RECIPIENT:-}}"
HELPER_NODE="${K3S_HELPER_NODE:-$BACKUP_TIMER_HOST}"
[[ -n "$HELPER_NODE" ]] || HELPER_NODE="$(k3s_host_with_role "$VALUES_FILE" k3s-control-plane | head -n1)"
[[ -n "$HELPER_NODE" ]] || fail "Could not resolve a cluster node for helper Jobs."

MAIN_PID=$$
BACKUP_ID="full_$(date -u +%Y%m%dT%H%M%SZ)_$$"
WINDOW_ID="$BACKUP_ID"
RUN_DIR="${STATE_DIR}/k3s/backups/${BACKUP_ID}"
mkdir -p "$RUN_DIR"
chmod 700 "$RUN_DIR"
IN_PROGRESS_FILE="${RUN_DIR}/in-progress.json"

if [[ "$DRY_RUN" == "true" ]]; then
    log "[DRY-RUN] Would back up namespace ${NAMESPACE} as ${BACKUP_ID}"
    log "[DRY-RUN] pgBackRest online base -> ${BACKUP_REMOTE_ROOT}; media data/ only; registry read-only archive; age key archive"
    log "[DRY-RUN] Retention: ${BACKUP_RETENTION_DAYS} days, max ${BACKUP_MAX_BYTES} bytes, period ${BACKUP_PERIOD}"
    exit 0
fi

# Crash-safe rerun: an incomplete backup without a manifest is discarded and
# a new backup starts; a stale marker never masquerades as a restorable set.
if [[ -f "${STATE_DIR}/k3s/backups/.in-progress.json" ]]; then
    prior_id="$(sed -nE 's/.*"backupId"[[:space:]]*:[[:space:]]*"([^"]+)".*/\1/p' \
        "${STATE_DIR}/k3s/backups/.in-progress.json" | head -n1)"
    if [[ -n "$prior_id" && "$prior_id" =~ ^full_[A-Za-z0-9_]+$ ]]; then
        prior_check_job="$(k3s_ops_job_name "backup-prior")"
        prior_manifest="${STATE_DIR}/k3s/jobs/${prior_check_job}.yaml"
        prior_command="set -eu; root='${BACKUP_REMOTE_ROOT}'; if [ -f \$root/manifests/${prior_id}.json ]; then echo PRIOR_COMPLETE=1; else rm -rf \$root/artifacts/${prior_id}; rm -f \$root/catalog/entries/full-${prior_id}.json \$root/catalog/entries/${prior_id}-keys.json; echo PRIOR_CLEANED=1; fi"
        k3s_ops_render_helper_common "backup-helper-job.yaml.tmpl" "$prior_manifest" "$prior_check_job" "$HELPER_NODE" "$prior_command" >/dev/null ||
            fail "Could not render prior-backup recovery helper Job."
        k3s_ops_run_job_manifest "$prior_check_job" "$prior_manifest" 600 ||
            fail "Could not inspect/clean prior incomplete backup ${prior_id}."
        if grep -Fq 'PRIOR_CLEANED=1' "${STATE_DIR}/k3s/jobs/${prior_check_job}.log"; then
            log "Discarded incomplete prior backup ${prior_id} (no remote manifest written)."
            rm -rf "${STATE_DIR}/k3s/backups/${prior_id}"
            rm -f "${BACKUP_DIR:?}/manifests/${prior_id}.json" "${BACKUP_DIR}/catalog/entries/full-${prior_id}.json" "${BACKUP_DIR}/catalog/entries/${prior_id}-keys.json"
        else
            log "Prior backup ${prior_id} already has a remote manifest; clearing stale in-progress marker without deleting it."
        fi
    fi
    rm -f "${STATE_DIR}/k3s/backups/.in-progress.json"
fi
printf '{"backupId":"%s","windowId":"%s","state":"in-progress","startedAt":"%s"}\n' \
    "$BACKUP_ID" "$WINDOW_ID" "$(date -u +%Y-%m-%dT%H:%M:%SZ)" >"$IN_PROGRESS_FILE"
chmod 600 "$IN_PROGRESS_FILE"
cp -f "$IN_PROGRESS_FILE" "${STATE_DIR}/k3s/backups/.in-progress.json"
chmod 600 "${STATE_DIR}/k3s/backups/.in-progress.json"

MEDIA_HOLD_ID=""
MEDIA_HOLD_RENEW_PID=""
REGISTRY_READONLY=false
declare -A ARTIFACT_SHA=()
declare -A ARTIFACT_SIZE=()

cleanup_backup() {
    if [[ -n "$MEDIA_HOLD_RENEW_PID" ]]; then
        kill "$MEDIA_HOLD_RENEW_PID" 2>/dev/null || true
        wait "$MEDIA_HOLD_RENEW_PID" 2>/dev/null || true
        MEDIA_HOLD_RENEW_PID=""
    fi
    if [[ -n "$MEDIA_HOLD_ID" ]]; then
        "$KUBECTL_BIN" -n "$NAMESPACE" exec deploy/media -c media -- \
            /app/server backup-hold release --hold-id "$MEDIA_HOLD_ID" \
            --owner "backup:${DEPLOYMENT_NAME}" >/dev/null 2>&1 ||
            warn "Could not release media hold ${MEDIA_HOLD_ID}; it will expire after its lease."
        MEDIA_HOLD_ID=""
    fi
    if [[ "$REGISTRY_READONLY" == "true" ]]; then
        k3s_registry_readonly_leave >/dev/null 2>&1 ||
            warn "Could not restore registry read-write mode; inspect registry config before the next push."
        REGISTRY_READONLY=false
    fi
    lifecycle_lock_release
    popd >/dev/null 2>&1 || true
}
trap cleanup_backup EXIT
trap 'warn "Backup interrupted; incomplete set will be discarded on rerun."; exit 1' INT TERM

parse_log_value() {
    local log_file="$1" key="$2"
    sed -nE "s/^${key}=([^[:space:]]+).*/\\1/p" "$log_file" | tail -n1
}

record_artifact() {
    local rel="$1" sha="$2" size="$3"
    [[ "$sha" =~ ^[0-9a-f]{64}$ ]] || fail "Invalid checksum recorded for ${rel}: '${sha}'."
    [[ "$size" =~ ^[0-9]+$ ]] || fail "Invalid size recorded for ${rel}: '${size}'."
    ARTIFACT_SHA["$rel"]="$sha"
    ARTIFACT_SIZE["$rel"]="$size"
}

media_hold_cmd() {
    local action="$1"
    "$KUBECTL_BIN" -n "$NAMESPACE" exec deploy/media -c media -- \
        /app/server backup-hold "$action" --hold-id "$MEDIA_HOLD_ID" \
        --owner "backup:${DEPLOYMENT_NAME}" --ttl 600
}

start_media_hold() {
    if [[ "$BACKUP_OFFLINE" == "true" ]]; then
        log "Offline pre-reset backup: application workloads are stopped; skipping media hold (no writers)."
        return 0
    fi
    MEDIA_HOLD_ID="backup-${BACKUP_ID}"
    log "Acquiring media destructive-cleanup hold ${MEDIA_HOLD_ID}..."
    media_hold_cmd acquire >/dev/null ||
        fail "Failed to acquire media backup hold; backup aborted without touching data."
    (
        renewal_failed_file="${RUN_DIR}/renew-failed"
        rm -f "$renewal_failed_file"
        while sleep 60; do
            if ! media_hold_cmd renew >/dev/null 2>&1; then
                : >"$renewal_failed_file"
                kill -TERM "$MAIN_PID" 2>/dev/null || true
                exit 1
            fi
        done
    ) &
    MEDIA_HOLD_RENEW_PID=$!
}

check_renewal() {
    local marker="${RUN_DIR}/renew-failed"
    if [[ -e "$marker" ]]; then
        rm -f "$marker"
        fail "Media hold renewal failed during the backup; incomplete set discarded on rerun."
    fi
}

postgres_primary_pod() {
    local pod
    pod="$("$KUBECTL_BIN" -n "$NAMESPACE" get pods \
        -l postgres-operator.crunchydata.com/cluster=postgres,postgres-operator.crunchydata.com/role=master \
        -o jsonpath='{.items[0].metadata.name}' 2>/dev/null || true)"
    [[ -n "$pod" ]] || fail "PostgreSQL primary pod not found."
    printf '%s' "$pod"
}

postgres_psql() {
    local pod="$1" sql="$2"
    "$KUBECTL_BIN" -n "$NAMESPACE" exec -i "$pod" -c database -- \
        psql -U "${POSTGRES_USER:-postgres}" -d postgres -At -v ON_ERROR_STOP=1 -c "$sql"
}

pgbackrest_exec() {
    local pod="$1"
    shift
    "$KUBECTL_BIN" -n "$NAMESPACE" exec "$pod" -c database -- pgbackrest --stanza=db "$@"
}

# Resolve immutable image digests for the manifest (core/helper images plus
# the selected composition services only; unselected service images are not
# recorded in a subset backup).
digest_services=()
declare -A DIGEST_SEEN=()
for svc in app caddy tunnel "${SELECTED_SERVICES[@]}" opsTools postgresInitdb; do
    [[ -n "${DIGEST_SEEN[$svc]:-}" ]] && continue
    DIGEST_SEEN["$svc"]=1
    digest_services+=("$svc")
done
declare -A DIGESTS=()
for svc in "${digest_services[@]}"; do
    DIGESTS["$svc"]="$(k3s_ops_image_digest "$svc")" ||
        fail "Recorded image digest for ${svc} is missing; run k3s-deploy.sh first."
done

# Pre-capture free-space check (docs/backup-restore.md) runs in a short-lived
# helper Job that reports free bytes and durable media size; arithmetic and
# the formula stay in lib/backup-state.sh.
run_backup_preflight_helper() {
    local job manifest command log avail_kb
    job="$(k3s_ops_job_name "backup-space")"
    manifest="${STATE_DIR}/k3s/jobs/${job}.yaml"
    mkdir -p "${STATE_DIR}/k3s/jobs"
    if [[ -n "${SERVICE_SELECTED[media]:-}" ]]; then
        command="set -eu; avail_kb=\$(df -Pk /backup | tail -n1 | tr -s ' ' | cut -d' ' -f4); echo AVAIL_KB=\$avail_kb; med=\$(du -sb /media/data | cut -f1); echo MEDIA_BYTES=\$med"
    else
        command="set -eu; avail_kb=\$(df -Pk /backup | tail -n1 | tr -s ' ' | cut -d' ' -f4); echo AVAIL_KB=\$avail_kb; echo MEDIA_BYTES=0"
    fi
    k3s_ops_render_helper_common "backup-helper-job.yaml.tmpl" "$manifest" "$job" "$HELPER_NODE" "$command" >/dev/null ||
        fail "Could not render backup free-space preflight helper Job."
    k3s_ops_run_job_manifest "$job" "$manifest" 600 ||
        fail "Backup free-space preflight helper Job failed."
    log="${STATE_DIR}/k3s/jobs/${job}.log"
    avail_kb="$(parse_log_value "$log" AVAIL_KB)"
    backup_bytes_is_uint "$avail_kb" || fail "Could not parse backup export free space."
    PREFLIGHT_FREE_BYTES=$((avail_kb * 1024))
    PREFLIGHT_MEDIA_BYTES="$(parse_log_value "$log" MEDIA_BYTES)"
    [[ "$PREFLIGHT_MEDIA_BYTES" =~ ^[0-9]+$ ]] || PREFLIGHT_MEDIA_BYTES=0
}
PRIMARY_POD="$(postgres_primary_pod)"
run_backup_preflight_helper
if backup_newest_manifest "$BACKUP_DIR" >/dev/null 2>&1; then
    estimated_new_set_bytes="$(backup_estimate_new_set_bytes "$BACKUP_DIR" 0)" ||
        fail "Could not estimate newest complete backup set size."
else
    db_name_sql=""
    for service in "${BACKUP_DB_SERVICES[@]}"; do
        [[ -n "$db_name_sql" ]] && db_name_sql+=","
        db_name_sql+="'${service}'"
    done
    live_db_bytes="$(postgres_psql "$PRIMARY_POD" "SELECT COALESCE(sum(pg_database_size(datname)),0) FROM pg_database WHERE datname IN (${db_name_sql})" 2>/dev/null |
        tr -d '\r' | head -n1 || true)"
    [[ "$live_db_bytes" =~ ^[0-9]+$ ]] || live_db_bytes=0
    estimated_new_set_bytes="$(backup_estimate_new_set_bytes "$BACKUP_DIR" "$((live_db_bytes + PREFLIGHT_MEDIA_BYTES))")" ||
        fail "Could not estimate new backup set size."
fi
if ! backup_check_pre_capture "$BACKUP_DIR" "$estimated_new_set_bytes" "$BACKUP_MAX_BYTES" "$PREFLIGHT_FREE_BYTES"; then
    rm -f "$IN_PROGRESS_FILE" "${STATE_DIR}/k3s/backups/.in-progress.json"
    fail "Pre-capture free-space check failed; no backup data was captured."
fi

# 1. Media hold must be acquired before recording the DB recovery point T.
start_media_hold
check_renewal

# 2. Run the online pgBackRest base backup and record its DB-clock start time
# as the coherent capture point. PGO owns WAL archiving (archive_timeout=600s).
DB_CAPTURE_START="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
log "Running online pgBackRest base backup..."
PGBACKREST_BASE_LOG="${RUN_DIR}/pgbackrest-base.log"
if ! pgbackrest_exec "$PRIMARY_POD" --type=full backup >"$PGBACKREST_BASE_LOG" 2>&1; then
    cat "$PGBACKREST_BASE_LOG" >&2 || true
    fail "Online pgBackRest base backup failed; no manifest written."
fi
DB_CAPTURE_END="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
PGBACKREST_INFO="$("$KUBECTL_BIN" -n "$NAMESPACE" exec "$PRIMARY_POD" -c database -- \
    pgbackrest --stanza=db --output=json info 2>/dev/null || true)"
RECOVERY_LABEL="$(printf '%s' "$PGBACKREST_INFO" | sed -nE 's/.*"label"[[:space:]]*:[[:space:]]*"([^"]+)".*/\1/p' | head -n1)"
RECOVERY_START_EPOCH="$(printf '%s' "$PGBACKREST_INFO" | sed -nE 's/.*"start"[[:space:]]*:[[:space:]]*([0-9]+).*/\1/p' | head -n1)"
[[ -n "$RECOVERY_LABEL" ]] || fail "Could not parse pgBackRest base label from info output."
[[ "$RECOVERY_START_EPOCH" =~ ^[0-9]+$ ]] || fail "Could not parse pgBackRest base start timestamp from info output."
CAPTURE_EPOCH="$RECOVERY_START_EPOCH"
CAPTURE_TIME="$(date -u -d "@${CAPTURE_EPOCH}" +%Y-%m-%dT%H:%M:%SZ)"
log "pgBackRest base backup complete (label ${RECOVERY_LABEL}, capture point ${CAPTURE_TIME})."
check_renewal

# 3. Copy durable media data/ online (helper Job mounts media PVC read-only).
MEDIA_COPY_START=""
MEDIA_COPY_END=""
if [[ -n "${SERVICE_SELECTED[media]:-}" ]]; then
    log "Copying durable media data/ online (tmp excluded)..."
    media_job="$(k3s_ops_job_name "backup-media")"
    media_manifest="${STATE_DIR}/k3s/jobs/${media_job}.yaml"
    mkdir -p "${STATE_DIR}/k3s/jobs"
    media_command="set -eu; mkdir -p '${BACKUP_REMOTE_ROOT}/artifacts/${BACKUP_ID}/media'; tar -C /media -czf '/work/data.tar.gz' data; mv '/work/data.tar.gz' '${BACKUP_REMOTE_ROOT}/artifacts/${BACKUP_ID}/media/data.tar.gz'; sha=\$(sha256sum '${BACKUP_REMOTE_ROOT}/artifacts/${BACKUP_ID}/media/data.tar.gz' | cut -d' ' -f1); size=\$(stat -c '%s' '${BACKUP_REMOTE_ROOT}/artifacts/${BACKUP_ID}/media/data.tar.gz'); echo ARTIFACT_SHA=\$sha; echo ARTIFACT_SIZE=\$size"
    MEDIA_COPY_START="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
    k3s_ops_render_helper_common "backup-helper-job.yaml.tmpl" "$media_manifest" "$media_job" "$HELPER_NODE" "$media_command" >/dev/null ||
        fail "Could not render the media backup helper Job."
    k3s_ops_run_job_manifest "$media_job" "$media_manifest" 3600 ||
        fail "Media backup helper Job failed; incomplete set discarded on rerun."
    MEDIA_COPY_END="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
    media_log="${STATE_DIR}/k3s/jobs/${media_job}.log"
    record_artifact "media/data.tar.gz" "$(parse_log_value "$media_log" ARTIFACT_SHA)" "$(parse_log_value "$media_log" ARTIFACT_SIZE)"
    check_renewal
else
    log "Media is not in composition.services; skipping media durable data capture."
fi

# 4. Registry read-only maintenance mode + hostPath data-directory archive.
log "Entering registry read-only maintenance mode on ${REGISTRY_HOST}..."
k3s_registry_readonly_enter || fail "Could not enter registry read-only maintenance mode; archive not started."
REGISTRY_READONLY=true
REGISTRY_CAPTURE_START="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
reg_log_tmp="${RUN_DIR}/registry-archive.log"
if ! k3s_registry_archive "${BACKUP_REL_ROOT}/artifacts/${BACKUP_ID}" "registry/data.tar.gz" >"$reg_log_tmp"; then
    cat "$reg_log_tmp" >&2 || true
    fail "Registry archive helper Job failed."
fi
REGISTRY_CAPTURE_END="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
record_artifact "registry/data.tar.gz" "$(parse_log_value "$reg_log_tmp" ARTIFACT_SHA)" "$(parse_log_value "$reg_log_tmp" ARTIFACT_SIZE)"
k3s_registry_readonly_leave || fail "Could not leave registry read-only maintenance mode after archive."
REGISTRY_READONLY=false
check_renewal

# 5. Capture the age-encrypted auth key archive on the key host under the
# shared key-operation lock only when auth is selected (never while a key
# mutation marker is pending).
KEY_ARCHIVE_SHA=""
KEY_ARCHIVE_SIZE=""
KEY_KIDS=""
KEY_CAPTURE_TIME=""
key_entry_file=""
key_artifact_rel=""
KEY_ENTRY_BASENAME=""
if [[ -n "${SERVICE_SELECTED[auth]:-}" ]]; then
    [[ -n "$RECIPIENT" ]] ||
        fail "AUTH_KEY_ARCHIVE_RECIPIENT (age public recipient) is required to encrypt the auth key archive."
    log "Capturing age-encrypted auth key archive from ${AUTH_KEY_HOST}..."
    key_job="$(k3s_ops_job_name "backup-keys")"
    key_manifest="${STATE_DIR}/k3s/jobs/${key_job}.yaml"
    key_artifact_rel="keys/key_archive_${BACKUP_ID}.tar.gz.age"
    key_command="set -eu; exec 9</keys/.key-ops.lock; flock -x 9; test -f /keys/keys.json; test ! -e /keys/pending-operation.json; test ! -L /keys/keys.json; umask 077; before=\$(sha256sum /keys/keys.json | cut -d' ' -f1); all_kids=\$(grep -oE '\"kid\"[[:space:]]*:[[:space:]]*\"[^\"]+\"' /keys/keys.json | sed -E 's/.*\"([^\"]+)\"\$/\\1/' | sort -u); test -n \"\$all_kids\"; rm -rf /work/keys; mkdir -p /work/keys '${BACKUP_REMOTE_ROOT}/artifacts/${BACKUP_ID}/keys'; cp -p /keys/keys.json /work/keys/keys.json; n=0; for kid in \$all_kids; do test -f \"/keys/\$kid.pem\"; test ! -L \"/keys/\$kid.pem\"; cp -p \"/keys/\$kid.pem\" \"/work/keys/\$kid.pem\"; n=\$((n+1)); done; test \"\$n\" -ge 1; after=\$(sha256sum /keys/keys.json | cut -d' ' -f1); test \"\$before\" = \"\$after\"; test ! -e /keys/pending-operation.json; tar -C /work/keys -czf /work/keys.tar.gz keys.json \$(printf '%s\\n' \$all_kids | sed 's/\$/.pem/'); out='${BACKUP_REMOTE_ROOT}/artifacts/${BACKUP_ID}/${key_artifact_rel}'; age -r \"\$AGE_RECIPIENT\" -o \"\$out\" /work/keys.tar.gz; sha=\$(sha256sum \"\$out\" | cut -d' ' -f1); size=\$(stat -c '%s' \"\$out\"); echo ARTIFACT_SHA=\$sha; echo ARTIFACT_SIZE=\$size; active_kids=\$(grep -oE '\"kid\"[[:space:]]*:[[:space:]]*\"[^\"]+\"|\"status\"[[:space:]]*:[[:space:]]*\"[^\"]+\"' /keys/keys.json | awk -F'\"' '/^\"kid\"/{k=\$4} /^\"status\"/{if (\$4==\"active\" || \$4==\"retiring\") print k}' | sort -u | paste -sd, -); echo KEY_KIDS=\$active_kids"
    k3s_ops_render_helper_common "key-backup-job.yaml.tmpl" "$key_manifest" "$key_job" "$AUTH_KEY_HOST" "$key_command" \
        "AGE_RECIPIENT=${RECIPIENT}" \
        "KEY_DIR=${HOST_AUTH_KEY_DIR}" \
        "KEY_DIR_TYPE=Directory" >/dev/null ||
        fail "Could not render the auth key backup helper Job."
    if ! k3s_ops_run_job_manifest "$key_job" "$key_manifest" 1800; then
        fail "Auth key archive helper Job failed; incomplete set discarded on rerun."
    fi
    key_log="${STATE_DIR}/k3s/jobs/${key_job}.log"
    KEY_ARCHIVE_SHA="$(parse_log_value "$key_log" ARTIFACT_SHA)"
    KEY_ARCHIVE_SIZE="$(parse_log_value "$key_log" ARTIFACT_SIZE)"
    KEY_KIDS="$(parse_log_value "$key_log" KEY_KIDS)"
    record_artifact "$key_artifact_rel" "$KEY_ARCHIVE_SHA" "$KEY_ARCHIVE_SIZE"
    KEY_CAPTURE_EPOCH="$(postgres_psql "$PRIMARY_POD" "SELECT floor(extract(epoch from clock_timestamp()))::bigint")"
    [[ "$KEY_CAPTURE_EPOCH" =~ ^[0-9]+$ ]] || fail "Could not read PostgreSQL clock for key capture time."
    KEY_CAPTURE_TIME="$(date -u -d "@${KEY_CAPTURE_EPOCH}" +%Y-%m-%dT%H:%M:%SZ)"
    KEY_ENTRY_BASENAME="${BACKUP_ID}-keys.json"
else
    log "Auth is not in composition.services; skipping auth key archive capture."
fi
check_renewal

# Post-capture free-space contract: keep at least a 1 GiB reserve.
run_backup_preflight_helper
backup_check_post_capture "$BACKUP_DIR" "$PREFLIGHT_FREE_BYTES" ||
    fail "Post-capture free-space check failed; incomplete set discarded and manifest not written."

# 6. Build per-entry catalog records and the manifest locally, then write all
# metadata atomically to the backup export through a final helper Job.
DB_NOW_EPOCH="$(postgres_psql "$PRIMARY_POD" "SELECT floor(extract(epoch from clock_timestamp()))::bigint")"
DB_NOW="$(date -u -d "@${DB_NOW_EPOCH}" +%Y-%m-%dT%H:%M:%SZ)"
RECIPIENT_FINGERPRINT="$(printf '%s' "$RECIPIENT" | sha256sum | cut -d' ' -f1)"
META_DIR="${RUN_DIR}/metadata"
mkdir -p "$META_DIR"
chmod 700 "$META_DIR"

kids_json=""
if [[ -n "$KEY_KIDS" ]]; then
    IFS=',' read -r -a kid_array <<<"$KEY_KIDS"
    for kid in "${kid_array[@]}"; do
        [[ -n "$kid" ]] || continue
        [[ -n "$kids_json" ]] && kids_json+=","
        kids_json+="\"${kid}\""
    done
fi

if [[ -n "${SERVICE_SELECTED[auth]:-}" ]]; then
    key_entry_file="${META_DIR}/key-entry.json"
    printf '{"entryType":"key-archive","keyArchiveId":"backup-%s","operationId":"","kind":"backup","captureTime":"%s","kids":[%s],"ageRecipientFingerprint":"%s","backupWindowId":"%s","artifact":{"path":"artifacts/%s/%s","sha256":"%s","size":%s}}\n' \
        "$BACKUP_ID" "$KEY_CAPTURE_TIME" "$kids_json" "$RECIPIENT_FINGERPRINT" "$WINDOW_ID" \
        "$BACKUP_ID" "$key_artifact_rel" "$KEY_ARCHIVE_SHA" "$KEY_ARCHIVE_SIZE" >"$key_entry_file"
fi
printf '{"entryType":"full-backup","backupId":"%s","windowId":"%s","manifest":"manifests/%s.json","captureTime":"%s","completedAt":"%s"}\n' \
    "$BACKUP_ID" "$WINDOW_ID" "$BACKUP_ID" "$DB_NOW" "$(date -u +%Y-%m-%dT%H:%M:%SZ)" >"${META_DIR}/full-entry.json"

artifact_entries_file="${META_DIR}/artifacts.json"
: >"$artifact_entries_file"
first=true
for rel in $(printf '%s\n' "${!ARTIFACT_SHA[@]}" | LC_ALL=C sort); do
    [[ "$first" == true ]] || printf ',\n' >>"$artifact_entries_file"
    first=false
    printf '{"path":"%s","sha256":"%s","size":%s}' "$rel" "${ARTIFACT_SHA[$rel]}" "${ARTIFACT_SIZE[$rel]}" >>"$artifact_entries_file"
done

image_digests_file="${META_DIR}/image-digests.json"
first=true
for svc in "${digest_services[@]}"; do
    [[ "$first" == true ]] || printf ',\n' >>"$image_digests_file"
    first=false
    printf '"%s":"%s"' "$svc" "${DIGESTS[$svc]}" >>"$image_digests_file"
done

started_at=""
if [[ -f "$IN_PROGRESS_FILE" ]]; then
    started_at="$(sed -nE 's/.*"startedAt"[[:space:]]*:[[:space:]]*"([^"]+)".*/\1/p' "$IN_PROGRESS_FILE" | head -n1 || true)"
fi
[[ -n "$started_at" ]] || started_at="$DB_CAPTURE_START"

{
    printf '{\n'
    printf '  "backupId":"%s",\n' "$BACKUP_ID"
    printf '  "windowId":"%s",\n' "$WINDOW_ID"
    printf '  "captureTime":"%s",\n' "$CAPTURE_TIME"
    printf '  "startedAt":"%s",\n' "$started_at"
    printf '  "completedAt":"%s",\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)"
    printf '  "writingRelease":"k3s:%s:platform-0.1.0:app-0.1.0",\n' "$NAMESPACE"
    printf '  "platformChartVersion":"0.1.0",\n'
    printf '  "appChartVersion":"0.1.0",\n'
    printf '  "schemaInventory":['
    schema_sep=""
    for svc in "${BACKUP_DB_SERVICES[@]}"; do
        printf '%s"%s"' "$schema_sep" "$svc"
        schema_sep=","
    done
    printf '],\n'
    printf '  "serviceInventory":['
    schema_sep=""
    for svc in "${BACKUP_DB_SERVICES[@]}"; do
        printf '%s"%s"' "$schema_sep" "$svc"
        schema_sep=","
    done
    printf '],\n'
    printf '  "imageDigests":{\n'
    cat "$image_digests_file"
    printf '\n  },\n'
    printf '  "databaseSnapshot":{"type":"pgbackrest","stanza":"db","recoveryLabel":"%s","captureTime":"%s","captureStart":"%s","captureEnd":"%s"},\n' \
        "$RECOVERY_LABEL" "$CAPTURE_TIME" "$DB_CAPTURE_START" "$DB_CAPTURE_END"
    if [[ -n "${SERVICE_SELECTED[media]:-}" ]]; then
        printf '  "mediaHold":{"holdId":"%s","leaseSeconds":600},\n' "$MEDIA_HOLD_ID"
        printf '  "mediaCapture":{"copyStart":"%s","copyEnd":"%s"},\n' "$MEDIA_COPY_START" "$MEDIA_COPY_END"
    fi
    printf '  "registryCapture":{"snapshotStart":"%s","snapshotEnd":"%s","readOnlyMaintenanceMode":true},\n' \
        "$REGISTRY_CAPTURE_START" "$REGISTRY_CAPTURE_END"
    if [[ -n "$KEY_ENTRY_BASENAME" ]]; then
        printf '  "keyArchiveEntry":"%s",\n' "$KEY_ENTRY_BASENAME"
    fi
    printf '  "artifacts":[\n'
    cat "$artifact_entries_file"
    printf '\n  ]\n'
    printf '}\n'
} >"${META_DIR}/manifest.json"

# Add the capture-time DB timestamp to the key catalog entry? It already has
# captureTime from the archive stage; that is the capture-time catalog record.
cfgmap="backup-metadata-${BACKUP_ID}"
cfgmap_args=(
    --from-file=manifest.json="${META_DIR}/manifest.json"
    --from-file=full-entry.json="${META_DIR}/full-entry.json"
)
if [[ -n "$key_entry_file" ]]; then
    cfgmap_args+=(--from-file=key-entry.json="$key_entry_file")
fi
"$KUBECTL_BIN" -n "$NAMESPACE" create configmap "$cfgmap" \
    "${cfgmap_args[@]}" \
    --dry-run=client -o yaml | "$KUBECTL_BIN" apply -f - >/dev/null

meta_job="$(k3s_ops_job_name "backup-meta")"
meta_manifest="${STATE_DIR}/k3s/jobs/${meta_job}.yaml"
meta_command="set -eu; umask 077; root='${BACKUP_REMOTE_ROOT}'; mkdir -p \$root/manifests \$root/catalog/entries;"
if [[ -n "$key_entry_file" ]]; then
    meta_command+=" cp /metadata/key-entry.json \$root/catalog/entries/${KEY_ENTRY_BASENAME}.tmp; mv \$root/catalog/entries/${KEY_ENTRY_BASENAME}.tmp \$root/catalog/entries/${KEY_ENTRY_BASENAME};"
fi
meta_command+=" cp /metadata/full-entry.json \$root/catalog/entries/full-${BACKUP_ID}.json.tmp; mv \$root/catalog/entries/full-${BACKUP_ID}.json.tmp \$root/catalog/entries/full-${BACKUP_ID}.json; cp /metadata/manifest.json \$root/manifests/${BACKUP_ID}.json.tmp; mv \$root/manifests/${BACKUP_ID}.json.tmp \$root/manifests/${BACKUP_ID}.json; sync \$root/manifests/${BACKUP_ID}.json; echo MANIFEST_WRITTEN=1"
k3s_ops_render_helper_common "metadata-job.yaml.tmpl" "$meta_manifest" "$meta_job" "$HELPER_NODE" "$meta_command" \
    "METADATA_CONFIGMAP=${cfgmap}" >/dev/null ||
    fail "Could not render the backup metadata helper Job."
if ! k3s_ops_run_job_manifest "$meta_job" "$meta_manifest" 600; then
    "$KUBECTL_BIN" -n "$NAMESPACE" delete configmap "$cfgmap" --ignore-not-found >/dev/null 2>&1 || true
    fail "Backup metadata manifest helper Job failed; incomplete set discarded on rerun."
fi
"$KUBECTL_BIN" -n "$NAMESPACE" delete configmap "$cfgmap" --ignore-not-found >/dev/null 2>&1 || true
mkdir -p "${BACKUP_DIR}/manifests" "${BACKUP_DIR}/catalog/entries"
cp -f "${META_DIR}/manifest.json" "${BACKUP_DIR}/manifests/${BACKUP_ID}.json"
if [[ -n "$key_entry_file" ]]; then
    cp -f "$key_entry_file" "${BACKUP_DIR}/catalog/entries/${KEY_ENTRY_BASENAME}"
fi
cp -f "${META_DIR}/full-entry.json" "${BACKUP_DIR}/catalog/entries/full-${BACKUP_ID}.json"
check_renewal
rm -f "${STATE_DIR}/k3s/backups/.in-progress.json"

# Release the hold after the manifest is durable.
if [[ -n "$MEDIA_HOLD_RENEW_PID" ]]; then
    kill "$MEDIA_HOLD_RENEW_PID" 2>/dev/null || true
    wait "$MEDIA_HOLD_RENEW_PID" 2>/dev/null || true
    MEDIA_HOLD_RENEW_PID=""
fi
if [[ -n "$MEDIA_HOLD_ID" ]]; then
    media_hold_cmd release >/dev/null 2>&1 || warn "Could not release media hold ${MEDIA_HOLD_ID}."
    MEDIA_HOLD_ID=""
fi
if [[ -e "${RUN_DIR}/renew-failed" ]]; then
    fail "Media hold renewal failed before backup completion; manifest is incomplete and must not be used."
fi
log "Manifest written: ${BACKUP_REMOTE_ROOT}/manifests/${BACKUP_ID}.json"

# 7. Retention/space policy (single owner: this script; PGO auto-expire is off).
apply_retention() {
    local index_log="${RUN_DIR}/backup-index.log"
    local index_job index_manifest index_command
    index_job="$(k3s_ops_job_name "backup-index")"
    index_manifest="${STATE_DIR}/k3s/jobs/${index_job}.yaml"
    index_command="set -eu; root='${BACKUP_REMOTE_ROOT}'; test -d \$root/manifests || exit 0; for t in \$root/manifests/*.json.pruned; do [ -f \$t ] || continue; b=\$(basename \$t .json.pruned); rm -rf \$root/artifacts/\$b; rm -f \$root/catalog/entries/full-\$b.json \$root/catalog/entries/\$b-keys.json; rm -f \$t; done; for d in \$root/artifacts/full_*; do [ -d \$d ] || continue; b=\$(basename \$d); if [ ! -f \$root/manifests/\$b.json ]; then rm -rf \$d; rm -f \$root/catalog/entries/full-\$b.json \$root/catalog/entries/\$b-keys.json; fi; done; for m in \$root/manifests/full_*.json; do [ -f \$m ] || continue; b=\$(basename \$m .json); ct=\$(sed -nE 's/.*\"captureTime\"[[:space:]]*:[[:space:]]*\"([^\"]+)\".*/\\1/p' \$m | head -n1); mt=\$(date -u -d \$ct +%s 2>/dev/null || echo 0); sz=0; if [ -d \$root/artifacts/\$b ]; then sz=\$(du -sb \$root/artifacts/\$b | cut -f1); fi; echo INDEX=\$b:\$mt:\$sz; done; avail_kb=\$(df -Pk /backup | tail -n1 | tr -s ' ' | cut -d' ' -f4); echo AVAIL_KB=\$avail_kb"
    k3s_ops_render_helper_common "backup-helper-job.yaml.tmpl" "$index_manifest" "$index_job" "$HELPER_NODE" "$index_command" >/dev/null ||
        fail "Could not render the backup index helper Job."
    if ! k3s_ops_run_job_manifest "$index_job" "$index_manifest" 600; then
        fail "Could not read backup retention index; refusing to prune."
    fi
    cp -f "${STATE_DIR}/k3s/jobs/${index_job}.log" "$index_log"

    local now_epoch cutoff_epoch total_bytes max_bytes
    now_epoch="$(date +%s)"
    cutoff_epoch=$((now_epoch - BACKUP_RETENTION_DAYS * 86400))
    max_bytes="$BACKUP_MAX_BYTES"
    local -a ids=() mtimes=() sizes=()
    local line bid mt sz
    while IFS= read -r line; do
        line="${line#INDEX=}"
        [[ -n "$line" ]] || continue
        IFS=: read -r bid mt sz <<<"$line"
        [[ -n "$bid" && "$mt" =~ ^[0-9]+$ && "$sz" =~ ^[0-9]+$ ]] || continue
        ids+=("$bid")
        mtimes+=("$mt")
        sizes+=("$sz")
    done < <(sed -nE 's/^INDEX=.*/&/p' "$index_log")
    local n=${#ids[@]}
    (( n > 0 )) || return 0
    total_bytes=0
    local i
    for ((i = 0; i < n; i++)); do
        total_bytes=$((total_bytes + sizes[i]))
    done
    local current_indexed=false newest_index=0
    for ((i = 0; i < n; i++)); do
        if [[ "${ids[i]}" == "$BACKUP_ID" ]]; then
            current_indexed=true
        fi
        if (( mtimes[i] > mtimes[newest_index] )); then
            newest_index=$i
        fi
    done
    if [[ "$current_indexed" != true ]]; then
        fail "Newly written backup ${BACKUP_ID} is not visible in the backup index; refusing to prune."
    fi
    if (( sizes[newest_index] > max_bytes )); then
        warn "BACKUP_MAX_BYTES (${max_bytes}) is smaller than the newest complete backup (${sizes[newest_index]}); refusing to prune it."
        return 1
    fi

    # Sort oldest first; never prune the newest complete restorable set.
    local -a order=()
    while IFS= read -r i; do order+=("$i"); done < <(
        for ((i = 0; i < n; i++)); do printf '%s %s\n' "${mtimes[i]}" "$i"; done | sort -n | awk '{print $2}'
    )
    local pruned_any=false kept_count=$n
    for i in "${order[@]}"; do
        bid="${ids[i]}"
        [[ "$bid" == "$BACKUP_ID" || "$i" == "$newest_index" ]] && continue
        if (( mtimes[i] < cutoff_epoch || total_bytes > max_bytes )); then
            log "Pruning old backup ${bid} (age cutoff=${cutoff_epoch}, total=${total_bytes}, max=${max_bytes})..."
            local prune_job prune_manifest prune_command
            prune_job="$(k3s_ops_job_name "backup-prune")"
            prune_manifest="${STATE_DIR}/k3s/jobs/${prune_job}.yaml"
            prune_command="set -eu; root='${BACKUP_REMOTE_ROOT}'; test -f \$root/manifests/${bid}.json; mv \$root/manifests/${bid}.json \$root/manifests/${bid}.json.pruned; rm -rf \$root/artifacts/${bid}; rm -f \$root/catalog/entries/full-${bid}.json \$root/catalog/entries/${bid}-keys.json; rm -f \$root/manifests/${bid}.json.pruned; echo PRUNED=${bid}"
            k3s_ops_render_helper_common "backup-helper-job.yaml.tmpl" "$prune_manifest" "$prune_job" "$HELPER_NODE" "$prune_command" >/dev/null ||
                fail "Could not render the backup prune helper Job."
            k3s_ops_run_job_manifest "$prune_job" "$prune_manifest" 600 ||
                fail "Prune helper Job failed while pruning ${bid}; rerun retention with the next backup."
            rm -f "${BACKUP_DIR}/manifests/${bid}.json" \
                "${BACKUP_DIR}/catalog/entries/full-${bid}.json" \
                "${BACKUP_DIR}/catalog/entries/${bid}-keys.json"
            total_bytes=$((total_bytes - sizes[i]))
            kept_count=$((kept_count - 1))
            pruned_any=true
        fi
    done
    if [[ "$pruned_any" == true ]]; then
        log "Retention applied: kept backups within ${BACKUP_RETENTION_DAYS} days and ${BACKUP_MAX_BYTES} bytes."
    fi
    # pgBackRest is the second-layer base/WAL retainer; this script is the
    # single prune owner. Only expire when the pgBackRest repository base set
    # exactly matches the retained full manifests (labels), so an orphaned or
    # externally-created base can never cause a retained restorable set to be
    # expired by count. Any mismatch fails safe by retaining all bases/WAL.
    (( kept_count >= 1 )) || kept_count=1
    local retained_labels_file="${RUN_DIR}/retained-pgbackrest-labels.txt"
    : >"$retained_labels_file"
    local manifest_path label
    for manifest_path in "${BACKUP_DIR}"/manifests/full_*.json; do
        [[ -f "$manifest_path" ]] || continue
        label="$(sed -nE 's/.*"recoveryLabel"[[:space:]]*:[[:space:]]*"([^"]+)".*/\1/p' "$manifest_path" | head -n1)"
        [[ -n "$label" ]] || {
            warn "Retained manifest ${manifest_path} has no pgBackRest recoveryLabel; skipping pgBackRest expire (safe over-retention)."
            return 0
        }
        printf '%s\n' "$label" >>"$retained_labels_file"
    done
    LC_ALL=C sort -u -o "$retained_labels_file" "$retained_labels_file"
    local expected_count
    expected_count="$(grep -c . "$retained_labels_file" || true)"
    (( expected_count >= 1 )) || {
        warn "No retained pgBackRest labels found; skipping pgBackRest expire (safe over-retention)."
        return 0
    }
    local repo_info="${RUN_DIR}/pgbackrest-info.json"
    local repo_labels_file="${RUN_DIR}/repo-pgbackrest-labels.txt"
    if ! "$KUBECTL_BIN" -n "$NAMESPACE" exec "$PRIMARY_POD" -c database -- \
        pgbackrest --stanza=db --output=json info >"$repo_info" 2>"${RUN_DIR}/pgbackrest-info.err"; then
        cat "${RUN_DIR}/pgbackrest-info.err" >&2 || true
        warn "Could not read pgBackRest info; skipping expire (old bases/WAL retained safely)."
        return 0
    fi
    grep -oE '"label"[[:space:]]*:[[:space:]]*"[^"]+"' "$repo_info" |
        sed -E 's/.*"([^"]+)"$/\1/' | LC_ALL=C sort -u >"$repo_labels_file" || true
    if ! cmp -s "$retained_labels_file" "$repo_labels_file"; then
        warn "pgBackRest base labels do not exactly match retained backup manifests; skipping pgBackRest expire to avoid deleting a retained restorable set."
        return 0
    fi
    log "Expiring pgBackRest repos to the ${expected_count} retained full base(s)..."
    if ! "$KUBECTL_BIN" -n "$NAMESPACE" exec "$PRIMARY_POD" -c database -- \
        pgbackrest --stanza=db --repo1-retention-full="$expected_count" \
        --repo1-retention-archive-type=full --repo1-retention-archive="$expected_count" expire \
        >"${RUN_DIR}/pgbackrest-expire.log" 2>&1; then
        cat "${RUN_DIR}/pgbackrest-expire.log" >&2 || true
        warn "pgBackRest expire failed; old bases/WAL retained (safe)."
    fi
    return 0
}

apply_retention || fail "Retention/space quota would delete the newest complete restorable set or requires operator action."

log "Backup complete: ${BACKUP_ID}"
