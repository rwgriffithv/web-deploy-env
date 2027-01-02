#!/usr/bin/env bash
#
# scripts/deploy.sh
#
# Builds (or skips build with --skip-build) and deploys the web app.
#   ./deploy.sh          — full build + deploy
#   ./deploy.sh --skip-build — quick restart using existing images
#
# Hook functions below are invoked indirectly by scripts/lib/schema-reset.sh.
# shellcheck disable=SC2317
set -euo pipefail

# Resolve the real script directory so the committed helper is found when this
# script is invoked through the root symlink created by bootstrap.sh.
SCRIPT_DIR="$(cd -- "$(dirname -- "$(readlink -f "${BASH_SOURCE[0]}")")" && pwd)"
SUBMODULE_DIR="$(cd -- "${SCRIPT_DIR}/.." && pwd)"
# Committed helper libraries; ShellCheck runs with -x to follow sourced files.
# shellcheck source=lib/logging.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/logging.sh"
# shellcheck source=lib/deployment-name.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/deployment-name.sh"
# shellcheck source=lib/project-root.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/project-root.sh"
# shellcheck source=lib/env.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/env.sh"
# shellcheck source=lib/env-init.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/env-init.sh"
# shellcheck source=lib/data-dir.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/data-dir.sh"
# shellcheck source=lib/health.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/health.sh"
# shellcheck source=lib/docker.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/docker.sh"
# shellcheck source=lib/host-guard.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/host-guard.sh"
# shellcheck source=lib/services.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/services.sh"
# shellcheck source=lib/backup-config.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/backup-config.sh"
# shellcheck source=lib/catalog.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/catalog.sh"
# shellcheck source=lib/host-timer.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/host-timer.sh"
# shellcheck source=lib/state.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/state.sh"
# shellcheck source=lib/lifecycle-lock.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/lifecycle-lock.sh"
# shellcheck source=lib/backup-state.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/backup-state.sh"
# shellcheck source=lib/schema-reset.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/schema-reset.sh"

# Capture the shell-only confirmation before .env is loaded; env-file values
# for RESET_SCHEMAS_CONFIRM are never accepted.
SHELL_RESET_SCHEMAS_CONFIRM="${RESET_SCHEMAS_CONFIRM:-}"

# Anchor relative paths (.env, data/, backups/) to the parent project root even
# when this script is invoked through a symlink or from another directory.
PROJECT_DIR="$(project_root "${BASH_SOURCE[0]}")"
CATALOG="${SUBMODULE_DIR}/deploy/service-catalog.json"
pushd "$PROJECT_DIR" >/dev/null
trap 'lifecycle_lock_release; popd >/dev/null 2>&1 || true' EXIT

# Load .env without overriding values already set in the shell.
load_env .env
RESET_SCHEMAS_CONFIRM="$SHELL_RESET_SCHEMAS_CONFIRM"

########################################
# Parse Arguments
########################################

SKIP_BUILD=false
PULL=false
NO_CACHE=false
RESET_SCHEMAS=""
while [[ $# -gt 0 ]]; do
    case "$1" in
        --reset-schemas)
            [[ $# -ge 2 ]] || fail "--reset-schemas requires an explicit comma-separated target list (auth,media,message,speech,app)."
            RESET_SCHEMAS="$2"
            shift
            ;;
        --skip-build)
            SKIP_BUILD=true
            ;;
        --pull)
            PULL=true
            ;;
        --no-cache)
            NO_CACHE=true
            ;;
        -h|--help)
            cat <<EOF
Usage: deploy.sh [options]

Options:
  --skip-build   Skip image build and restart using existing images
  --pull         Pull newer base images before build
  --no-cache     Build images without cache
  --reset-schemas <auth,media,message,speech,app>
                 Breaking-schema reset: with services stopped and explicit
                 confirmation, drop/recreate ONLY the named logical databases
                 via the single docker/initdb owner. Media/keys/backups and
                 other DBs are preserved. Distinct from restore.
  -h, --help     Show this help
EOF
            exit 0
            ;;
        *)
            fail "Unknown argument: $1"
            ;;
    esac
    shift
done

########################################
# Host guard
########################################

require_host "Deploy"

