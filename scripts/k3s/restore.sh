#!/usr/bin/env bash
#
# scripts/k3s/restore.sh
#
# Strict offline data-only restore for the K3s fleet (approved A13a). The
# target deployment must already be down and an explicitly selected existing
# backup manifest is required. Restore verifies manifest/inventory/artifacts,
# key-era/KID archive integrity, release/digest pairing, and target backup
# storage/repository placement before touching targets, then replaces only the
# active databases, durable media data/ (when media is selected), and auth keys
# under the shared lifecycle lock and target marker. Auth is core so the auth
# key archive is always restored. It never starts/stops/scales/redeploys
# application workloads, never calls deploy or seed, never checks public
# traffic, and leaves the deployment down. It does not touch the shared OCI
# registry. Report-only reconciliation results are recorded in the restore
# report and never gate restore or start services.
#
set -euo pipefail
umask 077

SCRIPT_DIR="$(cd -- "$(dirname -- "$(readlink -f "${BASH_SOURCE[0]}")")" && pwd)"
SUBMODULE_DIR="$(cd -- "${SCRIPT_DIR}/../.." && pwd)"
CATALOG="${SUBMODULE_DIR}/deploy/service-catalog.json"
ORIGINAL_DIR="$PWD"

# shellcheck source=lib/logging.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/logging.sh"
# shellcheck source=lib/project-root.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/env.sh"
# shellcheck source=lib/host-guard.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/host-guard.sh"
# shellcheck source=lib/k3s-config.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/k3s-config.sh"
# shellcheck source=lib/k3s-runtime.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/k3s-runtime.sh"
# shellcheck source=lib/k3s-idempotency.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/k3s-idempotency.sh"
# shellcheck source=lib/k3s-ops.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/k3s-ops.sh"
# shellcheck source=lib/backup-config.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/backup-config.sh"
# shellcheck source=lib/catalog.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/catalog.sh"
# shellcheck source=lib/state.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/state.sh"
# shellcheck source=lib/lifecycle-lock.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/lifecycle-lock.sh"
# shellcheck source=lib/backup-state.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/backup-state.sh"
# shellcheck source=lib/services.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/services.sh"

usage() {
    cat <<'USAGE'
Usage: k3s/restore.sh <manifest-or-backup-id> [options]

Options:
  --values FILE            Fleet values file (required for --drill)
  --target-time TIME       pgBackRest PITR target (ISO-8601 UTC); default is
                           the manifest coherent joint captureTime
  --yes                    Non-interactive confirmation of target overwrite
  --accept-drift           Record operator acknowledgement for PITR target >
                           manifest capture; reconcile itself is report-only
  --drill                  Isolated restore drill into a separate deployment
                           project directory with its own values/namespace and
                           no active backup timer
  -h, --help               Show this help

Restore is strictly offline data-only replacement: the target deployment must
already be down and an explicit existing manifest/backup ID is required.
Application workloads are never started, stopped, scaled, or redeployed, and
the deployment remains down after restore. Target identity/namespace is
recomputed from the current physical project directory and .env DOMAIN.
K3s backup data (pgBackRest repository plus backups/ artifacts/manifests/
catalog) must be present in target backup storage; a local manifest path alone
is not enough. Cross-mode Compose/K3s restore is unsupported.
USAGE
}

VALUES_ARG=""
TARGET_TIME_ARG=""
ASSUME_YES=false
ACCEPT_DRIFT=false
DRILL=false
BACKUP_ARG=""
while [[ $# -gt 0 ]]; do
    case "$1" in
        --values)
            [[ $# -ge 2 ]] || fail "--values requires a file path."
            VALUES_ARG="$2"
            shift
            ;;
        --target-time)
            [[ $# -ge 2 ]] || fail "--target-time requires an ISO-8601 timestamp."
            TARGET_TIME_ARG="$2"
            shift
            ;;
        --yes|-y) ASSUME_YES=true ;;
        --accept-drift) ACCEPT_DRIFT=true ;;
        --drill) DRILL=true ;;
        -h|--help) usage; exit 0 ;;
        -*) fail "Unknown option: $1" ;;
        *)
            [[ -z "$BACKUP_ARG" ]] || fail "Only one backup manifest or ID may be given."
            BACKUP_ARG="$1"
            ;;
    esac
    shift
done

[[ -n "$BACKUP_ARG" ]] ||
    fail "k3s/restore.sh requires an explicitly selected backup manifest path or backup ID; implicit newest selection is not supported."

# Recompute target identity and namespace from the physical project directory
# and effective .env DOMAIN. Removed/legacy namespace overrides are ignored.
k3s_runtime_init "$VALUES_ARG"
k3s_validate_lifecycle_declaration "$VALUES_FILE" "$PROJECT_DIR" "$SUBMODULE_DIR" "$CATALOG" ||
    fail "K3s declaration validation failed."
k3s_ops_require_values
k3s_ops_require_cluster_tools
require_host "K3s restore"
command -v sha256sum >/dev/null 2>&1 || fail "sha256sum is required."
command -v date >/dev/null 2>&1 || fail "date is required."
command -v python3 >/dev/null 2>&1 || fail "python3 is required."

RESTORE_REPORT_FINALIZED=false
RESTORE_ERROR=""
REPORT_PATH=""
STARTED_AT=""
MARKER=""
BACKUP_ID=""
WRITING_RELEASE=""
TARGET_TIME=""
RELEASE_DIGEST_LINES=()
MANIFEST_SERVICES=()
MANIFEST_ART_RELS=()
SELECTED_SERVICES=()
ACTIVE_SERVICES=()
ACTIVE_WORKLOADS=()
ACTIVE_IMAGES=()
DEPLOYMENT_DB_SERVICES=()
key_entry_path=""
key_entry_basename=""
key_artifact_rel=""
key_artifact_sha=""
key_artifact_size=""
KEY_ENTRY_FIELD=""
KEY_ARCHIVE_PATH=""
MEDIA_ACTIVE=false
MEDIA_RECONCILE="skipped"
REFS_RECONCILE="skipped"
PRIMARY_POD=""
SNAPSHOT_STANZA=""
RECOVERY_LABEL=""

write_report() {
    local status="$1" failed_at="${2:-}" error="${3:-}"
    [[ -n "$REPORT_PATH" ]] || return 0
    state_write_restore_report "$REPORT_PATH" "$NAMESPACE" "k3s" \
        "$BACKUP_ID" "${MANIFEST_SERVICES[*]}" "$status" "$STARTED_AT" \
        "$failed_at" "$error" "$MEDIA_RECONCILE" "$REFS_RECONCILE" \
        "${key_artifact_rel:-}" "$WRITING_RELEASE" "$ACCEPT_DRIFT" "$(state_utc_now)"
}

restore_fail() {
    RESTORE_ERROR="$1"
    fail "$1"
}

cleanup_restore() {
    if [[ -n "$REPORT_PATH" && "$RESTORE_REPORT_FINALIZED" != "true" ]]; then
        local message="${RESTORE_ERROR:-restore failed or interrupted; target marker retained for rerun}"
        write_report "failed" "$(state_utc_now)" "$message" >/dev/null 2>&1 || true
    fi
    lifecycle_lock_release
    popd >/dev/null 2>&1 || true
}
trap cleanup_restore EXIT

