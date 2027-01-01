#!/usr/bin/env bash
#
# scripts/k3s-fleet.sh
#
# Full-lifecycle K3s fleet commander. Defaults to a local-validation-only
# dry-run plan; pass --execute to take the local flock, run read-only phase
# preflight checks, and delegate ordered actions to authoritative host-local
# stage scripts over strict SSH or an explicit ADDRESS=local transport.
#
set -euo pipefail

if [[ "$-" == *x* ]]; then
    printf 'k3s-fleet: refusing to run with xtrace enabled; run set +x first so secrets and stdin scripts are never traced.\n' >&2
    exit 1
fi

SCRIPT_DIR="$(cd -- "$(dirname -- "$(readlink -f "${BASH_SOURCE[0]}")")" && pwd -P)"
# shellcheck disable=SC2034
SUBMODULE_DIR="$(cd -- "${SCRIPT_DIR}/.." && pwd -P)"

# shellcheck source=lib/logging.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/logging.sh"
# shellcheck source=lib/project-root.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/project-root.sh"
# shellcheck source=lib/env.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/env.sh"
# shellcheck source=lib/k3s-config.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/k3s-config.sh"
# shellcheck source=lib/k3s-fleet.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/k3s-fleet.sh"

# Capture the inherited shell confirmation before any env/profile resolution.
# It is never accepted from the profile, CLI, or .env, and never logged.
INHERITED_RESET_SCHEMAS_CONFIRM="${RESET_SCHEMAS_CONFIRM:-}"

usage() {
    cat <<'EOF'
Usage: k3s-fleet.sh [options]

Full-lifecycle K3s fleet commander. Dry-run is the default and is LOCAL
VALIDATION ONLY — NOT PREFLIGHT: it prints the ordered plan and exits 0
without SSH, token fetch, stage execution, or a lock. Pass --execute to run
phase preflight checks and the selected action. All stages delegate to the
authoritative scripts in this web-deploy-env checkout; host-local role,
identity, lock, marker, run-state, and confirmation guards remain authoritative.

Actions (--stage STAGE, default all):
  all                         setup-host all hosts -> readiness -> bootstrap admin
                              -> auth-keys-provision auth-key-host -> deploy admin
  setup-host                  all declared hosts first control-plane first -> readiness
  bootstrap                   readiness barrier -> bootstrap on backup-timer-host/admin
  auth-keys-provision         provision keys on auth-key-host (convergent no-op/heal)
  auth-keys-rotate            maintenance-window rotate on auth-key-host
  auth-keys-prune             maintenance-window prune on auth-key-host
  auth-keys-emergency-rotate  maintenance-window emergency rotate on auth-key-host
  deploy                      rollout on backup-timer-host/admin (supports --skip-build)
  schema-reset                guarded schema reset via k3s-deploy.sh on admin
  backup                      online backup on admin (supports --backup-dry-run)
  down                        stop workload releases on admin (data retained)
  restore                     guarded offline restore on admin (no drill)

Action classes:
  convergent                  setup-host, bootstrap, auth-keys-provision,
                              deploy --skip-build, down
  rebuild-convergent          deploy without --skip-build rebuilds images by design
  explicit-new-operation      backup, completed rotate/prune/emergency-rotate
  maintenance-window          auth-key mutations stop/restart auth
  destructive-guarded         schema-reset, restore

Options:
  --values FILE       K3s values file (relative paths resolve from the project root)
  --config FILE       Connection profile (default: <project>/.env.k3s-fleet if present)
  --stage STAGE       Action from the list above (default: all)
  --execute           Execute the plan (default is dry-run/local validation only)
  --dry-run           Explicit local-validation-only dry-run (conflicts with --execute)
  --force             With setup-host/bootstrap/all: force reapply/restart/rebuild
  --skip-build        With deploy/all: reuse recorded image digests (no rebuild)
  --remote-dir DIR    Global absolute remote project directory override
  --wait-timeout SEC  Readiness/token wait timeout in seconds, 1-3600 (default 180)
  --host-address HOST=VALUE
  --host-user HOST=VALUE
  --host-port HOST=VALUE
  --host-identity-file HOST=VALUE
  --host-proxy-jump HOST=VALUE
  --host-project-dir HOST=VALUE
  --host-kubeconfig HOST=VALUE
                      Per-declared-host connection overrides (CLI > shell > profile)
  --reset-schemas LIST
                      schema-reset only; required comma-separated target list
  --restore-backup TARGET
                      restore only; required explicit manifest path or backup ID
  --restore-target-time TIME
                      restore only; ISO-8601 UTC timestamp YYYY-MM-DDTHH:MM:SSZ
  --restore-accept-drift
                      restore only; forward --accept-drift
  --restore-age-identity-secret NAME
                      restore only; forward --age-identity-secret NAME
  --yes               restore only; required non-interactive overwrite confirmation
  --backup-dry-run    backup only; forward stage --dry-run (still requires --execute)
  -h, --help          Show this help and exit 0

Profile/schema:
  Real profile: <project>/.env.k3s-fleet (regular non-symlink mode 600,
  gitignored). See deploy/k3s/.env.k3s-fleet.example. The file is parsed with
  the shared env parser, never sourced/executed. Precedence: CLI > shell >
  profile; per-host values beat globals. Advanced SSH options belong in
  ~/.ssh/config; SSH is invoked with BatchMode=yes and
  StrictHostKeyChecking=yes and no arbitrary -o options. Use ADDRESS=local
  only for one declared commander host; local identity (K3S_HOSTNAME or
  hostname -s) must match the declared hostname. The fleet admin target is
  pinned to the declared backup-timer-host; there is no admin override.

Guards and safety:
  Restore requires explicit --restore-backup and --yes for execute; no
  implicit newest and no drill. schema-reset requires the shell-inherited
  RESET_SCHEMAS_CONFIRM environment value for execute (for example
  RESET_SCHEMAS_CONFIRM='reset auth media' ./setup.sh --k3s --fleet ...);
  wrapper never prints, stores, or logs its value. Fleet bootstrap/commander
  does not run the parent .env.app/.env.seed append step.

Idempotency (bounded; details in docs/k3s-fleet.md):
  setup-host/bootstrap/auth-keys-provision/down and deploy --skip-build
  converge without unnecessary writes/restarts/resource churn. deploy without
  --skip-build rebuilds/pushes images by design. backup, completed key
  mutations, restore, and schema-reset are explicit new/guarded operations.
  The wrapper never cleans stage state and never auto-retries; interrupted or
  ambiguous remote operations are reported for operator inspection.
EOF
}

# Help takes precedence over all other validation.
for __raw_arg in "$@"; do
    case "$__raw_arg" in
        -h|--help)
            usage
            exit 0
            ;;
    esac
done

VALUES_ARG=""
CONFIG_ARG=""
CONFIG_SET=false
STAGE="all"
MODE=""
FORCE=false
SKIP_BUILD=false
CLI_REMOTE_DIR=""
CLI_WAIT_TIMEOUT=""
RESET_SCHEMAS_RAW=""
RESET_SCHEMAS_SET=false
RESTORE_BACKUP=""
RESTORE_BACKUP_SET=false
RESTORE_TARGET_TIME=""
RESTORE_TARGET_TIME_SET=false
RESTORE_ACCEPT_DRIFT=false
RESTORE_ACCEPT_DRIFT_SET=false
RESTORE_AGE_SECRET=""
RESTORE_AGE_SECRET_SET=false
RESTORE_YES=false
RESTORE_YES_SET=false
BACKUP_DRY_RUN=false
BACKUP_DRY_RUN_SET=false
declare -A CLI_HOST_PENDING=()

