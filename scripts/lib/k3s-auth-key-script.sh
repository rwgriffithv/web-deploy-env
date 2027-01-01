#!/usr/bin/env bash
#
# scripts/lib/k3s-auth-key-script.sh
#
# K3s auth-key operation workflow shared by k3s-auth-keys-*.sh. This script
# runs on the declared auth-key-host with local access to HOST_AUTH_KEY_DIR and
# admin kubectl. Key mutations run only through the deterministic one-shot Job
# rendered from deploy/k3s/jobs/auth-keys-job.yaml.tmpl; the service image
# contains no Kubernetes client or mode flag.
#
# Callers source logging, project-root, env, k3s-config, k3s-runtime, k3s-ops,
# key-ops, and this file, then call k3s_auth_key_run_operation.

k3s_auth_key_script_init() {
    k3s_ops_require_values
    k3s_ops_require_cluster_tools
    require_host "K3s auth key operation"

    local meta
    meta="$(k3s_ops_role_metadata_path)"
    [[ -f "$meta" ]] ||
        fail "Fleet role metadata ${meta} is missing. Run k3s-bootstrap.sh before key operations."
    local configured_host
    configured_host="$(sed -nE 's/.*"authKeys"[[:space:]]*:[[:space:]]*"([^"]+)".*/\1/p' "$meta" | head -n1)"
    [[ -n "$configured_host" ]] || configured_host="$AUTH_KEY_HOST"
    [[ "$LOCAL_HOSTNAME" == "$configured_host" ]] ||
        fail "Key scripts run only on the declared auth-key-host '${configured_host}' (current host '${LOCAL_HOSTNAME}'). No remote copy is performed; run this script on the key host."
    [[ "$configured_host" == "$AUTH_KEY_HOST" ]] ||
        fail "Role metadata auth-key-host (${configured_host}) disagrees with values authKeys (${AUTH_KEY_HOST})."

    [[ -n "${HOST_AUTH_KEY_DIR:-}" && -d "$HOST_AUTH_KEY_DIR" ]] ||
        fail "Host auth key directory missing on ${LOCAL_HOSTNAME}: ${HOST_AUTH_KEY_DIR:-<unset>}. Run k3s-setup-host.sh on this host."
    [[ "$(stat -c '%a' "$HOST_AUTH_KEY_DIR")" == "700" ]] ||
        fail "Host auth key directory ${HOST_AUTH_KEY_DIR} must be mode 0700."
    [[ "$(stat -c '%u:%g' "$HOST_AUTH_KEY_DIR")" == "${KEY_UID}:${KEY_GID}" ]] ||
        fail "Host auth key directory ${HOST_AUTH_KEY_DIR} must be owned by ${KEY_UID}:${KEY_GID}."
    local file
    while IFS= read -r file; do
        [[ -n "$file" ]] || continue
        [[ ! -L "$file" ]] || fail "Auth key directory entry must not be a symlink: ${file}"
        case "$(basename "$file")" in
            keys.json|*.pem|pending-operation.json|.k3s-operation-sentinel|.key-ops.lock) ;;
            *) fail "Unexpected file in auth key directory: ${file}" ;;
        esac
    done < <(find "$HOST_AUTH_KEY_DIR" -maxdepth 1 -mindepth 1 -print)

    BACKUP_DIR="${BACKUP_DIR:-./backups}"
    if [[ -z "${DEPLOYMENT_NAME:-}" ]]; then
        DEPLOYMENT_NAME="$(basename "$PROJECT_DIR")"
    fi
    export DEPLOYMENT_NAME BACKUP_DIR
    [[ -n "${AGE_RECIPIENT:-${AUTH_KEY_ARCHIVE_RECIPIENT:-}}" ]] ||
        fail "AUTH_KEY_ARCHIVE_RECIPIENT (age public recipient) is required for the key archive catalog entry."
}

k3s_auth_key_sentinel_path() {
    printf '%s/.k3s-operation-sentinel' "$HOST_AUTH_KEY_DIR"
}