# ---------------------------------------------------------------------------
# Drill isolation guard: target must be a separate deployment project
# directory with no active backup timer, and explicit canonical host-local live
# context must identify the protected live deployment. Raw export roots/hosts
# may match live because derived deployment child paths differ.
# ---------------------------------------------------------------------------
if [[ "$DRILL" == true ]]; then
    [[ -n "$VALUES_ARG" ]] ||
        fail "--drill requires an explicit --values file for the isolated separate deployment target."
    [[ -n "${K3S_LIVE_PROJECT_DIR:-}" ]] ||
        fail "--drill requires K3S_LIVE_PROJECT_DIR (host-local live deployment project directory)."
    [[ -n "${K3S_LIVE_VALUES_FILE:-}" ]] ||
        fail "--drill requires K3S_LIVE_VALUES_FILE (host-local live deployment values file)."
    [[ "$BACKUP_PERIOD" == "off" ]] ||
        fail "--drill target must have no active backup timer: set BACKUP_PERIOD=off in ${ENV_FILE} (effective BACKUP_PERIOD=${BACKUP_PERIOD})."

    [[ -d "$K3S_LIVE_PROJECT_DIR" ]] ||
        fail "--drill live project directory is missing or unreadable: ${K3S_LIVE_PROJECT_DIR}"
    live_project="$(realpath -- "$K3S_LIVE_PROJECT_DIR")" ||
        fail "--drill live project directory cannot be canonicalized: ${K3S_LIVE_PROJECT_DIR}"
    live_values_arg="$K3S_LIVE_VALUES_FILE"
    if [[ "$live_values_arg" != /* ]]; then
        live_values_arg="${live_project}/${live_values_arg}"
    fi
    [[ -f "$live_values_arg" ]] ||
        fail "--drill live values file is missing or unreadable: ${live_values_arg}"
    live_values="$(realpath -- "$live_values_arg")" ||
        fail "--drill live values file cannot be canonicalized: ${live_values_arg}"
    live_env="${live_project}/.env"
    [[ -f "$live_env" && -r "$live_env" ]] ||
        fail "--drill live .env is missing or unreadable: ${live_env}"
    live_domain="$(env_value "$live_env" DOMAIN)" ||
        fail "--drill live .env must define a non-empty DOMAIN: ${live_env}"
    deployment_domain_require "$live_domain" || fail "--drill live .env DOMAIN is invalid: ${live_env}"
    live_basename="$(deployment_project_basename "$live_project")" ||
        fail "--drill could not resolve live project basename."
    live_deployment_name="$(deployment_name "$live_basename" "$live_domain")" ||
        fail "--drill could not derive live deployment name."
    live_resource_name="$(deployment_k8s_resource_name "$live_deployment_name")" ||
        fail "--drill could not derive live namespace name."
    live_identity_digest="$(deployment_identity_digest "$live_basename" "$live_domain")" ||
        fail "--drill could not derive live identity digest."

    target_project="$(realpath -- "$PROJECT_DIR")" ||
        fail "Target project directory cannot be canonicalized: ${PROJECT_DIR}"
    target_values="$(realpath -- "$VALUES_FILE")" ||
        fail "Target values file cannot be canonicalized: ${VALUES_FILE}"

    [[ "$target_project" != "$live_project" ]] ||
        fail "--drill target project directory must differ from live project directory (${live_project})."
    [[ "$target_values" != "$live_values" ]] ||
        fail "--drill target values file must differ from live values file (${live_values})."
    [[ "$NAMESPACE" != "$live_resource_name" ]] ||
        fail "--drill target namespace ${NAMESPACE} must differ from live namespace ${live_resource_name}."
    [[ "$DEPLOYMENT_IDENTITY_DIGEST" != "$live_identity_digest" ]] ||
        fail "--drill target deployment identity ${DEPLOYMENT_IDENTITY_DIGEST} must differ from live identity ${live_identity_digest}."

    k3s_validate_values_shape "$live_values" "$CATALOG" || fail "--drill live values file is invalid: ${live_values}"
    mapfile -t live_selection < <(k3s_composition_services "$live_values")
    catalog_validate_selection "$CATALOG" "${live_selection[@]}" ||
        fail "--drill live composition.services is invalid: ${live_values}"
    live_media_active=false
    if printf '%s\n' "${live_selection[@]:-}" | grep -Fxq media; then
        live_media_active=true
    fi
    live_backup_root="$(k3s_host_path "$live_values" backupExport)"
    live_auth_root="$(k3s_host_path "$live_values" authKeys)"
    [[ -n "$live_backup_root" && "$live_backup_root" == /* ]] ||
        fail "--drill live hostPaths.backupExport must be an absolute path in ${live_values}."
    [[ -n "$live_auth_root" && "$live_auth_root" == /* ]] ||
        fail "--drill live hostPaths.authKeys must be an absolute path in ${live_values}."
    live_backup_dir="$(realpath -m -- "${live_backup_root%/}/${live_resource_name}")"
    live_auth_dir="$(realpath -m -- "${live_auth_root%/}/${live_resource_name}")"
    target_backup_dir="$(realpath -m -- "$BACKUP_EXPORT_DIR")"
    target_auth_dir="$(realpath -m -- "$HOST_AUTH_KEY_DIR")"
    [[ "$target_backup_dir" != "$live_backup_dir" ]] ||
        fail "--drill target backup deployment path must differ from live path (${live_backup_dir})."
    [[ "$target_auth_dir" != "$live_auth_dir" ]] ||
        fail "--drill target auth-key deployment path must differ from live path (${live_auth_dir})."
    target_media_active=false
    if printf '%s\n' "${SELECTED_SERVICES[@]:-}" | grep -Fxq media; then
        target_media_active=true
    fi
    if [[ "$live_media_active" == true && "$target_media_active" == true ]]; then
        live_media_root="$(k3s_host_path "$live_values" mediaExport)"
        [[ -n "$live_media_root" && "$live_media_root" == /* ]] ||
            fail "--drill live hostPaths.mediaExport must be an absolute path when media is selected in ${live_values}."
        live_media_dir="$(realpath -m -- "${live_media_root%/}/${live_resource_name}")"
        target_media_dir="$(realpath -m -- "$MEDIA_EXPORT_DIR")"
        [[ "$target_media_dir" != "$live_media_dir" ]] ||
            fail "--drill target media deployment path must differ from live path (${live_media_dir})."
    fi
    warn "Drill mode: target deployment namespace ${NAMESPACE} at ${target_project}; live deployment ${live_resource_name} at ${live_project} is protected."
fi

[[ -n "$BACKUP_HOST" ]] || fail "nfs-backup-export is not resolved from ${VALUES_FILE}."
[[ -n "$AUTH_KEY_HOST" ]] || fail "auth-key-host is not resolved from ${VALUES_FILE}."
[[ -n "$HOST_AUTH_KEY_DIR" ]] || fail "hostPaths.authKeys is missing in ${VALUES_FILE}."
[[ -n "$BACKUP_EXPORT_DIR" ]] || fail "hostPaths.backupExport is missing in ${VALUES_FILE}."
if [[ "$MEDIA_ACTIVE" == true ]]; then
    [[ -n "$MEDIA_HOST" ]] || fail "nfs-media-export is not resolved from ${VALUES_FILE}."
    [[ -n "$MEDIA_EXPORT_DIR" ]] || fail "hostPaths.mediaExport is missing in ${VALUES_FILE}."
fi

BACKUP_REL_ROOT="${K3S_BACKUP_REL_ROOT:-backups}"
if [[ -z "$BACKUP_REL_ROOT" || "$BACKUP_REL_ROOT" == /* || "$BACKUP_REL_ROOT" == *..* ||
      ! "$BACKUP_REL_ROOT" =~ ^[A-Za-z0-9._/-]+$ ]]; then
    fail "K3S_BACKUP_REL_ROOT must be a safe relative path (got '${BACKUP_REL_ROOT}')."
fi
BACKUP_DIR="${BACKUP_DIR:-${PROJECT_DIR}/backups}"

# ---------------------------------------------------------------------------
# Shared per-deployment lifecycle lock serializes deploy/backup/restore.
# ---------------------------------------------------------------------------
if ! lifecycle_lock_acquire "$STATE_DIR" "$NAMESPACE"; then
    fail "Another lifecycle operation is running for namespace '${NAMESPACE}' (lock: $(lifecycle_lock_path "$STATE_DIR" "$NAMESPACE"))."
fi

# Verify-only bootstrap prerequisites (namespace/PV/bootstrap stamp/expected
# object key sets/active deployment dirs/lock). No creation or repair.
k3s_ops_verify_bootstrap_prereqs ||
    restore_fail "Target bootstrap state verification failed; run k3s/bootstrap.sh and ensure the target deployment is provisioned and stopped before restoring."

# ---------------------------------------------------------------------------
# Resolve and strictly validate the explicitly selected manifest.
# ---------------------------------------------------------------------------
if [[ "$BACKUP_ARG" != /* && "$BACKUP_ARG" != */* && -f "${BACKUP_DIR}/manifests/${BACKUP_ARG}.json" ]]; then
    BACKUP_FILE="${BACKUP_DIR}/manifests/${BACKUP_ARG}.json"
