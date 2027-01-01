#!/usr/bin/env bash
#
# scripts/lib/k3s-fleet.sh
#
# Schema, profile parsing, resolution, validation, SSH/local transport script
# builders, preflight matrix helpers, and action/flag policy for
# scripts/k3s-fleet.sh. Source this file; defines functions only.
#
# The commander sets globals before calling resolver functions:
#   DECLARED_HOSTS (ordered array), K3S_FLEET_HOST_IDS (host->normalized ID),
#   PROFILE_VALUE (associative array from the profile file),
#   CLI_HOST_VALUE (associative host|FIELD -> value),
#   CLI_REMOTE_DIR, CLI_WAIT_TIMEOUT, LOCAL_PROJECT_DIR, LOCAL_IDENTITY.

K3S_FLEET_STAGE_NAMES="all setup-host bootstrap auth-keys-provision auth-keys-rotate auth-keys-prune auth-keys-emergency-rotate deploy schema-reset backup down restore"
K3S_FLEET_HOST_FIELDS="ADDRESS USER PORT IDENTITY_FILE PROXY_JUMP PROJECT_DIR KUBECONFIG"
K3S_FLEET_GLOBAL_KEYS="K3S_FLEET_REMOTE_DIR K3S_FLEET_WAIT_TIMEOUT_SECONDS K3S_FLEET_SSH_USER K3S_FLEET_SSH_PORT K3S_FLEET_SSH_IDENTITY_FILE K3S_FLEET_SSH_PROXY_JUMP K3S_FLEET_KUBECONFIG"
# Stage-env allowlist groups owned here and mirrored in the tracked template.
K3S_FLEET_ALLOW_SETUP_HOST="KUBECTL_BIN K3S_NFS_CLIENT_CIDR K3S_REGISTRY_IMAGE K3S_REGISTRY_PORT K3S_PINNED_IMAGES K3S_SERVER_URL K3S_SERVER_ARGS K3S_AGENT_ARGS K3S_KEY_UID_GID K3S_REGISTRY_DATA_DIR K3S_POD_MANIFESTS_DIR K3S_REGISTRY_MANIFEST_NAME K3S_REGISTRY_POD_NAME K3S_REGISTRY_POD_LABELS K3S_REGISTRY_NAMESPACE K3S_HELPER_DEADLINE_SECONDS"
K3S_FLEET_ALLOW_BOOTSTRAP="KUBECTL_BIN K3S_PROBE_IMAGE K3S_BACKUP_PV K3S_REGISTRY_PORT K3S_HELPER_DEADLINE_SECONDS K3S_IMAGE_DIGEST_FILE_OVERRIDE SYSTEMCTL_BIN WEB_DEPLOY_SYSTEMD_DIR HOST_TIMER_KUBECONFIG"
K3S_FLEET_ALLOW_AUTH_KEYS="KUBECTL_BIN HELM_BIN K3S_HELPER_DEADLINE_SECONDS K3S_HELPER_NODE K3S_BACKUP_REL_ROOT K3S_BACKUP_PVC K3S_MEDIA_PVC K3S_IMAGE_DIGEST_FILE_OVERRIDE BACKUP_DIR"
K3S_FLEET_ALLOW_DEPLOY="KUBECTL_BIN HELM_BIN K3S_BACKUP_PV K3S_PGBACKREST_REPO_PATH K3S_PG_MAX_CONNECTIONS K3S_IMAGE_DIGEST_FILE_OVERRIDE K3S_HELPER_DEADLINE_SECONDS K3S_BACKUP_PVC K3S_MEDIA_PVC DATABASE_MAX_OPEN_CONNS DATABASE_MAX_IDLE_CONNS DATABASE_LOCK_MAX_CONNS POSTGRES_UPSTREAM_IMAGE TUNNEL_UPSTREAM_IMAGE POSTGRES_IMAGE SYSTEMCTL_BIN WEB_DEPLOY_SYSTEMD_DIR HOST_TIMER_KUBECONFIG"
K3S_FLEET_ALLOW_BACKUP="KUBECTL_BIN K3S_HELPER_DEADLINE_SECONDS K3S_HELPER_NODE K3S_BACKUP_REL_ROOT K3S_BACKUP_PVC K3S_MEDIA_PVC K3S_IMAGE_DIGEST_FILE_OVERRIDE BACKUP_DIR"
K3S_FLEET_ALLOW_DOWN="KUBECTL_BIN HELM_BIN"
K3S_FLEET_ALLOW_RESTORE="KUBECTL_BIN HELM_BIN K3S_HELPER_DEADLINE_SECONDS K3S_HELPER_NODE K3S_BACKUP_REL_ROOT K3S_BACKUP_PVC K3S_MEDIA_PVC K3S_MEDIA_MOUNT_PATH K3S_IMAGE_DIGEST_FILE_OVERRIDE BACKUP_DIR"
K3S_FLEET_ALLOW_READINESS="KUBECTL_BIN"
K3S_FLEET_EXCLUDED_ENV="K3S_TOKEN RESET_SCHEMAS_CONFIRM K3S_NAMESPACE DEPLOYMENT_NAME PUBLIC_ORIGIN POSTGRES_USER POSTGRES_PASSWORD AUTH_DB_PASSWORD MEDIA_DB_PASSWORD MESSAGE_DB_PASSWORD SPEECH_DB_PASSWORD APP_DB_PASSWORD AUTH_API_TOKEN MEDIA_API_TOKEN MESSAGE_API_TOKEN SPEECH_API_TOKEN MESSAGE_CONTENT_KEY MESSAGE_CURSOR_KEY TUNNEL_TOKEN AUTH_KEY_ARCHIVE_RECIPIENT AGE_RECIPIENT AGE_IDENTITY_SECRET BACKUP_PERIOD BACKUP_RETENTION_DAYS BACKUP_MAX_BYTES BACKUP_SCHEDULED BACKUP_OFFLINE BACKUP_PRERESET BACKUP_DRY_RUN BACKUP_FREE_BYTES_OVERRIDE K3S_VALUES_FILE K3S_HOSTNAME K3S_LIVE_VALUES_FILE K3S_DRILL_AGE_IDENTITY_SECRET K3S_REGISTRY_POD_SELECTOR KUBECONFIG REGISTRY_HOST MEDIA_HOST BACKUP_HOST AUTH_KEY_HOST BACKUP_TIMER_HOST K3S_IMAGE_REGISTRY FORCE_OVERWRITE SKIP_BUILD"

