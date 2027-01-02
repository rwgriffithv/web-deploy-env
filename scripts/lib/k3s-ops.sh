#!/usr/bin/env bash
# shellcheck disable=SC2016 # kubectl go-template strings contain literal $ variables
#
# scripts/lib/k3s-ops.sh
#
# Shared K3s deployment helpers used by the lifecycle, key, and backup
# scripts. Source this file; defines functions only.
#
# Callers initialize the runtime first (k3s_runtime_init) so VALUES_FILE,
# NAMESPACE, PROJECT_DIR, SUBMODULE_DIR, KUBECTL_BIN and HELM_BIN are set.

k3s_ops_role_metadata_path() {
    printf '%s/k3s/k3s-role-hosts.json' "$STATE_DIR"
}

k3s_ops_image_digest_file() {
    printf '%s/k3s/k3s-image-digests.env' "$STATE_DIR"
}

k3s_ops_write_role_metadata() {
    local path roles_json rendered
    path="$(k3s_ops_role_metadata_path)"
    roles_json="$(k3s_hosts_json "$VALUES_FILE")" || return 1
    mkdir -p "$(dirname -- "$path")"
    chmod 700 "$STATE_DIR" "$(dirname -- "$path")"
    rendered="$(mktemp "${path}.XXXXXX")" || return 1
    cat >"$rendered" <<JSON
{
  "namespace": "${NAMESPACE}",
  "valuesFile": "${VALUES_FILE}",
  "roles": ${roles_json},
  "exportHosts": {
    "media": "$(k3s_export_host "$VALUES_FILE" media)",
    "backup": "$(k3s_export_host "$VALUES_FILE" backup)",
    "registry": "$(k3s_export_host "$VALUES_FILE" registry)",
    "authKeys": "$(k3s_export_host "$VALUES_FILE" authKeys)",
    "backupTimer": "$(k3s_export_host "$VALUES_FILE" backupTimer)"
  }
}
JSON
    chmod 600 "$rendered"
    if ! idempotency_write_if_changed "$path" "$rendered" 600; then
        rm -f "$rendered"
        return 1
    fi
    rm -f "$rendered"
    return 0
}

# Extract sorted key=base64 lines from the data map of a Secret YAML document.
k3s_ops_secret_data_lines() {
    awk '
        /^data:[[:space:]]*(\{\})?[[:space:]]*$/ { in_data = ($0 !~ /\{\}/); next }
        in_data && /^[^[:space:]]/ { in_data = 0 }
        in_data && /^  [A-Za-z0-9._-]+:/ {
            line = $0
            sub(/^  /, "", line)
            key = line
            sub(/:.*/, "", key)
            val = line
            sub(/^[^:]*:[[:space:]]?/, "", val)
            gsub(/^"|"$/, "", val)
            print key "=" val
        }
    ' | LC_ALL=C sort
}

# k3s_ops_secret_yaml_matches_current <name> <desired-yaml-file>
# Success when the current Secret .data map exactly matches desired YAML data.
k3s_ops_secret_yaml_matches_current() {
    local name="$1" desired_yaml_file="$2"
    local desired_lines current_yaml current_lines
    [[ -f "$desired_yaml_file" ]] || return 1
    desired_lines="$(k3s_ops_secret_data_lines <"$desired_yaml_file")"
    current_yaml="$("${KUBECTL_BIN}" -n "$NAMESPACE" get secret "$name" -o yaml 2>/dev/null)" || return 1
    current_lines="$(printf '%s\n' "$current_yaml" | k3s_ops_secret_data_lines)"
    [[ "$desired_lines" == "$current_lines" ]]
}

# Enforce the exact desired Secret data map: create/apply when absent, or
# merge-patch desired values plus explicit nulls for stale keys so bootstrap
# prunes deselected framework-generated keys without deleting the object.
k3s_ops_apply_secret_yaml_if_changed() {
    local name="$1" desired_yaml_file="$2"
    local desired_lines current_yaml current_lines patch
    desired_lines="$(k3s_ops_secret_data_lines <"$desired_yaml_file")"
    if "${KUBECTL_BIN}" -n "$NAMESPACE" get secret "$name" >/dev/null 2>&1; then
        current_yaml="$("${KUBECTL_BIN}" -n "$NAMESPACE" get secret "$name" -o yaml 2>/dev/null)" || {
            printf 'Could not read Secret %s.\n' "$name" >&2
            return 1
        }
        current_lines="$(printf '%s\n' "$current_yaml" | k3s_ops_secret_data_lines)"
        if [[ "$desired_lines" == "$current_lines" ]]; then
            K3S_OPS_CHANGED=false
            return 0
        fi
        patch="$(python3 -c '
import json
import sys
from pathlib import Path

def parse(path):
    out = {}
    for line in Path(path).read_text().splitlines():
        if not line:
            continue
        key, _, value = line.partition("=")
        if key:
            out[key] = value
    return out

current = parse(sys.argv[1])
desired = parse(sys.argv[2])
data = {}
for key, value in desired.items():
    data[key] = value
for key in current:
    if key not in desired:
        data[key] = None
print(json.dumps({"data": data}, separators=(",", ":")))
' <(printf '%s\n' "$current_lines") <(printf '%s\n' "$desired_lines"))" || return 1
        "${KUBECTL_BIN}" -n "$NAMESPACE" patch secret "$name" --type=merge -p "$patch" >/dev/null || {
            printf 'Could not apply exact Secret data map for %s.\n' "$name" >&2
            return 1
        }
    else
        "${KUBECTL_BIN}" -n "$NAMESPACE" apply -f "$desired_yaml_file" >/dev/null || {
            printf 'Could not apply Secret %s.\n' "$name" >&2
            return 1
        }
    fi
    # shellcheck disable=SC2034 # read by callers to report convergence
    K3S_OPS_CHANGED=true
    return 0
}

# k3s_ops_apply_secret_if_changed <name> <env-file>
# Compare desired env-file key/value set against the current Secret .data map
# (base64 values), ignoring annotations/extra metadata. Any key/value or exact
# key-set difference (including extra keys) applies the desired data map once.
k3s_ops_apply_secret_if_changed() {
    local name="$1" file="$2" desired_yaml desired_file
    [[ -f "$file" ]] || {
        printf 'Secret %s source env file is missing: %s\n' "$name" "$file" >&2
        return 1
    }
    desired_file="$(mktemp "${TMPDIR:-/tmp}/k3s-secret.XXXXXX")" || return 1
    chmod 600 "$desired_file"
    if ! awk 'NF && $0 !~ /^[[:space:]]*#/' "$file" | grep -q .; then
        desired_yaml="$(printf 'apiVersion: v1\nkind: Secret\nmetadata:\n  name: %s\ntype: Opaque\ndata: {}\n' "$name")"
        printf '%s\n' "$desired_yaml" >"$desired_file"
    else
        desired_yaml="$("${KUBECTL_BIN}" -n "$NAMESPACE" create secret generic "$name"             --from-env-file="$file" --dry-run=client -o yaml)" || {
            rm -f "$desired_file"
            printf 'Could not render desired Secret %s.\n' "$name" >&2
            return 1
        }
        printf '%s\n' "$desired_yaml" >"$desired_file"
    fi
    if ! k3s_ops_apply_secret_yaml_if_changed "$name" "$desired_file"; then
        rm -f "$desired_file"
        return 1
    fi
    rm -f "$desired_file"
    return 0
}