elif [[ "$BACKUP_ARG" != /* && -f "${ORIGINAL_DIR}/${BACKUP_ARG}" ]]; then
    BACKUP_FILE="$(realpath -- "${ORIGINAL_DIR}/${BACKUP_ARG}")"
elif [[ -f "$BACKUP_ARG" ]]; then
    BACKUP_FILE="$(realpath -- "$BACKUP_ARG")"
else
    restore_fail "Backup manifest '${BACKUP_ARG}' not found locally (copy it from the backup export manifests/ directory)."
fi
[[ -f "$BACKUP_FILE" ]] || restore_fail "Backup manifest not found: ${BACKUP_FILE}"

backup_validate_manifest "$BACKUP_FILE" "$CATALOG" "k3s" ||
    restore_fail "Restore refused: manifest validation failed."

BACKUP_ID="$(state_json_get "$BACKUP_FILE" backupId)"
CAPTURE_TIME="$(state_json_get "$BACKUP_FILE" captureTime)"
WRITING_RELEASE="$(state_json_get "$BACKUP_FILE" writingRelease)"
KEY_ENTRY_FIELD="$(state_json_get "$BACKUP_FILE" keyArchiveEntry)"
snapshot_json="$(state_json_get "$BACKUP_FILE" databaseSnapshot)"
SNAPSHOT_STANZA="$(python3 -c 'import json,sys; print(json.load(sys.stdin).get("stanza",""))' <<<"$snapshot_json")"
RECOVERY_LABEL="$(python3 -c 'import json,sys; print(json.load(sys.stdin).get("recoveryLabel",""))' <<<"$snapshot_json")"
[[ -n "$SNAPSHOT_STANZA" && -n "$RECOVERY_LABEL" ]] ||
    restore_fail "Manifest databaseSnapshot is missing stanza/recoveryLabel."
mapfile -t MANIFEST_SERVICES < <(state_json_get "$BACKUP_FILE" serviceInventory)

# Validate target composition selection (empty optional is valid core-only).
mapfile -t SELECTED_SERVICES < <(k3s_composition_services "$VALUES_FILE")
catalog_validate_selection "$CATALOG" "${SELECTED_SERVICES[@]}" ||
    restore_fail "composition.services in ${VALUES_FILE} is invalid."
if printf '%s\n' "${SELECTED_SERVICES[@]:-}" | grep -Fxq media; then
    MEDIA_ACTIVE=true
fi
mapfile -t ACTIVE_SERVICES < <(catalog_active_services "$CATALOG" "${SELECTED_SERVICES[@]}") ||
    restore_fail "Unable to derive active services from catalog."
mapfile -t DEPLOYMENT_DB_SERVICES < <(catalog_active_db_services "$CATALOG" "${SELECTED_SERVICES[@]}") ||
    restore_fail "Unable to derive target active database inventory from catalog."
(( ${#DEPLOYMENT_DB_SERVICES[@]} > 0 )) ||
    restore_fail "No active database-owning services resolved for ${VALUES_FILE}."

if [[ "${MANIFEST_SERVICES[*]}" != "${DEPLOYMENT_DB_SERVICES[*]}" ]]; then
    restore_fail "Manifest serviceInventory (${MANIFEST_SERVICES[*]}) does not match target active database inventory (${DEPLOYMENT_DB_SERVICES[*]}): expected [${DEPLOYMENT_DB_SERVICES[*]}] actual [${MANIFEST_SERVICES[*]}]; different-selection restore is refused."
fi

# Active application workloads (long-running platform/app services) derived
# from catalog metadata; auth is core and always present.
for svc in "${ACTIVE_SERVICES[@]}"; do
    local_workload="$(catalog_service_field "$CATALOG" "$svc" workload 2>/dev/null || true)"
    local_chart="$(catalog_service_field "$CATALOG" "$svc" chart 2>/dev/null || true)"
    case "$local_chart" in
        platform|app) ;;
        *) continue ;;
    esac
    [[ "$local_workload" == "long-running" ]] || continue
    ACTIVE_WORKLOADS+=("$svc")
done
(( ${#ACTIVE_WORKLOADS[@]} > 0 )) ||
    restore_fail "Unable to derive active application workloads from catalog."

# Refuse running or multi-replica application targets before touching anything.
workload_selector="$(printf '%s,' "${ACTIVE_WORKLOADS[@]}")"
workload_selector="${workload_selector%,}"
running_workloads="$("$KUBECTL_BIN" -n "$NAMESPACE" get pods \
    -l "app.kubernetes.io/name in (${workload_selector})" \
    --field-selector=status.phase=Running -o name 2>/dev/null || true)"
if [[ -n "$running_workloads" ]]; then
    restore_fail "Target namespace ${NAMESPACE} has running application workloads (${running_workloads//$'\n'/, }); stop the deployment before restoring."
fi
active_workload_regex="^($(IFS='|'; printf '%s' "${ACTIVE_WORKLOADS[*]}"))$"
active_deployments="$("$KUBECTL_BIN" -n "$NAMESPACE" get deployments \
    -o jsonpath='{range .items[*]}{.metadata.name}{" "}{.spec.replicas}{"\n"}{end}' 2>/dev/null |
    awk -v re="$active_workload_regex" '$1 ~ re && ($2 + 0) > 0 { print $1 "=" $2 }' || true)"
if [[ -n "$active_deployments" ]]; then
    restore_fail "Target namespace ${NAMESPACE} has running/multi-replica application deployments (${active_deployments//$'\n'/, }); deployment must already be down and multi-replica restore is refused."
fi

MANIFEST_DIR="$(dirname -- "$BACKUP_FILE")"
if [[ "$MANIFEST_DIR" == */manifests ]]; then
    MANIFEST_ROOT="$(dirname -- "$MANIFEST_DIR")"
else
    MANIFEST_ROOT="$BACKUP_DIR"
fi
MANIFEST_SHA="$(sha256sum "$BACKUP_FILE" | cut -d' ' -f1)"
if [[ -f "${BACKUP_FILE}.sha256" ]]; then
    expected="$(head -n1 "${BACKUP_FILE}.sha256" | cut -d' ' -f1)"
    [[ -n "$expected" && "$expected" == "$MANIFEST_SHA" ]] || restore_fail "Manifest checksum verification failed."
fi