k3s_fleet_error() {
    printf 'k3s-fleet: %s\n' "$*" >&2
}

k3s_fleet_stage_valid() {
    [[ " ${K3S_FLEET_STAGE_NAMES} " == *" $1 "* ]]
}

k3s_fleet_allowlist_for() {
    case "$1" in
        setup-host) printf '%s\n' "$K3S_FLEET_ALLOW_SETUP_HOST" | tr ' ' '\n' ;;
        bootstrap) printf '%s\n' "$K3S_FLEET_ALLOW_BOOTSTRAP" | tr ' ' '\n' ;;
        auth-keys|auth-keys-provision|auth-keys-rotate|auth-keys-prune|auth-keys-emergency-rotate)
            printf '%s\n' "$K3S_FLEET_ALLOW_AUTH_KEYS" | tr ' ' '\n' ;;
        deploy|schema-reset) printf '%s\n' "$K3S_FLEET_ALLOW_DEPLOY" | tr ' ' '\n' ;;
        backup) printf '%s\n' "$K3S_FLEET_ALLOW_BACKUP" | tr ' ' '\n' ;;
        down) printf '%s\n' "$K3S_FLEET_ALLOW_DOWN" | tr ' ' '\n' ;;
        restore) printf '%s\n' "$K3S_FLEET_ALLOW_RESTORE" | tr ' ' '\n' ;;
        readiness) printf '%s\n' "$K3S_FLEET_ALLOW_READINESS" | tr ' ' '\n' ;;
        *) return 1 ;;
    esac
}

k3s_fleet_all_allowlist_keys() {
    local group key
    local -A seen=()
    for group in setup-host bootstrap auth-keys deploy backup down restore readiness; do
        while IFS= read -r key; do
            [[ -n "$key" ]] || continue
            [[ -n "${seen[$key]:-}" ]] && continue
            seen["$key"]=1
            printf '%s\n' "$key"
        done < <(k3s_fleet_allowlist_for "$group")
    done
}

k3s_fleet_normalize_host_id() {
    local host="${1:?k3s_fleet_normalize_host_id: host required}"
    printf '%s' "$host" | tr '[:lower:]' '[:upper:]' | sed 's/[^A-Z0-9_]/_/g'
}

k3s_fleet_field_global_key() {
    case "$1" in
        USER) printf 'K3S_FLEET_SSH_USER' ;;
        PORT) printf 'K3S_FLEET_SSH_PORT' ;;
        IDENTITY_FILE) printf 'K3S_FLEET_SSH_IDENTITY_FILE' ;;
        PROXY_JUMP) printf 'K3S_FLEET_SSH_PROXY_JUMP' ;;
        PROJECT_DIR) printf 'K3S_FLEET_REMOTE_DIR' ;;
        KUBECONFIG) printf 'K3S_FLEET_KUBECONFIG' ;;
        ADDRESS) printf '' ;;
        *) return 1 ;;
    esac
}

k3s_fleet_build_allowed_profile_map() {
    local host id field key
    declare -gA K3S_FLEET_ALLOWED_PROFILE_KEYS=()
    while IFS= read -r key; do
        [[ -n "$key" ]] || continue
        K3S_FLEET_ALLOWED_PROFILE_KEYS["$key"]=1
    done < <(printf '%s\n' "$K3S_FLEET_GLOBAL_KEYS" | tr ' ' '\n')
    for host in "${DECLARED_HOSTS[@]}"; do
        id="${K3S_FLEET_HOST_IDS[$host]}"
        for field in $K3S_FLEET_HOST_FIELDS; do
            key="K3S_FLEET_HOST_${id}_${field}"
            K3S_FLEET_ALLOWED_PROFILE_KEYS["$key"]=1
        done
    done
    while IFS= read -r key; do
        [[ -n "$key" ]] || continue
        K3S_FLEET_ALLOWED_PROFILE_KEYS["$key"]=1
    done < <(k3s_fleet_all_allowlist_keys)
}