k3s_auth_key_verify_sentinel() {
    local operation_id="$1" sentinel node_id op_id
    sentinel="$(k3s_auth_key_sentinel_path)"
    [[ -f "$sentinel" && ! -L "$sentinel" ]] ||
        fail "Missing Job-written sentinel ${sentinel}; refusing to package/restart. Rerun the key operation resuming the Job."
    mapfile -t lines <"$sentinel"
    node_id="${lines[0]:-}"
    op_id="${lines[1]:-}"
    [[ "$node_id" == "$LOCAL_HOSTNAME" ]] ||
        fail "Job sentinel hostname '${node_id}' does not match local auth-key-host '${LOCAL_HOSTNAME}'."
    [[ "$op_id" == "$operation_id" ]] ||
        fail "Job sentinel operationId '${op_id}' does not match run operation '${operation_id}'."
}

k3s_auth_key_delete_sentinel() {
    rm -f "$(k3s_auth_key_sentinel_path)"
}

k3s_auth_key_job_name() {
    local operation_id="$1" kind="$2" hash
    hash="$(printf '%s/%s' "$operation_id" "$kind" | sha256sum | cut -c1-12)"
    local safe_kind
    safe_kind="$(printf '%s' "$kind" | tr '[:upper:]' '[:lower:]' | tr -c 'a-z0-9-' '-' | sed 's/^-*//; s/-*$//')"
    printf 'auth-keys-%s-%s' "$safe_kind" "$hash"
}

k3s_auth_key_scale_replicas_file() {
    printf '%s/%s.replicas' "$(key_ops_state_dir)" "$1"
}

k3s_auth_key_stop_auth() {
    local operation_id="$1" replicas
    replicas="$("${KUBECTL_BIN}" -n "$NAMESPACE" get deployment auth -o jsonpath='{.spec.replicas}' 2>/dev/null || true)"
    [[ -n "$replicas" ]] || fail "auth Deployment is missing; cannot perform a maintenance-window rotation."
    local rep_file
    rep_file="$(k3s_auth_key_scale_replicas_file "$operation_id")"
    mkdir -p "$(dirname "$rep_file")"
    if [[ ! -f "$rep_file" ]]; then
        printf '%s\n' "$replicas" >"$rep_file"
        chmod 600 "$rep_file"
    fi
    info "Scaling auth Deployment to zero for the key maintenance window..."
    "${KUBECTL_BIN}" -n "$NAMESPACE" scale deployment auth --replicas=0 >/dev/null
    local deadline=$(( $(date +%s) + 120 ))
    while true; do
        running="$("${KUBECTL_BIN}" -n "$NAMESPACE" get pods -l app.kubernetes.io/name=auth --field-selector=status.phase=Running -o name 2>/dev/null || true)"
        [[ -z "$running" ]] && break
        (( $(date +%s) < deadline )) ||
            fail "auth replicas are still running (${running//$'\n'/, }); refusing key mutation."
        sleep 2
    done
    success "Auth scaled to zero and verified stopped."
}

k3s_auth_key_start_auth() {
    local operation_id="$1" replicas=2
    local rep_file
    rep_file="$(k3s_auth_key_scale_replicas_file "$operation_id")"
    if [[ -f "$rep_file" ]]; then
        replicas="$(tr -d '[:space:]' <"$rep_file")"
    fi
    [[ "$replicas" =~ ^[1-9][0-9]*$ ]] || replicas=2
    info "Restoring auth Deployment to ${replicas} replica(s)..."
    "${KUBECTL_BIN}" -n "$NAMESPACE" scale deployment auth --replicas="$replicas" >/dev/null
    "${KUBECTL_BIN}" -n "$NAMESPACE" rollout status deployment/auth --timeout=300s >/dev/null ||
        fail "auth Deployment did not become ready after the key operation."
}

