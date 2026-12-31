#!/usr/bin/env bash
#
# scripts/restore.sh
#
# Strict offline data-only restore for Compose (approved A13a). Restore never
# starts/stops/scales/redeploys application services, never invokes deploy or
# seed, and never checks public traffic. It requires an already stopped
# deployment and an explicitly selected existing backup manifest, verifies
# manifest/selection/artifacts/key-era/release pairing, then replaces the
# selected logical databases, durable media data/, and auth signing keys under
# the shared lifecycle lock and a target marker. Only the PostgreSQL target is
# provisioned temporarily and it is stopped again before exit; the deployment
# remains down. Report-only reconciliation is recorded and never gates restore
# or starts services.
#
set -euo pipefail
umask 077

SCRIPT_DIR="$(cd -- "$(dirname -- "$(readlink -f "${BASH_SOURCE[0]}")")" && pwd)"
SUBMODULE_DIR="$(cd -- "${SCRIPT_DIR}/.." && pwd)"
CATALOG="${SUBMODULE_DIR}/deploy/service-catalog.json"
ORIGINAL_DIR="$PWD"

# shellcheck source=lib/logging.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/logging.sh"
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

BACKUP_DIR="${BACKUP_DIR:-./backups}"
HOST_MEDIA_DATA_DIR="${HOST_MEDIA_DATA_DIR:-./data/media}"
HOST_AUTH_KEY_DIR="${HOST_AUTH_KEY_DIR:-./data/auth-keys}"
ASSUME_YES=false
ACCEPT_DRIFT=false
BACKUP_FILE=""

RESTORE_REPORT_FINALIZED=false
RESTORE_ERROR=""
REPORT_PATH=""
POSTGRES_STARTED=false
key_decrypt_dir=""
MARKER=""
BACKUP_ID=""
MANIFEST_DB_SERVICES=()
key_entry_rel=""
WRITING_RELEASE=""
STARTED_AT=""
MEDIA_RECONCILE="skipped"
REFS_RECONCILE="skipped"

usage() {
    cat <<'USAGE'
Usage: restore.sh <manifest-or-backup-id> [--yes] [--accept-drift]

Strict offline data-only restore of an explicitly selected current-shape
backup written by backup.sh. The deployment must already be stopped; restore
never starts, stops, scales, or redeploys application services, never calls
deploy.sh or seed, and leaves the deployment down. Restores only the selected
databases, durable media data/, and auth signing keys, then records a
report-only reconciliation in the restore report. --accept-drift records
operator acknowledgement in the report; reconcile never gates restore.
USAGE
}

write_report() {
    local status="$1" failed_at="${2:-}" error="${3:-}"
    [[ -n "$REPORT_PATH" ]] || return 0
    state_write_restore_report "$REPORT_PATH" "$DEPLOYMENT_NAME" "compose" \
        "$BACKUP_ID" "${MANIFEST_DB_SERVICES[*]}" "$status" "$STARTED_AT" \
        "$failed_at" "$error" "$MEDIA_RECONCILE" "$REFS_RECONCILE" \
        "${key_entry_rel:-}" "$WRITING_RELEASE" "$ACCEPT_DRIFT" "$(state_utc_now)"
}

restore_fail() {
    RESTORE_ERROR="$1"
    fail "$1"
}

cleanup_restore() {
    if [[ -n "${key_decrypt_dir:-}" && -d "$key_decrypt_dir" ]]; then
        rm -rf "$key_decrypt_dir"
    fi
    if [[ "$POSTGRES_STARTED" == "true" ]]; then
        "${compose_cmd[@]}" stop postgres >/dev/null 2>&1 || true
        POSTGRES_STARTED=false
    fi
    if [[ -n "$REPORT_PATH" && "$RESTORE_REPORT_FINALIZED" != "true" ]]; then
        local message="${RESTORE_ERROR:-restore failed or interrupted; target marker retained for rerun}"
        write_report "failed" "$(state_utc_now)" "$message" >/dev/null 2>&1 || true
    fi
    lifecycle_lock_release
    popd >/dev/null 2>&1 || true
}
trap cleanup_restore EXIT