########################################
# Deployment Identity
########################################
# DOMAIN is the deployment identity input. Its format, the tunnel token, and
# service/app values are validated by the consuming process, not by this
# script. Only presence is required here to derive DEPLOYMENT_NAME.
deployment_domain_require "${DOMAIN:-}" ||
    fail "DOMAIN is required to derive DEPLOYMENT_NAME; set DOMAIN in .env."

# Validate bootstrap-owned Compose selection state before persisting identity.
python3 "${SCRIPT_DIR}/lib/compose_state.py" validate "$PROJECT_DIR" "$SUBMODULE_DIR" ||
    fail "Compose selection state validation failed; run ./web-deploy-env/scripts/bootstrap.sh then retry deploy."

# One deployment per project directory. The Compose project is namespaced by
# the physical directory basename and the deployment domain, so multiple
# deployments can share a host without colliding on networks, containers, or
# built images.
if ! project_basename="$(deployment_project_basename "$PROJECT_DIR")"; then
    fail "Unable to resolve the physical project directory basename."
fi
if ! DEPLOYMENT_NAME="$(deployment_name "$project_basename" "$DOMAIN")"; then
    fail "Unable to derive DEPLOYMENT_NAME (sha256sum is required)."
fi
export DEPLOYMENT_NAME

# Persist the derived name so `docker compose` in any host shell targets this
# deployment. deploy.sh is the only Compose writer; repeated runs replace the
# same value idempotently. The shared helper creates .env if the values came
# only from the shell.
persist_env_value "${PROJECT_DIR}/.env" DEPLOYMENT_NAME "$DEPLOYMENT_NAME"

# Validate timer paths early (before builds) so unsafe paths fail closed.
host_timer_validate_path "project directory" "$PROJECT_DIR" ||
    fail "Project directory path is not valid for host backup timer units."
host_timer_validate_path "backup script" "${SUBMODULE_DIR}/scripts/backup.sh" ||
    fail "Backup script path is not valid for host backup timer units."

mapfile -t SELECTED_OPTIONAL < <(python3 "${SCRIPT_DIR}/lib/compose_state.py" selected-optional "$PROJECT_DIR" "$SUBMODULE_DIR") ||
    fail "Unable to resolve selected optional services from the Compose root."

########################################
# Compose Command
########################################

COMPOSE_FILE="${PROJECT_DIR}/docker-compose.yml"
ENV_FILE="${PROJECT_DIR}/.env"
[[ -f "$COMPOSE_FILE" ]] || fail "Missing ${COMPOSE_FILE}. Run ./web-deploy-env/scripts/bootstrap.sh first."

require_docker
require_compose

compose_cmd=(
    docker compose
    -p "$DEPLOYMENT_NAME"
    -f "$COMPOSE_FILE"
    -f "${PROJECT_DIR}/.state/compose/selection.yml"
    --project-directory "$PROJECT_DIR"
    --env-file "$ENV_FILE"
)
info "Using: ${compose_cmd[*]}"

# Serialize deploy/reset/backup/restore for this deployment.
if ! lifecycle_lock_acquire "${PROJECT_DIR}/.state" "$DEPLOYMENT_NAME"; then
    fail "Another lifecycle operation is running for deployment '${DEPLOYMENT_NAME}' (lock: $(lifecycle_lock_path "${PROJECT_DIR}/.state" "$DEPLOYMENT_NAME"))."
fi

########################################
# Build
########################################

# The Compose service list is the current deployment shape. Only services in
# the model own data directories and participate in seed startup.
compose_services_output="$(compose_services "${compose_cmd[@]}")" \
    || fail "Unable to read the Compose services from ${COMPOSE_FILE}."

# The standardized one-shot seed service is required in every Compose root.
# Fail closed before any build, provisioning, or container mutation when the
# model omits it. There is no seed-omission path.
service_in_list seed "$compose_services_output" ||
    fail "Compose root is missing the required standardized seed service; run bootstrap.sh and verify docker-compose.yml includes services/seed.yml."

data_services=()
while IFS= read -r service; do
    [[ -n "$service" ]] || continue
    data_services+=("$service")
done <<<"$(present_data_services "$compose_services_output")"