# Render the desired app-runtime Secret env file from effective app-only content
# values. The active key is required when message is selected; optional rotation
# values are emitted only when non-empty (empty is unset).
k3s_ops_render_app_runtime_env() {
    local file="${1:?k3s_ops_render_app_runtime_env: file required}"
    local message_selected="${2:-false}"
    if [[ "$message_selected" != true && "$message_selected" != false ]]; then
        printf 'k3s_ops_render_app_runtime_env: message flag must be true or false.\n' >&2
        return 1
    fi
    : >"$file" || return 1
    [[ "$message_selected" == true ]] || return 0
    if [[ -z "${MESSAGE_CONTENT_KEY:-}" ]]; then
        printf 'MESSAGE_CONTENT_KEY is required in .env when message is selected.\n' >&2
        return 1
    fi
    printf 'MESSAGE_CONTENT_KEY=%s\n' "$MESSAGE_CONTENT_KEY" >"$file" || return 1
    local key value
    for key in MESSAGE_CONTENT_PREVIOUS_KEYS MESSAGE_CONTENT_MAX_KEYS; do
        value="${!key:-}"
        if [[ -n "${value//[[:space:]]/}" ]]; then
            printf '%s=%s\n' "$key" "$value" >>"$file" || return 1
        fi
    done
    return 0
}

# Prune ConfigMap keys outside the desired key set without deleting the object.
k3s_ops_prune_configmap_keys() {
    local name="$1" desired_keys="$2" current_keys stale_json
    current_keys="$("${KUBECTL_BIN}" -n "$NAMESPACE" get configmap "$name" \
        -o go-template='{{range $k,$v := .data}}{{$k}}{{"\n"}}{{end}}' 2>/dev/null | LC_ALL=C sort)" || return 0
    if [[ "$current_keys" == "$desired_keys" ]]; then
        return 0
    fi
    stale_json="$(python3 -c '
import json
import sys
from pathlib import Path
desired = {line for line in Path(sys.argv[1]).read_text().splitlines() if line}
current = {line for line in Path(sys.argv[2]).read_text().splitlines() if line}
data = {key: None for key in sorted(current - desired)}
print(json.dumps({"data": data}, separators=(",", ":")))
' <(printf '%s\n' "$desired_keys") <(printf '%s\n' "$current_keys"))" || return 1
    [[ "$stale_json" != '{"data":{}}' ]] || return 0
    "${KUBECTL_BIN}" -n "$NAMESPACE" patch configmap "$name" --type=merge -p "$stale_json" >/dev/null || {
        printf 'Could not prune stale ConfigMap keys for %s.\n' "$name" >&2
        return 1
    }
    return 0
}

# k3s_ops_apply_configmap_from_file <name> <key> <path>
# Apply a single-key ConfigMap only when its key set or content differs.
k3s_ops_apply_configmap_from_file() {
    local name="$1" key="$2" path="$3"
    local desired_yaml current_keys current_tmp
    [[ "$key" =~ ^[A-Za-z0-9._-]+$ ]] || {
        printf 'ConfigMap key is invalid: %s\n' "$key" >&2
        return 1
    }
    [[ -f "$path" ]] || {
        printf 'ConfigMap %s source file is missing: %s\n' "$name" "$path" >&2
        return 1
    }
    desired_yaml="$("${KUBECTL_BIN}" -n "$NAMESPACE" create configmap "$name" \
        --from-file="${key}=${path}" --dry-run=client -o yaml)" || {
        printf 'Could not render desired ConfigMap %s.\n' "$name" >&2
        return 1
    }
    # shellcheck disable=SC2016 # Go template literal; no shell expansion intended
    if current_keys="$("${KUBECTL_BIN}" -n "$NAMESPACE" get configmap "$name" \
        -o go-template='{{range $k,$v := .data}}{{$k}}{{"\n"}}{{end}}' 2>/dev/null | LC_ALL=C sort)"; then
        # shellcheck disable=SC2016 # intentional ignored-notice; no shell expansion in Go template
        if [[ "$current_keys" == "$key" ]]; then
            current_tmp="$(mktemp "${TMPDIR:-/tmp}/k3s-configmap.XXXXXX")" || return 1
            if "${KUBECTL_BIN}" -n "$NAMESPACE" get configmap "$name" \
                -o go-template="{{index .data \"${key}\"}}" >"$current_tmp" 2>/dev/null &&
                cmp -s -- "$path" "$current_tmp"; then
                rm -f "$current_tmp"
                K3S_OPS_CHANGED=false
                return 0
            fi
            rm -f "$current_tmp"
        fi
    fi
    printf '%s\n' "$desired_yaml" | "${KUBECTL_BIN}" -n "$NAMESPACE" apply -f - >/dev/null || {
        printf 'Could not apply ConfigMap %s.\n' "$name" >&2
        return 1
    }
    k3s_ops_prune_configmap_keys "$name" "${key}"$'\n' || return 1
    # shellcheck disable=SC2034 # read by callers to report convergence
    K3S_OPS_CHANGED=true
    return 0
}

k3s_ops_require_values() {
    k3s_validate_values_shape "$VALUES_FILE" "${CATALOG:-}" || fail "K3s values shape/selection in ${VALUES_FILE} is invalid."
    k3s_validate_role_topology "$VALUES_FILE" || fail "Declared host-role topology in ${VALUES_FILE} is invalid."
    local -a selected=()
    mapfile -t selected < <(k3s_composition_services "$VALUES_FILE")
    local catalog="${CATALOG:-}"
    [[ -n "$catalog" ]] || catalog="$(k3s_catalog_path)"
    catalog_validate_selection "$catalog" "${selected[@]}" || fail "composition.services in ${VALUES_FILE} is invalid."
}

k3s_ops_require_cluster_tools() {
    command -v "$KUBECTL_BIN" >/dev/null 2>&1 || fail "kubectl not found (set KUBECTL_BIN or install kubectl)."
    command -v "$HELM_BIN" >/dev/null 2>&1 || fail "helm not found (set HELM_BIN or install helm)."
}

k3s_ops_tolerations_json() {
    if command -v yq >/dev/null 2>&1; then
        local v
        v="$(yq -o=json '.tolerations // []' "$VALUES_FILE" 2>/dev/null || true)"
        if [[ -n "$v" && "$v" != "null" ]]; then
            printf '%s' "$v" | tr -d '\n'
            return 0
        fi
    fi
    printf '[]'
}

k3s_ops_image_digest() {
    local svc="$1" digest=""
    local file
    file="${K3S_IMAGE_DIGEST_FILE_OVERRIDE:-$(k3s_ops_image_digest_file)}"
    if [[ -f "$file" ]]; then
        digest="$(sed -nE "s/^[[:space:]]*${svc}_DIGEST=([^[:space:]]+).*/\\1/p" "$file" | tail -n1)"
    fi
    if [[ -z "$digest" ]]; then
        digest="$(k3s_image_digest "$VALUES_FILE" "$svc" || true)"
    fi
    if [[ -z "$digest" || ! "$digest" =~ ^sha256:[0-9a-f]{64}$ || "$digest" == sha256:0000000000000000000000000000000000000000000000000000000000000000 ]]; then
        printf 'Unresolved image digest for %s. Run k3s/deploy.sh (or build/push images and record %s_DIGEST in %s).\n' \
            "$svc" "$svc" "$file" >&2
        return 1
    fi
    printf '%s' "$digest"
}

