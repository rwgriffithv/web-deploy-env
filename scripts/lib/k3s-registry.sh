#!/usr/bin/env bash
#
# scripts/lib/k3s-registry.sh
#
# Pinned host registry maintenance-mode helpers for K3s backup/restore.
# Source this file; defines functions only. Callers set NAMESPACE,
# REGISTRY_HOST, REGISTRY_DATA_DIR, K3S_REGISTRY_MANIFESTS_DIR,
# REGISTRY_POD_SELECTOR, KUBECTL_BIN, and source k3s-ops helpers.
#
# All config writes and file-plane copies run through short-lived helper Jobs
# pinned to the registry host; the operator script never needs the host NFS or
# registry hostPath mounted locally.

k3s_registry_manifests_dir() {
    printf '%s' "${K3S_REGISTRY_MANIFESTS_DIR:-/var/lib/rancher/k3s/agent/pod-manifests}"
}

k3s_registry_manifest_name() {
    printf '%s' "${K3S_REGISTRY_MANIFEST_NAME:-web-deploy-registry.yaml}"
}

k3s_registry_namespace() {
    printf '%s' "${K3S_REGISTRY_NAMESPACE:-kube-system}"
}

k3s_registry_port() {
    printf '%s' "${K3S_REGISTRY_PORT:-5000}"
}

k3s_registry_repo_prefix() {
    local registry
    registry="$(k3s_image_registry "$VALUES_FILE")"
    registry="${registry:-${REGISTRY_HOST}:$(k3s_registry_port)/web-deploy}"
    registry="${registry#*/}"
    registry="${registry%/}"
    printf '%s' "${registry:-web-deploy}"
}

k3s_registry_config_helper_command() {
    local readonly="$1" port command ro_value delete_value
    port="$(k3s_registry_port)"
    if [[ "$readonly" == "true" ]]; then
        ro_value=true
        delete_value=false
    else
        ro_value=false
        delete_value=true
    fi
    command="set -eu; mkdir -p /registry-data/config; { echo 'version: 0.1'; echo 'log:'; echo '  level: info'; echo 'storage:'; echo '  filesystem:'; echo '    rootdirectory: /var/lib/registry'; echo '    maxthreads: 5'; echo '  delete:'; echo '    enabled: ${delete_value}'; echo '  maintenance:'; echo '    uploadpurging:'; echo '      enabled: false'; echo '      age: 168h'; echo '      interval: 24h'; echo '      dryrun: false'; echo '    readonly:'; echo '      enabled: ${ro_value}'; echo '  cache:'; echo '    blobdescriptor: inmemory'; echo 'http:'; echo '  addr: :__REGISTRY_PORT__'; } > /registry-data/config/config.yml; if [ '${ro_value}' = true ]; then printf 'readonly\n' > /registry-data/.maintenance-mode; else rm -f /registry-data/.maintenance-mode; fi; sync /registry-data/config/config.yml /registry-data/.maintenance-mode 2>/dev/null || sync /registry-data/config/config.yml; echo REGISTRY_MODE=${readonly}"
    printf '%s' "${command//__REGISTRY_PORT__/$port}"
}

k3s_registry_wait_running() {
    local kubectl="${KUBECTL_BIN:-kubectl}" deadline pod
    deadline=$(( $(date +%s) + 180 ))
    while (( $(date +%s) < deadline )); do
        pod="$("$kubectl" -n "$(k3s_registry_namespace)" get pods -l "$REGISTRY_POD_SELECTOR" \
            --field-selector=status.phase=Running -o name 2>/dev/null | head -n1 || true)"
        if [[ -n "$pod" ]]; then
            return 0
        fi
        sleep 2
    done
    printf 'Registry pod did not become Running on %s.\n' "${REGISTRY_HOST:-registry host}" >&2
    return 1
}

k3s_registry_restart_pod() {
    local kubectl="${KUBECTL_BIN:-kubectl}" pods
    pods="$("$kubectl" -n "$(k3s_registry_namespace)" get pods -l "$REGISTRY_POD_SELECTOR" -o name 2>/dev/null || true)"
    if [[ -n "$pods" ]]; then
        while IFS= read -r pod; do
            [[ -n "$pod" ]] || continue
            "$kubectl" -n "$(k3s_registry_namespace)" delete "$pod" --wait=true --ignore-not-found >/dev/null 2>&1 || true
        done <<<"$pods"
    fi
    k3s_registry_wait_running
}