# Host data directories are bootstrap.sh's job (validated paths + ownership);
# apply the same small, user-scoped validator to every present data-owning
# service and fail fast instead of mounting an unvalidated or missing path.
for service in "${data_services[@]}"; do
    data_dir_var="$(data_service_env_var "$service")"
    data_dir_value="${!data_dir_var:-$(data_service_default_dir "$service")}"
    if ! data_dir_resolved="$(validate_data_dir "$data_dir_value" "$PROJECT_DIR" "$data_dir_var")"; then
        fail "Refusing to use ${data_dir_var} as a data directory."
    fi
    if [[ ! -d "$data_dir_resolved" ]]; then
        fail "Data directory '${data_dir_resolved}' for service '${service}' does not exist. Run ./web-deploy-env/scripts/bootstrap.sh first."
    fi
    printf -v "$data_dir_var" '%s' "$data_dir_resolved"
done

# Validate deployment backup settings (single owner: lib/backup-config.sh).
if ! backup_config_env_validate "${PROJECT_DIR}/.env"; then
    fail "Invalid backup configuration syntax in .env."
fi
if ! backup_config_init; then
    fail "Invalid backup configuration in .env."
fi

########################################
# Guarded breaking-schema reset (--reset-schemas)
########################################

if [[ -n "$RESET_SCHEMAS" ]]; then
    mapfile -t present_reset_db_services < <(catalog_active_db_services "$CATALOG" "${SELECTED_OPTIONAL[@]}") ||
        fail "Unable to derive reset targets from catalog."
    # shellcheck disable=SC2034 # consumed by sourced schema-reset.sh hooks
    RESET_SHELL_CONFIRM="$SHELL_RESET_SCHEMAS_CONFIRM"
    # shellcheck disable=SC2034 # consumed by sourced schema-reset.sh hooks
    RESET_DEPLOYMENT_NAME="$DEPLOYMENT_NAME"
    RESET_STATE_ROOT="${PROJECT_DIR}/.state"
    schema_reset_parse_targets "$CATALOG" "$RESET_SCHEMAS" "${present_reset_db_services[@]}" ||
        fail "--reset-schemas target validation failed."

    info "Breaking-schema reset targets: ${RESET_TARGETS_ARR[*]} (logical DBs: ${RESET_DATABASES_ARR[*]})."
    info "This drops/recreates ONLY those logical databases via docker/initdb; media, keys, backups, and other DBs are preserved."

    reset_assert_stopped() {
        local running
        running="$(docker ps --filter "label=com.web-deploy-env.deployment=${DEPLOYMENT_NAME}" --format '{{.Names}}')"
        if [[ -n "$running" ]]; then
            printf 'schema reset: cannot reset while deployment %q has running containers: %s. Stop it first with ./down.sh.\n' \
                "$DEPLOYMENT_NAME" "${running//$'\n'/, }" >&2
            return 1
        fi
        return 0
    }
    reset_prepare_primary() {
        "${compose_cmd[@]}" up -d --wait --wait-timeout 180 postgres ||
            { printf 'schema reset: PostgreSQL did not become healthy.\n' >&2; return 1; }
    }
    reset_primary_ready() {
        local state
        state="$("${compose_cmd[@]}" ps --all --format '{{.Service}}|{{.State}}|{{.Health}}' 2>/dev/null |
            awk -F'|' '$1 == "postgres" { print $2 "|" $3; exit }' || true)"
        [[ "$state" == "running|healthy" ]] || {
            printf 'schema reset: PostgreSQL health state is %s, expected running|healthy.\n' "${state:-unknown}" >&2
            return 1
        }
        return 0
    }
    reset_run_pre_backup() {
        BACKUP_PRERESET=true BACKUP_OFFLINE=true "${SCRIPT_DIR}/backup.sh"
    }
    reset_drop_db() {
        local db="$1"
        info "Dropping and recreating logical database '${db}'..."
        "${compose_cmd[@]}" exec -T postgres psql -v ON_ERROR_STOP=1 -U "${POSTGRES_USER:-postgres}" -d postgres \
            -c "DROP DATABASE IF EXISTS \"${db}\" WITH (FORCE);" || {
            printf 'schema reset: failed to drop database %q.\n' "$db" >&2
            return 1
        }
    }
    reset_run_initdb() {
        "${compose_cmd[@]}" exec -T postgres bash /docker-entrypoint-initdb.d/01-provision.sh || {
            printf 'schema reset: initdb owner failed to recreate reset databases.\n' >&2
            return 1
        }
    }
    reset_record_path() {
        schema_reset_default_record_path "$RESET_STATE_ROOT"
    }

    schema_reset_orchestrate || fail "--reset-schemas aborted; partial state is recorded in ${RESET_RECORD_PATH:-${RESET_STATE_ROOT}}."
    success "Schema reset complete; record: ${RESET_RECORD_PATH}"
    exit 0
