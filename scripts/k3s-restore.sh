#!/usr/bin/env bash
#
# scripts/k3s-restore.sh
#
# Same-shape disaster recovery for the K3s fleet. Restore order is fixed:
# verify manifest/artifact checksums and release pairing -> stop workloads ->
# quiesce registry, stage/swap its data directory atomically, resume and verify
# required digests -> restore PostgreSQL to the manifest capture time (or the
# explicit PITR --target-time) through PGO pgBackRest -> restore durable media
# data/ -> restore the age-encrypted auth key archive -> run report-only media
# reconcile and cross-service reference reconciliation (non-empty requires
# explicit sign-off) -> start auth first, verify, then dependent services.
#
# A target marker is written before touching any target; a rerun with the same
# marker drops/recreates the five target databases and replaces media/key
# targets before restoring the same manifest. The marker is removed only on
# success. --drill requires a separate namespace and separate target
# hostPaths/PVCs/registry instance, and refuses to touch live paths.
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
# shellcheck source=lib/host-guard.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/host-guard.sh"
# shellcheck source=lib/k3s-config.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/k3s-config.sh"
# shellcheck source=lib/k3s-runtime.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/k3s-runtime.sh"
# shellcheck source=lib/k3s-ops.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/k3s-ops.sh"
# shellcheck source=lib/k3s-registry.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/k3s-registry.sh"
# shellcheck source=lib/backup-config.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/backup-config.sh"