k3s_registry_helper_job() {
    local job_prefix="$1" helper_command="$2" registry_ro="$3" backup_ro="$4"
    local manifests_ro="${5:-true}"
    local job manifest work_dir
    work_dir="${STATE_DIR}/k3s/jobs"
    mkdir -p "$work_dir"
    chmod 700 "$work_dir"
    job="$(k3s_ops_job_name "$job_prefix")"
    manifest="${work_dir}/${job}.yaml"
    local manifests_dir
    manifests_dir="$(k3s_registry_manifests_dir)"
    k3s_ops_render_helper_common "registry-archive-job.yaml.tmpl" "$manifest" "$job" "$REGISTRY_HOST" "$helper_command" \
        "RUN_AS_UID=${REGISTRY_UID:-1000}" \
        "RUN_AS_GID=${REGISTRY_GID:-1000}" \
        "REGISTRY_DATA_DIR=${REGISTRY_DATA_DIR}" \
        "POD_MANIFESTS_DIR=${manifests_dir}" \
        "POD_MANIFESTS_READ_ONLY=${manifests_ro}" \
        "REGISTRY_READ_ONLY=${registry_ro}" \
        "BACKUP_READ_ONLY=${backup_ro}" || return 1
    k3s_ops_verify_helper_job_manifest "$manifest" "$REGISTRY_HOST" \
        "path: \"${REGISTRY_DATA_DIR}\"" "path: \"${manifests_dir}\"" >/dev/null || return 1
    k3s_ops_run_job_manifest "$job" "$manifest" "${K3S_HELPER_DEADLINE_SECONDS:-3600}" || return $?
    cat "${STATE_DIR}/k3s/jobs/${job}.log"
}

k3s_registry_set_mode() {
    local readonly="$1" command host port probe_code
    [[ "$readonly" == "true" || "$readonly" == "false" ]] ||
        { printf 'k3s_registry_set_mode requires true or false\n' >&2; return 2; }
    command="$(k3s_registry_config_helper_command "$readonly")"
    k3s_registry_helper_job "registry-mode" "$command" false true true >/dev/null ||
        { printf 'Registry config helper failed.\n' >&2; return 1; }
    k3s_registry_restart_pod
    if [[ "$readonly" == "true" ]]; then
        k3s_registry_helper_job "registry-verify-mode" \
            "set -eu; grep -q 'readonly:' /registry-data/config/config.yml; grep -A1 'readonly:' /registry-data/config/config.yml | grep -q 'enabled: true'; test \$(cat /registry-data/.maintenance-mode) = readonly; echo VERIFIED=readonly" \
            true true true >/dev/null || {
                printf 'Registry read-only maintenance mode could not be verified.\n' >&2
                return 1
            }
        host="${REGISTRY_HOST}:$(k3s_registry_port)"
        command -v curl >/dev/null 2>&1 || { printf 'curl is required to verify registry read-only mode.\n' >&2; return 1; }
        probe_code="$(curl -sS -o /dev/null -w '%{http_code}' -X POST "http://${host}/v2/web-deploy-readonly-probe/blobs/uploads/" 2>/dev/null || true)"
        case "$probe_code" in
            405|403) ;;
            *) printf 'Registry read-only enforcement probe failed (HTTP %s; expected 403/405).\n' "${probe_code:-000}" >&2; return 1 ;;
        esac
    else
        k3s_registry_helper_job "registry-verify-mode" \
            "set -eu; grep -A1 'readonly:' /registry-data/config/config.yml | grep -q 'enabled: false'; test ! -e /registry-data/.maintenance-mode; echo VERIFIED=readwrite" \
            true true true >/dev/null || {
                printf 'Registry read-write mode could not be verified.\n' >&2
                return 1
            }
    fi
}

k3s_registry_readonly_enter() {
    k3s_registry_set_mode true
}

k3s_registry_readonly_leave() {
    k3s_registry_set_mode false
}

k3s_registry_archive() {
    local backup_rel_dir="$1" artifact_rel="$2"
    local command
    command="set -eu; mkdir -p '/backup/${backup_rel_dir}/${artifact_rel%/*}'; out='/backup/${backup_rel_dir}/${artifact_rel}'; tmp=\$out.tmp.\$\$; tar -C /registry-data -czf \$tmp .; gzip -t \$tmp; tar -tzf \$tmp >/dev/null; mv \$tmp \$out; sha=\$(sha256sum \$out | cut -d' ' -f1); size=\$(stat -c '%s' \$out); echo ARTIFACT_SHA=\$sha; echo ARTIFACT_SIZE=\$size"
    k3s_registry_helper_job "registry-archive" "$command" true false
}

k3s_registry_restore_quiesce() {
    local command
    local manifest_name
    manifest_name="$(k3s_registry_manifest_name)"
    command="set -eu; if [ -f /pod-manifests/${manifest_name} ]; then mv /pod-manifests/${manifest_name} /pod-manifests/${manifest_name}.disabled; fi; test ! -e /pod-manifests/${manifest_name}; test -f /pod-manifests/${manifest_name}.disabled; echo REGISTRY_DISABLED=1"
    k3s_registry_helper_job "registry-disable" "$command" true true false >/dev/null || return 1
    local kubectl="${KUBECTL_BIN:-kubectl}" deadline
    deadline=$(( $(date +%s) + 120 ))
    while (( $(date +%s) < deadline )); do
        if [[ -z "$("$kubectl" -n "$(k3s_registry_namespace)" get pods -l "$REGISTRY_POD_SELECTOR" -o name 2>/dev/null || true)" ]]; then
            return 0
        fi
        sleep 2
    done
    printf 'Registry pod did not stop after disabling its static manifest.\n' >&2
    return 1
}

