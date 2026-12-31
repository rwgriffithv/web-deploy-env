#!/usr/bin/env bash
#
# scripts/restore.sh
#
# Same-shape disaster recovery from a manifest written by backups from the
# current PostgreSQL/media/keys shape. Old SQLite archives are unsupported and
# never migrated. Restore requires the deployment to be stopped; it restores
# registry-equivalent local state (Compose has no registry), PostgreSQL,
# durable media data/, and the age-encrypted auth key archive as a required
# pair with the auth database, then runs report-only reconciliation.
#
set -euo pipefail
umask 077

SCRIPT_DIR="$(cd -- "$(dirname -- "$(readlink -f "${BASH_SOURCE[0]}")")" && pwd)"
SUBMODULE_DIR="$(cd -- "${SCRIPT_DIR}/.." && pwd)"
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

PROJECT_DIR="$(project_root "${BASH_SOURCE[0]}")"
ORIGINAL_DIR="$PWD"
pushd "$PROJECT_DIR" >/dev/null
trap 'popd >/dev/null 2>&1 || true' EXIT

load_env .env

BACKUP_DIR="${BACKUP_DIR:-./backups}"
HOST_MEDIA_DATA_DIR="${HOST_MEDIA_DATA_DIR:-./data/media}"
HOST_AUTH_KEY_DIR="${HOST_AUTH_KEY_DIR:-./data/auth-keys}"
ASSUME_YES=false
ACCEPT_DRIFT=false
BACKUP_FILE=""

usage() {
    cat <<'USAGE'
Usage: restore.sh [manifest-or-backup-id] [--yes] [--accept-drift]

Restores a current-shape backup written by backup.sh. With no argument, the
newest backups/manifests/full_*.json manifest is used. Requires the deployment
to be stopped and every artifact checksum to verify. Auth DB and matching
age-encrypted key archive are restored as a required pair. Non-empty
reconciliation reports require --accept-drift or interactive sign-off.
USAGE
}

while [[ $# -gt 0 ]]; do
    case "$1" in
        --yes|-y) ASSUME_YES=true ;;
        --accept-drift) ACCEPT_DRIFT=true ;;
        --help|-h) usage; exit 0 ;;
        -*) fail "Unknown option: $1" ;;
        *)
            [[ -n "$BACKUP_FILE" ]] && fail "Only one backup manifest or ID may be given."
            BACKUP_FILE="$1"
            ;;
    esac
    shift
done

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

