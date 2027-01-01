#!/usr/bin/env bash
#
# scripts/k3s-restore.sh
#
# Strict offline data-only restore for the K3s fleet (approved A13a). The
# target deployment must already be down and an explicitly selected existing
# backup manifest is required. Restore verifies manifest/inventory/artifacts,
# key-era/KID decryptability, and release/digest pairing before touching
# targets, then replaces only the selected databases, durable media data/, and
# auth keys under the shared lifecycle lock and target marker. It never
# starts/stops/scales/redeploys application workloads, never calls deploy or
# seed, never checks public traffic, and leaves the deployment down. It does
# not quiesce or restart the registry static pod; report-only reconciliation
# is recorded in the restore report and never gates restore or starts services.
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
# shellcheck source=lib/backup-config.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/backup-config.sh"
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
# shellcheck source=lib/services.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/services.sh"

usage() {
    cat <<'USAGE'
Usage: k3s-restore.sh <manifest-or-backup-id> [options]

Options:
  --values FILE            Fleet values file (required for --drill)
  --namespace NAME         Target namespace (default K3S_NAMESPACE or web-deploy)
  --target-time TIME       pgBackRest PITR target (ISO-8601 UTC); default is
                           the manifest coherent joint captureTime
  --age-identity-secret S  Namespace Secret holding age identity.txt (default
                           AGE_IDENTITY_SECRET or age-restore-identity)
  --yes                    Non-interactive confirmation of target overwrite
  --accept-drift           Record operator acknowledgement for PITR target >
                           manifest capture; reconcile itself is report-only
  --drill                  Isolated restore drill into a separate namespace and
                           separate PVCs/hostPaths/registry instance
  -h, --help               Show this help

Restore is strictly offline data-only replacement: the target deployment must
already be down and an explicit existing manifest/backup ID is required.
Application workloads are never started, stopped, scaled, or redeployed, and
the deployment remains down after restore.
USAGE
}