k3s_ops_repo_name() {
    case "$1" in
        opsTools) printf 'ops-tools' ;;
        postgresInitdb) printf 'postgres-initdb' ;;
        *) printf '%s' "$1" ;;
    esac
}

k3s_ops_repo_prefix() {
    local registry
    registry="$(k3s_image_registry "$VALUES_FILE")"
    registry="${registry%/}"
    [[ -n "$registry" ]] || registry="${REGISTRY_HOST}:5000/web-deploy"
    printf '%s/%s' "$registry" "$K3S_RESOURCE_NAME"
}

k3s_ops_image_ref() {
    local svc="$1" digest prefix repo
    digest="$(k3s_ops_image_digest "$svc")" || return 1
    prefix="$(k3s_ops_repo_prefix)"
    repo="$(k3s_ops_repo_name "$svc")"
    printf '%s/%s@%s' "$prefix" "$repo" "$digest"
}

k3s_ops_wait_job() {
    local job="$1" timeout_seconds="${2:-360}" deadline status
    deadline=$(( $(date +%s) + timeout_seconds ))
    while true; do
        status="$("$KUBECTL_BIN" -n "$NAMESPACE" get job "$job" -o jsonpath='{.status.conditions[?(@.type=="Complete")].status}' 2>/dev/null || true)"
        if [[ "$status" == "True" ]]; then
            return 0
        fi
        status="$("$KUBECTL_BIN" -n "$NAMESPACE" get job "$job" -o jsonpath='{.status.conditions[?(@.type=="Failed")].status}' 2>/dev/null || true)"
        if [[ "$status" == "True" ]]; then
            "$KUBECTL_BIN" -n "$NAMESPACE" logs "job/${job}" --all-containers >&2 2>/dev/null || true
            return 1
        fi
        if [[ "$(date +%s)" -ge "$deadline" ]]; then
            printf 'Timed out waiting for Job %s (still blocked/running).\n' "$job" >&2
            return 2
        fi
        sleep 2
    done
}

k3s_ops_job_cleanup() {
    local job="$1"
    "$KUBECTL_BIN" -n "$NAMESPACE" delete job "$job" --ignore-not-found --wait=false >/dev/null 2>&1 || true
}

k3s_ops_verify_helper_job_manifest() {
    local manifest="$1" node="$2"
    shift 2
    grep -Fq 'automountServiceAccountToken: false' "$manifest" ||
        { printf 'Helper Job %s must disable the service-account token.\n' "$manifest" >&2; return 1; }
    grep -Fq "kubernetes.io/hostname: \"${node}\"" "$manifest" ||
        { printf 'Helper Job %s is not pinned to host %s.\n' "$manifest" "$node" >&2; return 1; }
    local required
    for required in "$@"; do
        [[ -n "$required" ]] || continue
        grep -Fq -- "$required" "$manifest" ||
            { printf 'Helper Job %s is missing required pin/content: %s\n' "$manifest" "$required" >&2; return 1; }
    done
}

k3s_ops_run_job_manifest() {
    local job="$1" manifest="$2" timeout_seconds="${3:-3600}" log_file
    mkdir -p "${STATE_DIR}/k3s/jobs"
    chmod 700 "${STATE_DIR}/k3s/jobs"
    log_file="${STATE_DIR}/k3s/jobs/${job}.log"
    "$KUBECTL_BIN" -n "$NAMESPACE" apply -f "$manifest" >/dev/null || return 1
    local status=0
    k3s_ops_wait_job "$job" "$timeout_seconds" || status=$?
    "$KUBECTL_BIN" -n "$NAMESPACE" logs "job/${job}" --all-containers >"$log_file" 2>&1 || true
    chmod 600 "$log_file" 2>/dev/null || true
    if (( status == 0 )); then
        k3s_ops_job_cleanup "$job"
        return 0
    fi
    k3s_ops_job_cleanup "$job"
    printf 'Helper Job %s failed (status %s); logs: %s\n' "$job" "$status" "$log_file" >&2
    return "$status"
}

k3s_ops_job_name() {
    local prefix="$1" suffix
    suffix="$(date -u +%Y%m%d%H%M%S)-$$-$RANDOM"
    printf '%s-%s' "$prefix" "$suffix" | tr '[:upper:]_' '[:lower:]-' | cut -c1-63
}

k3s_ops_render_helper_common() {
    local template="$1" manifest="$2" job="$3" node="$4" helper_command="$5" mount_mode="$6"
    shift 6
    case "$mount_mode" in
        with_media|backup_only) ;;
        *)
            printf 'Helper Job %s has invalid media mount mode: %s (expected with_media or backup_only).\n' "$job" "$mount_mode" >&2
            return 1
            ;;
    esac
    if [[ "$mount_mode" == "with_media" ]]; then
        if ! printf '%s\n' "${SELECTED_SERVICES[@]:-}" | grep -Fxq media; then
            printf 'Helper Job %s requests with_media but media is not selected in composition.services.\n' "$job" >&2
            return 1
        fi
    fi
    local ops_ref tolerations active_deadline
    local media_mount="" media_volume=""
    local run_uid="${BACKUP_UID:-1000}" run_gid="${BACKUP_GID:-1000}"
    local key_uid="${KEY_UID:-1000}" key_gid="${KEY_GID:-1000}"
    local pair pkey
    for pair in "$@"; do
        pkey="${pair%%=*}"
        case "$pkey" in
            RUN_AS_UID) run_uid="${pair#*=}" ;;
            RUN_AS_GID) run_gid="${pair#*=}" ;;
            KEY_UID) key_uid="${pair#*=}" ;;
            KEY_GID) key_gid="${pair#*=}" ;;
        esac
    done
    ops_ref="$(k3s_ops_image_ref opsTools)" || return 1
    tolerations="$(k3s_ops_tolerations_json)"
    active_deadline="${K3S_HELPER_DEADLINE_SECONDS:-3600}"
    if [[ "$mount_mode" == "with_media" ]]; then
        case "$template" in
            media-reconcile-job.yaml.tmpl)
                media_mount=$'            - name: media-shared\n              mountPath: __MEDIA_MOUNT_PATH__\n              readOnly: true\n'
                media_volume=$'        - name: media-shared\n          persistentVolumeClaim:\n            claimName: __MEDIA_CLAIM__\n'
                ;;
            restore-helper-job.yaml.tmpl)
                media_mount=$'            - name: media-shared\n              mountPath: /media\n'
                media_volume=$'        - name: media-shared\n          persistentVolumeClaim:\n            claimName: media-shared\n'
                ;;
            *)
                media_mount=$'            - name: media-shared\n              mountPath: /media\n              readOnly: true\n'
                media_volume=$'        - name: media-shared\n          persistentVolumeClaim:\n            claimName: media-shared\n'
                ;;
        esac
    fi
    k3s_render_template "${SUBMODULE_DIR}/deploy/k3s/jobs/${template}" "$manifest" \
        "JOB_NAME=${job}" \
        "NAMESPACE=${NAMESPACE}" \
        "NODE_HOST=${node}" \
        "OPS_TOOLS_IMAGE_DIGEST=${ops_ref}" \
        "TOLERATIONS_JSON=${tolerations}" \
        "ACTIVE_DEADLINE_SECONDS=${active_deadline}" \
        "HELPER_COMMAND=${helper_command}" \
        "MEDIA_VOLUME_MOUNT=${media_mount}" \
        "MEDIA_VOLUME=${media_volume}" \
        "BACKUP_PVC=postgres-repo1" \
        "MEDIA_PVC=media-shared" \
        "MEDIA_CLAIM=media-shared" \
        "MEDIA_MOUNT_PATH=/media" \
        "KEY_UID=${key_uid}" \
        "KEY_GID=${key_gid}" \
        "RUN_AS_UID=${run_uid}" \
        "RUN_AS_GID=${run_gid}" \
        "$@"
    if [[ "$mount_mode" == "backup_only" ]]; then
        if grep -Eq 'media-shared|mountPath: /media$' "$manifest"; then
            printf 'Helper Job %s rendered a media volume/mount in backup_only mode.\n' "$job" >&2
            return 1
        fi
    else
        if ! grep -Fq 'media-shared' "$manifest" || ! grep -Eq 'mountPath: /media$' "$manifest"; then
            printf 'Helper Job %s must render the media-shared volume/mount in with_media mode.\n' "$job" >&2
            return 1
        fi
    fi
    if [[ "$template" != "media-reconcile-job.yaml.tmpl" ]]; then
        grep -Fq 'claimName: postgres-repo1' "$manifest" ||
            { printf 'Helper Job %s must reference fixed postgres-repo1 claim.\n' "$job" >&2; return 1; }
    fi
    k3s_ops_verify_helper_job_manifest "$manifest" "$node"
}