k3s_registry_restore_archive() {
    local backup_rel_dir="$1" artifact_rel="$2"
    local command
    local manifest_name
    manifest_name="$(k3s_registry_manifest_name)"
    command="set -eu; test ! -e /pod-manifests/${manifest_name}; test -f '/backup/${backup_rel_dir}/${artifact_rel}'; rm -rf /registry-data/registry.stage /registry-data/registry.old; mkdir -p /registry-data/registry.stage; tar -C /registry-data/registry.stage -xzf '/backup/${backup_rel_dir}/${artifact_rel}' --no-same-owner; test -d /registry-data/registry.stage/registry; test -d /registry-data/registry.stage/config; sync /registry-data/registry.stage; if [ -e /registry-data/registry ]; then mv /registry-data/registry /registry-data/registry.old; fi; mv /registry-data/registry.stage/registry /registry-data/registry; cp /registry-data/registry.stage/config/config.yml /registry-data/config/config.yml; rm -rf /registry-data/registry.stage /registry-data/registry.old; sync /registry-data; echo REGISTRY_RESTORED=1"
    k3s_registry_helper_job "registry-restore" "$command" false true >/dev/null
}

k3s_registry_restore_resume() {
    local command
    local manifest_name
    manifest_name="$(k3s_registry_manifest_name)"
    command="set -eu; if [ -f /pod-manifests/${manifest_name}.disabled ]; then mv /pod-manifests/${manifest_name}.disabled /pod-manifests/${manifest_name}; fi; test -f /pod-manifests/${manifest_name}; echo REGISTRY_ENABLED=1"
    k3s_registry_helper_job "registry-enable" "$command" true true false >/dev/null || return 1
    k3s_registry_restart_pod
}

k3s_registry_verify_digest_repo() {
    local repo="$1" digest="$2" host headers header_digest
    host="${REGISTRY_HOST}:$(k3s_registry_port)"
    headers="$(curl -fsSI \
        -H 'Accept: application/vnd.docker.distribution.manifest.v2+json' \
        -H 'Accept: application/vnd.oci.image.manifest.v1+json' \
        -H 'Accept: application/vnd.docker.distribution.manifest.list.v2+json' \
        -H 'Accept: application/vnd.oci.image.index.v1+json' \
        "http://${host}/v2/${repo}/manifests/${digest}" 2>/dev/null)" || return 1
    header_digest="$(printf '%s' "$headers" | tr -d '\r' |
        awk -F': ' 'tolower($1)=="docker-content-digest" { print $2 }' | tail -n1)"
    [[ "$header_digest" == "$digest" ]]
}

k3s_registry_verify_digests() {
    local manifest_json="$1" digest svc repo_prefix repo
    repo_prefix="$(k3s_registry_repo_prefix)"
    while IFS= read -r digest; do
        [[ -n "$digest" ]] || continue
        svc="$(sed -nE "s/.*\"([^\"]+)\"[[:space:]]*:[[:space:]]*\"${digest}\".*/\1/p" "$manifest_json" | head -n1 || true)"
        [[ -n "$svc" ]] || svc="$(grep -B1 "$digest" "$manifest_json" | sed -nE 's/.*"([^"]+)"[[:space:]]*:.*/\1/p' | head -n1 || true)"
        [[ -n "$svc" ]] || { printf 'Cannot determine repository for digest %s in %s.\n' "$digest" "$manifest_json" >&2; return 1; }
        repo="$(k3s_ops_repo_name "$svc")"
        k3s_registry_verify_digest_repo "${repo_prefix}/${repo}" "$digest" ||
            { printf 'Restored registry is missing/incorrect digest %s for %s.\n' "$digest" "${repo_prefix}/${repo}" >&2; return 1; }
    done < <(grep -oE 'sha256:[0-9a-f]{64}' "$manifest_json" | sort -u)
    return 0
}

k3s_registry_verify_release_lines() {
    local lines_file="$1" line svc digest repo_prefix
    repo_prefix="$(k3s_registry_repo_prefix)"
    while IFS= read -r line; do
        [[ -n "$line" ]] || continue
        svc="${line%% *}"
        digest="${line#* }"
        [[ "$digest" =~ ^sha256:[0-9a-f]{64}$ ]] || continue
        repo="$(k3s_ops_repo_name "$svc")"
        k3s_registry_verify_digest_repo "${repo_prefix}/${repo}" "$digest" ||
            { printf 'Restored registry is missing/incorrect required digest %s for %s/%s; refusing to start workloads.\n' "$digest" "$repo_prefix" "$repo" >&2; return 1; }
    done <"$lines_file"
}