while [[ $# -gt 0 ]]; do
    case "$1" in
        --yes|-y) ASSUME_YES=true ;;
        --accept-drift) ACCEPT_DRIFT=true ;;
        --help|-h) usage; exit 0 ;;
        -*) fail "Unknown option: $1" ;;
        *)
            [[ -z "$BACKUP_FILE" ]] || fail "Only one backup manifest or ID may be given."
            BACKUP_FILE="$1"
            ;;
    esac
    shift
done

[[ -n "$BACKUP_FILE" ]] ||
    fail "restore.sh requires an explicitly selected backup manifest path or backup ID; implicit newest selection is not supported."

load_env .env

if [[ -z "${DEPLOYMENT_NAME:-}" ]]; then
    restore_domain="$(env_value .env DOMAIN || true)"
    [[ -n "$restore_domain" ]] || fail "DEPLOYMENT_NAME is not set and DOMAIN is missing."
    DEPLOYMENT_NAME="$(deployment_name "$(basename "$PROJECT_DIR")" "$restore_domain")" ||
        fail "Unable to derive DEPLOYMENT_NAME."
fi
export DEPLOYMENT_NAME

command -v docker >/dev/null 2>&1 || fail "Docker is not available."
docker info >/dev/null 2>&1 || fail "Docker daemon is not reachable."
docker compose version >/dev/null 2>&1 || fail "Docker Compose v2 plugin not found."

COMPOSE_FILE="${PROJECT_DIR}/docker-compose.yml"
ENV_FILE="${PROJECT_DIR}/.env"
[[ -f "$COMPOSE_FILE" ]] || fail "Missing ${COMPOSE_FILE}. Run bootstrap.sh first."
compose_cmd=(
    docker compose
    -p "$DEPLOYMENT_NAME"
    -f "$COMPOSE_FILE"
    --project-directory "$PROJECT_DIR"
)
if [[ -f "$ENV_FILE" ]]; then
    compose_cmd+=(--env-file "$ENV_FILE")
fi

STATE_DIR="${PROJECT_DIR}/.state"
state_prepare_dir "$STATE_DIR" || fail "Could not prepare state directory ${STATE_DIR}."
if ! lifecycle_lock_acquire "$STATE_DIR" "$DEPLOYMENT_NAME"; then
    fail "Another lifecycle operation is running for deployment '${DEPLOYMENT_NAME}' (lock: $(lifecycle_lock_path "$STATE_DIR" "$DEPLOYMENT_NAME"))."
fi

# Resolve the explicitly selected manifest path or backup ID.
if [[ "$BACKUP_FILE" != /* && "$BACKUP_FILE" != */* && -f "${BACKUP_DIR}/manifests/${BACKUP_FILE}.json" ]]; then
    BACKUP_FILE="${BACKUP_DIR}/manifests/${BACKUP_FILE}.json"
elif [[ "$BACKUP_FILE" != /* && "$BACKUP_FILE" != */* && -f "${ORIGINAL_DIR}/${BACKUP_FILE}" ]]; then
    BACKUP_FILE="${ORIGINAL_DIR}/${BACKUP_FILE}"
elif [[ "$BACKUP_FILE" != /* && "$BACKUP_FILE" == */* && -f "${ORIGINAL_DIR}/${BACKUP_FILE}" ]]; then
    BACKUP_FILE="${ORIGINAL_DIR}/${BACKUP_FILE}"
elif [[ -f "$BACKUP_FILE" ]]; then
    BACKUP_FILE="$(realpath -- "$BACKUP_FILE")"
fi
[[ -f "$BACKUP_FILE" ]] || fail "Backup manifest '${BACKUP_FILE}' not found."

# Strict current-shape manifest validation (unique inventory; duplicate-manifest
# pre-fix backups are unsupported, no normalizer).
backup_validate_manifest "$BACKUP_FILE" "$CATALOG" "compose" ||
    restore_fail "Restore refused: manifest validation failed."