usage() {
    cat <<'USAGE'
Usage: k3s-restore.sh [manifest-or-backup-id] [options]

Options:
  --values FILE            Fleet values file (required for --drill)
  --namespace NAME         Target namespace (default K3S_NAMESPACE or web-deploy)
  --target-time TIME       pgBackRest PITR target (ISO-8601 UTC); default is
                           the manifest coherent joint captureTime
  --age-identity-secret S  Namespace Secret holding age identity.txt (default
                           AGE_IDENTITY_SECRET or age-restore-identity)
  --yes                    Non-interactive confirmation of target overwrite
  --accept-drift           Accept reconciliation drift / PITR target > capture
  --drill                  Isolated restore drill into a separate namespace and
                           separate PVCs/hostPaths/registry instance
  -h, --help               Show this help

Manifest/artifact files must be available locally and on the fleet backup
export. Helper Jobs read the backup export through the backup PVC; the operator
host does not need node filesystem/NFS mounts.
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

BACKUP_REL_ROOT="${K3S_BACKUP_REL_ROOT:-backups}"
BACKUP_DIR="${BACKUP_DIR:-${PROJECT_DIR}/backups}"
mkdir -p "${STATE_DIR}/k3s/jobs"
chmod 700 "${STATE_DIR}/k3s" "${STATE_DIR}/k3s/jobs"

# ---------------------------------------------------------------------------
# Drill isolation guard: never touch the live namespace/paths/registry.
# ---------------------------------------------------------------------------
if [[ "$DRILL" == true ]]; then
    [[ -n "$VALUES_ARG" ]] || fail "--drill requires an explicit --values file for the isolated drill target."
    [[ -n "$NAMESPACE_ARG" ]] || fail "--drill requires an explicit --namespace distinct from the live namespace."
    default_values="${SUBMODULE_DIR}/deploy/k3s/values/starter-values.yaml"
    live_ns="${LIVE_NS_ENV}"
    # Read the live namespace from the default live values/env when possible.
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
    [[ "$AGE_IDENTITY_SECRET" != "age-restore-identity" || -n "${K3S_DRILL_AGE_IDENTITY_SECRET:-}" ]] ||
        warn "Drill uses age identity Secret '${AGE_IDENTITY_SECRET}' in the drill namespace."
    warn "Drill mode: target namespace ${NAMESPACE}, values ${VALUES_FILE}; live namespace/data/registry are refused."
fi

if ! backup_config_init; then
    fail "Invalid fleet backup configuration in ${VALUES_FILE}."
fi

[[ -n "$BACKUP_HOST" && -n "$MEDIA_HOST" ]] || fail "backup/media export hosts are not resolved from ${VALUES_FILE}."
[[ -n "$REGISTRY_HOST" && -n "$REGISTRY_DATA_DIR" && -n "$HOST_AUTH_KEY_DIR" ]] ||
    fail "registry/auth-key host and paths are required in ${VALUES_FILE}."
command -v "$KUBECTL_BIN" >/dev/null 2>&1 || fail "kubectl not found (${KUBECTL_BIN})."

"$KUBECTL_BIN" -n "$NAMESPACE" get namespace "$NAMESPACE" >/dev/null 2>&1 ||
    fail "Target namespace ${NAMESPACE} does not exist. For a drill, provision the isolated namespace/rollout first."

# ---------------------------------------------------------------------------
# Resolve and validate manifest + artifact catalog.
# ---------------------------------------------------------------------------
if [[ -z "$BACKUP_ARG" ]]; then
    shopt -s nullglob
    candidates=("${BACKUP_DIR}"/manifests/full_*.json)
    shopt -u nullglob
    (( ${#candidates[@]} > 0 )) || fail "No current-shape K3s manifests found in ${BACKUP_DIR}/manifests."
    if [[ -n "$TARGET_TIME_ARG" ]]; then
        want_epoch="$(date -u -d "$TARGET_TIME_ARG" +%s 2>/dev/null || true)"
        [[ "$want_epoch" =~ ^[0-9]+$ ]] || fail "Invalid --target-time '${TARGET_TIME_ARG}'."
        BACKUP_FILE=""
        best_epoch=-1
        for candidate in "${candidates[@]}"; do
            ct="$(sed -nE 's/.*"captureTime"[[:space:]]*:[[:space:]]*"([^"]+)".*/\1/p' "$candidate" | head -n1)"
            ce="$(date -u -d "$ct" +%s 2>/dev/null || true)"
            [[ "$ce" =~ ^[0-9]+$ ]] || continue
            if (( ce <= want_epoch && ce > best_epoch )); then
                best_epoch="$ce"
                BACKUP_FILE="$candidate"
            fi
        done
        [[ -n "$BACKUP_FILE" ]] || fail "No manifest has captureTime <= ${TARGET_TIME_ARG}."
    else
        BACKUP_FILE="$(printf '%s\n' "${candidates[@]}" | LC_ALL=C sort | tail -n1)"
    fi
elif [[ "$BACKUP_ARG" != /* && "$BACKUP_ARG" != */* && -f "${BACKUP_DIR}/manifests/${BACKUP_ARG}.json" ]]; then
    BACKUP_FILE="${BACKUP_DIR}/manifests/${BACKUP_ARG}.json"
elif [[ -f "$BACKUP_ARG" ]]; then
    BACKUP_FILE="$(realpath -- "$BACKUP_ARG")"
else
    fail "Backup manifest '${BACKUP_ARG}' not found locally (copy it from the backup export manifests/ directory)."
fi
[[ -f "$BACKUP_FILE" ]] || fail "Backup manifest not found: ${BACKUP_FILE}"

manifest_field() {
    local field="$1"
    sed -nE "s/.*\"${field}\"[[:space:]]*:[[:space:]]*\"?([^\",}]+)\"?.*/\1/p" "$BACKUP_FILE" | head -n1
}

manifest_image_digests() {
    sed -n '/"imageDigests"[[:space:]]*:[[:space:]]*{/,/}/p' "$BACKUP_FILE" |
        grep -oE '"[A-Za-z0-9_-]+"[[:space:]]*:[[:space:]]*"sha256:[0-9a-f]{64}"' |
        sed -E 's/^"([^"]+)"[[:space:]]*:[[:space:]]*"(sha256:[0-9a-f]{64})"$/\1 \2/'
}
BACKUP_ID="$(manifest_field backupId)"
CAPTURE_TIME="$(manifest_field captureTime)"
WRITING_RELEASE="$(manifest_field writingRelease)"
[[ -n "$BACKUP_ID" && "$BACKUP_ID" == full_* ]] ||
    fail "File '${BACKUP_FILE}' is not a current-shape K3s backup manifest (old archives are unsupported)."
[[ -n "$CAPTURE_TIME" ]] || fail "Manifest is missing captureTime."
[[ -n "$WRITING_RELEASE" ]] || fail "Manifest is missing writingRelease release/digest pairing."

MANIFEST_DIR="$(dirname -- "$BACKUP_FILE")"
if [[ "$MANIFEST_DIR" == */manifests ]]; then
    MANIFEST_ROOT="$(dirname -- "$MANIFEST_DIR")"
else
    MANIFEST_ROOT="$BACKUP_DIR"
fi
if [[ -f "${BACKUP_FILE}.sha256" ]]; then
    expected="$(head -n1 "${BACKUP_FILE}.sha256" | cut -d' ' -f1)"
    actual="$(sha256sum "$BACKUP_FILE" | cut -d' ' -f1)"
    [[ -n "$expected" && "$expected" == "$actual" ]] || fail "Manifest checksum verification failed."
fi

# Target time selection and PITR guard.
TARGET_TIME="${TARGET_TIME_ARG:-$CAPTURE_TIME}"
[[ -n "$TARGET_TIME" ]] || fail "Target time is empty."
target_epoch="$(date -u -d "$TARGET_TIME" +%s 2>/dev/null || true)"
capture_epoch="$(date -u -d "$CAPTURE_TIME" +%s 2>/dev/null || true)"
[[ "$target_epoch" =~ ^[0-9]+$ && "$capture_epoch" =~ ^[0-9]+$ ]] ||
    fail "Invalid restore target time '${TARGET_TIME}' (ISO-8601 expected)."
if (( target_epoch < capture_epoch )); then
    fail "PITR target ${TARGET_TIME} is before manifest capture ${CAPTURE_TIME}; choose a manifest with captureTime <= target (omit the manifest argument to select automatically)."
fi
if (( target_epoch > capture_epoch )) && [[ "$ACCEPT_DRIFT" != true ]]; then
    fail "PITR target ${TARGET_TIME} is after the media/registry/key capture ${CAPTURE_TIME}; rerun with --accept-drift after operator sign-off (missing media/registry for T > C)."
fi

# The current Helm/state release digest pairing must match the manifest or
# workloads would boot images not present in the restored registry.
mapfile -t RELEASE_DIGEST_LINES < <(manifest_image_digests)
RELEASE_DIGEST_COUNT="${#RELEASE_DIGEST_LINES[@]}"
(( RELEASE_DIGEST_COUNT > 0 )) || fail "Manifest has no imageDigests entries for the recorded release pair."
for line in "${RELEASE_DIGEST_LINES[@]}"; do
    svc="${line%% *}"
    want="${line#* }"
    have="$(k3s_ops_image_digest "$svc" 2>/dev/null || true)"
    [[ -n "$have" ]] || fail "No recorded current image digest for ${svc}; run k3s-deploy.sh with the manifest's release digests before restoring."
    [[ "$have" == "$want" ]] ||
        fail "Current recorded ${svc} digest ${have} does not match manifest release digest ${want}; redeploy/roll back Helm to the recorded release before restore."
done

# Deterministic key catalog selection: choose the newest key-operation/full
# key archive with captureTime <= target, not merely the manifest's original
# archive, because rotations may occur after the base backup.
catalog_entries=("${MANIFEST_ROOT}/catalog/entries"/*.json)
[[ ${#catalog_entries[@]} -gt 0 ]] || fail "No key catalog entries found under ${MANIFEST_ROOT}/catalog/entries."
KEY_ENTRY_PATH=""
best_key_epoch=-1
for entry in "${catalog_entries[@]}"; do
    [[ -f "$entry" ]] || continue
    etype="$(sed -nE 's/.*"entryType"[[:space:]]*:[[:space:]]*"([^"]+)".*/\1/p' "$entry" | head -n1)"
    case "$etype" in key-archive|key-operation) ;; *) continue ;; esac
    ct="$(sed -nE 's/.*"captureTime"[[:space:]]*:[[:space:]]*"([^"]+)".*/\1/p' "$entry" | head -n1)"
    ce="$(date -u -d "$ct" +%s 2>/dev/null || true)"
    [[ "$ce" =~ ^[0-9]+$ ]] || continue
    if (( ce <= target_epoch && ce > best_key_epoch )); then
        best_key_epoch="$ce"
        KEY_ENTRY_PATH="$entry"
    fi
done
[[ -n "$KEY_ENTRY_PATH" ]] || fail "No key archive catalog entry with captureTime <= target ${TARGET_TIME}."
key_artifact_rel="$(sed -nE 's/.*"path":"([^"]+)".*/\1/p' "$KEY_ENTRY_PATH" | head -n1)"
key_artifact_sha="$(sed -nE 's/.*"sha256":"([0-9a-f]{64})".*/\1/p' "$KEY_ENTRY_PATH" | head -n1)"
key_artifact_size="$(sed -nE 's/.*"size":([0-9]+).*/\1/p' "$KEY_ENTRY_PATH" | head -n1)"
[[ -n "$key_artifact_rel" && -n "$key_artifact_sha" && -n "$key_artifact_size" ]] ||
    fail "Key catalog entry is missing artifact path/checksum/size."
[[ "$key_artifact_rel" == artifacts/*/keys/* || "$key_artifact_rel" == artifacts/keys/* ]] ||
    fail "Key archive path '${key_artifact_rel}' is not a key archive artifact."
# Validate expected KIDs referenced by the selected catalog entry.
mapfile -t EXPECTED_KIDS < <(sed -nE 's/.*"kids"[[:space:]]*:[[:space:]]*\[([^]]*)\].*/\1/p' "$KEY_ENTRY_PATH" | tr ',' '\n' | tr -d '" ' | sed '/^$/d')
(( ${#EXPECTED_KIDS[@]} > 0 )) || fail "Selected key catalog entry has no KIDs."
for kid in "${EXPECTED_KIDS[@]}"; do
    [[ "$kid" =~ ^[A-Za-z0-9_-]+$ ]] || fail "Key catalog entry contains an invalid KID: ${kid}"
done

# Parse manifest artifacts (relative to /backup/<backup root>/artifacts/<backupId>/).
artifact_lines="$(grep -oE '\{"path":"[^"]+","sha256":"[0-9a-f]{64}","size":[0-9]+\}' "$BACKUP_FILE" || true)"
[[ -n "$artifact_lines" ]] || fail "Manifest contains no verifiable artifact entries."
declare -a ART_RELS=()
declare -a ART_SHAS=()
declare -a ART_SIZES=()
while IFS= read -r line; do
    [[ -n "$line" ]] || continue
    rel="$(sed -nE 's/.*"path":"([^"]+)".*/\1/p' <<<"$line")"
    sha="$(sed -nE 's/.*"sha256":"([0-9a-f]{64})".*/\1/p' <<<"$line")"
    size="$(sed -nE 's/.*"size":([0-9]+).*/\1/p' <<<"$line")"
    [[ -n "$rel" && -n "$sha" && -n "$size" ]] || fail "Malformed artifact entry in manifest: ${line}"
    ART_RELS+=("$rel")
    ART_SHAS+=("$sha")
    ART_SIZES+=("$size")
done <<<"$artifact_lines"
found_media=false
found_registry=false
for rel in "${ART_RELS[@]}"; do
    [[ "$rel" == media/data.tar.gz ]] && found_media=true
    [[ "$rel" == registry/data.tar.gz ]] && found_registry=true
done
[[ "$found_media" == true && "$found_registry" == true ]] ||
    fail "Manifest is incomplete: media/data.tar.gz and registry/data.tar.gz are required for fleet restore."

# Exact deployment/service inventory check.
for req in auth media message speech app; do
    grep -q "\"${req}\"" "$BACKUP_FILE" || fail "Manifest is missing service ${req} in its inventory."
done

log "Manifest ${BACKUP_ID} capture=${CAPTURE_TIME} target=${TARGET_TIME} release=${WRITING_RELEASE} (${RELEASE_DIGEST_COUNT} digests)."

# ---------------------------------------------------------------------------
# Artifact preflight in a pinned helper Job before touching targets.
# ---------------------------------------------------------------------------
HELPER_NODE="${K3S_HELPER_NODE:-$BACKUP_TIMER_HOST}"
[[ -n "$HELPER_NODE" ]] || HELPER_NODE="$(k3s_host_with_role "$VALUES_FILE" k3s-control-plane | head -n1)"
[[ -n "$HELPER_NODE" ]] || fail "Could not resolve a cluster node for restore helper Jobs."
BACKUP_HELPER_NODE="$HELPER_NODE"
MEDIA_HELPER_NODE="$(k3s_host_with_role "$VALUES_FILE" nfs-media-export || true)"
[[ -n "$MEDIA_HELPER_NODE" ]] || MEDIA_HELPER_NODE="$HELPER_NODE"

verify_helpers_available() {
    k3s_ops_image_ref opsTools >/dev/null || fail "Resolve/build the ops-tools image digest before restoring (k3s-deploy.sh)."
    k3s_ops_image_ref media >/dev/null || fail "Resolve/build the media image digest before restoring (k3s-deploy.sh)."
    k3s_ops_image_ref auth >/dev/null || fail "Resolve/build the auth image digest before restoring (k3s-deploy.sh)."
    "$KUBECTL_BIN" -n "$NAMESPACE" get secret "$AGE_IDENTITY_SECRET" >/dev/null 2>&1 ||
        fail "age identity Secret '${AGE_IDENTITY_SECRET}' is missing in namespace ${NAMESPACE}. Create it out of band from the offline age identity before restoring keys."
    "$KUBECTL_BIN" -n "$NAMESPACE" get secret "$AGE_IDENTITY_SECRET" -o jsonpath='{.data.identity\.txt}' 2>/dev/null | grep -q . ||
        fail "age identity Secret '${AGE_IDENTITY_SECRET}' must contain key 'identity.txt'."
}
verify_helpers_available

preflight_command="set -eu"
add_artifact_check() {
    local abs_path="$1" sha="$2" size="$3"
    preflight_command+="; test -f '${abs_path}'; test \$(stat -c '%s' '${abs_path}') = '${size}'; test \$(sha256sum '${abs_path}' | cut -d' ' -f1) = '${sha}'"
}
for i in "${!ART_RELS[@]}"; do
    add_artifact_check "/backup/${BACKUP_REL_ROOT}/artifacts/${BACKUP_ID}/${ART_RELS[$i]}" "${ART_SHAS[$i]}" "${ART_SIZES[$i]}"
done
add_artifact_check "/backup/${BACKUP_REL_ROOT}/${key_artifact_rel}" "$key_artifact_sha" "$key_artifact_size"
preflight_command+="; echo ARTIFACTS_VERIFIED=1"

log "Verifying manifest artifacts on the backup export..."
pre_job="$(k3s_ops_job_name "restore-verify")"
pre_manifest="${STATE_DIR}/k3s/jobs/${pre_job}.yaml"
mkdir -p "${STATE_DIR}/k3s/jobs"
# shellcheck disable=SC2153
k3s_ops_render_helper_common "restore-helper-job.yaml.tmpl" "$pre_manifest" "$pre_job" "$BACKUP_HELPER_NODE" "$preflight_command" \
    "RUN_AS_UID=${BACKUP_UID}" "RUN_AS_GID=${BACKUP_GID}" >/dev/null ||
    fail "Could not render the artifact verification helper Job."
k3s_ops_run_job_manifest "$pre_job" "$pre_manifest" 900 ||
    fail "Artifact verification failed; incomplete/tampered backup set rejected before touching targets."
grep -Fq 'ARTIFACTS_VERIFIED=1' "${STATE_DIR}/k3s/jobs/${pre_job}.log" ||
    fail "Artifact verification helper did not report success."
log "All manifest and key archive artifacts verified."

# ---------------------------------------------------------------------------
# Target marker + workload stop/replica preservation.
# ---------------------------------------------------------------------------
MARKER="${STATE_DIR}/restore-target-${NAMESPACE}.json"
REPLICAS_FILE="${STATE_DIR}/restore-replicas-${NAMESPACE}.env"
if [[ -f "$MARKER" ]]; then
    marker_id="$(sed -nE 's/.*"backupId"[[:space:]]*:[[:space:]]*"([^"]+)".*/\1/p' "$MARKER" | head -n1)"
    marker_ns="$(sed -nE 's/.*"namespace"[[:space:]]*:[[:space:]]*"([^"]+)".*/\1/p' "$MARKER" | head -n1)"
    [[ "$marker_id" == "$BACKUP_ID" && "$marker_ns" == "$NAMESPACE" ]] ||
        fail "A restore marker for ${marker_id} in ${marker_ns:-?} exists; finish that restore before restoring ${BACKUP_ID} in ${NAMESPACE}."
    log "Resuming interrupted restore of ${BACKUP_ID} in ${NAMESPACE} from target marker."
fi
if [[ "$ASSUME_YES" != true ]]; then
    printf 'Restore %s (capture %s, target %s) into namespace %s?\n' \
        "$BACKUP_ID" "$CAPTURE_TIME" "$TARGET_TIME" "$NAMESPACE"
    printf 'Targets: registry data %s, PostgreSQL cluster, media export %s, auth keys %s\n' \
        "$REGISTRY_DATA_DIR" "$MEDIA_EXPORT_DIR" "$HOST_AUTH_KEY_DIR"
    printf 'Continue? [y/N] '
    read -r reply || fail "No confirmation received; use --yes to run non-interactively."
    [[ "$reply" =~ ^[Yy]$ ]] || { log "Aborted."; exit 1; }
fi
if [[ ! -f "$MARKER" ]]; then
    printf '{"backupId":"%s","namespace":"%s","targetTime":"%s","startedAt":"%s"}\n' \
        "$BACKUP_ID" "$NAMESPACE" "$TARGET_TIME" "$(date -u +%Y-%m-%dT%H:%M:%SZ)" >"$MARKER"
    chmod 600 "$MARKER"
fi

if [[ ! -f "$REPLICAS_FILE" ]]; then
    : >"$REPLICAS_FILE"
    chmod 600 "$REPLICAS_FILE"
fi
for svc in app caddy tunnel auth media message speech; do
    if "$KUBECTL_BIN" -n "$NAMESPACE" get deployment "$svc" >/dev/null 2>&1; then
        if ! grep -q "^${svc}=" "$REPLICAS_FILE"; then
            replicas="$("$KUBECTL_BIN" -n "$NAMESPACE" get deployment "$svc" -o jsonpath='{.spec.replicas}' 2>/dev/null || true)"
            [[ "$replicas" =~ ^[0-9]+$ ]] || replicas=0
            printf '%s=%s\n' "$svc" "$replicas" >>"$REPLICAS_FILE"
        fi
    fi
done

stop_workloads() {
    local svc
    for svc in caddy tunnel app message speech media auth; do
        if "$KUBECTL_BIN" -n "$NAMESPACE" get deployment "$svc" >/dev/null 2>&1; then
            "$KUBECTL_BIN" -n "$NAMESPACE" scale deployment "$svc" --replicas=0 >/dev/null
        fi
    done
    local deadline=$(( $(date +%s) + 240 ))
    while true; do
        running="$("$KUBECTL_BIN" -n "$NAMESPACE" get pods \
            -l 'app.kubernetes.io/name in (app,caddy,tunnel,auth,media,message,speech)' \
            --field-selector=status.phase=Running -o name 2>/dev/null || true)"
        [[ -z "$running" ]] && return 0
        (( $(date +%s) < deadline )) ||
            fail "Workloads are still running in ${NAMESPACE}: ${running//$'\n'/, }. Stop them before restoring."
        sleep 2
    done
}
log "Stopping all application workloads in ${NAMESPACE}..."
stop_workloads

# ---------------------------------------------------------------------------
# 1. Registry: quiesce, staged atomic restore, resume, verify required digests.
# ---------------------------------------------------------------------------
log "Quiescing registry on ${REGISTRY_HOST}..."
k3s_registry_restore_quiesce ||
    fail "Could not quiesce the registry static pod; restore aborted before touching targets."
REGISTRY_QUIESCED=true
registry_restore_cleanup() {
    if [[ "${REGISTRY_QUIESCED:-false}" == "true" ]]; then
        k3s_registry_restore_quiesce >/dev/null 2>&1 || true
        warn "Registry restore did not complete; static manifest is disabled (.disabled). Re-run k3s-restore.sh to resume; registry traffic stays blocked until verified."
    fi
}
trap registry_restore_cleanup EXIT

log "Staging and atomically swapping restored registry data directory..."
k3s_registry_restore_archive "${BACKUP_REL_ROOT}/artifacts/${BACKUP_ID}" "registry/data.tar.gz" ||
    fail "Registry archive extraction/swap failed; live registry remains quiesced and target marker is retained for rerun."

# Write the read-write config while the static manifest is still disabled.
reg_config_cmd="$(k3s_registry_config_helper_command false)"
k3s_registry_helper_job "registry-mode" "$reg_config_cmd" false true >/dev/null ||
    fail "Could not write restored registry read-write config."
k3s_registry_restore_resume ||
    fail "Could not re-enable the restored registry static pod."

# Verify every digest required by the recorded release exists with the exact
# digest in the restored registry. A failure fails closed by disabling the
# registry static manifest again.
log "Verifying recorded release image digests in the restored registry..."
release_digest_file="${STATE_DIR}/k3s/restore-release-digests-${BACKUP_ID}.txt"
printf '%s\n' "${RELEASE_DIGEST_LINES[@]}" >"$release_digest_file"
chmod 600 "$release_digest_file"
if ! k3s_registry_verify_release_lines "$release_digest_file"; then
    fail "Restored registry digest verification failed; leaving registry disabled (quiesced) and workloads stopped. Restore a matching registry archive/backup or inspect the failure before retrying."
fi
REGISTRY_QUIESCED=false
MANIFEST_DIGEST_FILE="${STATE_DIR}/k3s/restore-manifest-digests.env"
: >"$MANIFEST_DIGEST_FILE"
while IFS= read -r line; do
    svc="${line%% *}"
    digest="${line#* }"
    [[ -n "$svc" && "$digest" =~ ^sha256:[0-9a-f]{64}$ ]] || continue
    printf '%s_DIGEST=%s\n' "$svc" "$digest" >>"$MANIFEST_DIGEST_FILE"
done <<<"${RELEASE_DIGEST_LINES[*]}"
chmod 600 "$MANIFEST_DIGEST_FILE"
export K3S_IMAGE_DIGEST_FILE_OVERRIDE="$MANIFEST_DIGEST_FILE"
success "Registry restored, resumed, and required digests verified."

# ---------------------------------------------------------------------------
# 2. PostgreSQL restore via PGO pgBackRest to target time T.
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

log "Waiting for PostgreSQL primary before reset..."
PRIMARY_POD="$(wait_postgres_ready 300)" ||
    fail "PostgreSQL primary is not available in ${NAMESPACE}; cannot perform restore."

for db in auth media message speech app; do
    log "Dropping target logical database '${db}' (clean target; rerun-safe)..."
    "$KUBECTL_BIN" -n "$NAMESPACE" exec "$PRIMARY_POD" -c database -- \
        psql -U "${POSTGRES_USER:-postgres}" -d postgres -v ON_ERROR_STOP=1 \
        -c "DROP DATABASE IF EXISTS \"${db}\" WITH (FORCE);" >/dev/null ||
        fail "Failed to drop target database '${db}'."
done

pg_target="$(date -u -d "@${target_epoch}" '+%Y-%m-%d %H:%M:%S+00')"
log "Requesting PGO pgBackRest restore to ${pg_target} (stanza db, repo1)..."
restore_patch="$(printf '{"spec":{"backups":{"pgbackrest":{"restore":{"enabled":true,"repoName":"repo1","options":["--type=time","--target=%s","--target-action=promote"]}}}}}' "$pg_target")"
"$KUBECTL_BIN" -n "$NAMESPACE" patch postgrescluster postgres --type=merge -p "$restore_patch" >/dev/null ||
    fail "Could not configure PGO restore on PostgresCluster postgres."

# PGO performs the restore when the PostgresCluster instance pods are
# recreated. Delete existing pods; the operator recreates them from the restore
# repository and then resumes normal cluster management.
"$KUBECTL_BIN" -n "$NAMESPACE" delete pods \
    -l postgres-operator.crunchydata.com/cluster=postgres \
    --wait=false >/dev/null 2>&1 || true
PRIMARY_POD="$(wait_postgres_ready 900)" ||
    fail "PostgreSQL did not become ready after PGO restore (target ${pg_target}); inspect PGO restore status/logs and rerun after fixing, or inspect named recovery action in docs/backup-restore.md."

# Remove the one-shot restore block so future restarts do not re-restore.
"$KUBECTL_BIN" -n "$NAMESPACE" patch postgrescluster postgres --type=json \
    -p '[{"op":"remove","path":"/spec/backups/pgbackrest/restore"}]' >/dev/null 2>&1 || true
log "PostgreSQL restore to ${pg_target} complete; initdb will not recreate dropped DBs automatically."

# Re-run the idempotent logical role/database provisioning owner if any target
# database dropped/recreated by the restore is absent (never migrates schema).
initdb_job="$(k3s_ops_job_name "postgres-initdb")"
initdb_manifest="${STATE_DIR}/k3s/jobs/${initdb_job}.yaml"
k3s_render_template "${SUBMODULE_DIR}/deploy/k3s/postgres/initdb-job.yaml.tmpl" "$initdb_manifest" \
    "JOB_NAME=${initdb_job}" \
    "NAMESPACE=${NAMESPACE}" \
    "POSTGRES_IMAGE=${POSTGRES_IMAGE:?digest-pinned postgres image is required}" \
    "POSTGRES_HOST=postgres-primary.${NAMESPACE}.svc.cluster.local" \
    "INITDB_SECRET=postgres-app-secrets" \
    "PGO_SUPERUSER_SECRET=postgres-pguser-postgres" \
    "PGO_CA_SECRET=postgres-cluster-cert"
"$KUBECTL_BIN" -n "$NAMESPACE" apply -f "$initdb_manifest" >/dev/null
k3s_ops_wait_job "$initdb_job" 320 || {
    "$KUBECTL_BIN" -n "$NAMESPACE" logs "job/${initdb_job}" --all-containers >&2 2>/dev/null || true
    k3s_ops_job_cleanup "$initdb_job"
    fail "initdb provisioning Job failed after PostgreSQL restore."
}
k3s_ops_job_cleanup "$initdb_job"
success "PostgreSQL restored to ${TARGET_TIME}."

# ---------------------------------------------------------------------------
# 3. Media durable data/ restore (never tmp/tmp/tus).
# ---------------------------------------------------------------------------
log "Restoring durable media data/ (tmp preserved)..."
media_job="$(k3s_ops_job_name "restore-media")"
media_manifest="${STATE_DIR}/k3s/jobs/${media_job}.yaml"
media_command="set -eu; test -f '/backup/${BACKUP_REL_ROOT}/artifacts/${BACKUP_ID}/media/data.tar.gz'; rm -rf /media/data; mkdir -p /media /media/tmp/tus; tar -C /media -xzf '/backup/${BACKUP_REL_ROOT}/artifacts/${BACKUP_ID}/media/data.tar.gz' --no-same-owner; test -d /media/data; mkdir -p /media/tmp/tus; find /media/data -type d -exec chmod 770 {} +; find /media/data -type f -exec chmod 660 {} +; sync /media/data; echo MEDIA_RESTORED=1"
k3s_ops_render_helper_common "restore-helper-job.yaml.tmpl" "$media_manifest" "$media_job" "$MEDIA_HELPER_NODE" "$media_command" \
    "RUN_AS_UID=${MEDIA_UID}" "RUN_AS_GID=${MEDIA_GID}" >/dev/null ||
    fail "Could not render the media restore helper Job."
if ! k3s_ops_run_job_manifest "$media_job" "$media_manifest" 3600; then
    fail "Media restore helper Job failed; target marker retained for rerun."
fi
success "Durable media data/ restored."

# ---------------------------------------------------------------------------
# 4. Auth key archive restore on the key host (shared key-operation path).
# ---------------------------------------------------------------------------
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
    fail "Could not render the auth key restore helper Job."
k3s_ops_verify_helper_job_manifest "$key_manifest" "$AUTH_KEY_HOST" \
    "path: \"${HOST_AUTH_KEY_DIR}\"" >/dev/null ||
    fail "Auth key restore helper Job failed path verification."
if ! k3s_ops_run_job_manifest "$key_job" "$key_manifest" 1800; then
    fail "Auth key restore helper Job failed (wrong age identity or corrupt archive); target marker retained for rerun."
fi
success "Auth keys restored and verified as the required pair with auth DB."

# ---------------------------------------------------------------------------
# 5. Report-only reconciliation before exposing traffic.
# ---------------------------------------------------------------------------
drift=false
log "Running media reconcile --report..."
media_rec_job="$(k3s_ops_job_name "media-reconcile")"
media_rec_manifest="${STATE_DIR}/k3s/jobs/${media_rec_job}.yaml"
media_mount_path="${K3S_MEDIA_MOUNT_PATH:-/var/lib/media}"
k3s_render_template "${SUBMODULE_DIR}/deploy/k3s/jobs/media-reconcile-job.yaml.tmpl" "$media_rec_manifest" \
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
    "MEDIA_TMP_DIR=${media_mount_path}/tmp" \
    "MEDIA_TUS_DIR=${media_mount_path}/tmp/tus"
k3s_ops_verify_helper_job_manifest "$media_rec_manifest" "$MEDIA_HELPER_NODE" ||
    fail "Media reconcile Job manifest failed helper safety verification."
if ! k3s_ops_run_job_manifest "$media_rec_job" "$media_rec_manifest" 1800; then
    drift=true
    warn "Media reconcile reported drift (report-only; no data was modified)."
    cat "${STATE_DIR}/k3s/jobs/${media_rec_job}.log" >&2 2>/dev/null || true
fi

log "Running cross-service reference reconciliation report..."
PRIMARY_POD="$(postgres_primary_pod)"
[[ -n "$PRIMARY_POD" ]] || fail "PostgreSQL primary pod disappeared before reconciliation."
if ! RECONCILE_PSQL_MODE=kubectl \
    RECONCILE_KUBECTL_BIN="$KUBECTL_BIN" \
    RECONCILE_NAMESPACE="$NAMESPACE" \
    RECONCILE_PG_POD="$PRIMARY_POD" \
    RECONCILE_POSTGRES_USER="${POSTGRES_USER:-postgres}" \
    bash "${SCRIPT_DIR}/lib/reconcile-refs.sh"; then
    drift=true
    warn "Cross-service reference reconciliation reported drift."
fi

if [[ "$drift" == true && "$ACCEPT_DRIFT" != true ]]; then
    if [[ "$ASSUME_YES" == true ]]; then
        fail "Reconciliation reported drift; workloads remain stopped. Rerun with --accept-drift after operator sign-off."
    fi
    printf 'Reconciliation reported drift. Type "accept drift" to record sign-off and expose traffic: '
    read -r drift_reply || fail "No sign-off received; workloads remain stopped."
    [[ "$drift_reply" == "accept drift" ]] ||
        fail "Sign-off not accepted; workloads remain stopped."
    log "Operator accepted reconciliation drift; recording sign-off."
    printf '{"backupId":"%s","namespace":"%s","signedOffAt":"%s","driftAccepted":true,"targetTime":"%s"}\n' \
        "$BACKUP_ID" "$NAMESPACE" "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "$TARGET_TIME" \
        >"${STATE_DIR}/restore-signoff-${NAMESPACE}.json"
    chmod 600 "${STATE_DIR}/restore-signoff-${NAMESPACE}.json"
fi

# ---------------------------------------------------------------------------
# 6. Start workloads: auth first and verify, then dependents/app/perimeter.
# ---------------------------------------------------------------------------
start_service() {
    local svc="$1" replicas
    replicas="$(sed -nE "s/^${svc}=([0-9]+)$/\\1/p" "$REPLICAS_FILE" | tail -n1)"
    [[ "${replicas:-}" =~ ^[0-9]+$ ]] || return 0
    (( replicas > 0 )) || return 0
    "$KUBECTL_BIN" -n "$NAMESPACE" scale deployment "$svc" --replicas="$replicas" >/dev/null
    "$KUBECTL_BIN" -n "$NAMESPACE" rollout status "deployment/${svc}" --timeout=300s >/dev/null ||
        fail "Deployment ${svc} did not become ready after restore."
}

log "Starting auth first..."
start_service auth
if "$KUBECTL_BIN" -n "$NAMESPACE" get deployment auth >/dev/null 2>&1; then
    public_origin="$(k3s_value "$VALUES_FILE" publicOrigin || true)"
    [[ -n "$public_origin" ]] || fail "values publicOrigin is required to verify restored auth JWKS; dependent workloads remain stopped."
    command -v curl >/dev/null 2>&1 || fail "curl is required to verify restored auth JWKS; dependent workloads remain stopped."
    jwks_ok=false
    jwks_body=""
    for _ in 1 2 3 4 5 6 7 8 9 10; do
        if jwks_body="$(curl -fsS --max-time 10 "${public_origin%/}/.well-known/jwks.json" 2>/dev/null)" &&
           [[ "$jwks_body" == *'"keys"'* ]]; then
            jwks_ok=true
            break
        fi
        sleep 2
    done
    [[ "$jwks_ok" == true ]] ||
        fail "Could not verify restored auth JWKS at ${public_origin%/}/.well-known/jwks.json; dependent workloads remain stopped."
fi

for svc in media message speech app caddy tunnel; do
    start_service "$svc"
done

rm -f "$MARKER" "$REPLICAS_FILE"
trap - EXIT
success "K3s restore complete for ${BACKUP_ID} in namespace ${NAMESPACE}."
info "Recorded release/digest pairing: ${WRITING_RELEASE}"
if [[ -f "$BACKUP_FILE" ]]; then
    grep -oE '"(app|caddy|tunnel|auth|media|message|speech|opsTools|postgresInitdb)"[[:space:]]*:[[:space:]]*"sha256:[0-9a-f]{64}"' "$BACKUP_FILE" | sed 's/^/  /' || true
fi