# Target time selection and PITR guard.
TARGET_TIME="${TARGET_TIME_ARG:-$CAPTURE_TIME}"
[[ -n "$TARGET_TIME" ]] || restore_fail "Target time is empty."
target_epoch="$(date -u -d "$TARGET_TIME" +%s 2>/dev/null || true)"
capture_epoch="$(date -u -d "$CAPTURE_TIME" +%s 2>/dev/null || true)"
[[ "$target_epoch" =~ ^[0-9]+$ && "$capture_epoch" =~ ^[0-9]+$ ]] ||
    restore_fail "Invalid restore target time '${TARGET_TIME}' (ISO-8601 expected)."
if (( target_epoch < capture_epoch )); then
    restore_fail "PITR target ${TARGET_TIME} is before manifest capture ${CAPTURE_TIME}; choose a manifest with captureTime <= target."
fi
if (( target_epoch > capture_epoch )) && [[ "$ACCEPT_DRIFT" != true ]]; then
    restore_fail "PITR target ${TARGET_TIME} is after the media/key capture ${CAPTURE_TIME}; rerun with --accept-drift after operator sign-off (missing media/keys for T > C)."
fi

# Release/digest pairing from the target's active catalog images before any
# target is touched.
mapfile -t RELEASE_DIGEST_LINES < <(state_helper manifest-digests "$BACKUP_FILE")
(( ${#RELEASE_DIGEST_LINES[@]} > 0 )) || restore_fail "Manifest has no imageDigests entries for the recorded release pair."
mapfile -t ACTIVE_IMAGES < <(k3s_required_images "$VALUES_FILE") ||
    restore_fail "Unable to resolve active catalog images for ${VALUES_FILE}."
(( ${#ACTIVE_IMAGES[@]} > 0 )) || restore_fail "No active catalog images resolved for ${VALUES_FILE}."
declare -A MANIFEST_DIGESTS=()
for line in "${RELEASE_DIGEST_LINES[@]}"; do
    svc="${line%% *}"
    MANIFEST_DIGESTS["$svc"]="${line#* }"
done
declare -A ACTIVE_IMAGE_SEEN=()
for svc in "${ACTIVE_IMAGES[@]}"; do
    [[ -n "${ACTIVE_IMAGE_SEEN[$svc]:-}" ]] && continue
    ACTIVE_IMAGE_SEEN["$svc"]=1
    [[ -n "${MANIFEST_DIGESTS[$svc]:-}" ]] ||
        restore_fail "Manifest imageDigests is missing active catalog image '${svc}'; release pairing failed."
    want="${MANIFEST_DIGESTS[$svc]}"
    have="$(k3s_ops_image_digest "$svc" 2>/dev/null || true)"
    [[ -n "$have" ]] ||
        restore_fail "No recorded current image digest for ${svc}; run k3s/deploy.sh with the manifest's release digests before restoring."
    [[ "$have" == "$want" ]] ||
        restore_fail "Current recorded ${svc} digest ${have} does not match manifest release digest ${want}; redeploy/roll back Helm to the recorded release before restore."
done
if (( ${#MANIFEST_DIGESTS[@]} != ${#ACTIVE_IMAGE_SEEN[@]} )); then
    restore_fail "Manifest imageDigests keys do not match the target active catalog images; release pairing failed."
fi
log "Verified release pairing: ${WRITING_RELEASE} (${#ACTIVE_IMAGE_SEEN[@]} active images)."

# Deterministic key archive selection and KID validation before touching data.
# Auth is core, so the key archive is always selected/verified/restored.
shopt -s nullglob
catalog_entries=("${MANIFEST_ROOT}/catalog/entries"/*.json)
shopt -u nullglob
(( ${#catalog_entries[@]} > 0 )) ||
    restore_fail "No key catalog entries found under ${MANIFEST_ROOT}/catalog/entries."
EXPECTED_KIDS=()
best_key_epoch=-1
for entry in "${catalog_entries[@]}"; do
    [[ -f "$entry" ]] || continue
    etype="$(state_json_get "$entry" entryType 2>/dev/null || true)"
    case "$etype" in key-archive|key-operation) ;; *) continue ;; esac
    ct="$(state_json_get "$entry" captureTime 2>/dev/null || true)"
    ce="$(date -u -d "$ct" +%s 2>/dev/null || true)"
    [[ "$ce" =~ ^[0-9]+$ ]] || continue
    if (( ce <= target_epoch && ce > best_key_epoch )); then
        best_key_epoch="$ce"
        key_entry_path="$entry"
    fi
done
[[ -n "$key_entry_path" ]] ||
    restore_fail "No key archive catalog entry with captureTime <= target ${TARGET_TIME}."
key_entry_basename="$(basename -- "$key_entry_path")"
key_artifact_info="$(state_helper artifact-info "$key_entry_path")" ||
    restore_fail "Key catalog entry is missing artifact path/checksum/size."
IFS='|' read -r key_artifact_rel key_artifact_sha key_artifact_size <<<"$key_artifact_info"
[[ -n "$key_artifact_rel" && "$key_artifact_rel" != /* && "$key_artifact_rel" != *..* ]] ||
    restore_fail "Key archive path '${key_artifact_rel}' is unsafe."
[[ "$key_artifact_sha" =~ ^[0-9a-f]{64}$ && "$key_artifact_size" =~ ^[0-9]+$ ]] ||
    restore_fail "Key catalog entry artifact checksum/size is malformed."
mapfile -t EXPECTED_KIDS < <(state_json_get "$key_entry_path" kids)
(( ${#EXPECTED_KIDS[@]} > 0 )) || restore_fail "Selected key catalog entry has no KIDs."
for kid in "${EXPECTED_KIDS[@]}"; do
    [[ "$kid" =~ ^[A-Za-z0-9_-]+$ ]] || restore_fail "Key catalog entry contains an invalid KID: ${kid}"
done
KEY_ARCHIVE_PATH="/backup/${BACKUP_REL_ROOT}/${key_artifact_rel}"

# Parse manifest artifacts and enforce exact active artifact contract.
mapfile -t ART_LINES < <(state_helper manifest-artifacts "$BACKUP_FILE")
(( ${#ART_LINES[@]} > 0 )) || restore_fail "Manifest contains no verifiable artifact entries."
declare -a ART_RELS=()
declare -a ART_SHAS=()
declare -a ART_SIZES=()
for line in "${ART_LINES[@]}"; do
    IFS='|' read -r rel sha size <<<"$line"
    [[ -n "$rel" && "$sha" =~ ^[0-9a-f]{64}$ && "$size" =~ ^[0-9]+$ ]] ||
        restore_fail "Malformed artifact entry in manifest: ${line}"
    ART_RELS+=("$rel")
    ART_SHAS+=("$sha")
    ART_SIZES+=("$size")
    MANIFEST_ART_RELS+=("$rel")
done
log "Manifest ${BACKUP_ID} capture=${CAPTURE_TIME} target=${TARGET_TIME} release=${WRITING_RELEASE} (${#ACTIVE_IMAGE_SEEN[@]} images, ${#MANIFEST_SERVICES[@]} db services)."

# ---------------------------------------------------------------------------
# One complete pre-drop gate: target placement, artifact checksums, key
# archive integrity/KIDs, pgBackRest repository presence/path parity, and
# bootstrap-owned initdb roles. Nothing below may mutate targets until all
# checks pass and the operator confirms.
# ---------------------------------------------------------------------------
HELPER_NODE="${K3S_HELPER_NODE:-$BACKUP_TIMER_HOST}"
[[ -n "$HELPER_NODE" ]] || HELPER_NODE="$(k3s_host_with_role "$VALUES_FILE" k3s-control-plane | head -n1)"
[[ -n "$HELPER_NODE" ]] || restore_fail "Could not resolve a cluster node for restore helper Jobs."
BACKUP_HELPER_NODE="$HELPER_NODE"
MEDIA_HELPER_NODE=""
if [[ "$MEDIA_ACTIVE" == true ]]; then
    MEDIA_HELPER_NODE="$(k3s_host_with_role "$VALUES_FILE" nfs-media-export || true)"
    [[ -n "$MEDIA_HELPER_NODE" ]] || MEDIA_HELPER_NODE="$HELPER_NODE"
fi

k3s_ops_image_ref opsTools >/dev/null ||
    restore_fail "Resolve/build the ops-tools image digest before restoring (k3s/deploy.sh)."
k3s_ops_image_ref postgresInitdb >/dev/null ||
    restore_fail "Resolve/build the postgres-initdb image digest before restoring (k3s/deploy.sh)."
if [[ "$MEDIA_ACTIVE" == true ]]; then
    k3s_ops_image_ref media >/dev/null ||
        restore_fail "Resolve/build the media image digest before restoring (k3s/deploy.sh)."
fi

mkdir -p "${STATE_DIR}/k3s/jobs"
chmod 700 "${STATE_DIR}/k3s" "${STATE_DIR}/k3s/jobs"

preflight_command="set -eu"
preflight_command+="; root='/backup/${BACKUP_REL_ROOT}'"
# Target backup storage manifest/catalog placement parity.
preflight_command+="; test -f \"\$root/manifests/${BACKUP_ID}.json\"; test ! -L \"\$root/manifests/${BACKUP_ID}.json\""
preflight_command+="; test \"\$(sha256sum \"\$root/manifests/${BACKUP_ID}.json\" | cut -d' ' -f1)\" = '${MANIFEST_SHA}'"
preflight_command+="; test -f \"\$root/catalog/entries/full-${BACKUP_ID}.json\"; test ! -L \"\$root/catalog/entries/full-${BACKUP_ID}.json\""
preflight_command+="; grep -Fq '\"backupId\":\"${BACKUP_ID}\"' \"\$root/catalog/entries/full-${BACKUP_ID}.json\""
preflight_command+="; grep -Fq '\"manifest\":\"manifests/${BACKUP_ID}.json\"' \"\$root/catalog/entries/full-${BACKUP_ID}.json\""
preflight_command+="; test -f \"\$root/catalog/entries/${KEY_ENTRY_FIELD}\"; test ! -L \"\$root/catalog/entries/${KEY_ENTRY_FIELD}\""
key_entry_sha="$(sha256sum "$key_entry_path" | cut -d' ' -f1)"
preflight_command+="; test -f \"\$root/catalog/entries/${key_entry_basename}\"; test ! -L \"\$root/catalog/entries/${key_entry_basename}\""
preflight_command+="; test \"\$(sha256sum \"\$root/catalog/entries/${key_entry_basename}\" | cut -d' ' -f1)\" = '${key_entry_sha}'"

declare -A ARTIFACT_CHECK_SEEN=()
add_artifact_check_abs() {
    local abs_path="$1" sha="$2" size="$3"
    [[ -z "${ARTIFACT_CHECK_SEEN[$abs_path]:-}" ]] || return 0
    ARTIFACT_CHECK_SEEN["$abs_path"]=1
    # shellcheck disable=SC2016 # command is expanded inside the helper Job
    preflight_command+="; test -f '${abs_path}'; test ! -L '${abs_path}'; test \$(stat -c '%s' '${abs_path}') = '${size}'; test \$(sha256sum '${abs_path}' | cut -d' ' -f1) = '${sha}'"
}
for i in "${!ART_RELS[@]}"; do
    add_artifact_check_abs "/backup/${BACKUP_REL_ROOT}/artifacts/${BACKUP_ID}/${ART_RELS[$i]}" \
        "${ART_SHAS[$i]}" "${ART_SIZES[$i]}"
done
add_artifact_check_abs "$KEY_ARCHIVE_PATH" "$key_artifact_sha" "$key_artifact_size"

# Exact artifact directory set (no missing, extra, or symlinked files).
sorted_artifacts="$(printf '%s\n' "${MANIFEST_ART_RELS[@]}" | LC_ALL=C sort | paste -sd '|' -)"
preflight_command+="; test -z \"\$(find \"\$root/artifacts/${BACKUP_ID}\" -type l -print -quit)\""
preflight_command+="; actual_artifacts=\"\$(find \"\$root/artifacts/${BACKUP_ID}\" -type f | sed \"s|^\$root/artifacts/${BACKUP_ID}/||\" | LC_ALL=C sort | paste -sd '|' -)\""
preflight_command+="; test \"\$actual_artifacts\" = '${sorted_artifacts}'"
preflight_command+="; echo PLACEMENT_VERIFIED=1"

log "Verifying target backup storage placement and artifact checksums..."
pre_job="$(k3s_ops_job_name "restore-verify")"
pre_manifest="${STATE_DIR}/k3s/jobs/${pre_job}.yaml"
# shellcheck disable=SC2153
k3s_ops_render_helper_common "restore-helper-job.yaml.tmpl" "$pre_manifest" "$pre_job" "$BACKUP_HELPER_NODE" "$preflight_command" "backup_only" \
    "RUN_AS_UID=${BACKUP_UID}" "RUN_AS_GID=${BACKUP_GID}" >/dev/null ||
    restore_fail "Could not render the placement/artifact verification helper Job."
k3s_ops_run_job_manifest "$pre_job" "$pre_manifest" 900 ||
    restore_fail "Target placement/artifact verification failed; missing, mixed, extra, or tampered backup data rejected before touching targets."
grep -Fq 'PLACEMENT_VERIFIED=1' "${STATE_DIR}/k3s/jobs/${pre_job}.log" ||
    restore_fail "Placement/artifact verification helper did not report success."
log "Target placement, manifest/catalog parity, and artifact checksums verified."

# Key archive integrity/KID preflight before touching targets (auth core).
expected_kids_csv="${EXPECTED_KIDS[*]}"
key_verify_job="$(k3s_ops_job_name "restore-key-verify")"
key_verify_manifest="${STATE_DIR}/k3s/jobs/${key_verify_job}.yaml"
key_verify_command="$(cat <<'KEYVERIFY'
set -eu
umask 077
rm -rf /work/keys
mkdir -p /work/keys
archive='@@BACKUP_ROOT@@'
test -f "$archive"
test ! -L "$archive"
tar -C /work/keys -xzf "$archive"
test -f /work/keys/keys.json
test ! -L /work/keys/keys.json
test ! -e /work/keys/pending-operation.json
test -z "$(find /work/keys -mindepth 1 -maxdepth 1 -type d -print -quit)"
test -z "$(find /work/keys -mindepth 1 -maxdepth 1 -name '.*' -print -quit)"
grep -q '"version"[[:space:]]*:[[:space:]]*1' /work/keys/keys.json
kids="$(grep -oE '"kid"[[:space:]]*:[[:space:]]*"[^"]+"' /work/keys/keys.json | sed -E 's/.*"([^"]+)"$/\1/' | LC_ALL=C sort -u)"
test -n "$kids"
for kid in $kids; do
    case "$kid" in ''|*[!A-Za-z0-9_-]*) echo "invalid-kid-$kid" >&2; exit 1;; esac
    test -f "/work/keys/$kid.pem"
    test ! -L "/work/keys/$kid.pem"
done
for expect in @@EXPECTED_KIDS@@; do
    grep -q "\"$expect\"" /work/keys/keys.json || { echo "missing-expected-kid-$expect" >&2; exit 1; }
done
active="$(grep -oE '"activeKid"[[:space:]]*:[[:space:]]*"[^"]+"' /work/keys/keys.json | sed -E 's/.*"([^"]+)"$/\1/' | head -n1)"
test -n "$active"
case "$active" in *[!A-Za-z0-9_-]*) echo "invalid-active-kid" >&2; exit 1;; esac
echo KEY_ARCHIVE_VERIFIED=1
KEYVERIFY
)"
key_verify_command="${key_verify_command//@@BACKUP_ROOT@@/${KEY_ARCHIVE_PATH}}"
key_verify_command="${key_verify_command//@@EXPECTED_KIDS@@/${expected_kids_csv}}"
k3s_ops_render_helper_common "key-restore-job.yaml.tmpl" "$key_verify_manifest" "$key_verify_job" "$AUTH_KEY_HOST" "$key_verify_command" "backup_only" \
    "KEY_DIR=${HOST_AUTH_KEY_DIR}" \
    "KEY_DIR_TYPE=Directory" >/dev/null ||
    restore_fail "Could not render the key archive verification helper Job."
k3s_ops_verify_helper_job_manifest "$key_verify_manifest" "$AUTH_KEY_HOST" \
    "path: \"${HOST_AUTH_KEY_DIR}\"" >/dev/null ||
    restore_fail "Key archive verification helper Job failed path verification."
k3s_ops_run_job_manifest "$key_verify_job" "$key_verify_manifest" 900 ||
    restore_fail "Auth key archive is invalid or its KID era does not satisfy the capture; restore aborted before touching targets."
grep -Fq 'KEY_ARCHIVE_VERIFIED=1' "${STATE_DIR}/k3s/jobs/${key_verify_job}.log" ||
    restore_fail "Key archive verification helper did not report success."
log "Auth key archive extracted and KID era verified before target writes."

# pgBackRest target repository parity/presence before drops. Target actual
# PostgresCluster repo1-path is authoritative and must match K3S_PGBACKREST_REPO_PATH.
postgres_primary_pod() {
    "$KUBECTL_BIN" -n "$NAMESPACE" get pods \
        -l postgres-operator.crunchydata.com/cluster=postgres,postgres-operator.crunchydata.com/role=master \
        -o jsonpath='{.items[0].metadata.name}' 2>/dev/null || true
}
wait_postgres_ready() {
    local deadline=$(( $(date +%s) + ${1:-900} )) pod
    while (( $(date +%s) < deadline )); do
        pod="$(postgres_primary_pod)"
        if [[ -n "$pod" ]]; then
            if "$KUBECTL_BIN" -n "$NAMESPACE" exec "$pod" -c database -- \
                psql -U "${POSTGRES_USER:-postgres}" -d postgres -At -c 'SELECT 1' >/dev/null 2>&1; then
                printf '%s' "$pod"
                return 0
            fi
        fi
        sleep 3
    done
    return 1
}

PRIMARY_POD="$(wait_postgres_ready 300)" ||
    restore_fail "PostgreSQL primary is not available in ${NAMESPACE}; cannot perform offline restore."
actual_repo_path="$("$KUBECTL_BIN" -n "$NAMESPACE" get postgrescluster postgres \
    -o jsonpath='{.spec.backups.pgbackrest.global.repo1-path}' 2>/dev/null || true)"
expected_repo_path="${K3S_PGBACKREST_REPO_PATH:-/pgbackrest}"
[[ -n "$expected_repo_path" && "$expected_repo_path" == /* ]] ||
    restore_fail "K3S_PGBACKREST_REPO_PATH must be an absolute path (got '${expected_repo_path}')."
if [[ -n "$actual_repo_path" && "$actual_repo_path" != "$expected_repo_path" ]]; then
    restore_fail "Target pgBackRest repo1-path (${actual_repo_path}) does not match expected target repo path (${expected_repo_path}); align K3S_PGBACKREST_REPO_PATH with the target deployment repository placement before restoring."
fi
repo_info_json="$("$KUBECTL_BIN" -n "$NAMESPACE" exec "$PRIMARY_POD" -c database -- \
    pgbackrest --stanza="$SNAPSHOT_STANZA" --output=json info 2>/dev/null)" ||
    restore_fail "Target pgBackRest repository at ${expected_repo_path} is missing or unreadable for stanza ${SNAPSHOT_STANZA}; copy the pgBackRest repository into target backup storage before restoring."
if ! printf '%s' "$repo_info_json" | python3 -c '
import json
import sys

want = sys.argv[1]
try:
    data = json.load(sys.stdin)
except Exception:
    sys.exit(1)
labels = set()


def walk(value):
    if isinstance(value, dict):
        label = value.get("label")
        if isinstance(label, str):
            labels.add(label)
        for child in value.values():
            walk(child)
    elif isinstance(value, list):
        for child in value:
            walk(child)


walk(data)
sys.exit(0 if want in labels else 1)
' "$RECOVERY_LABEL"; then
    restore_fail "Selected pgBackRest base label ${RECOVERY_LABEL} is missing from the target repository at ${expected_repo_path}; repository placement/path parity failed before any drops."
fi
log "Verified pgBackRest repository placement and base label ${RECOVERY_LABEL}."

# Bootstrap-owned active initdb roles must be readable/valid before mutation.
initdb_roles="$(k3s_ops_initdb_roles_from_configmap)" ||
    restore_fail "Could not read bootstrap-owned ConfigMap initdb-owner in namespace ${NAMESPACE}."
k3s_ops_initdb_env_yaml "postgres-app-secrets" "$initdb_roles" >/dev/null ||
    restore_fail "Bootstrap-owned initdb-owner ConfigMap roles are invalid; rerun k3s/bootstrap.sh."

if [[ "$ASSUME_YES" != true ]]; then
    printf 'Restore %s (capture %s, target %s) offline into namespace %s?\n' \
        "$BACKUP_ID" "$CAPTURE_TIME" "$TARGET_TIME" "$NAMESPACE"
    printf 'Targets: PostgreSQL databases %s, durable media data/%s, auth keys; deployment remains down\n' \
        "${MANIFEST_SERVICES[*]}" "$([[ "$MEDIA_ACTIVE" == true ]] && printf ' (media selected)' || printf ' (media not selected)')"
    printf 'Continue? [y/N] '
    read -r reply || restore_fail "No confirmation received; use --yes to run non-interactively."
    [[ "$reply" =~ ^[Yy]$ ]] || { log "Aborted."; exit 1; }
fi

STARTED_AT="$(state_utc_now)"
REPORT_PATH="${STATE_DIR}/restore-report-${NAMESPACE}-${BACKUP_ID}.json"
state_prepare_dir "${STATE_DIR}/k3s" || restore_fail "Could not prepare K3s state directory."
write_report "in-progress" "" "" || restore_fail "Could not write restore report ${REPORT_PATH}."

# Target marker: rerun with the same marker replaces the same selected targets;
# a different manifest or namespace fails closed. The marker is removed only on
# success.
MARKER="${STATE_DIR}/restore-target-${NAMESPACE}.json"
if [[ -f "$MARKER" ]]; then
    marker_id="$(state_json_get "$MARKER" backupId 2>/dev/null || true)"
    marker_target="$(state_json_get "$MARKER" target 2>/dev/null || true)"
    marker_time="$(state_json_get "$MARKER" targetTime 2>/dev/null || true)"
    marker_drift="$(state_json_get "$MARKER" acceptDrift 2>/dev/null || true)"
    marker_removed_age="$(state_json_get "$MARKER" ageIdentitySecret 2>/dev/null || true)"
    [[ -z "$marker_removed_age" ]] ||
        restore_fail "Restore marker contains the removed ageIdentitySecret field; resolve the interrupted old-shape restore under the previous release before upgrading."
    [[ "$marker_id" == "$BACKUP_ID" && "$marker_target" == "$NAMESPACE" ]] ||
        restore_fail "A restore marker for ${marker_id:-unknown} in ${marker_target:-?} exists; finish that restore before restoring ${BACKUP_ID} in ${NAMESPACE}."
    [[ "$marker_time" == "$TARGET_TIME" ]] ||
        restore_fail "Restore marker targetTime (${marker_time:-unset}) differs from requested ${TARGET_TIME}; rerun with the same --target-time or complete the interrupted restore."
    [[ "$marker_drift" == "$ACCEPT_DRIFT" ]] ||
        restore_fail "Restore marker accept-drift (${marker_drift:-unset}) differs from requested ${ACCEPT_DRIFT}; rerun with the same drift option or complete the interrupted restore."
    log "Resuming interrupted restore of ${BACKUP_ID} in ${NAMESPACE} from target marker."
else
    state_write_restore_target "$MARKER" "$BACKUP_ID" "$NAMESPACE" "$STARTED_AT" "$TARGET_TIME" \
        "$ACCEPT_DRIFT" ||
        restore_fail "Could not write restore target marker."
fi

# ---------------------------------------------------------------------------
# 1. PostgreSQL offline restore via PGO pgBackRest to target time T.
# ---------------------------------------------------------------------------
log "Waiting for PostgreSQL primary before offline restore..."
PRIMARY_POD="$(wait_postgres_ready 300)" ||
    restore_fail "PostgreSQL primary is not available in ${NAMESPACE}; cannot perform offline restore."

for svc in "${MANIFEST_SERVICES[@]}"; do
    db="$(state_helper db-name "$CATALOG" "$svc")" ||
        restore_fail "Cannot resolve logical database for service '${svc}' from catalog."
    log "Resetting selected target logical database '${db}' (rerun-safe)..."
    "$KUBECTL_BIN" -n "$NAMESPACE" exec "$PRIMARY_POD" -c database -- \
        psql -U "${POSTGRES_USER:-postgres}" -d postgres -v ON_ERROR_STOP=1 \
        -c "DROP DATABASE IF EXISTS \"${db}\" WITH (FORCE);" >/dev/null ||
        restore_fail "Failed to drop target database '${db}'."
done

pg_target="$(date -u -d "@${target_epoch}" '+%Y-%m-%d %H:%M:%S+00')"
log "Requesting PGO pgBackRest restore to ${pg_target} (stanza ${SNAPSHOT_STANZA}, repo1)..."
restore_patch="$(printf '{"spec":{"backups":{"pgbackrest":{"restore":{"enabled":true,"repoName":"repo1","options":["--type=time","--target=%s","--target-action=promote"]}}}}}' "$pg_target")"
"$KUBECTL_BIN" -n "$NAMESPACE" patch postgrescluster postgres --type=merge -p "$restore_patch" >/dev/null ||
    restore_fail "Could not configure PGO restore on PostgresCluster postgres."
"$KUBECTL_BIN" -n "$NAMESPACE" delete pods \
    -l postgres-operator.crunchydata.com/cluster=postgres \
    --wait=false >/dev/null 2>&1 || true
PRIMARY_POD="$(wait_postgres_ready 900)" ||
    restore_fail "PostgreSQL did not become ready after PGO restore (target ${pg_target}); inspect PGO restore status/logs and rerun."
"$KUBECTL_BIN" -n "$NAMESPACE" patch postgrescluster postgres --type=json \
    -p '[{"op":"remove","path":"/spec/backups/pgbackrest/restore"}]' >/dev/null 2>&1 || true
log "PostgreSQL restore to ${pg_target} complete."

# Offline initdb provisions current active roles/databases/passwords for fresh
# targets from the bootstrap ConfigMap; it never migrates or rewrites restored
# application schemas.
postgres_image="$(k3s_ops_image_ref postgresInitdb)" ||
    restore_fail "Resolve/build the postgres-initdb image digest before restoring."
initdb_job="$(k3s_ops_job_name "postgres-initdb")"
initdb_manifest="${STATE_DIR}/k3s/jobs/${initdb_job}.yaml"
k3s_ops_render_initdb_job "$initdb_manifest" "$initdb_job" "$postgres_image" ||
    restore_fail "Could not render active-role initdb Job from bootstrap initdb-owner ConfigMap."
"$KUBECTL_BIN" -n "$NAMESPACE" apply -f "$initdb_manifest" >/dev/null
if ! k3s_ops_wait_job "$initdb_job" 320; then
    "$KUBECTL_BIN" -n "$NAMESPACE" logs "job/${initdb_job}" --all-containers >&2 2>/dev/null || true
    k3s_ops_job_cleanup "$initdb_job"
    restore_fail "initdb provisioning Job failed after PostgreSQL restore."
fi
k3s_ops_job_cleanup "$initdb_job"
success "PostgreSQL restored to ${TARGET_TIME}."

# ---------------------------------------------------------------------------
# 2. Durable media data/ restore only when media is selected (never tmp/).
# ---------------------------------------------------------------------------
if [[ "$MEDIA_ACTIVE" == true ]]; then
    log "Restoring durable media data/ (tmp excluded)..."
    media_job="$(k3s_ops_job_name "restore-media")"
    media_manifest="${STATE_DIR}/k3s/jobs/${media_job}.yaml"
    media_command="set -eu; test -f '/backup/${BACKUP_REL_ROOT}/artifacts/${BACKUP_ID}/media/data.tar.gz'; rm -rf /media/data /media/tmp; mkdir -p /media; tar -C /media -xzf '/backup/${BACKUP_REL_ROOT}/artifacts/${BACKUP_ID}/media/data.tar.gz' --no-same-owner; test -d /media/data; mkdir -p /media/tmp; chmod 770 /media/data /media/tmp; find /media/data -type d -exec chmod 770 {} +; find /media/data -type f -exec chmod 660 {} +; sync /media/data; echo MEDIA_RESTORED=1"
    k3s_ops_render_helper_common "restore-helper-job.yaml.tmpl" "$media_manifest" "$media_job" "$MEDIA_HELPER_NODE" "$media_command" "with_media" \
        "RUN_AS_UID=${MEDIA_UID}" "RUN_AS_GID=${MEDIA_GID}" >/dev/null ||
        restore_fail "Could not render the media restore helper Job."
    k3s_ops_run_job_manifest "$media_job" "$media_manifest" 3600 ||
        restore_fail "Media restore helper Job failed; target marker retained for rerun."
    grep -Fq 'MEDIA_RESTORED=1' "${STATE_DIR}/k3s/jobs/${media_job}.log" ||
        restore_fail "Media restore helper did not report success."
    success "Durable media data/ restored."
else
    log "Media is not in target active database inventory; skipping media restore."
fi

# ---------------------------------------------------------------------------
# 3. Auth key archive restore on the key host (auth is core; always active).
# ---------------------------------------------------------------------------
log "Restoring auth signing keys from key archive on ${AUTH_KEY_HOST}..."
key_job="$(k3s_ops_job_name "restore-keys")"
key_manifest="${STATE_DIR}/k3s/jobs/${key_job}.yaml"
key_command="$(cat <<'KEYCMD'
set -eu
umask 077
exec 9</keys/.key-ops.lock
flock -x 9
rm -rf /work/keys
mkdir -p /work/keys
archive='@@BACKUP_ROOT@@'
test -f "$archive"
test ! -L "$archive"
tar -C /work/keys -xzf "$archive"
test -f /work/keys/keys.json
test ! -L /work/keys/keys.json
test "$(stat -c '%a' /work/keys/keys.json)" = "600"
test ! -e /work/keys/pending-operation.json
test -z "$(find /work/keys -mindepth 1 -maxdepth 1 -type d -print -quit)"
test -z "$(find /work/keys -mindepth 1 -maxdepth 1 -name '.*' -print -quit)"
grep -q '"version"[[:space:]]*:[[:space:]]*1' /work/keys/keys.json
active="$(grep -oE '"activeKid"[[:space:]]*:[[:space:]]*"[^"]+"' /work/keys/keys.json | sed -E 's/.*"([^"]+)"$/\1/' | head -n1)"
test -n "$active"
case "$active" in *[!A-Za-z0-9_-]*) echo "invalid-active-kid" >&2; exit 1;; esac
for f in /work/keys/*; do
    b="$(basename "$f")"
    case "$b" in
        keys.json) ;;
        *.pem)
            test -f "$f"
            test ! -L "$f"
            test "$(stat -c '%a' "$f")" = "600"
            ;;
        *) echo "unexpected-file-$b" >&2; exit 1 ;;
    esac
done
kids="$(grep -oE '"kid"[[:space:]]*:[[:space:]]*"[^"]+"' /work/keys/keys.json | sed -E 's/.*"([^"]+)"$/\1/' | LC_ALL=C sort -u)"
test -n "$kids"
for kid in $kids; do
    case "$kid" in ''|*[!A-Za-z0-9_-]*) echo "invalid-kid-$kid" >&2; exit 1;; esac
    test -f "/work/keys/$kid.pem"
    test ! -L "/work/keys/$kid.pem"
done
printf '%s\n' $kids > /work/referenced-kids
for f in /work/keys/*.pem; do basename "$f" .pem; done | LC_ALL=C sort > /work/actual-kids
cmp -s /work/referenced-kids /work/actual-kids || { echo "archive-pem-set-mismatch" >&2; exit 1; }
awk -F'"' '/"kid":/ {kid=$4} /"status":/ {if (kid != "") {print kid " " $4; kid=""}}' /work/keys/keys.json > /work/kid-status
status_lines="$(wc -l < /work/kid-status | tr -d ' ')"
kid_lines="$(wc -l < /work/referenced-kids | tr -d ' ')"
test "$status_lines" = "$kid_lines"
awk -F' ' '{if ($2 != "active" && $2 != "retiring" && $2 != "retired") exit 1}' /work/kid-status
awk -F' ' -v active="$active" '$1 == active && $2 == "active" {found=1} END {exit !found}' /work/kid-status
for expect in @@EXPECTED_KIDS@@; do
    grep -q "^${expect} " /work/kid-status || { echo "missing-expected-kid-${expect}" >&2; exit 1; }
done
test "$(awk -F' ' '$2 == "active" {c++} END {print c+0}' /work/kid-status)" = "1"
for f in /keys/*; do
    [ -e "$f" ] || continue
    b="$(basename "$f")"
    case "$b" in
        keys.json|*.pem|pending-operation.json|.k3s-operation-sentinel) rm -f "$f" ;;
        .key-ops.lock) ;;
        *) echo "unexpected-target-file-$b" >&2; exit 1 ;;
    esac
done
for f in /work/keys/*; do
    b="$(basename "$f")"
    cp -p "$f" "/keys/.$b.tmp"
    mv -f "/keys/.$b.tmp" "/keys/$b"
done
chmod 700 /keys
find /keys -maxdepth 1 -type f -exec chmod 600 {} +
test ! -e /keys/pending-operation.json
sync /keys
echo KEYS_RESTORED=1
KEYCMD
)"
key_command="${key_command//@@BACKUP_ROOT@@/${KEY_ARCHIVE_PATH}}"
key_command="${key_command//@@EXPECTED_KIDS@@/${expected_kids_csv}}"
k3s_ops_render_helper_common "key-restore-job.yaml.tmpl" "$key_manifest" "$key_job" "$AUTH_KEY_HOST" "$key_command" "backup_only" \
    "KEY_DIR=${HOST_AUTH_KEY_DIR}" \
    "KEY_DIR_TYPE=Directory" >/dev/null ||
    restore_fail "Could not render the auth key restore helper Job."
k3s_ops_verify_helper_job_manifest "$key_manifest" "$AUTH_KEY_HOST" \
    "path: \"${HOST_AUTH_KEY_DIR}\"" >/dev/null ||
    restore_fail "Auth key restore helper Job failed path verification."
k3s_ops_run_job_manifest "$key_job" "$key_manifest" 1800 ||
    restore_fail "Auth key restore helper Job failed; target marker retained for rerun."
grep -Fq 'KEYS_RESTORED=1' "${STATE_DIR}/k3s/jobs/${key_job}.log" ||
    restore_fail "Auth key restore helper did not report success."
success "Auth keys restored and verified as the required pair with auth DB."

# ---------------------------------------------------------------------------
# 4. Report-only reconciliation: recorded, never gates restore or starts services.
# ---------------------------------------------------------------------------
if [[ "$MEDIA_ACTIVE" == true ]]; then
    log "Running report-only media reconcile Job..."
    media_rec_job="$(k3s_ops_job_name "media-reconcile")"
    media_rec_manifest="${STATE_DIR}/k3s/jobs/${media_rec_job}.yaml"
    if k3s_ops_render_helper_common "media-reconcile-job.yaml.tmpl" "$media_rec_manifest" "$media_rec_job" "$MEDIA_HELPER_NODE" \
        "true" "with_media" \
        "MEDIA_IMAGE=$(k3s_ops_image_ref media)" \
        "DB_SECRET=postgres-app-secrets" \
        "PGO_CA_SECRET=postgres-cluster-cert" \
        "MEDIA_DATA_DIR=/media/data" \
        "MEDIA_TMP_DIR=/media/tmp" >/dev/null 2>&1 &&
        k3s_ops_run_job_manifest "$media_rec_job" "$media_rec_manifest" 1800 >/dev/null 2>&1; then
        MEDIA_RECONCILE="clean"
    else
        MEDIA_RECONCILE="drift"
        warn "Media reconcile reported drift or error (report-only; recorded in ${REPORT_PATH})."
    fi
fi

log "Running report-only cross-service reference reconciliation..."
PRIMARY_POD="$(postgres_primary_pod)"
if [[ -n "$PRIMARY_POD" ]] && RECONCILE_PSQL_MODE=kubectl \
    RECONCILE_KUBECTL_BIN="$KUBECTL_BIN" \
    RECONCILE_NAMESPACE="$NAMESPACE" \
    RECONCILE_PG_POD="$PRIMARY_POD" \
    RECONCILE_POSTGRES_USER="${POSTGRES_USER:-postgres}" \
    RECONCILE_SELECTED_OPTIONAL="${SELECTED_SERVICES[*]:-}" \
    bash "${SUBMODULE_DIR}/scripts/reconcile-refs.sh" >/dev/null 2>&1; then
    REFS_RECONCILE="clean"
else
    REFS_RECONCILE="drift"
    warn "Cross-service reference reconciliation reported drift or error (report-only; recorded in ${REPORT_PATH})."
fi

write_report "complete" "" "" || restore_fail "Restore data replaced but writing final report failed."
RESTORE_REPORT_FINALIZED=true
rm -f "$MARKER"
success "K3s offline data-only restore complete for ${BACKUP_ID} in namespace ${NAMESPACE}."
info "Deployment remains down; report: ${REPORT_PATH}"
info "Recorded release/digest pairing: ${WRITING_RELEASE}"