VALUES_ARG=""
NAMESPACE_ARG=""
TARGET_TIME_ARG=""
AGE_IDENTITY_SECRET="${AGE_IDENTITY_SECRET:-age-restore-identity}"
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
        --namespace)
            [[ $# -ge 2 ]] || fail "--namespace requires a name."
            NAMESPACE_ARG="$2"
            shift
            ;;
        --target-time)
            [[ $# -ge 2 ]] || fail "--target-time requires an ISO-8601 timestamp."
            TARGET_TIME_ARG="$2"
            shift
            ;;
        --age-identity-secret)
            [[ $# -ge 2 ]] || fail "--age-identity-secret requires a Secret name."
            AGE_IDENTITY_SECRET="$2"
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
    fail "k3s-restore.sh requires an explicitly selected backup manifest path or backup ID; implicit newest selection is not supported."

LIVE_NS_ENV=""
if [[ -f "${SUBMODULE_DIR}/../.env" ]]; then
    LIVE_NS_ENV="$(sed -nE 's/^[[:space:]]*K3S_NAMESPACE[[:space:]]*=[[:space:]]*//p' "${SUBMODULE_DIR}/../.env" | tail -n1 | tr -d '\r' | sed -E 's/^["'"'"']|["'"'"']$//g')"
fi
LIVE_NS_ENV="${LIVE_NS_ENV:-web-deploy}"
if [[ -n "$NAMESPACE_ARG" ]]; then
    export K3S_NAMESPACE="$NAMESPACE_ARG"
fi
k3s_runtime_init "$VALUES_ARG"
k3s_ops_require_values
k3s_ops_require_cluster_tools
require_host "K3s restore"
command -v sha256sum >/dev/null 2>&1 || fail "sha256sum is required."
command -v date >/dev/null 2>&1 || fail "date is required."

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
SELECTED_SERVICES_NEWLINE=""
key_entry_path=""
key_artifact_rel=""
MEDIA_RECONCILE="skipped"
REFS_RECONCILE="skipped"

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
# Drill isolation guard: never touch the live namespace/paths/registry.
# ---------------------------------------------------------------------------
if [[ "$DRILL" == true ]]; then
    [[ -n "$VALUES_ARG" ]] || fail "--drill requires an explicit --values file for the isolated drill target."
    [[ -n "$NAMESPACE_ARG" ]] || fail "--drill requires an explicit --namespace distinct from the live namespace."
    default_values="${SUBMODULE_DIR}/deploy/k3s/values/starter-values.yaml"
    live_ns="${LIVE_NS_ENV}"
    live_values="${K3S_LIVE_VALUES_FILE:-$default_values}"
    [[ "$VALUES_FILE" != "$live_values" ]] ||
        fail "--drill refuses to use the live values file (${live_values}); provide a distinct drill values file."
    if [[ -f "$live_values" ]]; then
        for key in mediaExport backupExport registryData authKeys; do
            live_path="$(k3s_host_path "$live_values" "$key")"
            drill_path="$(k3s_host_path "$VALUES_FILE" "$key")"
            if [[ -n "$live_path" && "$drill_path" == "$live_path" ]]; then
                fail "--drill refuses to touch live hostPaths.${key} (${live_path}); set a distinct drill path."
            fi
        done
        live_reg_backup="$(k3s_export_host "$live_values" backup || true)"
        live_reg_media="$(k3s_export_host "$live_values" media || true)"
        drill_reg_backup="$(k3s_export_host "$VALUES_FILE" backup || true)"
        drill_reg_media="$(k3s_export_host "$VALUES_FILE" media || true)"
        if [[ -n "$live_reg_backup" && "$drill_reg_backup" == "$live_reg_backup" ]]; then
            fail "--drill refuses the live backup export host (${live_reg_backup}); declare a distinct drill backup host/export."
        fi
        if [[ -n "$live_reg_media" && "$drill_reg_media" == "$live_reg_media" ]]; then
            fail "--drill refuses the live media export host (${live_reg_media}); declare a distinct drill media host/export."
        fi
    fi
    [[ "$NAMESPACE" != "$live_ns" ]] ||
        fail "--drill requires a namespace distinct from the live namespace (${live_ns})."
    [[ "$NAMESPACE" != "web-deploy" ]] ||
        fail "--drill must not use the live default namespace 'web-deploy'."
    [[ -n "${K3S_BACKUP_PVC:-}" && "${K3S_BACKUP_PVC}" != "postgres-repo1" ]] ||
        fail "--drill requires a distinct K3S_BACKUP_PVC (not the live postgres-repo1)."
    [[ -n "${K3S_MEDIA_PVC:-}" && "${K3S_MEDIA_PVC}" != "media-shared" ]] ||
        fail "--drill requires a distinct K3S_MEDIA_PVC (not the live media-shared)."
    [[ -n "${K3S_REGISTRY_MANIFEST_NAME:-}" && "${K3S_REGISTRY_MANIFEST_NAME}" != "web-deploy-registry.yaml" ]] ||
        fail "--drill requires a separate drill registry static manifest K3S_REGISTRY_MANIFEST_NAME (not live web-deploy-registry.yaml)."
    [[ -n "${K3S_REGISTRY_POD_SELECTOR:-}" && "${K3S_REGISTRY_POD_SELECTOR}" != "app.kubernetes.io/name=registry" ]] ||
        fail "--drill requires a separate drill registry selector K3S_REGISTRY_POD_SELECTOR (not the live registry pod)."
    [[ -n "${K3S_REGISTRY_PORT:-}" && "${K3S_REGISTRY_PORT}" != "5000" ]] ||
        fail "--drill requires a separate drill registry port K3S_REGISTRY_PORT (not live port 5000)."
    if [[ "$AGE_IDENTITY_SECRET" == "age-restore-identity" && -z "${K3S_DRILL_AGE_IDENTITY_SECRET:-}" ]]; then
        warn "Drill uses age identity Secret '${AGE_IDENTITY_SECRET}' in the drill namespace."
    fi
    warn "Drill mode: target namespace ${NAMESPACE}, values ${VALUES_FILE}; live namespace/data/registry are refused."
fi

if ! k3s_backup_config_init "$VALUES_FILE"; then
    fail "Invalid fleet backup configuration in ${VALUES_FILE}."
fi

[[ -n "$BACKUP_HOST" && -n "$MEDIA_HOST" ]] || fail "backup/media export hosts are not resolved from ${VALUES_FILE}."
[[ -n "$REGISTRY_HOST" && -n "$REGISTRY_DATA_DIR" && -n "$HOST_AUTH_KEY_DIR" ]] ||
    fail "registry/auth-key host and paths are required in ${VALUES_FILE}."
command -v "$KUBECTL_BIN" >/dev/null 2>&1 || fail "kubectl not found (${KUBECTL_BIN})."

BACKUP_REL_ROOT="${K3S_BACKUP_REL_ROOT:-backups}"
BACKUP_DIR="${BACKUP_DIR:-${PROJECT_DIR}/backups}"
mkdir -p "${STATE_DIR}/k3s/jobs"
chmod 700 "${STATE_DIR}/k3s" "${STATE_DIR}/k3s/jobs"

if ! lifecycle_lock_acquire "$STATE_DIR" "$NAMESPACE"; then
    fail "Another lifecycle operation is running for namespace '${NAMESPACE}' (lock: $(lifecycle_lock_path "$STATE_DIR" "$NAMESPACE"))."
fi

"$KUBECTL_BIN" -n "$NAMESPACE" get namespace "$NAMESPACE" >/dev/null 2>&1 ||
    fail "Target namespace ${NAMESPACE} does not exist. For a drill, provision the isolated namespace/rollout first."

# Validate current deployment selection against catalog.
mapfile -t CURRENT_SELECTION < <(k3s_composition_services "$VALUES_FILE")
(( ${#CURRENT_SELECTION[@]} > 0 )) || fail "composition.services is empty in ${VALUES_FILE}."
catalog_validate_selection "$CATALOG" "${CURRENT_SELECTION[@]}" ||
    fail "composition.services in ${VALUES_FILE} is invalid."
mapfile -t DEPLOYMENT_DB_SERVICES < <(backup_db_services "$CATALOG" app "${CURRENT_SELECTION[@]}") ||
    fail "Unable to derive deployment database services from catalog."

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
    fail "Backup manifest '${BACKUP_ARG}' not found locally (copy it from the backup export manifests/ directory)."
fi
[[ -f "$BACKUP_FILE" ]] || fail "Backup manifest not found: ${BACKUP_FILE}"

backup_validate_manifest "$BACKUP_FILE" "$CATALOG" "k3s" ||
    restore_fail "Restore refused: manifest validation failed."

BACKUP_ID="$(state_json_get "$BACKUP_FILE" backupId)"
CAPTURE_TIME="$(state_json_get "$BACKUP_FILE" captureTime)"
WRITING_RELEASE="$(state_json_get "$BACKUP_FILE" writingRelease)"
mapfile -t MANIFEST_SERVICES < <(state_json_get "$BACKUP_FILE" serviceInventory)
SELECTED_SERVICES_NEWLINE="$(printf '%s\n' "${MANIFEST_SERVICES[@]}")"
if [[ "$(printf '%s\n' "${MANIFEST_SERVICES[@]}")" != "$(printf '%s\n' "${DEPLOYMENT_DB_SERVICES[@]}")" ]]; then
    restore_fail "Manifest serviceInventory (${MANIFEST_SERVICES[*]}) does not match the current deployment selection (${DEPLOYMENT_DB_SERVICES[*]}); different-selection restore is refused."
fi
mapfile -t RELEASE_DIGEST_LINES < <(state_helper manifest-digests "$BACKUP_FILE")
(( ${#RELEASE_DIGEST_LINES[@]} > 0 )) || restore_fail "Manifest has no imageDigests entries for the recorded release pair."

# Refuse running or multi-replica application targets before touching anything.
running_workloads="$("$KUBECTL_BIN" -n "$NAMESPACE" get pods \
    -l 'app.kubernetes.io/name in (app,caddy,tunnel,auth,media,message,speech)' \
    --field-selector=status.phase=Running -o name 2>/dev/null || true)"
if [[ -n "$running_workloads" ]]; then
    restore_fail "Target namespace ${NAMESPACE} has running application workloads (${running_workloads//$'\n'/, }); stop the deployment before restoring."
fi
active_deployments="$("$KUBECTL_BIN" -n "$NAMESPACE" get deployments \
    -o jsonpath='{range .items[*]}{.metadata.name}{" "}{.spec.replicas}{"\n"}{end}' 2>/dev/null |
    awk '$1 ~ /^(app|caddy|tunnel|auth|media|message|speech)$/ && ($2 + 0) > 0 { print $1 "=" $2 }' || true)"
if [[ -n "$active_deployments" ]]; then
    restore_fail "Target namespace ${NAMESPACE} has running/multi-replica application deployments (${active_deployments//$'\n'/, }); deployment must already be down and multi-replica restore is refused."
fi

MANIFEST_DIR="$(dirname -- "$BACKUP_FILE")"
if [[ "$MANIFEST_DIR" == */manifests ]]; then
    MANIFEST_ROOT="$(dirname -- "$MANIFEST_DIR")"
else
    MANIFEST_ROOT="$BACKUP_DIR"
fi
if [[ -f "${BACKUP_FILE}.sha256" ]]; then
    expected="$(head -n1 "${BACKUP_FILE}.sha256" | cut -d' ' -f1)"
    actual="$(sha256sum "$BACKUP_FILE" | cut -d' ' -f1)"
    [[ -n "$expected" && "$expected" == "$actual" ]] || restore_fail "Manifest checksum verification failed."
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
    restore_fail "PITR target ${TARGET_TIME} is after the media/registry/key capture ${CAPTURE_TIME}; rerun with --accept-drift after operator sign-off (missing media/registry for T > C)."
fi

# Release/digest pairing: the current recorded release digests must match the
# manifest before any target is touched.
for line in "${RELEASE_DIGEST_LINES[@]}"; do
    svc="${line%% *}"
    want="${line#* }"
    have="$(k3s_ops_image_digest "$svc" 2>/dev/null || true)"
    [[ -n "$have" ]] || restore_fail "No recorded current image digest for ${svc}; run k3s-deploy.sh with the manifest's release digests before restoring."
    [[ "$have" == "$want" ]] ||
        restore_fail "Current recorded ${svc} digest ${have} does not match manifest release digest ${want}; redeploy/roll back Helm to the recorded release before restore."
done
log "Verified release pairing: ${WRITING_RELEASE} (${#RELEASE_DIGEST_LINES[@]} digests)."

# Deterministic key archive selection and KID validation before touching data.
EXPECTED_KIDS=()
if service_in_list auth "$SELECTED_SERVICES_NEWLINE"; then
    shopt -s nullglob
    catalog_entries=("${MANIFEST_ROOT}/catalog/entries"/*.json)
    shopt -u nullglob
    (( ${#catalog_entries[@]} > 0 )) || restore_fail "No key catalog entries found under ${MANIFEST_ROOT}/catalog/entries."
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
    [[ -n "$key_entry_path" ]] || restore_fail "No key archive catalog entry with captureTime <= target ${TARGET_TIME}."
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
fi

# Parse manifest artifacts and enforce selected-service artifact contract.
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
done
log "Manifest ${BACKUP_ID} capture=${CAPTURE_TIME} target=${TARGET_TIME} release=${WRITING_RELEASE} (${#RELEASE_DIGEST_LINES[@]} digests, ${#MANIFEST_SERVICES[@]} db services)."

# ---------------------------------------------------------------------------
# Artifact preflight in pinned helper Jobs before touching targets.
# ---------------------------------------------------------------------------
HELPER_NODE="${K3S_HELPER_NODE:-$BACKUP_TIMER_HOST}"
[[ -n "$HELPER_NODE" ]] || HELPER_NODE="$(k3s_host_with_role "$VALUES_FILE" k3s-control-plane | head -n1)"
[[ -n "$HELPER_NODE" ]] || restore_fail "Could not resolve a cluster node for restore helper Jobs."
BACKUP_HELPER_NODE="$HELPER_NODE"
MEDIA_HELPER_NODE="$(k3s_host_with_role "$VALUES_FILE" nfs-media-export || true)"
[[ -n "$MEDIA_HELPER_NODE" ]] || MEDIA_HELPER_NODE="$HELPER_NODE"

verify_helpers_available() {
    k3s_ops_image_ref opsTools >/dev/null || restore_fail "Resolve/build the ops-tools image digest before restoring (k3s-deploy.sh)."
    if service_in_list media "$SELECTED_SERVICES_NEWLINE"; then
        k3s_ops_image_ref media >/dev/null || restore_fail "Resolve/build the media image digest before restoring (k3s-deploy.sh)."
    fi
    if service_in_list auth "$SELECTED_SERVICES_NEWLINE"; then
        k3s_ops_image_ref auth >/dev/null || restore_fail "Resolve/build the auth image digest before restoring (k3s-deploy.sh)."
        "$KUBECTL_BIN" -n "$NAMESPACE" get secret "$AGE_IDENTITY_SECRET" >/dev/null 2>&1 ||
            restore_fail "age identity Secret '${AGE_IDENTITY_SECRET}' is missing in namespace ${NAMESPACE}. Create it out of band from the offline age identity before restoring keys."
        "$KUBECTL_BIN" -n "$NAMESPACE" get secret "$AGE_IDENTITY_SECRET" -o jsonpath='{.data.identity\.txt}' 2>/dev/null | grep -q . ||
            restore_fail "age identity Secret '${AGE_IDENTITY_SECRET}' must contain key 'identity.txt'."
    fi
}
verify_helpers_available

preflight_command="set -eu"
add_artifact_check() {
    local abs_path="$1" sha="$2" size="$3"
    # shellcheck disable=SC2016 # command is expanded inside the helper Job
    preflight_command+="; test -f '${abs_path}'; test \$(stat -c '%s' '${abs_path}') = '${size}'; test \$(sha256sum '${abs_path}' | cut -d' ' -f1) = '${sha}'"
}
for i in "${!ART_RELS[@]}"; do
    add_artifact_check "/backup/${BACKUP_REL_ROOT}/artifacts/${BACKUP_ID}/${ART_RELS[$i]}" "${ART_SHAS[$i]}" "${ART_SIZES[$i]}"
done
if service_in_list auth "$SELECTED_SERVICES_NEWLINE"; then
    add_artifact_check "/backup/${BACKUP_REL_ROOT}/${key_artifact_rel}" "$key_artifact_sha" "$key_artifact_size"
fi
preflight_command+="; echo ARTIFACTS_VERIFIED=1"

log "Verifying manifest artifacts on the backup export..."
pre_job="$(k3s_ops_job_name "restore-verify")"
pre_manifest="${STATE_DIR}/k3s/jobs/${pre_job}.yaml"
# shellcheck disable=SC2153
k3s_ops_render_helper_common "restore-helper-job.yaml.tmpl" "$pre_manifest" "$pre_job" "$BACKUP_HELPER_NODE" "$preflight_command" \
    "RUN_AS_UID=${BACKUP_UID}" "RUN_AS_GID=${BACKUP_GID}" >/dev/null ||
    restore_fail "Could not render the artifact verification helper Job."
k3s_ops_run_job_manifest "$pre_job" "$pre_manifest" 900 ||
    restore_fail "Artifact verification failed; incomplete/tampered backup set rejected before touching targets."
grep -Fq 'ARTIFACTS_VERIFIED=1' "${STATE_DIR}/k3s/jobs/${pre_job}.log" ||
    restore_fail "Artifact verification helper did not report success."
log "All manifest and key archive artifacts verified."

# Key archive decryptability/KID preflight before touching targets.
if service_in_list auth "$SELECTED_SERVICES_NEWLINE"; then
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
age -d -i /age-identity/identity.txt "$archive" | tar -C /work/keys -xzf -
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
    key_verify_command="${key_verify_command//@@BACKUP_ROOT@@//backup/${BACKUP_REL_ROOT}/${key_artifact_rel}}"
    key_verify_command="${key_verify_command//@@EXPECTED_KIDS@@/${expected_kids_csv}}"
    k3s_ops_render_helper_common "key-restore-job.yaml.tmpl" "$key_verify_manifest" "$key_verify_job" "$AUTH_KEY_HOST" "$key_verify_command" \
        "KEY_DIR=${HOST_AUTH_KEY_DIR}" \
        "KEY_DIR_TYPE=Directory" \
        "AGE_IDENTITY_SECRET=${AGE_IDENTITY_SECRET}" >/dev/null ||
        restore_fail "Could not render the key archive verification helper Job."
    k3s_ops_verify_helper_job_manifest "$key_verify_manifest" "$AUTH_KEY_HOST" \
        "path: \"${HOST_AUTH_KEY_DIR}\"" >/dev/null ||
        restore_fail "Key archive verification helper Job failed path verification."
    k3s_ops_run_job_manifest "$key_verify_job" "$key_verify_manifest" 900 ||
        restore_fail "Auth key archive is not decryptable or its KID era does not satisfy the capture; restore aborted before touching targets."
    grep -Fq 'KEY_ARCHIVE_VERIFIED=1' "${STATE_DIR}/k3s/jobs/${key_verify_job}.log" ||
        restore_fail "Key archive verification helper did not report success."
    log "Auth key archive decrypted and KID era verified before target writes."
fi

if [[ "$ASSUME_YES" != true ]]; then
    printf 'Restore %s (capture %s, target %s) offline into namespace %s?\n' \
        "$BACKUP_ID" "$CAPTURE_TIME" "$TARGET_TIME" "$NAMESPACE"
    printf 'Targets: PostgreSQL databases %s, durable media data/, auth keys; deployment remains down\n' "${MANIFEST_SERVICES[*]}"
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
    marker_age="$(state_json_get "$MARKER" ageIdentitySecret 2>/dev/null || true)"
    [[ "$marker_id" == "$BACKUP_ID" && "$marker_target" == "$NAMESPACE" ]] ||
        restore_fail "A restore marker for ${marker_id:-unknown} in ${marker_target:-?} exists; finish that restore before restoring ${BACKUP_ID} in ${NAMESPACE}."
    [[ "$marker_time" == "$TARGET_TIME" ]] ||
        restore_fail "Restore marker targetTime (${marker_time:-unset}) differs from requested ${TARGET_TIME}; rerun with the same --target-time or complete the interrupted restore."
    [[ "$marker_drift" == "$ACCEPT_DRIFT" ]] ||
        restore_fail "Restore marker accept-drift (${marker_drift:-unset}) differs from requested ${ACCEPT_DRIFT}; rerun with the same drift option or complete the interrupted restore."
    [[ "$marker_age" == "$AGE_IDENTITY_SECRET" ]] ||
        restore_fail "Restore marker age-identity-secret (${marker_age:-unset}) differs from requested ${AGE_IDENTITY_SECRET}; rerun with the same --age-identity-secret or complete the interrupted restore."
    log "Resuming interrupted restore of ${BACKUP_ID} in ${NAMESPACE} from target marker."
else
    state_write_restore_target "$MARKER" "$BACKUP_ID" "$NAMESPACE" "$STARTED_AT" "$TARGET_TIME" \
        "$ACCEPT_DRIFT" "$AGE_IDENTITY_SECRET" ||
        restore_fail "Could not write restore target marker."
fi

# ---------------------------------------------------------------------------
# 1. PostgreSQL offline restore via PGO pgBackRest to target time T.
# ---------------------------------------------------------------------------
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

log "Waiting for PostgreSQL primary before offline restore..."
PRIMARY_POD="$(wait_postgres_ready 300)" ||
    restore_fail "PostgreSQL primary is not available in ${NAMESPACE}; cannot perform offline restore."

for db in "${MANIFEST_SERVICES[@]}"; do
    log "Resetting selected target logical database '${db}' (rerun-safe)..."
    "$KUBECTL_BIN" -n "$NAMESPACE" exec "$PRIMARY_POD" -c database -- \
        psql -U "${POSTGRES_USER:-postgres}" -d postgres -v ON_ERROR_STOP=1 \
        -c "DROP DATABASE IF EXISTS \"${db}\" WITH (FORCE);" >/dev/null ||
        restore_fail "Failed to drop target database '${db}'."
done

pg_target="$(date -u -d "@${target_epoch}" '+%Y-%m-%d %H:%M:%S+00')"
log "Requesting PGO pgBackRest restore to ${pg_target} (stanza db, repo1)..."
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

# Offline initdb provisions current roles/databases for fresh targets; it never
# migrates or rewrites restored application schemas.
postgres_image="$(k3s_ops_image_ref postgresInitdb)" ||
    restore_fail "Resolve/build the postgres-initdb image digest before restoring."
initdb_job="$(k3s_ops_job_name "postgres-initdb")"
initdb_manifest="${STATE_DIR}/k3s/jobs/${initdb_job}.yaml"
k3s_render_template "${SUBMODULE_DIR}/deploy/k3s/postgres/initdb-job.yaml.tmpl" "$initdb_manifest" \
    "JOB_NAME=${initdb_job}" \
    "NAMESPACE=${NAMESPACE}" \
    "POSTGRES_IMAGE=${postgres_image}" \
    "POSTGRES_HOST=postgres-primary.${NAMESPACE}.svc.cluster.local" \
    "INITDB_SECRET=postgres-app-secrets" \
    "PGO_SUPERUSER_SECRET=postgres-pguser-postgres" \
    "PGO_CA_SECRET=postgres-cluster-cert"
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
if service_in_list media "$SELECTED_SERVICES_NEWLINE"; then
    log "Restoring durable media data/ (tmp excluded)..."
    media_job="$(k3s_ops_job_name "restore-media")"
    media_manifest="${STATE_DIR}/k3s/jobs/${media_job}.yaml"
    media_command="set -eu; test -f '/backup/${BACKUP_REL_ROOT}/artifacts/${BACKUP_ID}/media/data.tar.gz'; rm -rf /media/data /media/tmp; mkdir -p /media; tar -C /media -xzf '/backup/${BACKUP_REL_ROOT}/artifacts/${BACKUP_ID}/media/data.tar.gz' --no-same-owner; test -d /media/data; mkdir -p /media/tmp; chmod 770 /media/data /media/tmp; find /media/data -type d -exec chmod 770 {} +; find /media/data -type f -exec chmod 660 {} +; sync /media/data; echo MEDIA_RESTORED=1"
    k3s_ops_render_helper_common "restore-helper-job.yaml.tmpl" "$media_manifest" "$media_job" "$MEDIA_HELPER_NODE" "$media_command" \
        "RUN_AS_UID=${MEDIA_UID}" "RUN_AS_GID=${MEDIA_GID}" >/dev/null ||
        restore_fail "Could not render the media restore helper Job."
    k3s_ops_run_job_manifest "$media_job" "$media_manifest" 3600 ||
        restore_fail "Media restore helper Job failed; target marker retained for rerun."
    success "Durable media data/ restored."
else
    log "Media is not selected in manifest serviceInventory; skipping media restore."
fi

# ---------------------------------------------------------------------------
# 3. Auth key archive restore on the key host only when auth is selected.
# ---------------------------------------------------------------------------
if service_in_list auth "$SELECTED_SERVICES_NEWLINE"; then
    log "Restoring auth signing keys from age-encrypted archive on ${AUTH_KEY_HOST}..."
    key_job="$(k3s_ops_job_name "restore-keys")"
    key_manifest="${STATE_DIR}/k3s/jobs/${key_job}.yaml"
    expected_kids_csv="${EXPECTED_KIDS[*]}"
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
age -d -i /age-identity/identity.txt "$archive" | tar -C /work/keys -xzf -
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
    key_command="${key_command//@@BACKUP_ROOT@@//backup/${BACKUP_REL_ROOT}/${key_artifact_rel}}"
    key_command="${key_command//@@EXPECTED_KIDS@@/${expected_kids_csv}}"
    k3s_ops_render_helper_common "key-restore-job.yaml.tmpl" "$key_manifest" "$key_job" "$AUTH_KEY_HOST" "$key_command" \
        "KEY_DIR=${HOST_AUTH_KEY_DIR}" \
        "KEY_DIR_TYPE=Directory" \
        "AGE_IDENTITY_SECRET=${AGE_IDENTITY_SECRET}" >/dev/null ||
        restore_fail "Could not render the auth key restore helper Job."
    k3s_ops_verify_helper_job_manifest "$key_manifest" "$AUTH_KEY_HOST" \
        "path: \"${HOST_AUTH_KEY_DIR}\"" >/dev/null ||
        restore_fail "Auth key restore helper Job failed path verification."
    k3s_ops_run_job_manifest "$key_job" "$key_manifest" 1800 ||
        restore_fail "Auth key restore helper Job failed; target marker retained for rerun."
    success "Auth keys restored and verified as the required pair with auth DB."
else
    log "Auth is not selected in manifest serviceInventory; skipping auth key restore."
fi

# ---------------------------------------------------------------------------
# 4. Report-only reconciliation: recorded, never gates restore or starts services.
# ---------------------------------------------------------------------------
if service_in_list media "$SELECTED_SERVICES_NEWLINE"; then
    log "Running report-only media reconcile Job..."
    media_rec_job="$(k3s_ops_job_name "media-reconcile")"
    media_rec_manifest="${STATE_DIR}/k3s/jobs/${media_rec_job}.yaml"
    media_mount_path="${K3S_MEDIA_MOUNT_PATH:-/var/lib/media}"
    if k3s_render_template "${SUBMODULE_DIR}/deploy/k3s/jobs/media-reconcile-job.yaml.tmpl" "$media_rec_manifest" \
        "JOB_NAME=${media_rec_job}" \
        "NAMESPACE=${NAMESPACE}" \
        "NODE_HOST=${MEDIA_HELPER_NODE}" \
        "TOLERATIONS_JSON=$(k3s_ops_tolerations_json)" \
        "RUN_AS_UID=${MEDIA_UID}" \
        "RUN_AS_GID=${MEDIA_GID}" \
        "MEDIA_IMAGE=$(k3s_ops_image_ref media)" \
        "DB_SECRET=postgres-app-secrets" \
        "PGO_CA_SECRET=postgres-cluster-cert" \
        "MEDIA_CLAIM=${MEDIA_PVC_USED:-${K3S_MEDIA_PVC:-media-shared}}" \
        "MEDIA_MOUNT_PATH=${media_mount_path}" \
        "MEDIA_DATA_DIR=${media_mount_path}/data" \
        "MEDIA_TMP_DIR=${media_mount_path}/tmp" >/dev/null 2>&1 &&
        k3s_ops_verify_helper_job_manifest "$media_rec_manifest" "$MEDIA_HELPER_NODE" >/dev/null 2>&1 &&
        k3s_ops_run_job_manifest "$media_rec_job" "$media_rec_manifest" 1800 >/dev/null 2>&1; then
        MEDIA_RECONCILE="clean"
    else
        MEDIA_RECONCILE="drift"
        warn "Media reconcile reported drift or error (report-only; recorded in ${REPORT_PATH})."
    fi
fi

if service_in_list auth "$SELECTED_SERVICES_NEWLINE"; then
    log "Running report-only cross-service reference reconciliation..."
    PRIMARY_POD="$(postgres_primary_pod)"
    if [[ -n "$PRIMARY_POD" ]] && RECONCILE_PSQL_MODE=kubectl \
        RECONCILE_KUBECTL_BIN="$KUBECTL_BIN" \
        RECONCILE_NAMESPACE="$NAMESPACE" \
        RECONCILE_PG_POD="$PRIMARY_POD" \
        RECONCILE_POSTGRES_USER="${POSTGRES_USER:-postgres}" \
        bash "${SCRIPT_DIR}/reconcile-refs.sh" >/dev/null 2>&1; then
        REFS_RECONCILE="clean"
    else
        REFS_RECONCILE="drift"
        warn "Cross-service reference reconciliation reported drift or error (report-only; recorded in ${REPORT_PATH})."
    fi
fi

write_report "complete" "" "" || restore_fail "Restore data replaced but writing final report failed."
RESTORE_REPORT_FINALIZED=true
rm -f "$MARKER"
success "K3s offline data-only restore complete for ${BACKUP_ID} in namespace ${NAMESPACE}."
info "Deployment remains down; report: ${REPORT_PATH}"
info "Recorded release/digest pairing: ${WRITING_RELEASE}"