k3s_ops_image_ref_for_helper() {
    k3s_ops_image_ref "$1"
}

# Derived cluster-scoped PV names (single owner).
k3s_ops_backup_pv_name() {
    printf 'backup-pv-%s' "$K3S_RESOURCE_NAME"
}

k3s_ops_media_pv_name() {
    printf 'media-pv-%s' "$K3S_RESOURCE_NAME"
}

# Apply a multi-key ConfigMap only when its key set or content differs.
k3s_ops_apply_configmap_files() {
    local name="$1"
    shift
    local -a args=()
    local pair key path
    for pair in "$@"; do
        key="${pair%%=*}"
        path="${pair#*=}"
        [[ "$key" =~ ^[A-Za-z0-9._-]+$ ]] || {
            printf 'ConfigMap key is invalid: %s\n' "$key" >&2
            return 1
        }
        [[ -f "$path" ]] || {
            printf 'ConfigMap %s source file is missing: %s\n' "$name" "$path" >&2
            return 1
        }
        args+=(--from-file="${key}=${path}")
    done
    local desired_yaml current_keys desired_keys
    desired_yaml="$("${KUBECTL_BIN}" -n "$NAMESPACE" create configmap "$name" \
        "${args[@]}" --dry-run=client -o yaml)" || {
        printf 'Could not render desired ConfigMap %s.\n' "$name" >&2
        return 1
    }
    desired_keys=""
    for pair in "$@"; do
        key="${pair%%=*}"
        desired_keys+="${key}"$'\n'
    done
    desired_keys="$(printf '%s' "$desired_keys" | LC_ALL=C sort)"
    if current_keys="$("${KUBECTL_BIN}" -n "$NAMESPACE" get configmap "$name" \
        -o go-template='{{range $k,$v := .data}}{{$k}}{{"\n"}}{{end}}' 2>/dev/null | LC_ALL=C sort)"; then
        if [[ "$current_keys" == "$desired_keys" ]]; then
            local same=true tmp
            for pair in "$@"; do
                key="${pair%%=*}"
                path="${pair#*=}"
                tmp="$(mktemp "${TMPDIR:-/tmp}/k3s-configmap.XXXXXX")" || return 1
                if ! "${KUBECTL_BIN}" -n "$NAMESPACE" get configmap "$name" \
                    -o go-template="{{index .data \"${key}\"}}" >"$tmp" 2>/dev/null ||
                    ! cmp -s -- "$path" "$tmp"; then
                    same=false
                fi
                rm -f "$tmp"
                [[ "$same" == true ]] || break
            done
            if [[ "$same" == true ]]; then
                K3S_OPS_CHANGED=false
                return 0
            fi
        fi
    fi
    printf '%s\n' "$desired_yaml" | "${KUBECTL_BIN}" -n "$NAMESPACE" apply -f - >/dev/null || {
        printf 'Could not apply ConfigMap %s.\n' "$name" >&2
        return 1
    }
    k3s_ops_prune_configmap_keys "$name" "$desired_keys" || return 1
    # shellcheck disable=SC2034 # read by callers to report convergence
    K3S_OPS_CHANGED=true
    return 0
}

k3s_ops_namespace_markers_match() {
    local deploy_label digest
    deploy_label="$("${KUBECTL_BIN}" get namespace "$NAMESPACE" -o jsonpath='{.metadata.labels.web-deploy-env/deployment}' 2>/dev/null || true)"
    digest="$("${KUBECTL_BIN}" get namespace "$NAMESPACE" -o jsonpath='{.metadata.annotations.web-deploy-env/identity-digest}' 2>/dev/null || true)"
    [[ "$deploy_label" == "$K3S_RESOURCE_NAME" && "$digest" == "$DEPLOYMENT_IDENTITY_DIGEST" ]]
}

k3s_ops_ensure_namespace() {
    if "${KUBECTL_BIN}" get namespace "$NAMESPACE" >/dev/null 2>&1; then
        if ! k3s_ops_namespace_markers_match; then
            printf 'Namespace %s exists without matching web-deploy-env/deployment=%s and identity digest annotation; refusing to adopt an unmarked/legacy namespace.\n' \
                "$NAMESPACE" "$K3S_RESOURCE_NAME" >&2
            return 1
        fi
        return 0
    fi
    local manifest tmp
    tmp="$(mktemp "${TMPDIR:-/tmp}/k3s-ns.XXXXXX")" || return 1
    cat >"$tmp" <<YAML
apiVersion: v1
kind: Namespace
metadata:
  name: ${NAMESPACE}
  labels:
    app.kubernetes.io/managed-by: web-deploy-env
    web-deploy-env/deployment: "${K3S_RESOURCE_NAME}"
  annotations:
    web-deploy-env/identity-digest: "${DEPLOYMENT_IDENTITY_DIGEST}"
YAML
    "${KUBECTL_BIN}" apply -f "$tmp" >/dev/null || { rm -f "$tmp"; return 1; }
    rm -f "$tmp"
}

