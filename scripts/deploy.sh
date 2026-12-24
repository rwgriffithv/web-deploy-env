#!/usr/bin/env bash
#
# scripts/deploy.sh
#
# Builds (or skips build with --skip-build) and deploys the web app.
#   ./deploy.sh          — full build + deploy
#   ./deploy.sh --skip-build — quick restart using existing images
#
set -euo pipefail

# Resolve the real script directory so the committed helper is found when this
# script is invoked through the root symlink created by bootstrap.sh.
SCRIPT_DIR="$(cd -- "$(dirname -- "$(readlink -f "${BASH_SOURCE[0]}")")" && pwd)"
# Committed helpers; CI runs plain shellcheck without -x.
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

# Anchor relative paths (.env, data/, backups/) to the parent project root even
# when this script is invoked through a symlink or from another directory.
PROJECT_DIR="$(project_root "${BASH_SOURCE[0]}")"
pushd "$PROJECT_DIR" >/dev/null
trap 'popd >/dev/null 2>&1 || true' EXIT

# Load .env without overriding values already set in the shell.
load_env .env

########################################
# Parse Arguments
########################################

SKIP_BUILD=false
PULL=false
NO_CACHE=false
while [[ $# -gt 0 ]]; do
    case "$1" in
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
[[ -n "${DOMAIN:-}" ]] ||
    fail "DOMAIN is required to derive DEPLOYMENT_NAME; set DOMAIN in .env."

# One deployment per project directory. The Compose project is namespaced by the
# directory name and the deployment domain, so multiple deployments can share a
# host without colliding on networks, containers, or built images.
if ! DEPLOYMENT_NAME="$(deployment_name "$(basename "$PWD")" "$DOMAIN")"; then
    fail "Unable to derive DEPLOYMENT_NAME (sha256sum is required)."
fi
export DEPLOYMENT_NAME

# Persist the derived name so `docker compose` in any host shell targets this
# deployment. deploy.sh is the only writer; repeated runs replace the same
# value idempotently. The shared helper creates .env if the values came only
# from the shell.
persist_env_value "${PROJECT_DIR}/.env" DEPLOYMENT_NAME "$DEPLOYMENT_NAME"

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
    --project-directory "$PROJECT_DIR"
    --env-file "$ENV_FILE"
)
info "Using: ${compose_cmd[*]}"

########################################
# Build
########################################

# The Compose service list is the current deployment shape. Only services in
# the model own data directories and participate in seed startup.
compose_services_output="$(compose_services "${compose_cmd[@]}")" \
    || fail "Unable to read the Compose services from ${COMPOSE_FILE}."

data_services=()
while IFS= read -r service; do
    [[ -n "$service" ]] || continue
    data_services+=("$service")
done <<<"$(present_data_services "$compose_services_output")"

# Data directories are bootstrap.sh's job (validated paths + ownership); apply
# the same small, user-scoped validator to every present data-owning service
# and fail fast instead of mounting an unvalidated or missing path.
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

# The template provides an optional one-shot seed service. When it is present,
# start and health-wait only the backend services present in the current
# deployment, then run the seed job before starting the long-running stack.
if service_in_list seed "$compose_services_output"; then
    seed_backends=()
    for service in auth media speech message; do
        if service_in_list "$service" "$compose_services_output"; then
            seed_backends+=("$service")
        fi
    done

    if (( ${#seed_backends[@]} > 0 )); then
        info "Starting ${seed_backends[*]} and waiting for them to become healthy..."
        if ! "${compose_cmd[@]}" up -d --wait --wait-timeout 300 "${seed_backends[@]}"; then
            fail "${seed_backends[*]} did not become healthy; the seed job was not run."
        fi
    fi

    info "Initializing the configured account and capability contracts..."
    if ! "${compose_cmd[@]}" --profile seed run --rm seed; then
        fail "Account or capability-contract initialization failed; the new app release was not started. A previously running release, if any, is still serving. Inspect the seed output above, fix .env.seed or service state, then rerun ./deploy.sh."
    fi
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
    success "Deployment complete."
else
    warn "Deployment finished but some services are not healthy/running."
    info "Check logs with: ${compose_cmd[*]} logs <service>"
    info "Check health with: ${compose_cmd[*]} ps --all"
    exit 1
fi