k3s_auth_key_run_job() {
    local command="$1" operation_id="$2" kind="$3"
    local job manifest auth_ref tolerations public_origin
    job="$(k3s_auth_key_job_name "$operation_id" "$kind")"
    # shellcheck disable=SC2153
    manifest="${STATE_DIR}/k3s/jobs/${job}.yaml"
    mkdir -p "$(dirname "$manifest")"
    auth_ref="$(k3s_ops_image_ref auth)" || fail "Resolve/build the auth image digest before running key operations (k3s-deploy.sh)."
    tolerations="$(k3s_ops_tolerations_json)"
    public_origin="$(k3s_value "$VALUES_FILE" publicOrigin)"
    [[ -n "$public_origin" ]] || public_origin="https://${DOMAIN:-invalid}"

    if "${KUBECTL_BIN}" -n "$NAMESPACE" get job "$job" >/dev/null 2>&1; then
        local existing_op existing_kind
        existing_op="$("${KUBECTL_BIN}" -n "$NAMESPACE" get job "$job" -o go-template='{{index .metadata.labels "web-deploy-env/operation-id"}}' 2>/dev/null || true)"
        existing_kind="$("${KUBECTL_BIN}" -n "$NAMESPACE" get job "$job" -o go-template='{{index .metadata.labels "web-deploy-env/operation-kind"}}' 2>/dev/null || true)"
        if [[ "$existing_op" != "$operation_id" || "$existing_kind" != "$kind" ]]; then
            fail "Existing Job ${job} does not match operationId=${operation_id} kind=${kind} (found '${existing_op}'/'${existing_kind}'); refusing to create a second Job. Resolve the conflicting Job first."
        fi
        info "Adopting existing matching Job ${job} for operation ${operation_id}."
    else
        k3s_render_template "${SUBMODULE_DIR}/deploy/k3s/jobs/auth-keys-job.yaml.tmpl" "$manifest" \
            "JOB_NAME=${job}" \
            "NAMESPACE=${NAMESPACE}" \
            "OPERATION_ID=${operation_id}" \
            "KIND=${kind}" \
            "COMMAND=${command}" \
            "NODE_HOST=${AUTH_KEY_HOST}" \
            "TOLERATIONS_JSON=${tolerations}" \
            "AUTH_IMAGE_DIGEST=${auth_ref}" \
            "DB_SECRET=postgres-app-secrets" \
            "PUBLIC_ORIGIN=${public_origin}" \
            "HOST_AUTH_KEY_DIR=${HOST_AUTH_KEY_DIR}" \
            "KEY_UID=${KEY_UID:-1000}" \
            "KEY_GID=${KEY_GID:-1000}" \
            "PGO_CA_SECRET=postgres-cluster-cert"
        chmod 600 "$manifest"
        # Verify the rendered Job pins the key host/path and has no SA token.
        grep -Fq "kubernetes.io/hostname: \"${AUTH_KEY_HOST}\"" "$manifest" ||
            fail "Rendered auth-keys Job is not pinned to ${AUTH_KEY_HOST}."
        grep -Fq "path: \"${HOST_AUTH_KEY_DIR}\"" "$manifest" ||
            fail "Rendered auth-keys Job does not pin ${HOST_AUTH_KEY_DIR}."
        grep -Fq 'automountServiceAccountToken: false' "$manifest" ||
            fail "Rendered auth-keys Job must disable the service-account token."
        "${KUBECTL_BIN}" -n "$NAMESPACE" apply -f "$manifest" >/dev/null ||
            fail "Failed to create auth-keys Job ${job}."
    fi

    local wait_status=0
    k3s_ops_wait_job "$job" 360 || wait_status=$?
    if (( wait_status == 2 )); then
        fail "BLOCKED: auth-keys Job ${job} did not complete within the wait timeout (check key-host node readiness). Auth remains scaled to zero; resolve the block and rerun the same script to adopt and finish operation ${operation_id}."
    elif (( wait_status != 0 )); then
        "${KUBECTL_BIN}" -n "$NAMESPACE" logs "job/${job}" --all-containers >&2 2>/dev/null || true
        k3s_ops_job_cleanup "$job"
        fail "auth-keys Job ${job} failed for ${command}; auth remains scaled to zero and run state is retained. Inspect logs and rerun the same script to resume operation ${operation_id}."
    fi
    k3s_ops_job_cleanup "$job"

    case "$command" in
        provision|rotate|prune|emergency-rotate)
            k3s_auth_key_verify_sentinel "$operation_id"
            ;;
        finalize)
            k3s_auth_key_verify_sentinel "$operation_id"
            ;;
    esac
}