k3s_ops_verify_namespace() {
    "${KUBECTL_BIN}" get namespace "$NAMESPACE" >/dev/null 2>&1 || {
        printf 'Namespace %s is missing; run k3s/bootstrap.sh first.\n' "$NAMESPACE" >&2
        return 1
    }
    k3s_ops_namespace_markers_match || {
        printf 'Namespace %s identity markers are missing or mismatched (expected deployment %s and digest %s).\n' \
            "$NAMESPACE" "$K3S_RESOURCE_NAME" "$DEPLOYMENT_IDENTITY_DIGEST" >&2
        return 1
    }
}

k3s_ops_pv_manifest_name() {
    local kind="$1" name
    if [[ "$kind" == "media" ]]; then
        name="$(k3s_ops_media_pv_name)"
    else
        name="$(k3s_ops_backup_pv_name)"
    fi
    printf '%s' "$name"
}

k3s_ops_pv_manifest() {
    local kind="$1" name server path
    name="$(k3s_ops_pv_manifest_name "$kind")"
    if [[ "$kind" == "media" ]]; then
        server="$MEDIA_HOST"
        path="$MEDIA_EXPORT_DIR"
        [[ -n "$server" && -n "$path" ]] || {
            printf 'media PV requires MEDIA_HOST and MEDIA_EXPORT_DIR (media must be selected).\n' >&2
            return 1
        }
    else
        server="$BACKUP_HOST"
        path="$BACKUP_EXPORT_DIR"
        [[ -n "$server" && -n "$path" ]] || {
            printf 'backup PV requires BACKUP_HOST and BACKUP_EXPORT_DIR.\n' >&2
            return 1
        }
    fi
    cat <<YAML
apiVersion: v1
kind: PersistentVolume
metadata:
  name: ${name}
  labels:
    app.kubernetes.io/managed-by: web-deploy-env
    web-deploy-env/deployment: "${K3S_RESOURCE_NAME}"
  annotations:
    web-deploy-env/identity-digest: "${DEPLOYMENT_IDENTITY_DIGEST}"
spec:
  capacity:
    storage: 150Gi
  accessModes:
    - ReadWriteMany
  persistentVolumeReclaimPolicy: Retain
  storageClassName: ""
  nfs:
    server: "${server}"
    path: "${path}"
YAML
}

k3s_ops_pv_markers_match() {
    local kind="$1" name deploy_label digest
    name="$(k3s_ops_pv_manifest_name "$kind")"
    deploy_label="$("${KUBECTL_BIN}" get pv "$name" -o jsonpath='{.metadata.labels.web-deploy-env/deployment}' 2>/dev/null || true)"
    digest="$("${KUBECTL_BIN}" get pv "$name" -o jsonpath='{.metadata.annotations.web-deploy-env/identity-digest}' 2>/dev/null || true)"
    [[ "$deploy_label" == "$K3S_RESOURCE_NAME" && "$digest" == "$DEPLOYMENT_IDENTITY_DIGEST" ]]
}

k3s_ops_ensure_pv() {
    local kind="$1" name manifest
    name="$(k3s_ops_pv_manifest_name "$kind")"
    if "${KUBECTL_BIN}" get pv "$name" >/dev/null 2>&1; then
        if ! k3s_ops_pv_markers_match "$kind"; then
            printf 'PersistentVolume %s exists without matching identity markers; refusing to adopt it.\n' "$name" >&2
            return 1
        fi
        return 0
    fi
    manifest="$(mktemp "${TMPDIR:-/tmp}/k3s-pv.XXXXXX")" || return 1
    k3s_ops_pv_manifest "$kind" >"$manifest" || { rm -f "$manifest"; return 1; }
    "${KUBECTL_BIN}" apply -f "$manifest" >/dev/null || { rm -f "$manifest"; return 1; }
    rm -f "$manifest"
}

k3s_ops_verify_pv() {
    local kind="$1" name
    name="$(k3s_ops_pv_manifest_name "$kind")"
    "${KUBECTL_BIN}" get pv "$name" >/dev/null 2>&1 || {
        printf 'PersistentVolume %s is missing; run k3s/bootstrap.sh first.\n' "$name" >&2
        return 1
    }
    k3s_ops_pv_markers_match "$kind" || {
        printf 'PersistentVolume %s identity markers are missing or mismatched; run k3s/bootstrap.sh.\n' "$name" >&2
        return 1
    }
}

k3s_ops_first_declared_node() {
    k3s_hosts "$VALUES_FILE" | head -n1
}

# Run a one-shot probe Pod pinned to a node with a raw hostPath mount.
# Args: <name-prefix> <node> <image> <uid> <gid> <hostPath> <mountPath> <script> <mode:rw|ro>
k3s_ops_run_pinned_pod() {
    local prefix="$1" node="$2" image="$3" uid="$4" gid="$5" host_path="$6" mount_path="$7" script="$8" mount_mode="${9:-rw}"
    local pod manifest deadline phase
    pod="$(k3s_ops_job_name "$prefix")"
    manifest="$(mktemp "${TMPDIR:-/tmp}/k3s-probe.XXXXXX.yaml")" || return 1
    local read_only=false
    [[ "$mount_mode" == "ro" ]] && read_only=true
    cat >"$manifest" <<YAML
apiVersion: v1
kind: Pod
metadata:
  name: ${pod}
  namespace: ${NAMESPACE}
  labels:
    app.kubernetes.io/name: k3s-probe
spec:
  restartPolicy: Never
  automountServiceAccountToken: false
  nodeSelector:
    kubernetes.io/hostname: "${node}"
  tolerations:
    - operator: Exists
  securityContext:
    runAsNonRoot: true
    runAsUser: ${uid}
    runAsGroup: ${gid}
    seccompProfile:
      type: RuntimeDefault
  containers:
    - name: probe
      image: "${image}"
      imagePullPolicy: IfNotPresent
      command: ["/bin/sh", "-c"]
      args:
        - |
$(printf '%s\n' "$script" | sed 's/^/          /')
      securityContext:
        allowPrivilegeEscalation: false
        readOnlyRootFilesystem: true
        capabilities:
          drop: ["ALL"]
      volumeMounts:
        - name: root
          mountPath: "${mount_path}"
          readOnly: ${read_only}
        - name: tmp
          mountPath: /tmp
  volumes:
    - name: root
      hostPath:
        path: "${host_path}"
        type: Directory
    - name: tmp
      emptyDir:
        medium: Memory
YAML
    "${KUBECTL_BIN}" -n "$NAMESPACE" delete pod "$pod" --ignore-not-found --wait=true >/dev/null 2>&1 || true
    if ! "${KUBECTL_BIN}" -n "$NAMESPACE" apply -f "$manifest" >/dev/null; then
        rm -f "$manifest"
        return 1
    fi
    rm -f "$manifest"
    deadline=$(( $(date +%s) + 120 ))
    phase=""
    while (( $(date +%s) < deadline )); do
        phase="$("${KUBECTL_BIN}" -n "$NAMESPACE" get pod "$pod" -o jsonpath='{.status.phase}' 2>/dev/null || true)"
        case "$phase" in
            Succeeded|Failed) break ;;
        esac
        sleep 1
    done
    if [[ "$phase" != "Succeeded" ]]; then
        "${KUBECTL_BIN}" -n "$NAMESPACE" logs "$pod" >&2 2>/dev/null || true
        "${KUBECTL_BIN}" -n "$NAMESPACE" delete pod "$pod" --ignore-not-found --wait=false >/dev/null 2>&1 || true
        return 1
    fi
    "${KUBECTL_BIN}" -n "$NAMESPACE" delete pod "$pod" --ignore-not-found --wait=false >/dev/null 2>&1 || true
    return 0
}