fi

if [[ "$SKIP_BUILD" == true ]]; then
    info "Skipping build (--skip-build). Using existing images."
else
    build_args=(build --build-arg BUILDKIT_INLINE_CACHE=1)
    [[ "$PULL" == true ]] && build_args+=(--pull)
    [[ "$NO_CACHE" == true ]] && build_args+=(--no-cache)
    info "Building images for ${DOMAIN} (deployment: ${DEPLOYMENT_NAME})..."
    "${compose_cmd[@]}" "${build_args[@]}"
    success "Build complete."
fi

########################################
# Deploy
########################################

# PostgreSQL is the hard dependency for every service. Bring it up and wait
# for its healthcheck before any backend or key operation runs.
if service_in_list postgres "$compose_services_output"; then
    info "Starting PostgreSQL and waiting for it to become healthy..."
    "${compose_cmd[@]}" up -d --wait --wait-timeout 300 postgres ||
        fail "PostgreSQL did not become healthy."
    info "Applying PostgreSQL active-role/database provisioning..."
    "${compose_cmd[@]}" exec -T postgres bash /docker-entrypoint-initdb.d/01-provision.sh ||
        fail "PostgreSQL role/database provisioning failed."
fi

# Auth signing keys are provisioned before any auth replica starts. Serving
# replicas mount the key directory read-only and refuse an empty/partial dir.
if service_in_list auth "$compose_services_output"; then
    info "Ensuring initial auth signing keys are provisioned..."
    "${SUBMODULE_DIR}/scripts/auth-keys-provision.sh" ||
        fail "Initial auth key provisioning failed; auth was not started."
fi

# Start and health-wait only the backend services selected in the current
# deployment, then always run the seed job before starting the long-running
# stack. There is no seed-omission path.
seed_backends=(auth)
for service in "${SELECTED_OPTIONAL[@]}"; do
    if service_in_list "$service" "$compose_services_output"; then
        seed_backends+=("$service")
    fi
done

info "Starting ${seed_backends[*]} and waiting for them to become healthy..."
if ! "${compose_cmd[@]}" up -d --wait --wait-timeout 300 "${seed_backends[@]}"; then
    fail "${seed_backends[*]} did not become healthy; the seed job was not run."
fi

info "Initializing the configured account and capability contracts..."
if ! "${compose_cmd[@]}" --profile seed run --rm seed; then
    fail "Account or capability-contract initialization failed; the new app release was not started. A previously running release, if any, is still serving. Inspect the seed output above, fix .env.seed or service state, then rerun ./deploy.sh."
fi

info "Starting services..."
"${compose_cmd[@]}" up -d
success "Services started."

########################################
# Health Check
########################################

info "Waiting for services to become healthy (up to 300s)..."
if wait_for_services 300 "${compose_cmd[@]}"; then
    success "All services are ready."
    HEALTHY=true
else
    warn "Some services did not become ready."
    "${compose_cmd[@]}" ps --all
    HEALTHY=false
fi

########################################
# Final Summary
########################################

echo -e "\n----------------------------------------"
info "Deployment: ${DEPLOYMENT_NAME} (${DOMAIN})"
if [[ "$HEALTHY" == true ]]; then
    # Render/install/verify the host backup timer (or remove it when off).
    if [[ -w "$(host_timer_unit_dir)" || -n "${WEB_DEPLOY_SYSTEMD_DIR:-}" || -n "${SYSTEMCTL_BIN:-}" ]]; then
        install_host_backup_timer "web-deploy-backup-${DEPLOYMENT_NAME}" "${SUBMODULE_DIR}/scripts/backup.sh" ||
            fail "Could not render/install the host backup timer."
    elif [[ "${BACKUP_PERIOD:-}" != "off" ]]; then
        warn "Host backup timer not installed here (requires root or WEB_DEPLOY_SYSTEMD_DIR); run deploy.sh on the host with systemd access."
    fi
    success "Deployment complete."
else
    warn "Deployment finished but some services are not healthy/running."
    info "Check logs with: ${compose_cmd[*]} logs <service>"
    info "Check health with: ${compose_cmd[*]} ps --all"
    exit 1
fi
