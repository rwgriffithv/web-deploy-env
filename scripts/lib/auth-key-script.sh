#!/usr/bin/env bash
#
# scripts/lib/auth-key-script.sh
#
# Compose auth-key operation workflow shared by auth-keys-*.sh scripts.
# Source this file; defines functions only. Callers set SCRIPT_DIR,
# SUBMODULE_DIR, PROJECT_DIR and source logging.sh, project-root.sh, env.sh,
# env-init.sh, deployment-name.sh, docker.sh, host-guard.sh, key-ops.sh.

auth_key_script_usage() {
    local operation="$1" script_name="${2:-$(basename "$0")}"
    cat <<EOF
Usage: ${script_name} [options]

Runs the Compose auth-key ${operation} maintenance-window operation against
the current deployment. Configure with .env and HOST_AUTH_KEY_DIR.

Options:
  -h, --help  Show this help
EOF
}

auth_key_script_parse_args() {
    local operation="$1"
    shift
    while [[ $# -gt 0 ]]; do
        case "$1" in
            -h|--help)
                auth_key_script_usage "$operation"
                exit 0
                ;;
            *)
                fail "Unknown argument: $1"
                ;;
        esac
    done
}

auth_key_script_init() {
    PROJECT_DIR="$(project_root "${BASH_SOURCE[0]}")"
    if [[ "$PROJECT_DIR" == "$SUBMODULE_DIR" || "$PROJECT_DIR" == "$SUBMODULE_DIR"/* ]]; then
        PROJECT_DIR="$(dirname -- "$SUBMODULE_DIR")"
    fi
    pushd "$PROJECT_DIR" >/dev/null || fail "Cannot enter project directory ${PROJECT_DIR}."
    trap 'popd >/dev/null 2>&1 || true' EXIT
    load_env .env
    ENV_FILE="${PROJECT_DIR}/.env"
    COMPOSE_FILE="${PROJECT_DIR}/docker-compose.yml"
    [[ -f "$COMPOSE_FILE" ]] || fail "Missing ${COMPOSE_FILE}. Run bootstrap.sh first."
    HOST_AUTH_KEY_DIR="${HOST_AUTH_KEY_DIR:-./data/auth-keys}"
    BACKUP_DIR="${BACKUP_DIR:-./backups}"
    if [[ -z "${DEPLOYMENT_NAME:-}" ]]; then
        local domain
        domain="$(env_value "$ENV_FILE" DOMAIN || true)"
        [[ -n "$domain" ]] || fail "DOMAIN is required in .env to derive DEPLOYMENT_NAME."
        DEPLOYMENT_NAME="$(deployment_name "$(basename "$PROJECT_DIR")" "$domain")" ||
            fail "Unable to derive DEPLOYMENT_NAME."
    fi
    export DEPLOYMENT_NAME
    require_docker
    require_compose
    compose_cmd=(
        docker compose
        -p "$DEPLOYMENT_NAME"
        -f "$COMPOSE_FILE"
        --project-directory "$PROJECT_DIR"
        --env-file "$ENV_FILE"
    )
    local services
    services="$(compose_services "${compose_cmd[@]}")" ||
        fail "Unable to read Compose services."
    service_in_list auth "$services" ||
        fail "The current Compose service set does not include auth."
    [[ -d "$HOST_AUTH_KEY_DIR" ]] ||
        fail "Host auth key directory does not exist: ${HOST_AUTH_KEY_DIR}. Run bootstrap.sh first."
    chmod 700 "$HOST_AUTH_KEY_DIR"
}

auth_key_ensure_postgres() {
    log "Ensuring PostgreSQL is running and healthy..."
    "${compose_cmd[@]}" up -d --wait --wait-timeout 300 postgres ||
        fail "PostgreSQL did not become healthy."
}

auth_key_stop_auth() {
    log "Stopping auth replicas for the maintenance window..."
    "${compose_cmd[@]}" stop auth
    local running
    running="$(docker ps --filter "label=com.web-deploy-env.deployment=${DEPLOYMENT_NAME}" \
        --filter "label=com.web-deploy-env.role=auth" --format '{{.Names}}')"
    [[ -z "$running" ]] ||
        fail "Auth replicas are still running (${running//$'\n'/, }); refusing key mutation."
}

auth_key_start_auth() {
    log "Starting auth replicas..."
    "${compose_cmd[@]}" up -d --wait --wait-timeout 300 auth ||
        fail "Auth did not become healthy after key operation."
}

auth_key_run_cli() {
    local command="$1" operation_id="$2" kind="$3"
    log "Running auth-keys CLI: keys ${command} (operation ${operation_id})..."
    "${compose_cmd[@]}" --profile auth-keys run --rm --no-deps auth-keys \
        keys "$command" --operation-id "$operation_id" --kind "$kind" ||
        fail "auth-keys CLI '${command}' failed for operation ${operation_id}; inspect run state and rerun the same script."
}

auth_key_finalize() {
    local operation_id="$1" kind="$2"
    if [[ -e "$(key_ops_marker_path)" ]]; then
        auth_key_run_cli finalize "$operation_id" "$kind"
    fi
    [[ ! -e "$(key_ops_marker_path)" ]] ||
        fail "pending-operation.json still exists after keys finalize; refusing to continue."
}

auth_key_capture_archive_once() {
    local operation_id="$1" kind="$2" archive_done
    archive_done="$(key_ops_read_run_state_field "$operation_id" archiveDone || true)"
    if [[ "$archive_done" == "true" ]]; then
        return 0
    fi
    key_ops_write_run_state "$operation_id" "$kind" "archiving" false
    key_ops_capture_archive "$operation_id" "$kind" "${BACKUP_WINDOW_ID:-}" >/dev/null ||
        fail "Auth key archive capture failed; auth remains stopped/runnable from run state."
    key_ops_write_run_state "$operation_id" "$kind" "archived" true
}

auth_key_find_resume_operation() {
    local kind="$1" state_dir file op_kind op_id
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

auth_key_run_operation() {
    local kind="$1" cli_command="$2" stop_auth="$3" start_auth="$4"
    key_ops_fail_closed_state || fail "Key operation state is inconsistent; refusing to proceed."
    key_ops_lock || fail "Could not acquire the shared key-operation lock."

    local operation_id status=0
    operation_id="$(auth_key_find_resume_operation "$kind")" || status=$?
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
                log "Initial auth signing keys are already provisioned; skipping provision."
                key_ops_unlock
                return 0
            fi
        fi
        operation_id="$(key_ops_new_operation_id "$kind")"
        key_ops_write_run_state "$operation_id" "$kind" "started" false
    else
        log "Resuming key operation ${operation_id} (${kind})."
    fi

    if [[ "$stop_auth" == "true" ]]; then
        auth_key_stop_auth
    fi
    auth_key_ensure_postgres

    local last_op_id=""
    if [[ -f "${HOST_AUTH_KEY_DIR}/keys.json" ]]; then
        last_op_id="$(grep -oE '"lastOperationId"[[:space:]]*:[[:space:]]*"[^"]+"' "${HOST_AUTH_KEY_DIR}/keys.json" 2>/dev/null | sed -E 's/.*"([^"]+)"$/\1/' | head -n1 || true)"
    fi
    if [[ "$last_op_id" != "$operation_id" ]] || [[ -e "$(key_ops_marker_path)" ]]; then
        key_ops_write_run_state "$operation_id" "$kind" "cli" false
        auth_key_run_cli "$cli_command" "$operation_id" "$kind"
    fi
    auth_key_finalize "$operation_id" "$kind"
    auth_key_capture_archive_once "$operation_id" "$kind"

    if [[ "$start_auth" == "true" ]]; then
        auth_key_start_auth
        key_ops_verify_jwks_replicas "" >/dev/null ||
            fail "JWKS verification failed after restart; run state retained for recovery."
    fi
    key_ops_remove_run_state "$operation_id"
    key_ops_unlock
    log "Key operation ${operation_id} (${kind}) complete."
}