require_option_value() {
    local opt="$1" val="${2:-}"
    [[ -n "$val" ]] || fail "k3s-fleet: ${opt} requires a non-empty value."
    [[ "$val" != -* ]] || fail "k3s-fleet: ${opt} requires a value that does not start with '-'."
}

store_host_override() {
    local field="$1" spec="$2" host value
    [[ "$spec" == *=* ]] || fail "k3s-fleet: --host-${field,,} requires HOST=VALUE (got '${spec}')."
    host="${spec%%=*}"
    value="${spec#*=}"
    [[ -n "$host" ]] || fail "k3s-fleet: --host-${field,,} requires a non-empty HOST."
    [[ -n "$value" ]] || fail "k3s-fleet: --host-${field,,} requires a non-empty VALUE for host '${host}'."
    CLI_HOST_PENDING["${host}|${field}"]="$value"
}

while [[ $# -gt 0 ]]; do
    case "$1" in
        --values)
            require_option_value "$1" "${2:-}"
            VALUES_ARG="$2"
            shift
            ;;
        --config)
            require_option_value "$1" "${2:-}"
            CONFIG_ARG="$2"
            CONFIG_SET=true
            shift
            ;;
        --stage)
            require_option_value "$1" "${2:-}"
            STAGE="$2"
            shift
            ;;
        --execute)
            if [[ "$MODE" == "dry-run" ]]; then
                fail "k3s-fleet: --execute and --dry-run cannot be combined."
            fi
            MODE="execute"
            ;;
        --dry-run)
            if [[ "$MODE" == "execute" ]]; then
                fail "k3s-fleet: --execute and --dry-run cannot be combined."
            fi
            MODE="dry-run"
            ;;
        --force)
            FORCE=true
            ;;
        --skip-build)
            SKIP_BUILD=true
            ;;
        --remote-dir)
            require_option_value "$1" "${2:-}"
            CLI_REMOTE_DIR="$2"
            shift
            ;;
        --wait-timeout)
            require_option_value "$1" "${2:-}"
            CLI_WAIT_TIMEOUT="$2"
            shift
            ;;
        --host-address|--host-user|--host-port|--host-identity-file|--host-proxy-jump|--host-project-dir|--host-kubeconfig)
            require_option_value "$1" "${2:-}"
            case "$1" in
                --host-address) store_host_override ADDRESS "$2" ;;
                --host-user) store_host_override USER "$2" ;;
                --host-port) store_host_override PORT "$2" ;;
                --host-identity-file) store_host_override IDENTITY_FILE "$2" ;;
                --host-proxy-jump) store_host_override PROXY_JUMP "$2" ;;
                --host-project-dir) store_host_override PROJECT_DIR "$2" ;;
                --host-kubeconfig) store_host_override KUBECONFIG "$2" ;;
            esac
            shift
            ;;
        --reset-schemas)
            require_option_value "$1" "${2:-}"
            [[ "$RESET_SCHEMAS_SET" == false ]] ||
                fail "k3s-fleet: --reset-schemas may be specified only once."
            RESET_SCHEMAS_SET=true
            RESET_SCHEMAS_RAW="$2"
            shift
            ;;
        --restore-backup)
            require_option_value "$1" "${2:-}"
            [[ "$RESTORE_BACKUP_SET" == false ]] ||
                fail "k3s-fleet: --restore-backup may be specified only once."
            RESTORE_BACKUP_SET=true
            RESTORE_BACKUP="$2"
            shift
            ;;
        --restore-target-time)
            require_option_value "$1" "${2:-}"
            [[ "$RESTORE_TARGET_TIME_SET" == false ]] ||
                fail "k3s-fleet: --restore-target-time may be specified only once."
            RESTORE_TARGET_TIME_SET=true
            RESTORE_TARGET_TIME="$2"
            shift
            ;;
        --restore-age-identity-secret)
            require_option_value "$1" "${2:-}"
            [[ "$RESTORE_AGE_SECRET_SET" == false ]] ||
                fail "k3s-fleet: --restore-age-identity-secret may be specified only once."
            RESTORE_AGE_SECRET_SET=true
            RESTORE_AGE_SECRET="$2"
            shift
            ;;
        --restore-accept-drift)
            [[ "$RESTORE_ACCEPT_DRIFT_SET" == false ]] ||
                fail "k3s-fleet: --restore-accept-drift may be specified only once."
            RESTORE_ACCEPT_DRIFT_SET=true
            RESTORE_ACCEPT_DRIFT=true
            ;;
        --yes)
            [[ "$RESTORE_YES_SET" == false ]] ||
                fail "k3s-fleet: --yes may be specified only once."
            RESTORE_YES_SET=true
            RESTORE_YES=true
            ;;
        --backup-dry-run)
            [[ "$BACKUP_DRY_RUN_SET" == false ]] ||
                fail "k3s-fleet: --backup-dry-run may be specified only once."
            BACKUP_DRY_RUN_SET=true
            BACKUP_DRY_RUN=true
            ;;
        -h|--help)
            usage
            exit 0
            ;;
        --*)
            fail "k3s-fleet: unknown option: $1"
            ;;
        *)
            fail "k3s-fleet: unexpected positional argument: $1"
            ;;
    esac
    shift
done

MODE="${MODE:-dry-run}"
k3s_fleet_stage_valid "$STAGE" ||
    fail "k3s-fleet: invalid --stage '${STAGE}'. Expected one of: ${K3S_FLEET_STAGE_NAMES}."

if [[ -n "$VALUES_ARG" ]]; then
    k3s_fleet_validate_single_line "$VALUES_ARG" "--values" || exit 1
fi
if [[ -n "$CONFIG_ARG" ]]; then
    k3s_fleet_validate_single_line "$CONFIG_ARG" "--config" || exit 1
fi
if [[ -n "$CLI_REMOTE_DIR" ]]; then
    k3s_fleet_validate_abs_path "$CLI_REMOTE_DIR" "--remote-dir" || exit 1
fi

# Stage x flag matrix validation against the final resolved stage.
case "$STAGE" in
    setup-host|bootstrap|all) ;;
    *)
        if [[ "$FORCE" == true ]]; then
            fail "k3s-fleet: --force is valid only with --stage setup-host, bootstrap, or all."
        fi
        ;;
esac
case "$STAGE" in
    deploy|all) ;;
    *)
        if [[ "$SKIP_BUILD" == true ]]; then
            fail "k3s-fleet: --skip-build is valid only with --stage deploy or all."
        fi
        ;;
esac
if [[ "$RESET_SCHEMAS_SET" == true && "$STAGE" != "schema-reset" ]]; then
    fail "k3s-fleet: --reset-schemas is valid only with --stage schema-reset."
fi
if [[ "$STAGE" == "schema-reset" && "$RESET_SCHEMAS_SET" != true ]]; then
    fail "k3s-fleet: --stage schema-reset requires an explicit --reset-schemas LIST."
fi
if [[ "$STAGE" == "schema-reset" ]]; then
    k3s_fleet_validate_reset_targets "$RESET_SCHEMAS_RAW" || exit 1
    if [[ "$MODE" == "execute" && -z "$INHERITED_RESET_SCHEMAS_CONFIRM" ]]; then
        fail "k3s-fleet: --stage schema-reset --execute requires the shell-inherited RESET_SCHEMAS_CONFIRM environment value (for example RESET_SCHEMAS_CONFIRM='reset auth media' ./setup.sh --k3s --fleet ...); .env and profile values are ignored and the wrapper never prints the value."
    fi