k3s_auth_key_secret_apply_and_verify() {
    local label="$1"
    local secret="auth-signing-keys"
    local dir="$HOST_AUTH_KEY_DIR"
    [[ -f "${dir}/keys.json" ]] || fail "Cannot package ${secret}: ${dir}/keys.json is missing."
    [[ ! -e "${dir}/pending-operation.json" ]] ||
        fail "Refusing to package ${secret} while pending-operation.json exists in ${dir}."
    [[ -f "${dir}/keys.json" && ! -L "${dir}/keys.json" ]] ||
        fail "keys.json must be a regular non-symlink file: ${dir}/keys.json"
    [[ "$(stat -c '%a' "${dir}/keys.json")" == "600" ]] ||
        fail "keys.json must be mode 0600 before Secret packaging."
    # Only keys.json and exactly the .pem files referenced by its KIDs may be
    # packaged; stale/unreferenced files must not leak into the Secret.
    mapfile -t key_kids < <(grep -oE '\"kid\"[[:space:]]*:[[:space:]]*\"[^\"]+\"' "${dir}/keys.json" |
        sed -E 's/.*\"([^\"]+)\"$/\1/' | sort -u)
    (( ${#key_kids[@]} > 0 )) || fail "${dir}/keys.json references no KIDs."
    local kid
    for kid in "${key_kids[@]}"; do
        [[ "$kid" =~ ^[A-Za-z0-9_-]+$ ]] || fail "Invalid KID in keys.json: ${kid}"
        [[ -f "${dir}/${kid}.pem" && ! -L "${dir}/${kid}.pem" ]] ||
            fail "Referenced key file missing or not regular: ${dir}/${kid}.pem"
        [[ "$(stat -c '%a' "${dir}/${kid}.pem")" == "600" ]] ||
            fail "Key file ${dir}/${kid}.pem must be mode 0600 before Secret packaging."
    done
    local unexpected
    while IFS= read -r unexpected; do
        [[ -n "$unexpected" ]] || continue
        case "$(basename "$unexpected")" in
            keys.json|.key-ops.lock) ;;
            *.pem)
                local base kid_ok=false
                base="$(basename "$unexpected" .pem)"
                for kid in "${key_kids[@]}"; do
                    [[ "$base" == "$kid" ]] && kid_ok=true && break
                done
                [[ "$kid_ok" == true ]] ||
                    fail "Refusing to package unreferenced key file into ${secret}: ${unexpected}"
                ;;
            *) fail "Refusing to package unexpected file into ${secret}: ${unexpected}" ;;
        esac
    done < <(find "$dir" -maxdepth 1 -mindepth 1 -type f -print)

    local files=("${dir}/keys.json")
    local f
    for kid in "${key_kids[@]}"; do
        files+=("${dir}/${kid}.pem")
    done
    local from_args=()
    for f in "${files[@]}"; do
        from_args+=(--from-file="$f")
    done
    local desired_file
    desired_file="$(mktemp "${TMPDIR:-/tmp}/k3s-auth-secret.XXXXXX")" ||
        fail "Could not create temporary Secret manifest for ${secret}."
    chmod 600 "$desired_file" 2>/dev/null || true
    if ! "${KUBECTL_BIN}" -n "$NAMESPACE" create secret generic "$secret" \
        "${from_args[@]}" --dry-run=client -o yaml >"$desired_file"; then
        rm -f "$desired_file"
        fail "Could not render desired ${secret} manifest."
    fi
    if ! k3s_ops_apply_secret_yaml_if_changed "$secret" "$desired_file"; then
        rm -f "$desired_file"
        fail "Could not apply ${secret} Secret."
    fi
    rm -f "$desired_file"

    # Verify byte parity between the finalized host directory and the Secret.
    local names expected expected_sha actual_sha
    # shellcheck disable=SC2016
    names="$("${KUBECTL_BIN}" -n "$NAMESPACE" get secret "$secret" -o go-template='{{range $k,$v := .data}}{{$k}}{{"\n"}}{{end}}' | LC_ALL=C sort)"
    expected="$(printf '%s\n' "${files[@]}" | xargs -n1 basename | LC_ALL=C sort)"
    [[ "$names" == "$expected" ]] ||
        fail "auth-signing-keys Secret file set differs from finalized host key directory."
    for f in "${files[@]}"; do
        expected_sha="$(sha256sum "$f" | cut -d' ' -f1)"
        actual_sha="$("${KUBECTL_BIN}" -n "$NAMESPACE" get secret "$secret" \
            -o "jsonpath={.data.$(basename "$f")}" | base64 -d | sha256sum | cut -d' ' -f1)"
        [[ "$actual_sha" == "$expected_sha" ]] ||
            fail "auth-signing-keys Secret bytes differ from ${f}."
    done
    if "${KUBECTL_BIN}" -n "$NAMESPACE" get secret "$secret" -o jsonpath='{.data.pending-operation\.json}' 2>/dev/null | grep -q .; then
        fail "auth-signing-keys Secret must never contain pending-operation.json."
    fi
    if [[ "${K3S_OPS_CHANGED:-false}" == true ]]; then
        success "Packaged ${secret} from ${dir} with verified host/Secret byte parity (${label})."
    else
        log "${secret} already matches ${dir}; no Secret write needed (${label})."
    fi
}

