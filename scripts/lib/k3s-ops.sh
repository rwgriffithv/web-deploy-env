#!/usr/bin/env bash
#
# scripts/lib/k3s-ops.sh
#
# Shared K3s deployment helpers used by the lifecycle, key, and backup
# scripts. Source this file; defines functions only.
#
# Callers initialize the runtime first (k3s_runtime_init) so VALUES_FILE,
# NAMESPACE, PROJECT_DIR, SUBMODULE_DIR, KUBECTL_BIN and HELM_BIN are set.

k3s_ops_role_metadata_path() {
    printf '%s/k3s-role-hosts.json' "$STATE_DIR"
}

k3s_ops_image_digest_file() {
    printf '%s/k3s-image-digests.env' "$STATE_DIR"
}

k3s_ops_write_role_metadata() {
    local path roles_json rendered
    path="$(k3s_ops_role_metadata_path)"
    roles_json="$(k3s_hosts_json "$VALUES_FILE")" || return 1
    mkdir -p "$STATE_DIR"
    chmod 700 "$STATE_DIR"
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

# k3s_ops_apply_secret_yaml_if_changed <name> <desired-yaml-file>
# Applies a mode-600 desired Secret YAML only when the data map differs; ignores
# annotations and all non-data metadata.
k3s_ops_apply_secret_yaml_if_changed() {
    local name="$1" desired_yaml_file="$2"
    if k3s_ops_secret_yaml_matches_current "$name" "$desired_yaml_file"; then
        K3S_OPS_CHANGED=false
        return 0
    fi
    "${KUBECTL_BIN}" -n "$NAMESPACE" apply -f "$desired_yaml_file" >/dev/null || {
        printf 'Could not apply Secret %s.\n' "$name" >&2
        return 1
    }
    # shellcheck disable=SC2034 # read by callers to report convergence
    K3S_OPS_CHANGED=true
    return 0
}

# k3s_ops_apply_secret_if_changed <name> <env-file>
# Compare desired env-file key/value set against the current Secret .data map
# (base64 values), ignoring annotations/extra metadata. Any key/value or exact
# key-set difference (including extra keys) applies the desired manifest once.
k3s_ops_apply_secret_if_changed() {
    local name="$1" file="$2" desired_yaml desired_file
    [[ -f "$file" ]] || {
        printf 'Secret %s source env file is missing: %s\n' "$name" "$file" >&2
        return 1
    }
    desired_yaml="$("${KUBECTL_BIN}" -n "$NAMESPACE" create secret generic "$name" \
        --from-env-file="$file" --dry-run=client -o yaml)" || {
        printf 'Could not render desired Secret %s.\n' "$name" >&2
        return 1
    }
    desired_file="$(mktemp "${TMPDIR:-/tmp}/k3s-secret.XXXXXX")" || return 1
    chmod 600 "$desired_file"
    printf '%s\n' "$desired_yaml" >"$desired_file"
    if ! k3s_ops_apply_secret_yaml_if_changed "$name" "$desired_file"; then
        rm -f "$desired_file"
        return 1
    fi
    rm -f "$desired_file"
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
    # shellcheck disable=SC2034 # read by callers to report convergence
    K3S_OPS_CHANGED=true
    return 0
}

k3s_ops_require_values() {
    k3s_validate_role_topology "$VALUES_FILE" || fail "Declared host-role topology in ${VALUES_FILE} is invalid."
    local required_services
    required_services="$(k3s_composition_services "$VALUES_FILE" | LC_ALL=C sort | paste -sd, -)"
    [[ -n "$required_services" ]] || fail "values composition.services is empty."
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
        printf 'Unresolved image digest for %s. Run k3s-deploy.sh (or build/push images and record %s_DIGEST in %s).\n' \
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

k3s_ops_image_ref() {
    local svc="$1" digest registry repo
    digest="$(k3s_ops_image_digest "$svc")" || return 1
    registry="$(k3s_image_registry "$VALUES_FILE")"
    repo="$(k3s_ops_repo_name "$svc")"
    printf '%s/%s@%s' "${registry:-${REGISTRY_HOST}:5000/web-deploy}" "$repo" "$digest"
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
    local template="$1" manifest="$2" job="$3" node="$4" helper_command="$5"
    shift 5
    local ops_ref tolerations active_deadline
    ops_ref="$(k3s_ops_image_ref opsTools)" || return 1
    tolerations="$(k3s_ops_tolerations_json)"
    active_deadline="${K3S_HELPER_DEADLINE_SECONDS:-3600}"
    k3s_render_template "${SUBMODULE_DIR}/deploy/k3s/jobs/${template}" "$manifest" \
        "JOB_NAME=${job}" \
        "NAMESPACE=${NAMESPACE}" \
        "NODE_HOST=${node}" \
        "OPS_TOOLS_IMAGE_DIGEST=${ops_ref}" \
        "TOLERATIONS_JSON=${tolerations}" \
        "ACTIVE_DEADLINE_SECONDS=${active_deadline}" \
        "HELPER_COMMAND=${helper_command}" \
        "BACKUP_PVC=${K3S_BACKUP_PVC:-postgres-repo1}" \
        "MEDIA_PVC=${K3S_MEDIA_PVC:-media-shared}" \
        "KEY_UID=${KEY_UID:-1000}" \
        "KEY_GID=${KEY_GID:-1000}" \
        "RUN_AS_UID=${BACKUP_UID:-1000}" \
        "RUN_AS_GID=${BACKUP_GID:-1000}" \
        "$@"
    k3s_ops_verify_helper_job_manifest "$manifest" "$node"
}

k3s_ops_image_ref_for_helper() {
    k3s_ops_image_ref "$1"
}