fi

if [[ "$STAGE" != "restore" ]]; then
    if [[ "$RESTORE_BACKUP_SET" == true || "$RESTORE_TARGET_TIME_SET" == true ||
        "$RESTORE_ACCEPT_DRIFT_SET" == true || "$RESTORE_AGE_SECRET_SET" == true ||
        "$RESTORE_YES_SET" == true ]]; then
        fail "k3s-fleet: restore flags are valid only with --stage restore."
    fi
fi
if [[ "$STAGE" == "restore" ]]; then
    if [[ "$RESTORE_BACKUP_SET" != true ]]; then
        fail "k3s-fleet: --stage restore requires an explicit --restore-backup TARGET; implicit newest selection is not supported."
    fi
    k3s_fleet_validate_restore_target "$RESTORE_BACKUP" || exit 1
    if [[ "$RESTORE_TARGET_TIME_SET" == true ]]; then
        k3s_fleet_validate_restore_time "$RESTORE_TARGET_TIME" || exit 1
    fi
    if [[ "$RESTORE_AGE_SECRET_SET" == true ]]; then
        k3s_fleet_validate_restore_age_secret "$RESTORE_AGE_SECRET" || exit 1
    fi
    if [[ "$MODE" == "execute" && "$RESTORE_YES" != true ]]; then
        fail "k3s-fleet: --stage restore --execute requires --yes before any SSH/preflight or restore mutation."
    fi
fi
if [[ "$BACKUP_DRY_RUN_SET" == true && "$STAGE" != "backup" ]]; then
    fail "k3s-fleet: --backup-dry-run is valid only with --stage backup."
fi