k3s_ops_probe_image() {
    local image="${K3S_PROBE_IMAGE:-}"
    [[ "$image" =~ @sha256:[0-9a-f]{64}$ ]] || {
        printf 'K3S_PROBE_IMAGE must be a digest-pinned image reference for deployment directory probes.\n' >&2
        return 1
    }
    printf '%s' "$image"
}

k3s_ops_export_role_node() {
    local role="$1" fallback="${2:-}" host
    host="$(k3s_host_with_role "$VALUES_FILE" "$role" 2>/dev/null | head -n1 || true)"
    if [[ -z "$host" ]]; then
        host="$fallback"
    fi
    printf '%s' "$host"
}

k3s_ops_ensure_deployment_dirs() {
    local image node
    image="$(k3s_ops_probe_image)" || return 1
    local media_selected=false
    if printf '%s\n' "${SELECTED_SERVICES[@]:-}" | grep -Fxq media; then
        media_selected=true
    fi
    node="$(k3s_ops_first_declared_node)"
    [[ -n "$node" ]] || { printf 'No declared node for deployment dir provisioning.\n' >&2; return 1; }
    if [[ "$media_selected" == true ]]; then
        [[ -n "$MEDIA_EXPORT_ROOT" && -n "$MEDIA_HOST" ]] || {
            printf 'Media is selected but hostPaths.mediaExport/exportHosts.media is missing.\n' >&2
            return 1
        }
        k3s_ops_run_pinned_pod "media-dir-ensure" "$node" "$image" "$MEDIA_UID" "$MEDIA_GID" \
            "$MEDIA_EXPORT_ROOT" /export "set -eu
root=/export/${K3S_RESOURCE_NAME}
if [ -e \"\$root\" ] && [ -L \"\$root\" ]; then echo 'deployment media dir is a symlink'; exit 1; fi
mkdir -p \"\$root/data\" \"\$root/tmp\"
for p in \"\$root\" \"\$root/data\" \"\$root/tmp\"; do
  [ -d \"\$p\" ] && [ ! -L \"\$p\" ] || { echo \"invalid media dir \$p\"; exit 1; }
done
umask 007
chmod 770 \"\$root\" \"\$root/data\" \"\$root/tmp\"
sync /export" rw || return 1
    fi
    k3s_ops_run_pinned_pod "backup-dir-ensure" "$node" "$image" "$BACKUP_UID" "$BACKUP_GID" \
        "$BACKUP_EXPORT_ROOT" /export "set -eu
root=/export/${K3S_RESOURCE_NAME}
if [ -e \"\$root\" ] && [ -L \"\$root\" ]; then echo 'deployment backup dir is a symlink'; exit 1; fi
umask 077
mkdir -p \"\$root\"
[ -d \"\$root\" ] && [ ! -L \"\$root\" ] || { echo 'invalid backup dir'; exit 1; }
chmod 700 \"\$root\"
sync /export" rw || return 1
    node="$(k3s_ops_export_role_node auth-key-host "$AUTH_KEY_HOST")"
    [[ -n "$node" ]] || { printf 'No declared node for auth key deployment dir provisioning.\n' >&2; return 1; }
    k3s_ops_run_pinned_pod "authdir-ensure" "$node" "$image" "$KEY_UID" "$KEY_GID" \
        "$HOST_AUTH_KEY_ROOT" /export "set -eu
root=/export/${K3S_RESOURCE_NAME}
if [ -e \"\$root\" ] && [ -L \"\$root\" ]; then echo 'deployment auth key dir is a symlink'; exit 1; fi
umask 077
mkdir -p \"\$root\"
[ -d \"\$root\" ] && [ ! -L \"\$root\" ] || { echo 'invalid auth key dir'; exit 1; }
chmod 700 \"\$root\"
lock=\"\$root/.key-ops.lock\"
if [ -e \"\$lock\" ] && [ -L \"\$lock\" ]; then echo 'key-ops lock is a symlink'; exit 1; fi
: >>\"\$lock\"
[ -f \"\$lock\" ] && [ ! -L \"\$lock\" ] || { echo 'invalid key-ops lock'; exit 1; }
chmod 600 \"\$lock\"
sync /export" rw || return 1
}

k3s_ops_verify_deployment_dirs() {
    local image node
    image="$(k3s_ops_probe_image)" || return 1
    local media_selected=false
    if printf '%s\n' "${SELECTED_SERVICES[@]:-}" | grep -Fxq media; then
        media_selected=true
    fi
    node="$(k3s_ops_first_declared_node)"
    [[ -n "$node" ]] || { printf 'No declared node for deployment dir verification.\n' >&2; return 1; }
    if [[ "$media_selected" == true ]]; then
        k3s_ops_run_pinned_pod "media-dir-verify" "$node" "$image" "$MEDIA_UID" "$MEDIA_GID" \
            "$MEDIA_EXPORT_ROOT" /export "set -eu
root=/export/${K3S_RESOURCE_NAME}
[ -d \"\$root\" ] && [ ! -L \"\$root\" ]
[ -d \"\$root/data\" ] && [ ! -L \"\$root/data\" ]
[ -d \"\$root/tmp\" ] && [ ! -L \"\$root/tmp\" ]
[ \"\$(stat -c '%a' \"\$root\")\" = 770 ]
[ \"\$(stat -c '%a' \"\$root/data\")\" = 770 ]
[ \"\$(stat -c '%a' \"\$root/tmp\")\" = 770 ]
[ \"\$(stat -c '%u:%g' \"\$root\")\" = '${MEDIA_UID}:${MEDIA_GID}' ]
[ \"\$(stat -c '%u:%g' \"\$root/data\")\" = '${MEDIA_UID}:${MEDIA_GID}' ]
[ \"\$(stat -c '%u:%g' \"\$root/tmp\")\" = '${MEDIA_UID}:${MEDIA_GID}' ]" ro || return 1
    fi
    k3s_ops_run_pinned_pod "backup-dir-verify" "$node" "$image" "$BACKUP_UID" "$BACKUP_GID" \
        "$BACKUP_EXPORT_ROOT" /export "set -eu
root=/export/${K3S_RESOURCE_NAME}
[ -d \"\$root\" ] && [ ! -L \"\$root\" ]
[ \"\$(stat -c '%a' \"\$root\")\" = 700 ]
[ \"\$(stat -c '%u:%g' \"\$root\")\" = '${BACKUP_UID}:${BACKUP_GID}' ]" ro || return 1
    node="$(k3s_ops_export_role_node auth-key-host "$AUTH_KEY_HOST")"
    [[ -n "$node" ]] || { printf 'No declared node for auth key deployment dir verification.\n' >&2; return 1; }
    k3s_ops_run_pinned_pod "authdir-verify" "$node" "$image" "$KEY_UID" "$KEY_GID" \
        "$HOST_AUTH_KEY_ROOT" /export "set -eu
root=/export/${K3S_RESOURCE_NAME}
[ -d \"\$root\" ] && [ ! -L \"\$root\" ]
[ -f \"\$root/.key-ops.lock\" ] && [ ! -L \"\$root/.key-ops.lock\" ]
[ \"\$(stat -c '%a' \"\$root\")\" = 700 ]
[ \"\$(stat -c '%a' \"\$root/.key-ops.lock\")\" = 600 ]
[ \"\$(stat -c '%u:%g' \"\$root\")\" = '${KEY_UID}:${KEY_GID}' ]
[ \"\$(stat -c '%u:%g' \"\$root/.key-ops.lock\")\" = '${KEY_UID}:${KEY_GID}' ]" ro || return 1
}

# Build the canonical bootstrap-state JSON from current catalog/selection/env
# files. Used by bootstrap (write) and deploy (verify only).
k3s_ops_expected_bootstrap_state_json() {
    local catalog="$1" submodule="$2" project="$3"
    shift 3
    python3 - "$catalog" "$submodule" "$project" "$@" <<'PY'
import hashlib
import importlib.util
import json
import os
import sys
from pathlib import Path

catalog_path = Path(sys.argv[1])
submodule = Path(sys.argv[2])
project = Path(sys.argv[3])
selected = sorted(sys.argv[4:])
catalog = json.loads(catalog_path.read_text())
services = catalog.get("services") or {}
roles = (catalog.get("database") or {}).get("roles") or {}

spec = importlib.util.spec_from_file_location("compose_state", submodule / "scripts" / "lib" / "compose_state.py")
mod = importlib.util.module_from_spec(spec)
spec.loader.exec_module(mod)
roles_text = mod.render_initdb_roles(catalog, selected)


def sha_text(text):
    return hashlib.sha256(text.encode()).hexdigest()


def sha_file(path):
    return hashlib.sha256(Path(path).read_bytes()).hexdigest()


def env_values(path):
    values = {}
    p = Path(path)
    if not p.is_file():
        return values
    for raw in p.read_text().splitlines():
        line = raw.strip()
        if not line or line.startswith("#") or "=" not in line:
            continue
        if line.startswith("export "):
            line = line[len("export "):].strip()
        key, value = line.split("=", 1)
        key = key.strip()
        if key:
            values[key] = value.strip()
    return values


def keys_digest(keys):
    return sha_text("\n".join(sorted(keys)) + "\n")


active_db = sorted(
    name
    for name, info in services.items()
    if info.get("class") in ("core", "optional")
    and info.get("databaseService")
    and (info.get("class") == "core" or name in selected)
)
db_password_keys = set()
db_url_keys = set()
for name in active_db:
    db = services[name].get("databaseService")
    role_info = roles.get(db) or {}
    if role_info.get("passwordEnv"):
        db_password_keys.add(role_info["passwordEnv"])
    if role_info.get("urlEnv"):
        db_url_keys.add(role_info["urlEnv"])
db_secret_keys = {"POSTGRES_USER", "POSTGRES_PASSWORD"} | db_password_keys | db_url_keys

token_keys = {"AUTH_API_TOKEN"}
for name in sorted(selected):
    if name in services:
        token_keys.add(f"{name.upper()}_API_TOKEN")
if "message" in selected:
    token_keys.add("MESSAGE_CURSOR_KEY")
runtime_keys = set()
if "message" in selected:
    runtime_keys.add("MESSAGE_CONTENT_KEY")
    for key in ("MESSAGE_CONTENT_PREVIOUS_KEYS", "MESSAGE_CONTENT_MAX_KEYS"):
        if os.environ.get(key, "").strip():
            runtime_keys.add(key)
tunnel_keys = {"TUNNEL_TOKEN"}
seed_keys = set(env_values(project / ".env.seed").keys())
initdb_owner_keys = {"01-provision.sh", "initdb.roles"}

state = {
    "formatVersion": 1,
    "catalogSha256": sha_file(catalog_path),
    "selectedOptional": selected,
    "valuesSelectionDigest": sha_text("\n".join(selected) + "\n"),
    "initdbRolesSha256": sha_text(roles_text),
    "expectedObjects": {
        "secrets": {
            "app-db-credentials": keys_digest(db_secret_keys),
            "postgres-app-secrets": keys_digest(db_secret_keys),
            "platform-service-tokens": keys_digest(token_keys),
            "app-runtime-secrets": keys_digest(runtime_keys),
            "tunnel-secrets": keys_digest(tunnel_keys),
            "app-seed-secrets": keys_digest(seed_keys),
        },
        "configmaps": {
            "initdb-owner": keys_digest(initdb_owner_keys),
        },
    },
}
print(json.dumps(state, sort_keys=True, separators=(",", ":")))
PY
}

k3s_ops_write_bootstrap_state() {
    local tmp
    tmp="$(mktemp "${TMPDIR:-/tmp}/k3s-bootstrap-state.XXXXXX")" || return 1
    chmod 600 "$tmp"
    k3s_ops_expected_bootstrap_state_json "$CATALOG" "$SUBMODULE_DIR" "$PROJECT_DIR" "${SELECTED_SERVICES[@]}" >"$tmp" || {
        rm -f "$tmp"
        return 1
    }
    k3s_ops_apply_configmap_from_file "web-deploy-bootstrap-state" "state.json" "$tmp" || {
        rm -f "$tmp"
        return 1
    }
    rm -f "$tmp"
}

k3s_ops_verify_bootstrap_state() {
    local expected current tmp
    tmp="$(mktemp "${TMPDIR:-/tmp}/k3s-bootstrap-state-check.XXXXXX")" || return 1
    k3s_ops_expected_bootstrap_state_json "$CATALOG" "$SUBMODULE_DIR" "$PROJECT_DIR" "${SELECTED_SERVICES[@]}" >"$tmp" || {
        rm -f "$tmp"
        return 1
    }
    expected="$(cat "$tmp")"
    rm -f "$tmp"
    if ! "${KUBECTL_BIN}" -n "$NAMESPACE" get configmap web-deploy-bootstrap-state >/dev/null 2>&1; then
        printf 'Bootstrap state ConfigMap web-deploy-bootstrap-state is missing in %s; run k3s/bootstrap.sh before k3s/deploy.sh.\n' "$NAMESPACE" >&2
        return 1
    fi
    current="$("${KUBECTL_BIN}" -n "$NAMESPACE" get configmap web-deploy-bootstrap-state \
        -o go-template='{{index .data "state.json"}}' 2>/dev/null || true)"
    if [[ "$current" != "$expected" ]]; then
        printf 'Bootstrap state is stale or mismatched with the current catalog/selection/env files; run k3s/bootstrap.sh then k3s/deploy.sh.\n' >&2
        return 1
    fi
    # Verify actual key sets of the bootstrap-owned objects match the stamp.
    local name keys digest
    local expected_names
    expected_names="$(printf '%s' "$expected" | python3 -c 'import json,sys; print("\n".join(sorted(json.load(sys.stdin)["expectedObjects"]["secrets"])))')"
    while IFS= read -r name; do
        [[ -n "$name" ]] || continue
        keys="$("${KUBECTL_BIN}" -n "$NAMESPACE" get secret "$name" \
            -o go-template='{{range $k,$v := .data}}{{$k}}{{"\n"}}{{end}}' 2>/dev/null | LC_ALL=C sort)" || {
            printf 'Bootstrap-owned Secret %s is missing; run k3s/bootstrap.sh.\n' "$name" >&2
            return 1
        }
        digest="$(printf '%s\n' "$keys" | sha256sum | cut -d' ' -f1)"
        if [[ -z "$keys" ]]; then
            digest="$(printf '\n' | sha256sum | cut -d' ' -f1)"
        fi
        if ! printf '%s' "$expected" | python3 -c 'import json,sys; d=json.load(sys.stdin); sys.exit(0 if d["expectedObjects"]["secrets"][sys.argv[1]] == sys.argv[2] else 1)' "$name" "$digest"; then
            printf 'Bootstrap-owned Secret %s key set differs from the bootstrap stamp; run k3s/bootstrap.sh.\n' "$name" >&2
            return 1
        fi
    done <<<"$expected_names"
    local expected_cm_names
    expected_cm_names="$(printf '%s' "$expected" | python3 -c 'import json,sys; print("\n".join(sorted(json.load(sys.stdin)["expectedObjects"]["configmaps"])))')"
    while IFS= read -r name; do
        [[ -n "$name" ]] || continue
        keys="$("${KUBECTL_BIN}" -n "$NAMESPACE" get configmap "$name" \
            -o go-template='{{range $k,$v := .data}}{{$k}}{{"\n"}}{{end}}' 2>/dev/null | LC_ALL=C sort)" || {
            printf 'Bootstrap-owned ConfigMap %s is missing; run k3s/bootstrap.sh.\n' "$name" >&2
            return 1
        }
        digest="$(printf '%s\n' "$keys" | sha256sum | cut -d' ' -f1)"
        if [[ -z "$keys" ]]; then
            digest="$(printf '\n' | sha256sum | cut -d' ' -f1)"
        fi
        if ! printf '%s' "$expected" | python3 -c 'import json,sys; d=json.load(sys.stdin); sys.exit(0 if d["expectedObjects"]["configmaps"][sys.argv[1]] == sys.argv[2] else 1)' "$name" "$digest"; then
            printf 'Bootstrap-owned ConfigMap %s key set differs from the bootstrap stamp; run k3s/bootstrap.sh.\n' "$name" >&2
            return 1
        fi
        if [[ "$name" == "initdb-owner" ]]; then
            local want_roles actual_roles
            want_roles="$(printf '%s' "$expected" | python3 -c 'import json,sys; print(json.load(sys.stdin)["initdbRolesSha256"])')"
            actual_roles="$("${KUBECTL_BIN}" -n "$NAMESPACE" get configmap initdb-owner \
                -o go-template='{{index .data "initdb.roles"}}' 2>/dev/null | sha256sum | cut -d' ' -f1)"
            if [[ "$actual_roles" != "$want_roles" ]]; then
                printf 'Bootstrap-owned ConfigMap initdb-owner roles differ from the bootstrap stamp; run k3s/bootstrap.sh.\n' >&2
                return 1
            fi
        fi
    done <<<"$expected_cm_names"
}


# Read the bootstrap-owned initdb roles file from its ConfigMap. The ConfigMap
# is the single runtime source for active K3s DB roles (bootstrap owns it).
k3s_ops_initdb_roles_from_configmap() {
    "${KUBECTL_BIN}" -n "$NAMESPACE" get configmap initdb-owner \
        -o go-template='{{index .data "initdb.roles"}}' 2>/dev/null
}

# Emit secretKeyRef env YAML entries for the active roles file. The roles file
# is strict role:database:passwordEnv lines (active DB services only).
k3s_ops_initdb_env_yaml() {
    local secret="$1" roles="${2:-}"
    python3 - "$secret" "$roles" <<'PY'
import re
import sys

secret = sys.argv[1]
text = sys.argv[2] if len(sys.argv) > 2 else ""
ident = re.compile(r"^[A-Za-z_][A-Za-z0-9_]*$")
seen_roles = set()
seen_dbs = set()
seen_pass = set()
if text and not text.endswith("\n"):
    text += "\n"
lines = text.splitlines()
if not lines:
    print("k3s-ops: initdb roles file is empty", file=sys.stderr)
    sys.exit(1)
out = []
for line in lines:
    if not line or line != line.strip():
        print(f"k3s-ops: initdb roles line is empty or padded: {line!r}", file=sys.stderr)
        sys.exit(1)
    parts = line.split(":")
    if len(parts) != 3 or not all(ident.match(p) for p in parts):
        print(f"k3s-ops: malformed initdb roles line: {line!r}", file=sys.stderr)
        sys.exit(1)
    role, db, password_env = parts
    if role in seen_roles or db in seen_dbs or password_env in seen_pass:
        print(f"k3s-ops: duplicate initdb roles entry: {line!r}", file=sys.stderr)
        sys.exit(1)
    seen_roles.add(role)
    seen_dbs.add(db)
    seen_pass.add(password_env)
    out.append(f"            - name: {password_env}")
    out.append("              valueFrom:")
    out.append("                secretKeyRef:")
    out.append(f"                  name: \"{secret}\"")
    out.append(f"                  key: {password_env}")
sys.stdout.write("\n".join(out) + "\n")
PY
}

# Validate the active roles file and render the initdb Job from the
# bootstrap-owned ConfigMap content only (no hardcoded service list).
k3s_ops_render_initdb_job() {
    local manifest="$1" job="$2" postgres_image="$3"
    local roles env_yaml
    roles="$(k3s_ops_initdb_roles_from_configmap)" || {
        printf 'Could not read bootstrap-owned ConfigMap initdb-owner in namespace %s; run k3s/bootstrap.sh.\n' "$NAMESPACE" >&2
        return 1
    }
    env_yaml="$(k3s_ops_initdb_env_yaml "postgres-app-secrets" "$roles")" || return 1
    k3s_render_template "${SUBMODULE_DIR}/deploy/k3s/postgres/initdb-job.yaml.tmpl" "$manifest" \
        "JOB_NAME=${job}" \
        "NAMESPACE=${NAMESPACE}" \
        "POSTGRES_IMAGE=${postgres_image}" \
        "POSTGRES_HOST=postgres-primary.${NAMESPACE}.svc.cluster.local" \
        "INITDB_SECRET=postgres-app-secrets" \
        "PGO_SUPERUSER_SECRET=postgres-pguser-postgres" \
        "PGO_CA_SECRET=postgres-cluster-cert" \
        "INITDB_ROLE_ENV_YAML=${env_yaml}"
}

# Combined verify-only bootstrap prerequisite gate used by deploy, restore,
# and auth-key workflows before any mutation. Never creates/repairs state.
k3s_ops_verify_bootstrap_prereqs() {
    k3s_ops_verify_namespace || return 1
    k3s_ops_verify_pv backup || return 1
    if printf '%s\n' "${SELECTED_SERVICES[@]:-}" | grep -Fxq media; then
        k3s_ops_verify_pv media || return 1
    fi
    k3s_ops_verify_bootstrap_state || return 1
    k3s_ops_verify_deployment_dirs || return 1
}