# Resolve requested manifest path/backup id.
if [[ -z "$BACKUP_FILE" ]]; then
    shopt -s nullglob
    candidates=("${BACKUP_DIR}"/manifests/full_*.json)
    shopt -u nullglob
    (( ${#candidates[@]} > 0 )) || fail "No current-shape manifests found in ${BACKUP_DIR}/manifests."
    BACKUP_FILE="$(printf '%s\n' "${candidates[@]}" | LC_ALL=C sort | tail -n1)"
elif [[ "$BACKUP_FILE" != /* && "$BACKUP_FILE" != */* && -f "${BACKUP_DIR}/manifests/${BACKUP_FILE}.json" ]]; then
    BACKUP_FILE="${BACKUP_DIR}/manifests/${BACKUP_FILE}.json"
elif [[ "$BACKUP_FILE" != /* && -f "${ORIGINAL_DIR}/${BACKUP_FILE}" ]]; then
    BACKUP_FILE="${ORIGINAL_DIR}/${BACKUP_FILE}"
elif [[ -f "$BACKUP_FILE" ]]; then
    BACKUP_FILE="$(realpath -- "$BACKUP_FILE")"
fi
[[ -f "$BACKUP_FILE" ]] || fail "Backup manifest '$BACKUP_FILE' not found."

manifest_field() {
    local field="$1"
    sed -nE "s/.*\"${field}\"[[:space:]]*:[[:space:]]*\"?([^\",}]+)\"?.*/\1/p" "$BACKUP_FILE" | head -n1
}

BACKUP_ID="$(manifest_field backupId)"
[[ -n "$BACKUP_ID" && "$BACKUP_ID" == full_* ]] ||
    fail "File '${BACKUP_FILE}' is not a current-shape backup manifest (old SQLite archives are unsupported)."
WINDOW_ID="$(manifest_field windowId)"
CAPTURE_TIME="$(manifest_field captureTime)"
WRITING_RELEASE="$(manifest_field writingRelease)"
SCHEMA_INVENTORY="$(manifest_field schemaInventory)"
[[ -n "$WINDOW_ID" ]] || fail "Manifest is missing windowId."
[[ -n "$CAPTURE_TIME" ]] || fail "Manifest is missing captureTime."
[[ -n "$WRITING_RELEASE" ]] || fail "Manifest is missing writingRelease release pairing."
[[ -n "$SCHEMA_INVENTORY" ]] || fail "Manifest is missing schemaInventory."
manifest_array() {
    local field="$1"
    sed -nE "s/.*\"${field}\"[[:space:]]*:[[:space:]]*\\[([^]]*)\\].*/\\1/p" "$BACKUP_FILE" |
        grep -oE '"[a-z_]+"' | tr -d '"' | LC_ALL=C sort -u
}
manifest_image_digests() {
    sed -n '/"imageDigests"[[:space:]]*:[[:space:]]*{/,/}/p' "$BACKUP_FILE" |
        grep -oE '"[A-Za-z0-9_-]+"[[:space:]]*:[[:space:]]*"sha256:[0-9a-f]{64}"' |
        sed -E 's/^"([^"]+)"[[:space:]]*:[[:space:]]*"(sha256:[0-9a-f]{64})"$/\1 \2/'
}
mapfile -t MANIFEST_DB_SERVICES < <(manifest_array serviceInventory)
(( ${#MANIFEST_DB_SERVICES[@]} > 0 )) || fail "Manifest serviceInventory is empty or malformed."
mapfile -t MANIFEST_SCHEMA_SERVICES < <(manifest_array schemaInventory)
(( ${#MANIFEST_SCHEMA_SERVICES[@]} > 0 )) || fail "Manifest schemaInventory is empty or malformed."
[[ "$(printf '%s\n' "${MANIFEST_SCHEMA_SERVICES[@]}")" == "$(printf '%s\n' "${MANIFEST_DB_SERVICES[@]}")" ]] ||
    fail "Manifest schemaInventory (${MANIFEST_SCHEMA_SERVICES[*]}) does not match serviceInventory (${MANIFEST_DB_SERVICES[*]})."
mapfile -t MANIFEST_IMAGE_DIGESTS < <(manifest_image_digests)
(( ${#MANIFEST_IMAGE_DIGESTS[@]} > 0 )) ||
    fail "Manifest has no imageDigests entries for the recorded release pair."
MANIFEST_DIR="$(dirname -- "$BACKUP_FILE")"
# Manifest should live under BACKUP_DIR/manifests; artifact paths are relative
# to BACKUP_DIR.
if [[ "$MANIFEST_DIR" == */manifests ]]; then
    MANIFEST_BACKUP_ROOT="$(dirname -- "$MANIFEST_DIR")"
else
    MANIFEST_BACKUP_ROOT="$BACKUP_DIR"
fi

# Checksum the manifest itself when a sidecar checksum exists.
if [[ -f "${BACKUP_FILE}.sha256" ]]; then
    expected="$(head -n1 "${BACKUP_FILE}.sha256" | cut -d' ' -f1)"
    actual="$(sha256sum "$BACKUP_FILE" | cut -d' ' -f1)"
    [[ -n "$expected" && "$expected" == "$actual" ]] || fail "Manifest checksum verification failed."
fi

# Verify every artifact entry checksum/size listed in the manifest.
log "Verifying manifest artifacts for ${BACKUP_ID}..."
artifact_lines="$(grep -oE '\{"path":"[^"]+","sha256":"[0-9a-f]{64}","size":[0-9]+\}' "$BACKUP_FILE" || true)"
[[ -n "$artifact_lines" ]] || fail "Manifest contains no verifiable artifact entries."
while IFS= read -r line; do
    [[ -n "$line" ]] || continue
    path="$(sed -nE 's/.*"path":"([^"]+)".*/\1/p' <<<"$line")"
    sha="$(sed -nE 's/.*"sha256":"([0-9a-f]{64})".*/\1/p' <<<"$line")"
    size="$(sed -nE 's/.*"size":([0-9]+).*/\1/p' <<<"$line")"
    full_artifact="${MANIFEST_BACKUP_ROOT}/artifacts/${BACKUP_ID}/${path}"
    [[ -f "$full_artifact" ]] || fail "Missing artifact: ${full_artifact}"
    actual_size="$(stat -c '%s' "$full_artifact")"
    [[ "$actual_size" == "$size" ]] || fail "Artifact size mismatch for ${path}: expected ${size}, got ${actual_size}."
    actual_sha="$(sha256sum "$full_artifact" | cut -d' ' -f1)"
    [[ "$actual_sha" == "$sha" ]] || fail "Artifact checksum mismatch for ${path}."
done <<<"$artifact_lines"
log "All manifest artifact checksums verified."

# Verify deployment is stopped (no running containers with deployment label).
running="$(docker ps --filter "label=com.web-deploy-env.deployment=${DEPLOYMENT_NAME}" --format '{{.Names}}')"
if [[ -n "$running" ]]; then
    fail "Deployment '${DEPLOYMENT_NAME}' still has running containers: ${running//$'\n'/, }. Stop it first with ./down.sh."
fi
compose_services_output="$(compose_services "${compose_cmd[@]}")" ||
    fail "Unable to read Compose services."
service_in_list postgres "$compose_services_output" || fail "Compose model has no postgres service."

present_db_services=()
for svc in auth media message speech app; do
    if service_in_list "$svc" "$compose_services_output"; then
        present_db_services+=("$svc")
    fi
done
mapfile -t PRESENT_DB_SERVICES_SORTED < <(printf '%s\n' "${present_db_services[@]}" | LC_ALL=C sort -u)
if [[ "$(printf '%s\n' "${PRESENT_DB_SERVICES_SORTED[@]}")" != "$(printf '%s\n' "${MANIFEST_DB_SERVICES[@]}")" ]]; then
    fail "Backup service inventory (${MANIFEST_DB_SERVICES[*]}) does not match the current Compose service set (${present_db_services[*]})."
fi
log "Verified manifest service/schema inventory: ${MANIFEST_DB_SERVICES[*]}."

# Enforce the recorded release/digest pairing against local images before any
# target is touched. Compose tags are deterministic; tunnel is verified by
# digest presence among the local Compose image references.
local_image_digests=()
while IFS= read -r image_ref; do
    [[ -n "$image_ref" ]] || continue
    image_id="$(docker image inspect --format '{{.Id}}' "$image_ref" 2>/dev/null || true)"
    if [[ -n "$image_id" ]]; then
        local_image_digests+=("$image_id")
    fi
done < <("${compose_cmd[@]}" config --images 2>/dev/null || true)
for line in "${MANIFEST_IMAGE_DIGESTS[@]}"; do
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
                if [[ "$actual_id" == "$digest" ]]; then found=true; break; fi
            done
            ;;
        *)
            warn "Manifest contains an unknown release image entry '${service}'; refusing to ignore it."
            ;;
    esac
    [[ "$found" == true ]] ||
        fail "Release pairing mismatch: local image for '${service}' does not match recorded digest ${digest}. Deploy/load the matching release before restore."
done
log "Verified release pairing: ${WRITING_RELEASE}; services: ${MANIFEST_DB_SERVICES[*]}."

# Key archive entry must exist for auth.
key_entry_rel="$(manifest_field keyArchiveEntry)"
key_entry_path=""
if service_in_list auth "$compose_services_output"; then
    [[ -n "$key_entry_rel" ]] || fail "Manifest has no key archive entry; auth DB and key archive are a required pair."
    key_entry_path="${MANIFEST_BACKUP_ROOT}/catalog/entries/${key_entry_rel}"
    [[ -f "$key_entry_path" ]] || fail "Missing key archive catalog entry: ${key_entry_path}"
fi

# Resolve and verify the encrypted key archive before touching targets.
key_decrypt_dir=""
cleanup_restore_work() {
    [[ -n "${key_decrypt_dir:-}" && -d "$key_decrypt_dir" ]] && rm -rf "$key_decrypt_dir"
    popd >/dev/null 2>&1 || true
}
trap cleanup_restore_work EXIT
if [[ -n "$key_entry_path" ]]; then
    key_archive_rel="$(sed -nE 's/.*"path":"([^"]+)".*/\1/p' "$key_entry_path" | head -n1)"
    [[ -n "$key_archive_rel" ]] || fail "Key archive catalog entry lacks artifact path."
    key_archive="${MANIFEST_BACKUP_ROOT}/${key_archive_rel}"
    [[ -f "$key_archive" ]] || fail "Missing key archive: ${key_archive}"
    expected_key_sha="$(sed -nE 's/.*"sha256":"([0-9a-f]{64})".*/\1/p' "$key_entry_path" | head -n1)"
    actual_key_sha="$(sha256sum "$key_archive" | cut -d' ' -f1)"
    [[ "$expected_key_sha" == "$actual_key_sha" ]] || fail "Key archive checksum mismatch."
    [[ -n "${AGE_IDENTITY_FILE:-}" && -f "$AGE_IDENTITY_FILE" ]] ||
        fail "AGE_IDENTITY_FILE pointing to the offline age identity is required to restore auth keys."
    command -v age >/dev/null 2>&1 || fail "age is required to decrypt the auth key archive."
    key_decrypt_dir="$(mktemp -d "${TMPDIR:-/tmp}/restore-keys.XXXXXX")"
    if ! age -d -i "$AGE_IDENTITY_FILE" "$key_archive" | tar -C "$key_decrypt_dir" -xzf -; then
        fail "Could not decrypt auth key archive (wrong recipient identity or corrupt archive)."
    fi
    [[ -f "${key_decrypt_dir}/keys.json" && ! -L "${key_decrypt_dir}/keys.json" ]] ||
        fail "Decrypted key archive has no regular keys.json."
    [[ ! -e "${key_decrypt_dir}/pending-operation.json" ]] ||
        fail "Key archive illegally contains pending-operation.json."
    while IFS= read -r key_file; do
        [[ -n "$key_file" ]] || continue
        key_base="$(basename "$key_file")"
        case "$key_base" in
            keys.json|*.pem) [[ -f "$key_file" && ! -L "$key_file" ]] || fail "Decrypted key archive contains an invalid entry: ${key_base}" ;;
            *) fail "Key archive illegally contains unexpected file ${key_base}." ;;
        esac
    done < <(find "$key_decrypt_dir" -mindepth 1 -maxdepth 1 -print)
    log "Key archive decrypted and verified."
fi

[[ -f "${SCRIPT_DIR}/lib/reconcile-refs.sh" ]] || fail "Missing reconcile-refs helper."

# Resolve media/key targets and validate host paths.
if ! media_data_resolved="$(validate_data_dir "$HOST_MEDIA_DATA_DIR" "$PROJECT_DIR" HOST_MEDIA_DATA_DIR)"; then
    fail "Refusing to use HOST_MEDIA_DATA_DIR."
fi
HOST_MEDIA_DATA_DIR="$media_data_resolved"
if ! auth_key_resolved="$(validate_data_dir "$HOST_AUTH_KEY_DIR" "$PROJECT_DIR" HOST_AUTH_KEY_DIR)"; then
    fail "Refusing to use HOST_AUTH_KEY_DIR."
fi
HOST_AUTH_KEY_DIR="$auth_key_resolved"

if [[ "$ASSUME_YES" != true ]]; then
    printf 'Restore manifest %s (capture %s) into deployment %s?\n' "$BACKUP_ID" "$CAPTURE_TIME" "$DEPLOYMENT_NAME"
    printf 'Targets: PostgreSQL (all five logical DBs), media data %s/data, auth keys %s\n' "$HOST_MEDIA_DATA_DIR" "$HOST_AUTH_KEY_DIR"
    printf 'Continue? [y/N] '
    read -r reply || fail "No confirmation received; use --yes to run non-interactively."
    [[ "$reply" =~ ^[Yy]$ ]] || { log "Aborted."; exit 1; }
fi

# Target marker: rerun after an interrupted restore drops/recreates all five
# targets and restores the same manifest; a different manifest fails closed.
STATE_DIR="${PROJECT_DIR}/.state"
mkdir -p "$STATE_DIR"
chmod 700 "$STATE_DIR"
MARKER="${STATE_DIR}/restore-target.json"
if [[ -f "$MARKER" ]]; then
    marker_id="$(sed -nE 's/.*"backupId"[[:space:]]*:[[:space:]]*"([^"]+)".*/\1/p' "$MARKER" | head -n1)"
    [[ "$marker_id" == "$BACKUP_ID" ]] ||
        fail "A restore marker for backup '${marker_id}' already exists; finish that restore before restoring '${BACKUP_ID}'."
    log "Resuming interrupted restore of ${BACKUP_ID} from target marker."
else
    printf '{"backupId":"%s","manifest":"%s","startedAt":"%s"}\n' \
        "$BACKUP_ID" "$BACKUP_FILE" "$(date -u +%Y-%m-%dT%H:%M:%SZ)" >"$MARKER"
    chmod 600 "$MARKER"
fi

# Start PostgreSQL only and wait healthy.
log "Starting PostgreSQL for restore..."
"${compose_cmd[@]}" up -d --wait --wait-timeout 300 postgres ||
    fail "PostgreSQL did not become healthy."
"${compose_cmd[@]}" exec -T postgres bash /docker-entrypoint-initdb.d/01-provision.sh >/dev/null ||
    fail "initdb owner failed."

# Drop/recreate all five target databases; marker reruns are safe.
for db in auth media message speech app; do
    log "Resetting target logical database '${db}'..."
    "${compose_cmd[@]}" exec -T postgres psql -v ON_ERROR_STOP=1 -U "${POSTGRES_USER:-postgres}" -d postgres \
        -c "DROP DATABASE IF EXISTS \"${db}\" WITH (FORCE);" >/dev/null ||
        fail "Failed to drop target database '${db}'."
done
"${compose_cmd[@]}" exec -T postgres bash /docker-entrypoint-initdb.d/01-provision.sh >/dev/null ||
    fail "initdb owner failed to recreate target databases."

# Restore PostgreSQL dumps for the manifest's database service inventory.
log "Restoring PostgreSQL databases..."
for db in "${MANIFEST_DB_SERVICES[@]}"; do
    dump_path="${MANIFEST_BACKUP_ROOT}/artifacts/${BACKUP_ID}/db/${db}.dump"
    [[ -f "$dump_path" ]] || fail "Missing database dump for '${db}': ${dump_path}"
    role="${db}_app"
    "${compose_cmd[@]}" exec -T postgres pg_restore -U "${POSTGRES_USER:-postgres}" \
        --no-owner --role="$role" -d "$db" <"$dump_path" ||
        fail "pg_restore failed for database '${db}'."
done

# Restore durable media data/ only (never tmp/).
if service_in_list media "$compose_services_output"; then
    media_archive="${MANIFEST_BACKUP_ROOT}/artifacts/${BACKUP_ID}/media/data.tar.gz"
    [[ -f "$media_archive" ]] || fail "Missing media durable data archive."
    log "Restoring media durable data/..."
    rm -rf "${HOST_MEDIA_DATA_DIR}/data"
    mkdir -p "${HOST_MEDIA_DATA_DIR}"
    tar -C "$HOST_MEDIA_DATA_DIR" -xzf "$media_archive" --no-same-owner ||
        fail "Failed to extract media data archive."
    mkdir -p "${HOST_MEDIA_DATA_DIR}/data"
    if chown -R 1000:1000 "${HOST_MEDIA_DATA_DIR}/data" 2>/dev/null; then
        find "${HOST_MEDIA_DATA_DIR}/data" -type d -exec chmod 770 {} +
        find "${HOST_MEDIA_DATA_DIR}/data" -type f -exec chmod 660 {} +
    else
        warn "Could not chown restored media data to 1000:1000; run host chown."
    fi
    # Scratch is ephemeral; clear any in-flight tus state from before restore.
    mkdir -p "${HOST_MEDIA_DATA_DIR}/tmp/tus"
fi

# Restore auth keys as the required pair with the auth DB.
if service_in_list auth "$compose_services_output"; then
    log "Restoring auth signing keys..."
    rm -rf "${HOST_AUTH_KEY_DIR}"
    mkdir -p "${HOST_AUTH_KEY_DIR}"
    cp -a "${key_decrypt_dir}/." "${HOST_AUTH_KEY_DIR}/"
    chmod 700 "${HOST_AUTH_KEY_DIR}"
    find "${HOST_AUTH_KEY_DIR}" -type f -exec chmod 600 {} +
    chown -R 1000:1000 "${HOST_AUTH_KEY_DIR}" 2>/dev/null || warn "Could not chown auth key directory to 1000:1000."
fi

# Report-only reconciliation before exposing traffic. A non-empty report
# requires explicit sign-off (--accept-drift or interactive).
drift=false
if service_in_list media "$compose_services_output"; then
    log "Running media reconcile --report..."
    if ! "${compose_cmd[@]}" run --rm --no-deps --entrypoint /app/server media reconcile --report; then
        drift=true
        warn "Media reconcile reported drift."
    fi
fi
log "Running cross-service reference reconciliation report..."
if ! bash "${SCRIPT_DIR}/lib/reconcile-refs.sh" "${compose_cmd[@]}"; then
    drift=true
    warn "Cross-service reference reconciliation reported drift."
fi
if [[ "$drift" == true && "$ACCEPT_DRIFT" != true ]]; then
    if [[ "$ASSUME_YES" == true ]]; then
        fail "Reconciliation reported drift; rerun with --accept-drift after operator sign-off."
    fi
    printf 'Reconciliation reported drift. Type "accept drift" to record sign-off and continue: '
    read -r drift_reply || fail "No sign-off received; restore stopped before exposing traffic."
    [[ "$drift_reply" == "accept drift" ]] ||
        fail "Sign-off not accepted; restore stopped before exposing traffic."
    log "Operator accepted reconciliation drift; recording sign-off."
    printf '{"backupId":"%s","signedOffAt":"%s","driftAccepted":true}\n' \
        "$BACKUP_ID" "$(date -u +%Y-%m-%dT%H:%M:%SZ)" >"${STATE_DIR}/restore-signoff.json"
fi

# Start auth first, then the rest of the stack and wait healthy.
log "Starting services after restore..."
if service_in_list auth "$compose_services_output"; then
    "${compose_cmd[@]}" up -d --wait --wait-timeout 300 auth ||
        fail "Auth did not become healthy after restore."
fi
bash "${SUBMODULE_DIR}/scripts/deploy.sh" --skip-build >/dev/null ||
    fail "Deployment start/health check failed after restore; target marker retained for rerun."

rm -f "$MARKER"
log "Restore complete for ${BACKUP_ID}. Recorded release: $(manifest_field writingRelease)"