# Local project root follows the same resolution as k3s_runtime_init: walk up
# for docker-compose.yml from this script and fall back to the parent of the
# web-deploy-env checkout when running in a standalone layout.
PROJECT_DIR="$(project_root "${BASH_SOURCE[0]}")"
if [[ "$PROJECT_DIR" == "$SUBMODULE_DIR" || "$PROJECT_DIR" == "$SUBMODULE_DIR"/* ]]; then
    PROJECT_DIR="$(dirname -- "$SUBMODULE_DIR")"
fi
[[ -d "$PROJECT_DIR" ]] || fail "k3s-fleet: local project directory not found: ${PROJECT_DIR}"
PROJECT_DIR="$(cd -- "$PROJECT_DIR" && pwd -P)"

LOCAL_VALUES_FILE=""
if [[ -n "$VALUES_ARG" ]]; then
    if [[ "$VALUES_ARG" == /* ]]; then
        LOCAL_VALUES_FILE="$VALUES_ARG"
        VALUES_FORWARD="$VALUES_ARG"
    else
        LOCAL_VALUES_FILE="${PROJECT_DIR}/${VALUES_ARG}"
        VALUES_FORWARD="$VALUES_ARG"
    fi
else
    LOCAL_VALUES_FILE="${SUBMODULE_DIR}/deploy/k3s/values/starter-values.yaml"
    if [[ "$LOCAL_VALUES_FILE" == "${PROJECT_DIR}/"* ]]; then
        VALUES_FORWARD="${LOCAL_VALUES_FILE#"${PROJECT_DIR}/"}"
    else
        VALUES_FORWARD="$LOCAL_VALUES_FILE"
    fi
fi
[[ -f "$LOCAL_VALUES_FILE" ]] || fail "k3s-fleet: K3s values file not found: ${LOCAL_VALUES_FILE}"
LOCAL_VALUES_REAL="$(readlink -f -- "$LOCAL_VALUES_FILE")" ||
    fail "k3s-fleet: cannot resolve values file: ${LOCAL_VALUES_FILE}"
VALUES_SHA="$(sha256sum -- "$LOCAL_VALUES_REAL" | cut -d' ' -f1)" ||
    fail "k3s-fleet: cannot hash values file: ${LOCAL_VALUES_REAL}"

DECLARED_HOSTS_TEXT="$(k3s_hosts "$LOCAL_VALUES_FILE")" ||
    fail "k3s-fleet: invalid hostRoles in ${LOCAL_VALUES_FILE}."
mapfile -t DECLARED_HOSTS <<<"$DECLARED_HOSTS_TEXT"
(( ${#DECLARED_HOSTS[@]} > 0 )) || fail "k3s-fleet: hostRoles map is empty in ${LOCAL_VALUES_FILE}."
k3s_validate_role_topology "$LOCAL_VALUES_FILE" ||
    fail "k3s-fleet: invalid host-role topology in ${LOCAL_VALUES_FILE}."
REQUIRED_SERVICES="$(k3s_composition_services "$LOCAL_VALUES_FILE" | LC_ALL=C sort | paste -sd, -)"
[[ -n "$REQUIRED_SERVICES" ]] || fail "k3s-fleet: values composition.services is empty."

declare -A K3S_FLEET_HOST_IDS=()
declare -A __SEEN_HOST_IDS=()
for host in "${DECLARED_HOSTS[@]}"; do
    normalized_id="$(k3s_fleet_normalize_host_id "$host")"
    if [[ -n "${__SEEN_HOST_IDS[$normalized_id]:-}" && "${__SEEN_HOST_IDS[$normalized_id]}" != "$host" ]]; then
        fail "k3s-fleet: declared hosts '${__SEEN_HOST_IDS[$normalized_id]}' and '${host}' normalize to the same profile ID '${normalized_id}'."
    fi
    __SEEN_HOST_IDS["$normalized_id"]="$host"
    K3S_FLEET_HOST_IDS["$host"]="$normalized_id"
done

# shellcheck disable=SC2034 # resolved by lib/k3s-fleet.sh resolver functions
declare -A CLI_HOST_VALUE=()
if (( ${#CLI_HOST_PENDING[@]} > 0 )); then
    while IFS= read -r pending_key; do
        [[ -n "$pending_key" ]] || continue
        pending_host="${pending_key%%|*}"
        pending_field="${pending_key#*|}"
        k3s_fleet_declared_host "$pending_host" ||
            fail "k3s-fleet: per-host CLI override references undeclared host '${pending_host}'."
        # shellcheck disable=SC2034 # read by lib/k3s-fleet.sh resolver functions
        CLI_HOST_VALUE["${pending_host}|${pending_field}"]="${CLI_HOST_PENDING[$pending_key]}"
    done < <(printf '%s\n' "${!CLI_HOST_PENDING[@]}" | LC_ALL=C sort)
fi

declare -A PROFILE_VALUE=()
k3s_fleet_build_allowed_profile_map

PROFILE_USED=""
if [[ "$CONFIG_SET" == true ]]; then
    if [[ "$CONFIG_ARG" == /* ]]; then
        PROFILE_FILE="$CONFIG_ARG"
    else
        PROFILE_FILE="${PROJECT_DIR}/${CONFIG_ARG}"
    fi
    k3s_fleet_parse_profile "$PROFILE_FILE" || exit 1
    PROFILE_USED="$PROFILE_FILE"
else
    PROFILE_FILE="${PROJECT_DIR}/.env.k3s-fleet"
    if [[ -e "$PROFILE_FILE" || -L "$PROFILE_FILE" ]]; then
        k3s_fleet_parse_profile "$PROFILE_FILE" || exit 1
        PROFILE_USED="$PROFILE_FILE"
    fi
fi

declare -A CFG_VALUE=()
for host in "${DECLARED_HOSTS[@]}"; do
    for field in $K3S_FLEET_HOST_FIELDS; do
        CFG_VALUE["${host}|${field}"]="$(k3s_fleet_resolved_value "$host" "$field")"
    done
    k3s_fleet_validate_host_config "$host" || exit 1
    if [[ -z "${CFG_VALUE["${host}|PROJECT_DIR"]:-}" ]]; then
        fail "k3s-fleet: host '${host}' has no project directory; set K3S_FLEET_HOST_${K3S_FLEET_HOST_IDS[$host]}_PROJECT_DIR or K3S_FLEET_REMOTE_DIR."
    fi
done

declare -A STAGE_ENV_VALUE=()
while IFS= read -r env_key; do
    [[ -n "$env_key" ]] || continue
    env_val="$(k3s_fleet_stage_env_value "$env_key")"
    if [[ -n "$env_val" ]]; then
        k3s_fleet_validate_stage_env_value "$env_key" "$env_val" || exit 1
        STAGE_ENV_VALUE["$env_key"]="$env_val"
    fi
done < <(k3s_fleet_all_allowlist_keys)

WAIT_TIMEOUT=""
if [[ -n "$CLI_WAIT_TIMEOUT" ]]; then
    WAIT_TIMEOUT="$CLI_WAIT_TIMEOUT"
else
    SHELL_WAIT_TIMEOUT="$(k3s_fleet_shell_value K3S_FLEET_WAIT_TIMEOUT_SECONDS)"
    if [[ -n "$SHELL_WAIT_TIMEOUT" ]]; then
        WAIT_TIMEOUT="$SHELL_WAIT_TIMEOUT"
    elif [[ -n "${PROFILE_VALUE[K3S_FLEET_WAIT_TIMEOUT_SECONDS]:-}" ]]; then
        WAIT_TIMEOUT="${PROFILE_VALUE[K3S_FLEET_WAIT_TIMEOUT_SECONDS]}"
    else
        WAIT_TIMEOUT=180
    fi
fi
k3s_fleet_validate_wait_timeout "$WAIT_TIMEOUT" || exit 1

LOCAL_HOST=""
LOCAL_IDENTITY=""
LOCAL_COUNT=0
for host in "${DECLARED_HOSTS[@]}"; do
    if k3s_fleet_is_local_host "$host"; then
        LOCAL_HOST="$host"
        LOCAL_COUNT=$((LOCAL_COUNT + 1))
    fi
done
if (( LOCAL_COUNT > 1 )); then
    fail "k3s-fleet: ADDRESS=local may be set for at most one declared host (${LOCAL_COUNT} configured)."
fi
if (( LOCAL_COUNT == 1 )); then
    LOCAL_IDENTITY="${K3S_HOSTNAME:-$(hostname -s 2>/dev/null || hostname)}"
    [[ -n "$LOCAL_IDENTITY" ]] || fail "k3s-fleet: cannot determine local identity for ADDRESS=local host '${LOCAL_HOST}'."
    if [[ "$LOCAL_IDENTITY" != "$LOCAL_HOST" ]]; then
        fail "k3s-fleet: ADDRESS=local is configured for declared host '${LOCAL_HOST}', but local identity (K3S_HOSTNAME or hostname -s) is '${LOCAL_IDENTITY}'."
    fi
fi

FIRST_CP="$(k3s_fleet_first_control_plane "$LOCAL_VALUES_FILE")" || exit 1
ADMIN_TARGET="$(k3s_fleet_admin_target "$LOCAL_VALUES_FILE")" || exit 1
AUTH_TARGET="$(k3s_fleet_auth_key_target "$LOCAL_VALUES_FILE")" || exit 1
for target_host in "$FIRST_CP" "$ADMIN_TARGET" "$AUTH_TARGET"; do
    k3s_fleet_declared_host "$target_host" ||
        fail "k3s-fleet: resolved target '${target_host}' is not declared in hostRoles."
done

HAS_JOINERS=false
for host in "${DECLARED_HOSTS[@]}"; do
    if k3s_fleet_host_is_joiner "$LOCAL_VALUES_FILE" "$host" "$FIRST_CP"; then
        HAS_JOINERS=true
        break
    fi
done

# Plan step arrays. Steps are built once for both dry-run output and execute.
declare -a STEP_ACTION=()
declare -a STEP_HOST=()
declare -a STEP_GROUP=()
declare -a STEP_KIND=()
declare -a STEP_ARG_COUNT=()
declare -a STEP_TOKEN=()
declare -a STEP_CONFIRM=()
declare -A STEP_ARGS=()
declare -a PLAN_SETUP_PREFLIGHT=()
declare -a PLAN_SETUP_EXEC=()
declare -a PLAN_READINESS_PREFLIGHT=()
declare -a PLAN_READINESS_EXEC=()
declare -a PLAN_AUTH_DEPLOY_PREFLIGHT=()
declare -a PLAN_AUTH_DEPLOY_EXEC=()
declare -a PLAN_SINGLE_PREFLIGHT=()
declare -a PLAN_SINGLE_EXEC=()

add_step() {
    local action="$1" host="$2" group="$3" kind="$4" token_mode="$5" confirm_mode="$6"
    shift 6
    local idx=${#STEP_ACTION[@]} n=0 arg
    STEP_ACTION[idx]="$action"
    STEP_HOST[idx]="$host"
    STEP_GROUP[idx]="$group"
    STEP_KIND[idx]="$kind"
    STEP_TOKEN[idx]="$token_mode"
    STEP_CONFIRM[idx]="$confirm_mode"
    for arg in "$@"; do
        STEP_ARGS["${idx}:${n}"]="$arg"
        n=$((n + 1))
    done
    STEP_ARG_COUNT[idx]="$n"
}

stage_script_basename() {
    case "$1" in
        setup-host) printf 'k3s-setup-host.sh' ;;
        bootstrap) printf 'k3s-bootstrap.sh' ;;
        auth-keys-provision|auth-keys-rotate|auth-keys-prune|auth-keys-emergency-rotate)
            printf 'k3s-%s.sh' "$1"
            ;;
        deploy|schema-reset) printf 'k3s-deploy.sh' ;;
        backup) printf 'k3s-backup.sh' ;;
        down) printf 'k3s-down.sh' ;;
        restore) printf 'k3s-restore.sh' ;;
        *) printf '' ;;
    esac
}

build_plan() {
    STEP_ACTION=()
    STEP_HOST=()
    STEP_GROUP=()
    STEP_KIND=()
    STEP_ARG_COUNT=()
    STEP_TOKEN=()
    STEP_CONFIRM=()
    STEP_ARGS=()
    PLAN_SETUP_PREFLIGHT=()
    PLAN_SETUP_EXEC=()
    PLAN_READINESS_PREFLIGHT=()
    PLAN_READINESS_EXEC=()
    PLAN_AUTH_DEPLOY_PREFLIGHT=()
    PLAN_AUTH_DEPLOY_EXEC=()
    PLAN_SINGLE_PREFLIGHT=()
    PLAN_SINGLE_EXEC=()

    local idx host token_mode i
    local -a setup_hosts=("$FIRST_CP")
    for host in "${DECLARED_HOSTS[@]}"; do
        [[ "$host" == "$FIRST_CP" ]] && continue
        setup_hosts+=("$host")
    done

    if [[ "$STAGE" == "all" || "$STAGE" == "setup-host" ]]; then
        local setup_args
        i=0
        for host in "${setup_hosts[@]}"; do
            if (( i == 1 )) && [[ "$HAS_JOINERS" == true ]]; then
                add_step "token-fetch" "$FIRST_CP" "" "token-fetch" "none" "none"
                idx=$(( ${#STEP_ACTION[@]} - 1 ))
                PLAN_SETUP_EXEC+=("$idx")
            fi
            token_mode="none"
            if k3s_fleet_host_is_joiner "$LOCAL_VALUES_FILE" "$host" "$FIRST_CP"; then
                token_mode="joiner"
            fi
            setup_args=(--values "$VALUES_FORWARD")
            [[ "$FORCE" != true ]] || setup_args+=(--force)
            add_step "setup-host" "$host" "setup-host" "stage" "$token_mode" "none" "${setup_args[@]}"
            idx=$(( ${#STEP_ACTION[@]} - 1 ))
            PLAN_SETUP_PREFLIGHT+=("$idx")
            PLAN_SETUP_EXEC+=("$idx")
            i=$((i + 1))
        done
    fi

    if [[ "$STAGE" == "all" || "$STAGE" == "setup-host" || "$STAGE" == "bootstrap" ]]; then
        add_step "readiness" "$ADMIN_TARGET" "readiness" "readiness" "none" "none"
        idx=$(( ${#STEP_ACTION[@]} - 1 ))
        PLAN_READINESS_PREFLIGHT+=("$idx")
        PLAN_READINESS_EXEC+=("$idx")
        if [[ "$STAGE" == "all" || "$STAGE" == "bootstrap" ]]; then
            local bootstrap_args=(--values "$VALUES_FORWARD")
            [[ "$FORCE" != true ]] || bootstrap_args+=(--force)
            add_step "bootstrap" "$ADMIN_TARGET" "bootstrap" "stage" "none" "none" "${bootstrap_args[@]}"
            idx=$(( ${#STEP_ACTION[@]} - 1 ))
            PLAN_READINESS_PREFLIGHT+=("$idx")
            PLAN_READINESS_EXEC+=("$idx")
        fi
    fi

    case "$STAGE" in
        all)
            add_step "auth-keys-provision" "$AUTH_TARGET" "auth-keys" "stage" "none" "none" \
                --values "$VALUES_FORWARD"
            idx=$(( ${#STEP_ACTION[@]} - 1 ))
            PLAN_AUTH_DEPLOY_PREFLIGHT+=("$idx")
            PLAN_AUTH_DEPLOY_EXEC+=("$idx")
            local deploy_args=(--values "$VALUES_FORWARD")
            [[ "$SKIP_BUILD" != true ]] || deploy_args+=(--skip-build)
            add_step "deploy" "$ADMIN_TARGET" "deploy" "stage" "none" "none" "${deploy_args[@]}"
            idx=$(( ${#STEP_ACTION[@]} - 1 ))
            PLAN_AUTH_DEPLOY_PREFLIGHT+=("$idx")
            PLAN_AUTH_DEPLOY_EXEC+=("$idx")
            ;;
        auth-keys-provision|auth-keys-rotate|auth-keys-prune|auth-keys-emergency-rotate)
            add_step "$STAGE" "$AUTH_TARGET" "auth-keys" "stage" "none" "none" \
                --values "$VALUES_FORWARD"
            idx=$(( ${#STEP_ACTION[@]} - 1 ))
            PLAN_SINGLE_PREFLIGHT+=("$idx")
            PLAN_SINGLE_EXEC+=("$idx")
            ;;
        deploy)
            local deploy_only_args=(--values "$VALUES_FORWARD")
            [[ "$SKIP_BUILD" != true ]] || deploy_only_args+=(--skip-build)
            add_step "deploy" "$ADMIN_TARGET" "deploy" "stage" "none" "none" "${deploy_only_args[@]}"
            idx=$(( ${#STEP_ACTION[@]} - 1 ))
            PLAN_SINGLE_PREFLIGHT+=("$idx")
            PLAN_SINGLE_EXEC+=("$idx")
            ;;
        schema-reset)
            add_step "schema-reset" "$ADMIN_TARGET" "deploy" "stage" "none" "forward" \
                --values "$VALUES_FORWARD" --reset-schemas "$RESET_SCHEMAS_RAW"
            idx=$(( ${#STEP_ACTION[@]} - 1 ))
            PLAN_SINGLE_PREFLIGHT+=("$idx")
            PLAN_SINGLE_EXEC+=("$idx")
            ;;
        backup)
            local backup_args=(--values "$VALUES_FORWARD")
            [[ "$BACKUP_DRY_RUN" != true ]] || backup_args+=(--dry-run)
            add_step "backup" "$ADMIN_TARGET" "backup" "stage" "none" "none" "${backup_args[@]}"
            idx=$(( ${#STEP_ACTION[@]} - 1 ))
            PLAN_SINGLE_PREFLIGHT+=("$idx")
            PLAN_SINGLE_EXEC+=("$idx")
            ;;
        down)
            add_step "down" "$ADMIN_TARGET" "down" "stage" "none" "none" \
                --values "$VALUES_FORWARD"
            idx=$(( ${#STEP_ACTION[@]} - 1 ))
            PLAN_SINGLE_PREFLIGHT+=("$idx")
            PLAN_SINGLE_EXEC+=("$idx")
            ;;
        restore)
            local restore_args=(--values "$VALUES_FORWARD" "$RESTORE_BACKUP")
            [[ "$RESTORE_TARGET_TIME_SET" != true ]] || restore_args+=(--target-time "$RESTORE_TARGET_TIME")
            [[ "$RESTORE_ACCEPT_DRIFT" != true ]] || restore_args+=(--accept-drift)
            [[ "$RESTORE_AGE_SECRET_SET" != true ]] || restore_args+=(--age-identity-secret "$RESTORE_AGE_SECRET")
            [[ "$RESTORE_YES" != true ]] || restore_args+=(--yes)
            add_step "restore" "$ADMIN_TARGET" "restore" "stage" "none" "none" "${restore_args[@]}"
            idx=$(( ${#STEP_ACTION[@]} - 1 ))
            PLAN_SINGLE_PREFLIGHT+=("$idx")
            PLAN_SINGLE_EXEC+=("$idx")
            ;;
    esac
}

declare -A LOCAL_SCRIPT_REL_CACHE=()

local_script_rel() {
    local filename="$1" need_exec="$2" cache_key
    cache_key="${filename}|${need_exec}"
    if [[ -n "${LOCAL_SCRIPT_REL_CACHE[$cache_key]:-}" ]]; then
        printf '%s' "${LOCAL_SCRIPT_REL_CACHE[$cache_key]}"
        return 0
    fi
    local path="${SUBMODULE_DIR}/scripts/${filename}" real rel
    [[ -f "$path" ]] || fail "k3s-fleet: local delegated file is missing: ${path}"
    if [[ "$need_exec" == true ]]; then
        [[ -x "$path" ]] || fail "k3s-fleet: local delegated script is not executable: ${path}"
    else
        [[ -r "$path" ]] || fail "k3s-fleet: local delegated library is not readable: ${path}"
    fi
    real="$(readlink -f -- "$path")" || fail "k3s-fleet: cannot resolve local delegated file: ${path}"
    case "$real" in
        "${PROJECT_DIR}/"*) ;;
        *) fail "k3s-fleet: local delegated file resolves outside project directory: ${path} -> ${real}" ;;
    esac
    rel="$(k3s_fleet_relative_script "$PROJECT_DIR" "$real")" || exit 1
    LOCAL_SCRIPT_REL_CACHE["$cache_key"]="$rel"
    printf '%s' "$rel"
}

validate_local_delegated_surface() {
    local i filename
    for i in "${!STEP_ACTION[@]}"; do
        if [[ "${STEP_KIND[$i]}" == "stage" ]]; then
            filename="$(stage_script_basename "${STEP_ACTION[$i]}")"
            [[ -n "$filename" ]] || fail "k3s-fleet: internal error: no stage script for action '${STEP_ACTION[$i]}'."
            local_script_rel "$filename" true >/dev/null
        elif [[ "${STEP_KIND[$i]}" == "readiness" ]]; then
            local_script_rel "lib/k3s-readiness.sh" false >/dev/null
            local_script_rel "lib/k3s-config.sh" false >/dev/null
        fi
    done
}

action_class_for() {
    local action="$1"
    local skip_value=false
    [[ "$SKIP_BUILD" == true ]] && skip_value=true
    k3s_fleet_action_class "$action" "$skip_value"
}

side_effect_summary() {
    case "$1" in
        setup-host) printf 'converges K3s install and local roles (no-op if healthy; partial/drift repaired)' ;;
        token-fetch) printf 'fetches cluster token from first control plane into shell memory' ;;
        readiness) printf 'waits for all declared nodes registered and Ready=True' ;;
        bootstrap) printf 'converges namespace/config, Secrets/ConfigMaps, role metadata, bases, probes, timers' ;;
        auth-keys-provision) printf 'provisions keys if absent; no-op and Secret heal when already valid; no key copy' ;;
        auth-keys-rotate) printf 'maintenance window: rotates signing key via pinned Job; stops/restarts auth' ;;
        auth-keys-prune) printf 'maintenance window: prunes retired keys via pinned Job' ;;
        auth-keys-emergency-rotate) printf 'maintenance window: emergency key rotation via pinned Job' ;;
        deploy) printf 'builds images unless --skip-build, rolls out PGO/platform/app/seed/timer' ;;
        schema-reset) printf 'destructive database drop/initdb for selected services under guard' ;;
        backup) printf 'creates a new online backup set (DB/media/registry/key archive)' ;;
        down) printf 'uninstalls workload releases; data retained' ;;
        restore) printf 'offline data-only restore; leaves deployment down' ;;
        *) printf 'unknown action' ;;
    esac
}

target_label_for() {
    case "$1" in
        token-fetch) printf 'first-control-plane' ;;
        setup-host) printf 'declared-host' ;;
        auth-keys-provision|auth-keys-rotate|auth-keys-prune|auth-keys-emergency-rotate)
            printf 'auth-key-host'
            ;;
        *) printf 'backup-timer-host/admin' ;;
    esac
}

env_keys_list() {
    local group="$1" key out=""
    while IFS= read -r key; do
        [[ -n "$key" ]] || continue
        if [[ -n "${STAGE_ENV_VALUE[$key]:-}" ]]; then
            [[ -z "$out" ]] || out+=" "
            out+="$key"
        fi
    done < <(k3s_fleet_allowlist_for "$group" 2>/dev/null || true)
    printf '%s' "${out:-(none)}"
}

plan_transport_line() {
    local host="$1"
    if k3s_fleet_is_local_host "$host"; then
        printf 'local (identity=%s)' "$LOCAL_IDENTITY"
        return 0
    fi
    local user address port proxy
    user="${CFG_VALUE["${host}|USER"]:-}"
    address="${CFG_VALUE["${host}|ADDRESS"]:-}"
    port="${CFG_VALUE["${host}|PORT"]:-}"
    proxy="${CFG_VALUE["${host}|PROXY_JUMP"]:-}"
    [[ -n "$user" ]] || user="ssh-config/default"
    [[ -n "$address" ]] || address="ssh-config/default"
    [[ -n "$port" ]] || port="ssh-config/default"
    [[ -n "$proxy" ]] || proxy="ssh-config/default"
    printf 'ssh %s user=%s address=%s port=%s proxy-jump=%s' "$host" "$user" "$address" "$port" "$proxy"
}

confirmation_presence() {
    if [[ -n "$INHERITED_RESET_SCHEMAS_CONFIRM" ]]; then
        printf 'present'
    else
        printf 'absent'
    fi
}

yes_presence() {
    if [[ "$RESTORE_YES" == true ]]; then
        printf 'present'
    else
        printf 'absent'
    fi
}

step_guards_summary() {
    local idx="$1" action="${STEP_ACTION[$1]}"
    case "$action" in
        setup-host)
            local token_state="unset"
            if [[ "${STEP_TOKEN[$idx]:-none}" == "joiner" ]]; then
                token_state="stdin-only(joiner)"
            fi
            printf 'host-local role guards authoritative; --force=%s; cluster-token=%s' "$FORCE" "$token_state"
            ;;
        token-fetch)
            printf 'fetched after first-control-plane setup-host; bounded wait=%ss poll=2s; held only in shell memory; joiners receive via stdin/local env only; never argv/logs/state' "$WAIT_TIMEOUT"
            ;;
        readiness)
            printf 'read-only barrier; timeout=%ss poll=2s; declared nodes registered+Ready=True; bootstrap immediate check authoritative' "$WAIT_TIMEOUT"
            ;;
        bootstrap)
            printf 'host-local guards authoritative; --force=%s; .env not required before bootstrap (copy-on-create)' "$FORCE"
            ;;
        auth-keys-provision)
            printf 'host-local guards + key lock/run-state; no-op when keys valid and Secret matches (heals Secret only); no key copying'
            ;;
        auth-keys-rotate|auth-keys-prune|auth-keys-emergency-rotate)
            printf 'maintenance-window; host-local guards + key lock/run-state; explicit new operation; resume/adopt or fail closed; no auto-retry; ambiguous SSH outcome reported'
            ;;
        deploy)
            printf 'backup-timer-host pinned; --skip-build=%s; full deploy rebuilds images by design unless --skip-build' "$SKIP_BUILD"
            ;;
        schema-reset)
            printf 'destructive-guarded; reset-targets=%s; confirmation=%s (value not shown); namespace=stage .env-owned; stage owns exact phrase/stopped guard/pre-reset backup/record; no auto-retry' \
                "$RESET_SCHEMAS_RAW" "$(confirmation_presence)"
            ;;
        backup)
            printf 'explicit new backup each run; backup-dry-run=%s (forwards stage --dry-run; still requires --execute); crash cleanup/lock/retention stage-owned; no auto-retry' "$BACKUP_DRY_RUN"
            ;;
        down)
            printf 'convergent; uninstalls releases; data retained'
            ;;
        restore)
            local target_time="stage-default" age_secret="stage-default"
            [[ "$RESTORE_TARGET_TIME_SET" != true ]] || target_time="$RESTORE_TARGET_TIME"
            [[ "$RESTORE_AGE_SECRET_SET" != true ]] || age_secret="$RESTORE_AGE_SECRET"
            printf 'destructive-guarded; restore-target=%s; target-time=%s; accept-drift=%s; age-identity-secret=%s; yes=%s (required for --execute); no drill; namespace=stage .env-owned (not read by wrapper); marker=stage state; changed-flag resume rejected by stage; manifest/artifact/key guards stage-owned' \
                "$RESTORE_BACKUP" "$target_time" "$RESTORE_ACCEPT_DRIFT" "$age_secret" "$(yes_presence)"
            ;;
    esac
}

print_plan() {
    info "DRY RUN (local validation only — not preflight): no SSH, token fetch, stage execution, or lock will occur."
    printf 'profile: %s\n' "${PROFILE_USED:-(none)}"
    printf 'values: %s (sha256 %s)\n' "$VALUES_FORWARD" "$VALUES_SHA"
    printf 'topology: first-control-plane=%s admin-target=%s auth-key-target=%s\n' \
        "$FIRST_CP" "$ADMIN_TARGET" "$AUTH_TARGET"
    printf 'note: parent setup.sh --k3s --fleet delegates here and does not run parent .env.app/.env.seed append\n'
    local i action host group roles
    for i in "${!STEP_ACTION[@]}"; do
        action="${STEP_ACTION[$i]}"
        host="${STEP_HOST[$i]}"
        group="${STEP_GROUP[$i]}"
        roles="$(k3s_fleet_host_roles_csv "$LOCAL_VALUES_FILE" "$host")"
        printf '%d. action=%s host=%s roles=%s target=%s\n' \
            "$((i + 1))" "$action" "$host" "${roles:-(none)}" "$(target_label_for "$action")"
        printf '   transport: %s\n' "$(plan_transport_line "$host")"
        printf '   project-dir: %s\n' "${CFG_VALUE["${host}|PROJECT_DIR"]}"
        if [[ "$action" != "token-fetch" ]]; then
            printf '   values: %s\n' "$VALUES_FORWARD"
        fi
        printf '   stage-env: %s\n' "$(env_keys_list "$group")"
        printf '   class: %s\n' "$(action_class_for "$action")"
        printf '   side-effect: %s\n' "$(side_effect_summary "$action")"
        printf '   guards: %s\n' "$(step_guards_summary "$i")"
    done
    if [[ "$MODE" == "dry-run" ]]; then
        if [[ "$STAGE" == "schema-reset" && -z "$INHERITED_RESET_SCHEMAS_CONFIRM" ]]; then
            warn "schema-reset requires the shell-inherited RESET_SCHEMAS_CONFIRM environment value for --execute; it is currently absent (dry-run did not print its value)."
        fi
        if [[ "$STAGE" == "restore" && "$RESTORE_YES" != true ]]; then
            warn "restore requires --yes for --execute; it is currently absent."
        fi
    fi
}

CURRENT_ACTION="startup"
CURRENT_HOST="local"
CLUSTER_TOKEN=""
STATE_DIR="${SUBMODULE_DIR}/.state"
LOCK_FILE="${STATE_DIR}/k3s-fleet.lock"
LOCK_HELD=false

release_lock() {
    if [[ "$LOCK_HELD" == true ]]; then
        flock -u 9 2>/dev/null || true
        { exec 9>&-; } 2>/dev/null || true
        LOCK_HELD=false
    fi
}

on_signal() {
    local sig="$1" code="$2"
    k3s_fleet_error "Interrupted by SIG${sig} while in-flight action='${CURRENT_ACTION}' host='${CURRENT_HOST}'; stopping. A remote stage may continue or be partially applied; inspect target state before rerunning."
    exit "$code"
}

trap 'release_lock' EXIT
trap 'on_signal INT 130' INT
trap 'on_signal TERM 143' TERM

acquire_lock() {
    command -v flock >/dev/null 2>&1 ||
        fail "k3s-fleet: flock is required for --execute."
    mkdir -p "$STATE_DIR" ||
        fail "k3s-fleet: cannot create state directory: ${STATE_DIR}"
    chmod 700 "$STATE_DIR" ||
        fail "k3s-fleet: cannot enforce mode 700 on state directory: ${STATE_DIR}"
    if ! exec 9>"$LOCK_FILE"; then
        fail "k3s-fleet: cannot open lock file: ${LOCK_FILE}"
    fi
    chmod 600 "$LOCK_FILE" 2>/dev/null || true
    if ! flock -n 9; then
        { exec 9>&-; } 2>/dev/null || true
        fail "k3s-fleet: another k3s-fleet operation is running for this checkout (lock: ${LOCK_FILE})."
    fi
    LOCK_HELD=true
}

preflight_step() {
    local idx="$1" action host project_dir target_values kubeconfig
    local rel require_exec check_sudo check_kubeconfig require_env extra check_identity
    local spec_file spec_exec spec_sudo kubeconfig_rule spec_env extra_rule
    action="${STEP_ACTION[$idx]}"
    host="${STEP_HOST[$idx]}"
    if [[ "$action" == "token-fetch" ]]; then
        return 0
    fi
    spec_file="$(k3s_fleet_preflight_spec "$action")" ||
        fail "k3s-fleet: internal error: no preflight spec for action '${action}'."
    IFS='|' read -r spec_file spec_exec spec_sudo kubeconfig_rule spec_env extra_rule <<<"$spec_file"
    rel="$(local_script_rel "$spec_file" "$spec_exec")" || exit 1
    require_exec="$spec_exec"
    check_sudo="$spec_sudo"
    require_env="$spec_env"
    extra=""
    case "$extra_rule" in
        none) ;;
        config) extra="$(local_script_rel "lib/k3s-config.sh" false)" ;;
        *) fail "k3s-fleet: internal error: unknown preflight extra rule '${extra_rule}'." ;;
    esac
    case "$kubeconfig_rule" in
        true) check_kubeconfig=true ;;
        false) check_kubeconfig=false ;;
        role)
            check_kubeconfig=false
            if k3s_fleet_host_requires_kubectl_role "$LOCAL_VALUES_FILE" "$host" &&
                ! k3s_fleet_host_is_control_plane "$LOCAL_VALUES_FILE" "$host"; then
                check_kubeconfig=true
            fi
            ;;
        *) fail "k3s-fleet: internal error: unknown kubeconfig preflight rule '${kubeconfig_rule}'." ;;
    esac
    project_dir="${CFG_VALUE["${host}|PROJECT_DIR"]}"
    target_values="$(k3s_fleet_values_target_path "$host" "$VALUES_FORWARD")"
    kubeconfig="${CFG_VALUE["${host}|KUBECONFIG"]:-}"
    check_identity=true
    if k3s_fleet_is_local_host "$host"; then
        check_identity=false
    fi
    local script rc=0
    script="$(k3s_fleet_preflight_script "$project_dir" "$rel" "$target_values" "$VALUES_SHA" \
        "$host" "$require_exec" "$check_sudo" "$check_kubeconfig" "$kubeconfig" \
        "$require_env" "$extra" "$check_identity")"
    CURRENT_ACTION="preflight:${action}"
    CURRENT_HOST="$host"
    info "Preflight ${action} on ${host} (read-only: no fleet/stage mutation)..."
    k3s_fleet_run_target_script "$host" "$script" || rc=$?
    if (( rc != 0 )); then
        if ! k3s_fleet_is_local_host "$host" && (( rc == 255 )); then
            k3s_fleet_error "Preflight transport failure on ${host} for ${action} (ssh exit 255); refusing to start phase before mutation."
        else
            k3s_fleet_error "Preflight failed on ${host} for ${action} (exit ${rc}); refusing to start phase before mutation."
        fi
        exit "$rc"
    fi
}

preflight_indices() {
    local idx
    for idx in "$@"; do
        preflight_step "$idx"
    done
}

fetch_cluster_token() {
    local host="$FIRST_CP" script output rc deadline
    script="$(k3s_fleet_build_token_fetch_script)"
    CURRENT_ACTION="token-fetch"
    CURRENT_HOST="$host"
    info "Fetching cluster token from first control plane ${host} (bounded ${WAIT_TIMEOUT}s; value not logged)..."
    deadline=$(( $(date +%s) + WAIT_TIMEOUT ))
    while true; do
        if output="$(k3s_fleet_capture_target_script "$host" "$script")"; then
            rc=0
        else
            rc=$?
        fi
        if (( rc == 0 )); then
            if [[ "$output" == *$'\n'* || "$output" == *$'\r'* ]]; then
                k3s_fleet_error "Invalid cluster token output from ${host}: expected a single line (value not shown)."
                exit 1
            fi
            if [[ -z "${output//[[:space:]]/}" ]]; then
                : # empty/whitespace is retryable while the file is being created
            elif [[ "$output" =~ [[:space:]] ]]; then
                k3s_fleet_error "Invalid cluster token output from ${host}: whitespace is not allowed in the token (value not shown)."
                exit 1
            else
                CLUSTER_TOKEN="$output"
                success "Fetched cluster token from first control plane ${host} (held in shell memory only)."
                return 0
            fi
        elif (( rc == 44 )); then
            : # absent/empty token file is retryable until timeout
        else
            if ! k3s_fleet_is_local_host "$host" && (( rc == 255 )); then
                k3s_fleet_error "Transport failure while fetching cluster token from ${host} (ssh exit 255); no token was accepted."
            else
                k3s_fleet_error "Cluster token fetch failed on ${host} (exit ${rc}); fix token readability/permissions and rerun."
            fi
            exit "$rc"
        fi
        if (( $(date +%s) >= deadline )); then
            k3s_fleet_error "Timed out after ${WAIT_TIMEOUT}s waiting for a non-empty cluster token from ${host}."
            exit 1
        fi
        sleep 2
    done
}

handle_transport_result() {
    local host="$1" action="$2" rc="$3"
    if (( rc == 0 )); then
        return 0
    fi
    if ! k3s_fleet_is_local_host "$host" && (( rc == 255 )); then
        k3s_fleet_error "Transport failure or unknown outcome for action='${action}' host='${host}' (ssh exit 255). The remote stage may have completed or partially applied state. Inspect target run-state/marker/Secret/logs before rerunning; the wrapper does not retry or clean state."
    else
        k3s_fleet_error "Stage failure: action='${action}' host='${host}' exit=${rc}. Stopped at first failure; no auto-retry or state cleanup was performed."
    fi
    exit "$rc"
}

execute_step() {
    local idx="$1" action host group kind
    action="${STEP_ACTION[$idx]}"
    host="${STEP_HOST[$idx]}"
    group="${STEP_GROUP[$idx]}"
    kind="${STEP_KIND[$idx]}"
    if [[ "$kind" == "token-fetch" ]]; then
        fetch_cluster_token
        return 0
    fi
    local kubeconfig="${CFG_VALUE["${host}|KUBECONFIG"]:-}" forward_kubeconfig=false
    [[ -z "$kubeconfig" ]] || forward_kubeconfig=true
    if [[ "$kind" == "readiness" ]]; then
        local rel_config rel_ready target_values script rc=0
        rel_config="$(local_script_rel "lib/k3s-config.sh" false)"
        rel_ready="$(local_script_rel "lib/k3s-readiness.sh" false)"
        target_values="$(k3s_fleet_values_target_path "$host" "$VALUES_FORWARD")"
        script="$(k3s_fleet_build_readiness_script "$host" "$target_values" "$WAIT_TIMEOUT" \
            "$kubeconfig" "$rel_config" "$rel_ready")"
        CURRENT_ACTION="readiness"
        CURRENT_HOST="$host"
        info "Running readiness barrier on ${host} (timeout ${WAIT_TIMEOUT}s, poll 2s)..."
        k3s_fleet_run_target_script "$host" "$script" || rc=$?
        handle_transport_result "$host" "readiness" "$rc"
        success "Readiness barrier passed on ${host}."
        return 0
    fi
    local filename rel args_joined="" n i arg include_token=false token_value=""
    local include_confirm=false confirm_value="" script rc=0
    filename="$(stage_script_basename "$action")"
    [[ -n "$filename" ]] || fail "k3s-fleet: internal error: no stage script for action '${action}'."
    rel="$(local_script_rel "$filename" true)"
    n="${STEP_ARG_COUNT[$idx]:-0}"
    i=0
    while (( i < n )); do
        arg="${STEP_ARGS["${idx}:${i}"]}"
        [[ -z "$args_joined" ]] || args_joined+=$'\n'
        args_joined+="$arg"
        i=$((i + 1))
    done
    if [[ "${STEP_TOKEN[$idx]:-none}" == "joiner" ]]; then
        include_token=true
        token_value="${CLUSTER_TOKEN:-}"
        [[ -n "$token_value" ]] ||
            fail "k3s-fleet: internal error: joiner step on ${host} has no fetched cluster token."
    fi
    if [[ "${STEP_CONFIRM[$idx]:-none}" == "forward" ]]; then
        include_confirm=true
        confirm_value="$INHERITED_RESET_SCHEMAS_CONFIRM"
    fi
    script="$(k3s_fleet_build_stage_script "$host" "$group" "$rel" "$args_joined" \
        "$include_token" "$token_value" "$include_confirm" "$confirm_value" \
        "$forward_kubeconfig" "$kubeconfig")"
    CURRENT_ACTION="$action"
    CURRENT_HOST="$host"
    info "Running ${action} on ${host} (class: $(action_class_for "$action"))..."
    k3s_fleet_run_target_script "$host" "$script" || rc=$?
    handle_transport_result "$host" "$action" "$rc"
    success "${action} completed on ${host}."
}

execute_indices() {
    local idx
    for idx in "$@"; do
        execute_step "$idx"
    done
}

execute_plan() {
    if (( ${#PLAN_SETUP_PREFLIGHT[@]} > 0 )); then
        preflight_indices "${PLAN_SETUP_PREFLIGHT[@]}"
    fi
    if (( ${#PLAN_SETUP_EXEC[@]} > 0 )); then
        execute_indices "${PLAN_SETUP_EXEC[@]}"
    fi
    if (( ${#PLAN_READINESS_PREFLIGHT[@]} > 0 )); then
        preflight_indices "${PLAN_READINESS_PREFLIGHT[@]}"
    fi
    if (( ${#PLAN_READINESS_EXEC[@]} > 0 )); then
        execute_indices "${PLAN_READINESS_EXEC[@]}"
    fi
    if (( ${#PLAN_AUTH_DEPLOY_PREFLIGHT[@]} > 0 )); then
        preflight_indices "${PLAN_AUTH_DEPLOY_PREFLIGHT[@]}"
    fi
    if (( ${#PLAN_AUTH_DEPLOY_EXEC[@]} > 0 )); then
        execute_indices "${PLAN_AUTH_DEPLOY_EXEC[@]}"
    fi
    if (( ${#PLAN_SINGLE_PREFLIGHT[@]} > 0 )); then
        preflight_indices "${PLAN_SINGLE_PREFLIGHT[@]}"
    fi
    if (( ${#PLAN_SINGLE_EXEC[@]} > 0 )); then
        execute_indices "${PLAN_SINGLE_EXEC[@]}"
    fi
}

build_plan
validate_local_delegated_surface

if [[ "$MODE" == "dry-run" ]]; then
    print_plan
    exit 0
fi

acquire_lock
info "Execute mode: stage=${STAGE} (local lock acquired at ${LOCK_FILE}; one commander per checkout)."
execute_plan
success "k3s-fleet stage '${STAGE}' completed."