BACKUP_ID="$(state_json_get "$BACKUP_FILE" backupId)"
CAPTURE_TIME="$(state_json_get "$BACKUP_FILE" captureTime)"
WRITING_RELEASE="$(state_json_get "$BACKUP_FILE" writingRelease)"
mapfile -t MANIFEST_DB_SERVICES < <(state_json_get "$BACKUP_FILE" serviceInventory)
SELECTED_SERVICES_NEWLINE="$(printf '%s\n' "${MANIFEST_DB_SERVICES[@]}")"
mapfile -t RELEASE_DIGEST_LINES < <(state_helper manifest-digests "$BACKUP_FILE")
(( ${#MANIFEST_DB_SERVICES[@]} > 0 )) || restore_fail "Manifest serviceInventory is empty."
(( ${#RELEASE_DIGEST_LINES[@]} > 0 )) || restore_fail "Manifest has no imageDigests entries."

MANIFEST_DIR="$(dirname -- "$BACKUP_FILE")"
if [[ "$MANIFEST_DIR" == */manifests ]]; then
    MANIFEST_BACKUP_ROOT="$(dirname -- "$MANIFEST_DIR")"
else
    MANIFEST_BACKUP_ROOT="$BACKUP_DIR"
fi
if [[ -f "${BACKUP_FILE}.sha256" ]]; then
    expected="$(head -n1 "${BACKUP_FILE}.sha256" | cut -d' ' -f1)"
    actual="$(sha256sum "$BACKUP_FILE" | cut -d' ' -f1)"
    [[ -n "$expected" && "$expected" == "$actual" ]] || restore_fail "Manifest checksum verification failed."
fi

# Verify every manifest artifact checksum/size and reject extra artifacts.
log "Verifying manifest artifacts for ${BACKUP_ID}..."
mapfile -t ARTIFACT_LINES < <(state_helper manifest-artifacts "$BACKUP_FILE")
(( ${#ARTIFACT_LINES[@]} > 0 )) || restore_fail "Manifest contains no verifiable artifact entries."
artifact_dir="${MANIFEST_BACKUP_ROOT}/artifacts/${BACKUP_ID}"
[[ -d "$artifact_dir" ]] || restore_fail "Missing backup artifact directory: ${artifact_dir}"
declare -A EXPECTED_ARTIFACT_SET=()
for line in "${ARTIFACT_LINES[@]}"; do
    IFS='|' read -r rel sha size <<<"$line"
    [[ -n "$rel" && "$sha" =~ ^[0-9a-f]{64}$ && "$size" =~ ^[0-9]+$ ]] ||
        restore_fail "Malformed manifest artifact entry: ${line}"
    EXPECTED_ARTIFACT_SET["$rel"]=1
    full_artifact="${artifact_dir}/${rel}"
    [[ -f "$full_artifact" ]] || restore_fail "Missing artifact: ${full_artifact}"
    actual_size="$(stat -c '%s' "$full_artifact")"
    [[ "$actual_size" == "$size" ]] || restore_fail "Artifact size mismatch for ${rel}: expected ${size}, got ${actual_size}."
    actual_sha="$(sha256sum "$full_artifact" | cut -d' ' -f1)"
    [[ "$actual_sha" == "$sha" ]] || restore_fail "Artifact checksum mismatch for ${rel}."
done
while IFS= read -r actual_rel; do
    [[ -n "$actual_rel" ]] || continue
    [[ -n "${EXPECTED_ARTIFACT_SET[$actual_rel]:-}" ]] ||
        restore_fail "Extra unlisted artifact in backup set: ${actual_rel}"
done < <(cd "$artifact_dir" && find . -type f | sed 's|^\./||' | LC_ALL=C sort)
log "All manifest artifact checksums verified."

# Running targets must be refused; restore never stops them.
running="$(docker ps --filter "label=com.web-deploy-env.deployment=${DEPLOYMENT_NAME}" --format '{{.Names}}')"
if [[ -n "$running" ]]; then
    restore_fail "Deployment '${DEPLOYMENT_NAME}' is running (${running//$'\n'/, }); stop it with ./down.sh before restoring."
fi

compose_services_output="$(compose_services "${compose_cmd[@]}")" ||
    restore_fail "Unable to read Compose services."
service_in_list postgres "$compose_services_output" || restore_fail "Compose model has no postgres service."
mapfile -t compose_service_list < <(printf '%s\n' "$compose_services_output" | sed '/^$/d')
mapfile -t present_db_services < <(backup_db_services "$CATALOG" "${compose_service_list[@]}") ||
    restore_fail "Unable to derive database-owning services from catalog."
if [[ "$(printf '%s\n' "${present_db_services[@]}")" != "$(printf '%s\n' "${MANIFEST_DB_SERVICES[@]}")" ]]; then
    restore_fail "Manifest serviceInventory (${MANIFEST_DB_SERVICES[*]}) does not match the current deployment selection (${present_db_services[*]})."
fi
log "Verified manifest service inventory matches deployment selection: ${MANIFEST_DB_SERVICES[*]}."

# Verify release/digest pairing against local images before touching targets.
declare -a local_image_digests=()
while IFS= read -r image_ref; do
    [[ -n "$image_ref" ]] || continue
    image_id="$(docker image inspect --format '{{.Id}}' "$image_ref" 2>/dev/null || true)"
    [[ -n "$image_id" ]] && local_image_digests+=("$image_id")
done < <("${compose_cmd[@]}" config --images 2>/dev/null || true)
for line in "${RELEASE_DIGEST_LINES[@]}"; do
    service="${line%% *}"
    digest="${line#* }"
    [[ -n "$service" && "$digest" =~ ^sha256:[0-9a-f]{64}$ ]] || continue
    found=false
    case "$service" in
        app|caddy|auth|media|message|speech)
            image_ref="${IMAGE_REGISTRY:-local}/${DEPLOYMENT_NAME}-${service}:latest"
            actual_id="$(docker image inspect --format '{{.Id}}' "$image_ref" 2>/dev/null || true)"
            [[ "$actual_id" == "$digest" ]] && found=true
            ;;
        tunnel)
            for actual_id in "${local_image_digests[@]}"; do
                if [[ "$actual_id" == "$digest" ]]; then
                    found=true
                    break
                fi
            done
            ;;
        *)
            restore_fail "Manifest contains unknown release image entry '${service}'."
            ;;
    esac
    [[ "$found" == true ]] ||
        restore_fail "Release pairing mismatch: local image for '${service}' does not match recorded digest ${digest}. Deploy/load the matching release before restore."
done
log "Verified release pairing: ${WRITING_RELEASE}; services: ${MANIFEST_DB_SERVICES[*]}."

# Key archive entry/era/KID verification and decryptability before touching data.
key_entry_path=""
if service_in_list auth "$SELECTED_SERVICES_NEWLINE"; then
    key_entry_rel="$(state_json_get "$BACKUP_FILE" keyArchiveEntry)"
    [[ -n "$key_entry_rel" ]] || restore_fail "Manifest has no key archive entry; auth DB and key archive are a required pair."
    key_entry_path="${MANIFEST_BACKUP_ROOT}/catalog/entries/${key_entry_rel}"
    [[ -f "$key_entry_path" ]] || restore_fail "Missing key archive catalog entry: ${key_entry_path}"
    key_entry_type="$(state_json_get "$key_entry_path" entryType)"
    case "$key_entry_type" in
        key-archive|key-operation) ;;
        *) restore_fail "Key archive catalog entry has invalid entryType '${key_entry_type}'." ;;
    esac
    key_artifact_info="$(state_helper artifact-info "$key_entry_path")" ||
        restore_fail "Key archive catalog entry lacks artifact path/checksum/size."
    IFS='|' read -r key_archive_rel expected_key_sha expected_key_size <<<"$key_artifact_info"
    [[ -n "$key_archive_rel" && "$key_archive_rel" != /* && "$key_archive_rel" != *..* ]] ||
        restore_fail "Key archive path is unsafe: ${key_archive_rel}"
    key_archive="${MANIFEST_BACKUP_ROOT}/${key_archive_rel}"
    [[ -f "$key_archive" ]] || restore_fail "Missing key archive: ${key_archive}"
    actual_key_size="$(stat -c '%s' "$key_archive")"
    [[ "$actual_key_size" == "$expected_key_size" ]] ||
        restore_fail "Key archive size mismatch: expected ${expected_key_size}, got ${actual_key_size}."
    actual_key_sha="$(sha256sum "$key_archive" | cut -d' ' -f1)"
    [[ "$expected_key_sha" == "$actual_key_sha" ]] || restore_fail "Key archive checksum mismatch."
    [[ -n "${AGE_IDENTITY_FILE:-}" && -f "$AGE_IDENTITY_FILE" ]] ||
        restore_fail "AGE_IDENTITY_FILE pointing to the offline age identity is required to restore auth keys."
    command -v age >/dev/null 2>&1 || restore_fail "age is required to decrypt the auth key archive."
    key_decrypt_dir="$(mktemp -d "${TMPDIR:-/tmp}/restore-keys.XXXXXX")"
    if ! age -d -i "$AGE_IDENTITY_FILE" "$key_archive" | tar -C "$key_decrypt_dir" -xzf -; then
        restore_fail "Could not decrypt auth key archive (wrong recipient identity or corrupt archive)."
    fi
    [[ -f "${key_decrypt_dir}/keys.json" && ! -L "${key_decrypt_dir}/keys.json" ]] ||
        restore_fail "Decrypted key archive has no regular keys.json."
    [[ ! -e "${key_decrypt_dir}/pending-operation.json" ]] ||
        restore_fail "Key archive illegally contains pending-operation.json."
    while IFS= read -r key_file; do
        [[ -n "$key_file" ]] || continue
        key_base="$(basename "$key_file")"
        case "$key_base" in
            keys.json|*.pem) [[ -f "$key_file" && ! -L "$key_file" ]] || restore_fail "Decrypted key archive contains an invalid entry: ${key_base}" ;;
            *) restore_fail "Key archive illegally contains unexpected file ${key_base}." ;;
        esac
    done < <(find "$key_decrypt_dir" -mindepth 1 -maxdepth 1 -print)
    mapfile -t EXPECTED_KEY_KIDS < <(state_json_get "$key_entry_path" kids)
    (( ${#EXPECTED_KEY_KIDS[@]} > 0 )) || restore_fail "Key archive catalog entry lists no KIDs."
    mapfile -t DECRYPTED_KEY_KIDS < <(state_helper keys-kids "${key_decrypt_dir}/keys.json")
    (( ${#DECRYPTED_KEY_KIDS[@]} > 0 )) || restore_fail "Decrypted keys.json has no KIDs."
    active_kid="$(state_helper keys-active-kid "${key_decrypt_dir}/keys.json")"
    [[ -n "$active_kid" ]] || restore_fail "Decrypted keys.json has no activeKid."
    grep -Fxq -- "$active_kid" <<<"$(printf '%s\n' "${DECRYPTED_KEY_KIDS[@]}")" ||
        restore_fail "Decrypted keys.json activeKid '${active_kid}' is not present in its keys."
    for expected_kid in "${EXPECTED_KEY_KIDS[@]}"; do
        grep -Fxq -- "$expected_kid" <<<"$(printf '%s\n' "${DECRYPTED_KEY_KIDS[@]}")" ||
            restore_fail "Decrypted key archive is missing captured KID '${expected_kid}'."
        [[ -f "${key_decrypt_dir}/${expected_kid}.pem" && ! -L "${key_decrypt_dir}/${expected_kid}.pem" ]] ||
            restore_fail "Decrypted key archive is missing private key file for KID '${expected_kid}'."
    done
    log "Key archive decrypted and KID era verified."
else
    key_entry_rel=""
fi

# Resolve selected media/auth host targets only for services in the backup.
HOST_MEDIA_RESOLVED=""
HOST_AUTH_RESOLVED=""
if service_in_list media "$SELECTED_SERVICES_NEWLINE"; then
    HOST_MEDIA_RESOLVED="$(validate_data_dir "$HOST_MEDIA_DATA_DIR" "$PROJECT_DIR" HOST_MEDIA_DATA_DIR)" ||
        restore_fail "Refusing to use HOST_MEDIA_DATA_DIR."
fi
if service_in_list auth "$SELECTED_SERVICES_NEWLINE"; then
    HOST_AUTH_RESOLVED="$(validate_data_dir "$HOST_AUTH_KEY_DIR" "$PROJECT_DIR" HOST_AUTH_KEY_DIR)" ||
        restore_fail "Refusing to use HOST_AUTH_KEY_DIR."
fi

[[ -f "${SCRIPT_DIR}/reconcile-refs.sh" ]] || restore_fail "Missing reconcile-refs helper."

if [[ "$ASSUME_YES" != true ]]; then
    printf 'Restore manifest %s (capture %s) into stopped deployment %s?\n' "$BACKUP_ID" "$CAPTURE_TIME" "$DEPLOYMENT_NAME"
    printf 'Targets (offline data-only): PostgreSQL databases %s, media data, auth keys selected by manifest\n' "${MANIFEST_DB_SERVICES[*]}"
    printf 'Continue? [y/N] '
    read -r reply || restore_fail "No confirmation received; use --yes to run non-interactively."
    [[ "$reply" =~ ^[Yy]$ ]] || { log "Aborted."; exit 1; }
fi

STARTED_AT="$(state_utc_now)"
REPORT_PATH="${STATE_DIR}/restore-report-${DEPLOYMENT_NAME}-${BACKUP_ID}.json"
write_report "in-progress" "" "" || restore_fail "Could not write restore report ${REPORT_PATH}."

# Target marker: rerun after an interrupted restore clears/replaces the same
# selected targets for the same manifest; a different manifest fails closed.
MARKER="${STATE_DIR}/restore-target.json"
if [[ -f "$MARKER" ]]; then
    marker_id="$(state_json_get "$MARKER" backupId 2>/dev/null || true)"
    [[ "$marker_id" == "$BACKUP_ID" ]] ||
        restore_fail "A restore marker for backup '${marker_id:-unknown}' already exists; finish that restore before restoring '${BACKUP_ID}'."
    log "Resuming interrupted restore of ${BACKUP_ID} from target marker."
else
    state_write_restore_target "$MARKER" "$BACKUP_ID" "$DEPLOYMENT_NAME" "$STARTED_AT" "$CAPTURE_TIME" ||
        restore_fail "Could not write restore target marker."
fi

# Provision only the PostgreSQL target temporarily; application services stay down.
log "Provisioning PostgreSQL target for offline data replacement..."
POSTGRES_STARTED=true
if ! "${compose_cmd[@]}" up -d --wait --wait-timeout 300 postgres; then
    restore_fail "PostgreSQL did not become healthy for offline restore."
fi

"${compose_cmd[@]}" exec -T postgres bash /docker-entrypoint-initdb.d/01-provision.sh >/dev/null ||
    restore_fail "initdb owner failed to provision current roles for fresh target."

for db in "${MANIFEST_DB_SERVICES[@]}"; do
    log "Resetting target logical database '${db}'..."
    "${compose_cmd[@]}" exec -T postgres psql -v ON_ERROR_STOP=1 -U "${POSTGRES_USER:-postgres}" -d postgres \
        -c "DROP DATABASE IF EXISTS \"${db}\" WITH (FORCE);" >/dev/null ||
        restore_fail "Failed to drop target database '${db}'."
done
"${compose_cmd[@]}" exec -T postgres bash /docker-entrypoint-initdb.d/01-provision.sh >/dev/null ||
    restore_fail "initdb owner failed to recreate selected target databases."

log "Restoring PostgreSQL databases..."
for db in "${MANIFEST_DB_SERVICES[@]}"; do
    dump_path="${MANIFEST_BACKUP_ROOT}/artifacts/${BACKUP_ID}/db/${db}.dump"
    [[ -f "$dump_path" ]] || restore_fail "Missing database dump for '${db}': ${dump_path}"
    role="$(state_helper db-role "$CATALOG" "$db")" ||
        restore_fail "Catalog has no role mapping for database '${db}'."
    "${compose_cmd[@]}" exec -T postgres pg_restore -U "${POSTGRES_USER:-postgres}" \
        --no-owner --role="$role" -d "$db" <"$dump_path" ||
        restore_fail "pg_restore failed for database '${db}'."
done

if service_in_list media "$SELECTED_SERVICES_NEWLINE"; then
    media_archive="${MANIFEST_BACKUP_ROOT}/artifacts/${BACKUP_ID}/media/data.tar.gz"
    [[ -f "$media_archive" ]] || restore_fail "Missing media durable data archive."
    log "Restoring durable media data/..."
    HOST_MEDIA_DATA_DIR="$HOST_MEDIA_RESOLVED"
    # Scratch is disposable and excluded from backups: clear old/changed tmp/ so
    # restored upload/transcode scratch cannot be mistaken for current state.
    rm -rf "${HOST_MEDIA_DATA_DIR}/data" "${HOST_MEDIA_DATA_DIR}/tmp"
    mkdir -p "${HOST_MEDIA_DATA_DIR}"
    tar -C "$HOST_MEDIA_DATA_DIR" -xzf "$media_archive" --no-same-owner ||
        restore_fail "Failed to extract media data archive."
    mkdir -p "${HOST_MEDIA_DATA_DIR}/data" "${HOST_MEDIA_DATA_DIR}/tmp"
    if chown -R 1000:1000 "${HOST_MEDIA_DATA_DIR}/data" "${HOST_MEDIA_DATA_DIR}/tmp" 2>/dev/null; then
        find "${HOST_MEDIA_DATA_DIR}/data" "${HOST_MEDIA_DATA_DIR}/tmp" -type d -exec chmod 770 {} +
        find "${HOST_MEDIA_DATA_DIR}/data" -type f -exec chmod 660 {} +
    else
        warn "Could not chown restored media data/scratch to 1000:1000; run host chown."
    fi
fi

if service_in_list auth "$SELECTED_SERVICES_NEWLINE"; then
    log "Restoring auth signing keys..."
    HOST_AUTH_KEY_DIR="$HOST_AUTH_RESOLVED"
    rm -rf "$HOST_AUTH_KEY_DIR"
    mkdir -p "$HOST_AUTH_KEY_DIR"
    cp -a "${key_decrypt_dir}/." "${HOST_AUTH_KEY_DIR}/"
    chmod 700 "$HOST_AUTH_KEY_DIR"
    find "$HOST_AUTH_KEY_DIR" -type f -exec chmod 600 {} +
    chown -R 1000:1000 "$HOST_AUTH_KEY_DIR" 2>/dev/null || warn "Could not chown auth key directory to 1000:1000."
fi

# Report-only reconciliation: recorded in the report; never gates restore or
# starts a deployment service.
MEDIA_RECONCILE="skipped"
if service_in_list media "$SELECTED_SERVICES_NEWLINE"; then
    log "Running report-only media reconcile..."
    if "${compose_cmd[@]}" run --rm --no-deps --entrypoint /app/server media reconcile --report >/dev/null 2>&1; then
        MEDIA_RECONCILE="clean"
    else
        MEDIA_RECONCILE="drift"
        warn "Media reconcile reported drift (report-only; recorded in ${REPORT_PATH})."
    fi
fi
REFS_RECONCILE="skipped"
if service_in_list auth "$SELECTED_SERVICES_NEWLINE"; then
    log "Running report-only cross-service reference reconciliation..."
    if bash "${SCRIPT_DIR}/reconcile-refs.sh" "${compose_cmd[@]}" >/dev/null 2>&1; then
        REFS_RECONCILE="clean"
    else
        REFS_RECONCILE="drift"
        warn "Cross-service reference reconciliation reported drift (report-only; recorded in ${REPORT_PATH})."
    fi
fi

# Leave the deployment down: stop the temporary PostgreSQL target and keep all
# application services stopped because they were never started.
if ! "${compose_cmd[@]}" stop postgres >/dev/null; then
    restore_fail "Could not stop PostgreSQL target after restore; deployment must remain down."
fi
POSTGRES_STARTED=false

write_report "complete" "" "" || restore_fail "Restore data replaced but writing final report failed."
RESTORE_REPORT_FINALIZED=true
rm -f "$MARKER"
success "Offline data-only restore complete for ${BACKUP_ID}."
info "Deployment remains down; report: ${REPORT_PATH}"
info "Start the stack separately with ./deploy.sh when ready."