k3s_auth_key_package_secret_once() {
    local operation_id="$1"
    k3s_auth_key_delete_sentinel
    k3s_auth_key_secret_apply_and_verify "operation ${operation_id}"
}

k3s_auth_key_verify_jwks() {
    local required_kid="${1:-}" public_origin url body
    public_origin="$(k3s_value "$VALUES_FILE" publicOrigin)"
    [[ -n "$public_origin" ]] || fail "values publicOrigin is required to verify JWKS."
    url="${public_origin%/}/.well-known/jwks.json"
    command -v curl >/dev/null 2>&1 || {
        info "curl unavailable; verify JWKS manually at ${url}"
        return 0
    }
    for _ in 1 2 3 4 5 6 7 8 9 10; do
        if body="$(curl -fsS --max-time 10 "$url" 2>/dev/null)"; then
            if [[ -z "$required_kid" || "$body" == *"\"$required_kid\""* ]]; then
                return 0
            fi
        fi
        sleep 2
    done
    fail "Could not verify JWKS at ${url} after auth restart."
}

k3s_auth_key_db_now() {
    local pod epoch
    pod="$("${KUBECTL_BIN}" -n "$NAMESPACE" get pods \
        -l postgres-operator.crunchydata.com/cluster=postgres,postgres-operator.crunchydata.com/role=master \
        -o jsonpath='{.items[0].metadata.name}' 2>/dev/null || true)"
    [[ -n "$pod" ]] || fail "PostgreSQL primary pod not found for key-operation DB timestamp."
    epoch="$("${KUBECTL_BIN}" -n "$NAMESPACE" exec "$pod" -c database -- \
        psql -U "${POSTGRES_USER:-postgres}" -d postgres -At -v ON_ERROR_STOP=1 \
        -c "SELECT floor(extract(epoch from clock_timestamp()))::bigint" 2>/dev/null | tr -d '[:space:]')"
    [[ "$epoch" =~ ^[0-9]+$ ]] || fail "Could not read PostgreSQL DB time for key archive capture."
    date -u -d "@${epoch}" +%Y-%m-%dT%H:%M:%SZ
}