k3s_fleet_parse_profile() {
    local file="$1" line key
    declare -gA PROFILE_VALUE=()
    [[ -f "$file" ]] || {
        k3s_fleet_error "profile file not found: $file"
        return 1
    }
    [[ ! -L "$file" ]] || {
        k3s_fleet_error "profile file must be a regular file, not a symlink: $file"
        return 1
    }
    [[ "$(stat -c '%a' "$file")" == "600" ]] || {
        k3s_fleet_error "profile file must be mode 600: $file"
        return 1
    }
    while IFS= read -r line || [[ -n "$line" ]]; do
        if ! parse_env_line "$line"; then
            local stripped="${line%$'\r'}"
            if [[ "$stripped" =~ ^[[:space:]]*$ || "$stripped" =~ ^[[:space:]]*# ]]; then
                continue
            fi
            k3s_fleet_error "profile contains an unparseable line: $file"
            return 1
        fi
        key="$ENV_KEY"
        if [[ -z "${K3S_FLEET_ALLOWED_PROFILE_KEYS[$key]:-}" ]]; then
            k3s_fleet_error "profile key '${key}' is unknown or not allowed in ${file}"
            return 1
        fi
        PROFILE_VALUE["$key"]="$ENV_VALUE"
    done <"$file"
    return 0
}

k3s_fleet_shell_value() {
    local key="$1"
    if [[ -v "$key" ]]; then
        printf '%s' "${!key}"
    fi
}

k3s_fleet_resolved_value() {
    local host="$1" field="$2" id key value global_key cli_key
    id="${K3S_FLEET_HOST_IDS[$host]}"
    cli_key="${host}|${field}"
    if [[ -n "${CLI_HOST_VALUE[$cli_key]:-}" ]]; then
        printf '%s' "${CLI_HOST_VALUE[$cli_key]}"
        return 0
    fi
    key="K3S_FLEET_HOST_${id}_${field}"
    value="$(k3s_fleet_shell_value "$key")"
    if [[ -n "$value" ]]; then
        printf '%s' "$value"
        return 0
    fi
    value="${PROFILE_VALUE[$key]:-}"
    if [[ -n "$value" ]]; then
        printf '%s' "$value"
        return 0
    fi
    if [[ "$field" == "PROJECT_DIR" && -n "${CLI_REMOTE_DIR:-}" ]]; then
        printf '%s' "$CLI_REMOTE_DIR"
        return 0
    fi
    global_key="$(k3s_fleet_field_global_key "$field")"
    if [[ -n "$global_key" ]]; then
        value="$(k3s_fleet_shell_value "$global_key")"
        if [[ -n "$value" ]]; then
            printf '%s' "$value"
            return 0
        fi
        value="${PROFILE_VALUE[$global_key]:-}"
        if [[ -n "$value" ]]; then
            printf '%s' "$value"
            return 0
        fi
    fi
    printf ''
}

k3s_fleet_stage_env_value() {
    local key="$1" value
    value="$(k3s_fleet_shell_value "$key")"
    if [[ -n "$value" ]]; then
        printf '%s' "$value"
        return 0
    fi
    printf '%s' "${PROFILE_VALUE[$key]:-}"
}

k3s_fleet_has_edge_ws_or_newline() {
    local value="$1"
    [[ "$value" == *$'\n'* || "$value" == *$'\r'* ]] && return 0
    [[ "$value" =~ ^[[:space:]] || "$value" =~ [[:space:]]$ ]] && return 0
    return 1
}

k3s_fleet_validate_single_line() {
    local value="$1" label="$2"
    if [[ "$value" == *$'\n'* || "$value" == *$'\r'* ]]; then
        k3s_fleet_error "${label} must be single-line"
        return 1
    fi
}

k3s_fleet_validate_abs_path() {
    local value="$1" label="$2"
    k3s_fleet_validate_single_line "$value" "$label" || return 1
    if k3s_fleet_has_edge_ws_or_newline "$value" || [[ "$value" != /* ]]; then
        k3s_fleet_error "${label} must be an absolute path without leading/trailing whitespace (got '${value}')"
        return 1
    fi
}

k3s_fleet_validate_ssh_identity_value() {
    local value="$1" label="$2"
    k3s_fleet_validate_single_line "$value" "$label" || return 1
    if k3s_fleet_has_edge_ws_or_newline "$value" || [[ "$value" == -* || "$value" == *[[:space:]]* ]]; then
        k3s_fleet_error "${label} must not contain whitespace or start with '-' (got '${value}')"
        return 1
    fi
}

k3s_fleet_validate_port() {
    local value="$1" label="$2"
    if [[ ! "$value" =~ ^[1-9][0-9]*$ ]] || (( value < 1 || value > 65535 )); then
        k3s_fleet_error "${label} must be an integer 1-65535 (got '${value}')"
        return 1
    fi
}

k3s_fleet_validate_address() {
    local value="$1" label="$2" octet
    [[ "$value" == "local" ]] && return 0
    k3s_fleet_validate_ssh_identity_value "$value" "$label" || return 1
    if [[ "$value" =~ ^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
        local IFS='.'
        # shellcheck disable=SC2206 # IPv4 validation splits only digits/dots
        local octets=($value)
        for octet in "${octets[@]}"; do
            (( 10#$octet >= 0 && 10#$octet <= 255 )) || {
                k3s_fleet_error "${label} has an invalid IPv4 octet: '${value}'"
                return 1
            }
        done
        return 0
    fi
    if [[ ! "$value" =~ ^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?$ || "$value" == *..* ]]; then
        k3s_fleet_error "${label} must be 'local', an IPv4 address, or a hostname (got '${value}')"
        return 1
    fi
}

k3s_fleet_validate_dns_name() {
    local value="$1" label="$2"
    if [[ ! "$value" =~ ^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$ || "$value" == *..* || ${#value} -gt 253 ]]; then
        k3s_fleet_error "${label} must be a lowercase DNS name (got '${value}')"
        return 1
    fi
}

k3s_fleet_validate_ipv4_cidr() {
    local value="$1" label="$2" ip prefix octet
    [[ "$value" == */* ]] || {
        k3s_fleet_error "${label} must be an IPv4 CIDR (got '${value}')"
        return 1
    }
    ip="${value%/*}"
    prefix="${value#*/}"
    if [[ ! "$prefix" =~ ^[0-9]+$ ]] || (( prefix < 0 || prefix > 32 )); then
        k3s_fleet_error "${label} has an invalid CIDR prefix (got '${value}')"
        return 1
    fi
    [[ "$ip" =~ ^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$ ]] || {
        k3s_fleet_error "${label} has an invalid IPv4 address (got '${value}')"
        return 1
    }
    local IFS='.'
    # shellcheck disable=SC2206
    local octets=($ip)
    for octet in "${octets[@]}"; do
        (( 10#$octet >= 0 && 10#$octet <= 255 )) || {
            k3s_fleet_error "${label} has an invalid IPv4 octet (got '${value}')"
            return 1
        }
    done
}

k3s_fleet_validate_stage_env_value() {
    local key="$1" value="$2" image
    k3s_fleet_validate_single_line "$value" "stage env ${key}" || return 1
    case "$key" in
        K3S_NFS_CLIENT_CIDR)
            k3s_fleet_validate_ipv4_cidr "$value" "$key" || return 1 ;;
        K3S_SERVER_URL)
            [[ "$value" =~ ^https://[^[:space:]]+$ ]] || {
                k3s_fleet_error "${key} must be an https URL (got '${value}')"
                return 1
            } ;;
        K3S_REGISTRY_PORT)
            k3s_fleet_validate_port "$value" "$key" || return 1 ;;
        K3S_REGISTRY_IMAGE|K3S_PROBE_IMAGE)
            [[ "$value" =~ ^[^[:space:]]+@sha256:[0-9a-f]{64}$ ]] || {
                k3s_fleet_error "${key} must be digest-pinned (name@sha256:...)"
                return 1
            } ;;
        K3S_PINNED_IMAGES)
            while IFS= read -r image; do
                [[ -n "$image" ]] || continue
                [[ "$image" =~ ^[^[:space:]]+@sha256:[0-9a-f]{64}$ ]] || {
                    k3s_fleet_error "${key} entries must be digest-pinned (name@sha256:...)"
                    return 1
                }
            done < <(printf '%s\n' "$value" | tr ', ' '\n')
            ;;
        K3S_PG_MAX_CONNECTIONS|K3S_HELPER_DEADLINE_SECONDS|DATABASE_MAX_OPEN_CONNS|DATABASE_LOCK_MAX_CONNS)
            [[ "$value" =~ ^[1-9][0-9]*$ ]] || {
                k3s_fleet_error "${key} must be a positive integer (got '${value}')"
                return 1
            } ;;
        DATABASE_MAX_IDLE_CONNS)
            [[ "$value" =~ ^[0-9]+$ ]] || {
                k3s_fleet_error "${key} must be a non-negative integer (got '${value}')"
                return 1
            } ;;
        K3S_KEY_UID_GID)
            [[ "$value" =~ ^[0-9]+:[0-9]+$ ]] || {
                k3s_fleet_error "${key} must be UID:GID (got '${value}')"
                return 1
            } ;;
        K3S_REGISTRY_DATA_DIR|K3S_POD_MANIFESTS_DIR|K3S_PGBACKREST_REPO_PATH|K3S_MEDIA_MOUNT_PATH|K3S_IMAGE_DIGEST_FILE_OVERRIDE|WEB_DEPLOY_SYSTEMD_DIR|HOST_TIMER_KUBECONFIG)
            k3s_fleet_validate_abs_path "$value" "$key" || return 1 ;;
        K3S_REGISTRY_MANIFEST_NAME)
            [[ "$value" =~ ^[A-Za-z0-9._-]+$ ]] || {
                k3s_fleet_error "${key} must be a single file name (got '${value}')"
                return 1
            } ;;
        K3S_REGISTRY_NAMESPACE|K3S_REGISTRY_POD_NAME|AGE_IDENTITY_SECRET)
            k3s_fleet_validate_dns_name "$value" "$key" || return 1 ;;
        K3S_BACKUP_PV|K3S_BACKUP_PVC|K3S_MEDIA_PVC)
            [[ "$value" =~ ^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$ ]] || {
                k3s_fleet_error "${key} must be a lowercase Kubernetes resource name (got '${value}')"
                return 1
            } ;;
        K3S_BACKUP_REL_ROOT)
            [[ "$value" != /* && "$value" != *..* && "$value" =~ ^[A-Za-z0-9._/-]+$ ]] || {
                k3s_fleet_error "${key} must be a safe relative path under the backup export (got '${value}')"
                return 1
            } ;;
        KUBECTL_BIN|HELM_BIN|SYSTEMCTL_BIN)
            [[ -n "$value" && "$value" != -* && "$value" != *[[:space:]]* ]] || {
                k3s_fleet_error "${key} must be a command name or path without whitespace (got '${value}')"
                return 1
            } ;;
        POSTGRES_UPSTREAM_IMAGE|TUNNEL_UPSTREAM_IMAGE|POSTGRES_IMAGE|K3S_REGISTRY_POD_SELECTOR|K3S_REGISTRY_POD_LABELS|K3S_SERVER_ARGS|K3S_AGENT_ARGS|BACKUP_DIR|K3S_HELPER_NODE)
            [[ -n "$value" ]] || {
                k3s_fleet_error "${key} must not be empty when set"
                return 1
            } ;;
    esac
    return 0
}

k3s_fleet_validate_host_config() {
    local host="$1" field value
    for field in $K3S_FLEET_HOST_FIELDS; do
        value="${CFG_VALUE["${host}|${field}"]:-}"
        [[ -n "$value" ]] || continue
        case "$field" in
            ADDRESS)
                k3s_fleet_validate_address "$value" "host ${host} ADDRESS" || return 1 ;;
            USER)
                k3s_fleet_validate_ssh_identity_value "$value" "host ${host} USER" || return 1
                [[ "$value" =~ ^[A-Za-z0-9][A-Za-z0-9._-]*$ ]] || {
                    k3s_fleet_error "host ${host} USER is invalid (got '${value}')"
                    return 1
                } ;;
            PORT)
                k3s_fleet_validate_port "$value" "host ${host} PORT" || return 1 ;;
            IDENTITY_FILE|KUBECONFIG|PROJECT_DIR)
                k3s_fleet_validate_abs_path "$value" "host ${host} ${field}" || return 1 ;;
            PROXY_JUMP)
                k3s_fleet_validate_ssh_identity_value "$value" "host ${host} PROXY_JUMP" || return 1 ;;
        esac
    done
    return 0
}

k3s_fleet_validate_wait_timeout() {
    local value="${1:-180}"
    if [[ ! "$value" =~ ^[1-9][0-9]*$ ]] || (( value < 1 || value > 3600 )); then
        k3s_fleet_error "K3S_FLEET_WAIT_TIMEOUT_SECONDS/--wait-timeout must be an integer 1-3600 (got '${value}')"
        return 1
    fi
}

k3s_fleet_is_local_host() {
    local host="$1"
    [[ "${CFG_VALUE["${host}|ADDRESS"]:-}" == "local" ]]
}

k3s_fleet_values_target_path() {
    local host="$1" values_forward="$2"
    if [[ "$values_forward" == /* ]]; then
        printf '%s' "$values_forward"
    else
        printf '%s/%s' "${CFG_VALUE["${host}|PROJECT_DIR"]}" "$values_forward"
    fi
}

k3s_fleet_relative_script() {
    local local_project_dir="$1" script_abs="$2" rel
    local_project_dir="${local_project_dir%/}"
    if [[ "$script_abs" != "${local_project_dir}/"* ]]; then
        k3s_fleet_error "delegated script resolves outside the project directory: ${script_abs}"
        return 1
    fi
    rel="${script_abs#"${local_project_dir}/"}"
    [[ -n "$rel" && "$rel" != /* && "$rel" != *..* ]] || {
        k3s_fleet_error "delegated script relative path is unsafe: ${rel}"
        return 1
    }
    printf '%s' "$rel"
}

k3s_fleet_build_ssh_argv() {
    local host="$1" value
    declare -ga K3S_FLEET_SSH_ARGV=()
    K3S_FLEET_SSH_ARGV=(ssh -T -o BatchMode=yes -o StrictHostKeyChecking=yes)
    value="${CFG_VALUE["${host}|IDENTITY_FILE"]:-}"
    [[ -z "$value" ]] || K3S_FLEET_SSH_ARGV+=(-i "$value")
    value="${CFG_VALUE["${host}|PORT"]:-}"
    [[ -z "$value" ]] || K3S_FLEET_SSH_ARGV+=(-p "$value")
    value="${CFG_VALUE["${host}|USER"]:-}"
    [[ -z "$value" ]] || K3S_FLEET_SSH_ARGV+=(-l "$value")
    value="${CFG_VALUE["${host}|PROXY_JUMP"]:-}"
    [[ -z "$value" ]] || K3S_FLEET_SSH_ARGV+=(-J "$value")
    value="${CFG_VALUE["${host}|ADDRESS"]:-}"
    [[ -z "$value" || "$value" == "local" ]] || K3S_FLEET_SSH_ARGV+=(-o "HostName=${value}")
    K3S_FLEET_SSH_ARGV+=("$host" bash -s)
}

# Run a generated stdin script on a declared target. The command runs in the
# background so a parent INT/TERM trap can report the in-flight host/action and
# exit while a remote/local stage may continue or be partially applied.
k3s_fleet_run_target_script() {
    local host="$1" script="$2" rc=0 pid
    if k3s_fleet_is_local_host "$host"; then
        bash -s < <(printf '%s\n' "$script") &
    else
        k3s_fleet_build_ssh_argv "$host"
        "${K3S_FLEET_SSH_ARGV[@]}" < <(printf '%s\n' "$script") &
    fi
    pid=$!
    wait "$pid" || rc=$?
    return "$rc"
}

# Capture stdout from a generated stdin script (cluster token fetch). The token
# stays in shell memory and is never written to a local temp file.
k3s_fleet_capture_target_script() {
    local host="$1" script="$2" rc=0 pid
    if k3s_fleet_is_local_host "$host"; then
        bash -s < <(printf '%s\n' "$script")
        return $?
    fi
    k3s_fleet_build_ssh_argv "$host"
    "${K3S_FLEET_SSH_ARGV[@]}" < <(printf '%s\n' "$script")
    return $?
}

# Build the read-only preflight script. Arguments are trusted/validated
# resolved values and paths; the script prints named diagnostics to stderr.
k3s_fleet_preflight_script() {
    local project_dir="$1" rel_script="$2" values_path="$3" values_sha="$4"
    local host="$5" require_exec="$6" check_sudo="$7" check_kubeconfig="$8"
    local kubeconfig_path="$9" require_env="${10}" extra_script="${11:-}"
    local check_identity="${12:-true}"
    local q
    q() { printf '%q' "$1"; }
    cat <<EOF
set -eu
PROJECT_DIR=$(q "$project_dir")
REL_SCRIPT=$(q "$rel_script")
EXTRA_SCRIPT=$(q "$extra_script")
VALUES_PATH=$(q "$values_path")
WANT_SHA=$(q "$values_sha")
WANT_HOST=$(q "$host")
REQUIRE_EXEC=$(q "$require_exec")
CHECK_SUDO=$(q "$check_sudo")
CHECK_KUBECONFIG=$(q "$check_kubeconfig")
KUBECONFIG_PATH=$(q "$kubeconfig_path")
REQUIRE_ENV=$(q "$require_env")
CHECK_IDENTITY=$(q "$check_identity")
if [ "\$CHECK_IDENTITY" = true ]; then
    target_identity="\$(hostname -s 2>/dev/null || hostname)"
    [ "\$target_identity" = "\$WANT_HOST" ] || { printf 'Preflight: target identity %s does not match declared host %s\\n' "\$target_identity" "\$WANT_HOST" >&2; exit 51; }
fi
[ -d "\$PROJECT_DIR" ] || { printf 'Preflight: project directory is missing: %s\\n' "\$PROJECT_DIR" >&2; exit 52; }
project_real="\$(readlink -f -- "\$PROJECT_DIR")"
script_abs="\${PROJECT_DIR}/\${REL_SCRIPT}"
[ -f "\$script_abs" ] || { printf 'Preflight: delegated script is missing: %s\\n' "\$script_abs" >&2; exit 53; }
script_real="\$(readlink -f -- "\$script_abs")"
case "\$script_real" in
    "\$project_real"/*) ;;
    *) printf 'Preflight: delegated script resolves outside project directory: %s\\n' "\$script_abs" >&2; exit 54 ;;
esac
if [ "\$REQUIRE_EXEC" = true ]; then
    [ -x "\$script_abs" ] || { printf 'Preflight: delegated script is not executable: %s\\n' "\$script_abs" >&2; exit 54; }
else
    [ -r "\$script_abs" ] || { printf 'Preflight: delegated library is not readable: %s\\n' "\$script_abs" >&2; exit 54; }
fi
if [ -n "\$EXTRA_SCRIPT" ]; then
    extra_abs="\${PROJECT_DIR}/\${EXTRA_SCRIPT}"
    [ -r "\$extra_abs" ] || { printf 'Preflight: required helper is not readable: %s\\n' "\$extra_abs" >&2; exit 54; }
    extra_real="\$(readlink -f -- "\$extra_abs")"
    case "\$extra_real" in
        "\$project_real"/*) ;;
        *) printf 'Preflight: required helper resolves outside project directory: %s\\n' "\$extra_abs" >&2; exit 54 ;;
    esac
fi
[ -f "\$VALUES_PATH" ] || { printf 'Preflight: values file is missing: %s\\n' "\$VALUES_PATH" >&2; exit 55; }
actual_sha="\$(sha256sum -- "\$VALUES_PATH" | cut -d' ' -f1)"
[ "\$actual_sha" = "\$WANT_SHA" ] || { printf 'Preflight: values file sha256 differs from commander local values (%s vs %s)\\n' "\$actual_sha" "\$WANT_SHA" >&2; exit 56; }
if [ "\$CHECK_SUDO" = true ] && [ "\$(id -u)" -ne 0 ]; then
    sudo -n true 2>/dev/null || { printf 'Preflight: passwordless sudo is required for host setup on %s\\n' "\$WANT_HOST" >&2; exit 57; }
fi
if [ "\$CHECK_KUBECONFIG" = true ]; then
    if [ -n "\$KUBECONFIG_PATH" ]; then
        [ -r "\$KUBECONFIG_PATH" ] || { printf 'Preflight: configured kubeconfig is not readable: %s\\n' "\$KUBECONFIG_PATH" >&2; exit 58; }
    else
        if [ ! -r /etc/rancher/k3s/k3s.yaml ] && [ ! -r "\$HOME/.kube/config" ]; then
            printf 'Preflight: no readable admin kubeconfig found (configure K3S_FLEET_KUBECONFIG/host KUBECONFIG or ensure /etc/rancher/k3s/k3s.yaml or ~/.kube/config is readable)\\n' >&2
            exit 58
        fi
    fi
fi
if [ "\$REQUIRE_ENV" = true ]; then
    if [ ! -f "\$PROJECT_DIR/.env" ] || [ -L "\$PROJECT_DIR/.env" ]; then
        printf 'Preflight: project .env is missing or not a regular non-symlink file: %s/.env\\n' "\$PROJECT_DIR" >&2
        exit 59
    fi
    env_mode="\$(stat -c '%a' "\$PROJECT_DIR/.env")"
    [ "\$env_mode" = "600" ] || { printf 'Preflight: project .env must be mode 600 (got %s)\\n' "\$env_mode" >&2; exit 60; }
fi
exit 0
EOF
}

k3s_fleet_excluded_env_unset_line() {
    local key
    printf 'for __k3s_fleet_var in'
    for key in $K3S_FLEET_EXCLUDED_ENV; do
        printf ' %s' "$key"
    done
    while IFS= read -r key; do
        [[ -n "$key" ]] || continue
        printf ' %s' "$key"
    done < <(k3s_fleet_all_allowlist_keys)
    # shellcheck disable=SC2016 # intentional literal variable name in generated script
    printf '; do unset "$__k3s_fleet_var" 2>/dev/null || true; done\n'
}

k3s_fleet_build_stage_script() {
    local host="$1" group="$2" rel_script="$3" args_newline="$4"
    local include_token="$5" token_value="$6" include_confirm="$7" confirm_value="$8"
    local forward_kubeconfig="$9" kubeconfig_value="${10}"
    local project_dir key value arg q
    project_dir="${CFG_VALUE["${host}|PROJECT_DIR"]}"
    q() { printf '%q' "$1"; }
    cat <<EOF
set -euo pipefail
PROJECT_DIR=$(q "$project_dir")
cd -- "\$PROJECT_DIR" || { printf 'k3s-fleet: cannot enter project directory %s\\n' "\$PROJECT_DIR" >&2; exit 40; }
EOF
    k3s_fleet_excluded_env_unset_line
    if k3s_fleet_is_local_host "$host"; then
        printf 'export K3S_HOSTNAME=%q\n' "$host"
    fi
    if [[ "$forward_kubeconfig" == true && -n "$kubeconfig_value" ]]; then
        printf 'export KUBECONFIG=%q\n' "$kubeconfig_value"
    fi
    while IFS= read -r key; do
        [[ -n "$key" ]] || continue
        value="${STAGE_ENV_VALUE[$key]:-}"
        [[ -n "$value" ]] || continue
        local stage_key_allowed=false
        while IFS= read -r allowed; do
            if [[ "$allowed" == "$key" ]]; then
                stage_key_allowed=true
                break
            fi
        done < <(k3s_fleet_allowlist_for "$group")
        [[ "$stage_key_allowed" == true ]] || continue
        printf 'export %s=%q\n' "$key" "$value"
    done < <(k3s_fleet_allowlist_for "$group")
    if [[ "$include_token" == true ]]; then
        printf 'export K3S_TOKEN=%q\n' "$token_value"
    else
        printf 'unset K3S_TOKEN\n'
    fi
    if [[ "$include_confirm" == true ]]; then
        printf 'export RESET_SCHEMAS_CONFIRM=%q\n' "$confirm_value"
    else
        printf 'unset RESET_SCHEMAS_CONFIRM\n'
    fi
    printf 'exec bash %q' "$rel_script"
    if [[ -n "$args_newline" ]]; then
        while IFS= read -r arg; do
            printf ' %q' "$arg"
        done <<<"$args_newline"
    fi
    printf ' < /dev/null\n'
}

k3s_fleet_build_readiness_script() {
    local host="$1" values_path="$2" timeout="$3" kubeconfig_value="$4"
    local config_rel="$5" readiness_rel="$6"
    # shellcheck disable=SC2034 # q is evaluated by outer-shell expansion in the unquoted heredocs below
    local project_dir q
    project_dir="${CFG_VALUE["${host}|PROJECT_DIR"]}"
    q() { printf '%q' "$1"; }
    cat <<EOF
set -euo pipefail
PROJECT_DIR=$(q "$project_dir")
cd -- "\$PROJECT_DIR" || { printf 'k3s-fleet: cannot enter project directory %s\\n' "\$PROJECT_DIR" >&2; exit 40; }
EOF
    k3s_fleet_excluded_env_unset_line
    if k3s_fleet_is_local_host "$host"; then
        printf 'export K3S_HOSTNAME=%q\n' "$host"
    fi
    if [[ -n "$kubeconfig_value" ]]; then
        printf 'export KUBECONFIG=%q\n' "$kubeconfig_value"
    fi
    if [[ -n "${STAGE_ENV_VALUE[KUBECTL_BIN]:-}" ]]; then
        printf 'export KUBECTL_BIN=%q\n' "${STAGE_ENV_VALUE[KUBECTL_BIN]}"
    fi
    cat <<EOF
source $(q "$config_rel")
source $(q "$readiness_rel")
k3s_readiness_wait $(q "$values_path") "\${KUBECTL_BIN:-kubectl}" $(q "$timeout") 2
EOF
}

k3s_fleet_build_token_fetch_script() {
    cat <<'EOF'
set -eu
token_file=/var/lib/rancher/k3s/server/node-token
if [ ! -e "$token_file" ]; then
    printf 'cluster token file is not present yet: %s\n' "$token_file" >&2
    exit 44
fi
read_token_file() {
    cat -- "$token_file" 2>/dev/null
}
read_token_sudo() {
    sudo -n cat -- "$token_file" 2>/dev/null
}
if [ -r "$token_file" ]; then
    value="$(read_token_file)" || exit 45
else
    if [ "$(id -u)" -eq 0 ]; then
        exit 45
    fi
    if ! command -v sudo >/dev/null 2>&1 || ! sudo -n true 2>/dev/null; then
        printf 'cluster token file is present but passwordless sudo is unavailable\n' >&2
        exit 45
    fi
    if ! sudo -n test -r "$token_file" 2>/dev/null; then
        printf 'cluster token file is present but not readable with passwordless sudo\n' >&2
        exit 45
    fi
    value="$(read_token_sudo)" || exit 45
fi
case "$value" in
    *[![:space:]]*) ;;
    *) exit 44 ;;
esac
printf '%s\n' "$value"
EOF
}
k3s_fleet_action_class() {
    local kind="$1" skip_build="$2"
    case "$kind" in
        token-fetch) printf 'read-only token retrieval' ;;
        setup-host|bootstrap) printf 'convergent' ;;
        auth-keys-provision) printf 'convergent' ;;
        auth-keys-rotate|auth-keys-prune|auth-keys-emergency-rotate) printf 'maintenance-window/explicit-new-operation' ;;
        deploy)
            if [[ "$skip_build" == true ]]; then
                printf 'convergent (--skip-build)'
            else
                printf 'rebuild-convergent (rebuilds images every run; not a no-op)'
            fi
            ;;
        backup) printf 'explicit-new-operation' ;;
        schema-reset|restore) printf 'destructive-guarded' ;;
        down) printf 'convergent' ;;
        readiness) printf 'read-only barrier' ;;
        *) printf 'unknown' ;;
    esac
}

# Preflight matrix single owner: prints pipe-separated static expectations for
# an action:
#   <delegated-file>|<require-exec>|<check-sudo>|<kubeconfig-rule>|<require-env>|<extra-rule>
# kubeconfig-rule is true/false/role (role = only non-control-plane hosts with
# an admin-kubectl role); extra-rule is none/config (readiness sources config).
# Callers add target-specific path checks and phase ordering.
k3s_fleet_preflight_spec() {
    case "$1" in
        setup-host)
            printf '%s' 'k3s-setup-host.sh|true|true|role|false|none' ;;
        readiness)
            printf '%s' 'lib/k3s-readiness.sh|false|false|true|false|config' ;;
        bootstrap)
            printf '%s' 'k3s-bootstrap.sh|true|false|true|false|none' ;;
        auth-keys-provision|auth-keys-rotate|auth-keys-prune|auth-keys-emergency-rotate)
            printf 'k3s-%s.sh|true|false|true|true|none' "$1" ;;
        deploy|schema-reset)
            printf '%s' 'k3s-deploy.sh|true|false|true|true|none' ;;
        backup)
            printf '%s' 'k3s-backup.sh|true|false|true|true|none' ;;
        down)
            printf '%s' 'k3s-down.sh|true|false|true|false|none' ;;
        restore)
            printf '%s' 'k3s-restore.sh|true|false|true|true|none' ;;
        *)
            return 1 ;;
    esac
}

k3s_fleet_host_requires_kubectl_role() {
    local values_file="$1" host="$2" role
    while IFS= read -r role; do
        case "$role" in
            auth-key-host|backup-timer-host|oci-registry-host) return 0 ;;
        esac
    done < <(k3s_host_roles "$values_file" "$host")
    return 1
}

k3s_fleet_host_is_control_plane() {
    k3s_host_roles "$1" "$2" | grep -Fxq 'k3s-control-plane'
}

k3s_fleet_host_is_joiner() {
    local values_file="$1" host="$2" first_cp="$3" role
    [[ "$host" != "$first_cp" ]] || return 1
    while IFS= read -r role; do
        case "$role" in
            k3s-control-plane|k3s-agent) return 0 ;;
        esac
    done < <(k3s_host_roles "$values_file" "$host")
    return 1
}

# Target resolution single owners (baseline A3=A): fleet admin target is the
# declared backup-timer-host (exportHosts.backupTimer or role), and auth-key
# target is the declared auth-key-host. No override flags/profile keys exist.
k3s_fleet_first_control_plane() {
    local values_file="$1" host
    while IFS= read -r host; do
        [[ -n "$host" ]] || continue
        if k3s_host_roles "$values_file" "$host" | grep -Fxq 'k3s-control-plane'; then
            printf '%s' "$host"
            return 0
        fi
    done < <(k3s_hosts "$values_file")
    k3s_fleet_error "values declare no k3s-control-plane host"
    return 1
}

k3s_fleet_admin_target() {
    local values_file="$1" target role_host
    target="$(k3s_export_host "$values_file" backupTimer)"
    if [[ -z "$target" ]]; then
        target="$(k3s_host_with_role "$values_file" backup-timer-host || true)"
    fi
    [[ -n "$target" ]] || {
        k3s_fleet_error "values declare no backup-timer-host admin target"
        return 1
    }
    role_host="$(k3s_host_with_role "$values_file" backup-timer-host || true)"
    if [[ -z "$role_host" || "$role_host" != "$target" ]]; then
        k3s_fleet_error "declared admin target '${target}' does not own the backup-timer-host role"
        return 1
    fi
    printf '%s' "$target"
}

k3s_fleet_auth_key_target() {
    local values_file="$1" target role_host
    target="$(k3s_export_host "$values_file" authKeys)"
    if [[ -z "$target" ]]; then
        target="$(k3s_host_with_role "$values_file" auth-key-host || true)"
    fi
    [[ -n "$target" ]] || {
        k3s_fleet_error "values declare no auth-key-host target"
        return 1
    }
    role_host="$(k3s_host_with_role "$values_file" auth-key-host || true)"
    if [[ -z "$role_host" || "$role_host" != "$target" ]]; then
        k3s_fleet_error "declared auth-key target '${target}' does not own the auth-key-host role"
        return 1
    fi
    printf '%s' "$target"
}

k3s_fleet_declared_host() {
    local candidate="$1" host
    while IFS= read -r host; do
        [[ "$host" == "$candidate" ]] && return 0
    done < <(printf '%s\n' "${DECLARED_HOSTS[@]}")
    return 1
}

k3s_fleet_host_roles_csv() {
    k3s_host_roles "$1" "$2" | paste -sd, -
}

k3s_fleet_validate_reset_targets() {
    local raw="$1" target
    local -A seen=()
    [[ -n "$raw" ]] || {
        k3s_fleet_error "--reset-schemas requires an explicit comma-separated target list"
        return 1
    }
    local -a targets=()
    IFS=',' read -r -a targets <<<"$raw"
    (( ${#targets[@]} > 0 )) || {
        k3s_fleet_error "--reset-schemas requires at least one target"
        return 1
    }
    for target in "${targets[@]}"; do
        [[ -n "$target" ]] || {
            k3s_fleet_error "--reset-schemas contains an empty target"
            return 1
        }
        [[ "$target" =~ ^[a-z][a-z0-9_]*$ ]] || {
            k3s_fleet_error "--reset-schemas target is invalid: '${target}'"
            return 1
        }
        [[ -z "${seen[$target]:-}" ]] || {
            k3s_fleet_error "--reset-schemas contains duplicate target '${target}'"
            return 1
        }
        seen["$target"]=1
    done
}

k3s_fleet_validate_restore_target() {
    local value="$1"
    [[ -n "$value" ]] || {
        k3s_fleet_error "--restore-backup requires a non-empty target"
        return 1
    }
    k3s_fleet_validate_single_line "$value" "--restore-backup" || return 1
    [[ "$value" != -* ]] || {
        k3s_fleet_error "--restore-backup must not start with '-'"
        return 1
    }
}

k3s_fleet_validate_restore_time() {
    local value="$1"
    [[ -n "$value" ]] || {
        k3s_fleet_error "--restore-target-time requires a non-empty value"
        return 1
    }
    if [[ ! "$value" =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z$ ]]; then
        k3s_fleet_error "--restore-target-time must be an ISO-8601 UTC timestamp (YYYY-MM-DDTHH:MM:SSZ), got '${value}'"
        return 1
    fi
    if command -v date >/dev/null 2>&1; then
        date -u -d "$value" +%s >/dev/null 2>&1 || {
            k3s_fleet_error "--restore-target-time is not a valid timestamp: '${value}'"
            return 1
        }
    fi
}

k3s_fleet_validate_restore_age_secret() {
    local value="$1"
    k3s_fleet_validate_dns_name "$value" "--restore-age-identity-secret" || return 1
    (( ${#value} <= 63 )) || {
        k3s_fleet_error "--restore-age-identity-secret must be <= 63 characters"
        return 1
    }
}