k3s_auth_key_capture_archive_once() {
    local operation_id="$1" kind="$2" archived
    archived="$(key_ops_read_run_state_field "$operation_id" archiveDone || true)"
    if [[ "$archived" == "true" ]]; then
        return 0
    fi
    key_ops_write_run_state "$operation_id" "$kind" "archiving" false
    local backup_rel_root="${K3S_BACKUP_REL_ROOT:-backups}"
    local remote_root="/backup/${backup_rel_root}"
    local archive_rel="artifacts/keys/key_archive_${operation_id}.tar.gz.age"
    local recipient fingerprint capture_time job manifest command log_file archive_sha archive_size active_kids kids_json helper_node
    helper_node="${K3S_HELPER_NODE:-$BACKUP_TIMER_HOST}"
    [[ -n "$helper_node" ]] || helper_node="$(k3s_host_with_role "$VALUES_FILE" k3s-control-plane | head -n1 || true)"
    [[ -n "$helper_node" ]] || fail "Could not resolve a cluster node for key catalog helper Job."
    recipient="$(key_ops_resolve_recipient)" || fail "Auth key archive recipient is missing."
    fingerprint="$(key_ops_recipient_fingerprint "$recipient")"
    capture_time="$(k3s_auth_key_db_now)"
    job="$(k3s_ops_job_name "key-op-archive")"
    # shellcheck disable=SC2153
    manifest="${STATE_DIR}/k3s/jobs/${job}.yaml"
    mkdir -p "${STATE_DIR}/k3s/jobs"
    command="set -eu; umask 077; exec 9</keys/.key-ops.lock; flock -x 9; test -f /keys/keys.json; test ! -e /keys/pending-operation.json; test ! -L /keys/keys.json; before=\$(sha256sum /keys/keys.json | cut -d' ' -f1); kids=\$(grep -oE '\"kid\"[[:space:]]*:[[:space:]]*\"[^\"]+\"' /keys/keys.json | sed -E 's/.*\"([^\"]+)\"\$/\\1/' | sort -u); test -n \"\$kids\"; rm -rf /work/keys; mkdir -p /work/keys '${remote_root}/artifacts/keys'; cp -p /keys/keys.json /work/keys/keys.json; for kid in \$kids; do test -f \"/keys/\$kid.pem\"; test ! -L \"/keys/\$kid.pem\"; cp -p \"/keys/\$kid.pem\" \"/work/keys/\$kid.pem\"; done; after=\$(sha256sum /keys/keys.json | cut -d' ' -f1); test \"\$before\" = \"\$after\"; test ! -e /keys/pending-operation.json; out='${remote_root}/${archive_rel}'; tmp=\"\$out.tmp.\$\$\"; tar -C /work/keys -czf - . | age -r \"\$AGE_RECIPIENT\" -o \"\$tmp\"; mv -f \"\$tmp\" \"\$out\"; sha=\$(sha256sum \"\$out\" | cut -d' ' -f1); size=\$(stat -c '%s' \"\$out\"); echo ARTIFACT_SHA=\$sha; echo ARTIFACT_SIZE=\$size; active_kids=\$(grep -oE '\"kid\"[[:space:]]*:[[:space:]]*\"[^\"]+\"|\"status\"[[:space:]]*:[[:space:]]*\"[^\"]+\"' /keys/keys.json | awk -F'\"' '/^\"kid\"/{k=\$4} /\"status\"/{if (\$4==\"active\" || \$4==\"retiring\") print k}' | sort -u | paste -sd, -); echo KEY_KIDS=\$active_kids"
    k3s_ops_render_helper_common "key-backup-job.yaml.tmpl" "$manifest" "$job" "$AUTH_KEY_HOST" "$command" \
        "AGE_RECIPIENT=${recipient}" \
        "KEY_DIR=${HOST_AUTH_KEY_DIR}" \
        "KEY_DIR_TYPE=Directory" >/dev/null ||
        fail "Could not render auth key operation archive helper Job."
    k3s_ops_verify_helper_job_manifest "$manifest" "$AUTH_KEY_HOST" \
        "path: \"${HOST_AUTH_KEY_DIR}\"" >/dev/null ||
        fail "Auth key operation archive helper Job failed path verification."
    k3s_ops_run_job_manifest "$job" "$manifest" 1800 ||
        fail "Auth key archive capture failed; auth remains stopped/runnable from run state."
    log_file="${STATE_DIR}/k3s/jobs/${job}.log"
    archive_sha="$(sed -nE 's/^ARTIFACT_SHA=([0-9a-f]{64})$/\1/p' "$log_file" | tail -n1)"
    archive_size="$(sed -nE 's/^ARTIFACT_SIZE=([0-9]+)$/\1/p' "$log_file" | tail -n1)"
    active_kids="$(sed -nE 's/^KEY_KIDS=(.*)$/\1/p' "$log_file" | tail -n1)"
    [[ "$archive_sha" =~ ^[0-9a-f]{64}$ && "$archive_size" =~ ^[0-9]+$ ]] ||
        fail "Auth key archive helper did not report artifact checksum/size."
    kids_json=""
    if [[ -n "$active_kids" ]]; then
        local kid
        IFS=',' read -r -a kid_array <<<"$active_kids"
        for kid in "${kid_array[@]}"; do
            [[ -n "$kid" ]] || continue
            [[ -n "$kids_json" ]] && kids_json+=","
            kids_json+="\"${kid}\""
        done
    fi
    local entry_file cfgmap meta_job meta_manifest meta_command
    entry_file="$(mktemp "${TMPDIR:-/tmp}/key-entry.XXXXXX")"
    printf '{"entryType":"key-operation","keyArchiveId":"%s","operationId":"%s","kind":"%s","captureTime":"%s","kids":[%s],"ageRecipientFingerprint":"%s","backupWindowId":"%s","artifact":{"path":"%s","sha256":"%s","size":%s}}\n' \
        "$operation_id" "$operation_id" "$kind" "$capture_time" "$kids_json" "$fingerprint" "${BACKUP_WINDOW_ID:-}" \
        "$archive_rel" "$archive_sha" "$archive_size" >"$entry_file"
    chmod 600 "$entry_file"
    cfgmap="key-op-catalog-$(printf '%s' "$operation_id" | tr '[:upper:]_' '[:lower:]-' | cut -c1-40)-$$"
    "${KUBECTL_BIN}" -n "$NAMESPACE" create configmap "$cfgmap" --from-file=entry.json="$entry_file" \
        --dry-run=client -o yaml | "${KUBECTL_BIN}" -n "$NAMESPACE" apply -f - >/dev/null ||
        { rm -f "$entry_file"; fail "Could not create key catalog ConfigMap."; }
    meta_job="$(k3s_ops_job_name "key-op-catalog")"
    meta_manifest="${STATE_DIR}/k3s/jobs/${meta_job}.yaml"
    meta_command="set -eu; umask 077; mkdir -p ${remote_root}/catalog/entries; cp /metadata/entry.json ${remote_root}/catalog/entries/${operation_id}.json.tmp; mv ${remote_root}/catalog/entries/${operation_id}.json.tmp ${remote_root}/catalog/entries/${operation_id}.json; sync ${remote_root}/catalog/entries/${operation_id}.json; echo CATALOG_WRITTEN=1"
    k3s_ops_render_helper_common "metadata-job.yaml.tmpl" "$meta_manifest" "$meta_job" "$helper_node" "$meta_command" \
        "METADATA_CONFIGMAP=${cfgmap}" >/dev/null ||
        { rm -f "$entry_file"; "${KUBECTL_BIN}" -n "$NAMESPACE" delete configmap "$cfgmap" --ignore-not-found >/dev/null 2>&1 || true; fail "Could not render key catalog helper Job."; }
    if ! k3s_ops_run_job_manifest "$meta_job" "$meta_manifest" 600; then
        rm -f "$entry_file"
        "${KUBECTL_BIN}" -n "$NAMESPACE" delete configmap "$cfgmap" --ignore-not-found >/dev/null 2>&1 || true
        fail "Key catalog entry write failed for ${operation_id}."
    fi
    rm -f "$entry_file"
    "${KUBECTL_BIN}" -n "$NAMESPACE" delete configmap "$cfgmap" --ignore-not-found >/dev/null 2>&1 || true
    key_ops_write_run_state "$operation_id" "$kind" "archived" true
}
k3s_auth_key_read_last_op() {
    local file="${HOST_AUTH_KEY_DIR}/keys.json"
    [[ -f "$file" ]] || return 1
    sed -nE 's/.*"lastOperationId"[[:space:]]*:[[:space:]]*"([^"]+)".*/\1/p' "$file" | head -n1
}

k3s_auth_key_find_resume_operation() {
    local kind="$1" state_dir file op_id op_kind
    state_dir="$(key_ops_state_dir)"
    [[ -d "$state_dir" ]] || return 1
    shopt -s nullglob
    local states=("$state_dir"/*.json)
    shopt -u nullglob
    (( ${#states[@]} > 0 )) || return 1
    if (( ${#states[@]} > 1 )); then
        printf 'Multiple key-operation run states exist in %s; resolve before continuing.\n' "$state_dir" >&2
        return 2
    fi
    file="${states[0]}"
    op_id="$(key_ops_read_run_state_field "$(basename "$file" .json)" operationId || true)"
    op_kind="$(key_ops_read_run_state_field "$(basename "$file" .json)" kind || true)"
    [[ -n "$op_id" && -n "$op_kind" ]] || {
        printf 'Malformed key-operation run state: %s\n' "$file" >&2
        return 2
    }
    if [[ "$op_kind" != "$kind" ]]; then
        printf 'Existing run state is for %s, not %s; resolve before starting a new operation.\n' "$op_kind" "$kind" >&2
        return 2
    fi
    printf '%s' "$op_id"
}

k3s_auth_key_run_operation() {
    local kind="$1" cli_command="$2" stop_auth="$3" start_auth="$4"
    k3s_auth_key_script_init
    key_ops_fail_closed_state || fail "Key operation state is inconsistent; refusing to proceed."
    key_ops_lock 120 || fail "Could not acquire the shared key-operation lock on ${LOCAL_HOSTNAME}."

    local operation_id status=0
    operation_id="$(k3s_auth_key_find_resume_operation "$kind")" || status=$?
    if (( status == 2 )); then
        fail "Key operation run state conflict."
    fi
    if (( status == 1 )); then
        [[ ! -e "$(key_ops_marker_path)" ]] ||
            fail "pending-operation.json exists without a matching script run state; named recovery action: restore the run state or contact the operator before retrying."
        if [[ "$kind" == "provision" ]]; then
            local provision_status
            provision_status="$(key_ops_provision_noop_status "$HOST_AUTH_KEY_DIR")" ||
                fail "Auth key provision state is invalid; refusing to start a new operation."
            if [[ "$provision_status" == "noop" ]]; then
                k3s_auth_key_secret_apply_and_verify "provision no-op"
                key_ops_unlock
                success "Initial auth signing keys are already provisioned; skipping provision (auth-signing-keys Secret converged)."
                return 0
            fi
        fi
        operation_id="$(key_ops_new_operation_id "$kind")"
        key_ops_write_run_state "$operation_id" "$kind" "started" false
    else
        info "Resuming key operation ${operation_id} (${kind})."
    fi

    if [[ "$stop_auth" == "true" ]]; then
        k3s_auth_key_stop_auth "$operation_id"
    fi

    local last_op=""
    last_op="$(k3s_auth_key_read_last_op || true)"
    if [[ "$last_op" != "$operation_id" ]] || [[ -e "$(key_ops_marker_path)" ]]; then
        key_ops_write_run_state "$operation_id" "$kind" "cli" false
        k3s_auth_key_run_job "$cli_command" "$operation_id" "$kind"
    fi
    if [[ -e "$(key_ops_marker_path)" ]]; then
        key_ops_write_run_state "$operation_id" "$kind" "finalizing" false
        k3s_auth_key_run_job finalize "$operation_id" "$kind"
    fi
    [[ ! -e "$(key_ops_marker_path)" ]] ||
        fail "pending-operation.json still exists after finalize; refusing to continue."

    # Package the finalized host directory exactly once per operation, after
    # verifying the Job-written sentinel and before restarting auth.
    k3s_auth_key_package_secret_once "$operation_id"
    k3s_auth_key_capture_archive_once "$operation_id" "$kind"

    if [[ "$start_auth" == "true" ]]; then
        k3s_auth_key_start_auth "$operation_id"
        k3s_auth_key_verify_jwks ""
    fi
    rm -f "$(k3s_auth_key_scale_replicas_file "$operation_id")"
    key_ops_remove_run_state "$operation_id"
    key_ops_unlock
    success "Key operation ${operation_id} (${kind}) complete."
}
