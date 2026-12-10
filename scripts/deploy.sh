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
# Environment Variables
########################################

REQUIRED_VARS=("DOMAIN" "TUNNEL_TOKEN")
missing_vars=false

is_known_placeholder() {
    local var="$1" value="$2"
    case "${var}:${value}" in
        DOMAIN:example.com|DOMAIN:*.example.com|DOMAIN:yourdomain.com|DOMAIN:app.yourdomain.com|\
        TUNNEL_TOKEN:your_cloudflare_tunnel_token|TUNNEL_TOKEN:your_cloudflare_tunnel_token_here|TUNNEL_TOKEN:your_token)
            return 0
            ;;
    esac
    return 1
}

for var in "${REQUIRED_VARS[@]}"; do
    if [[ -z "${!var:-}" ]]; then
        warn "Required environment variable '$var' is not set.
Please ensure it is defined in your .env file or set manually."
        missing_vars=true
        continue
    fi
    if is_known_placeholder "$var" "${!var}"; then
        warn "Required environment variable '$var' still has an example placeholder.
Set the real value in your .env file; required template fields ship empty so this cannot pass silently."
        missing_vars=true
    fi
done

if [[ "$missing_vars" == true ]]; then
    fail "Missing required environment variables"
fi

########################################
# Deployment Identity
########################################

# One deployment per project directory. The Compose project is namespaced by the
# directory name and the deployment domain, so multiple deployments can share a
# host without colliding on networks, containers, or built images.
if ! DEPLOYMENT_NAME="$(deployment_name "$(basename "$PWD")" "$DOMAIN")"; then
    fail "Unable to derive DEPLOYMENT_NAME (sha256sum is required)."
fi
export DEPLOYMENT_NAME

# The media/auth containers read these service-only values from their own
# env_file. Compose does not forward a shell export, so checking it here would
# suppress the warning while leaving the service disabled.
media_signing_secret="$(env_value .env.media MEDIA_SIGNING_SECRET || true)"
if [[ -z "${media_signing_secret//[[:space:]]/}" ]]; then
    warn "MEDIA_SIGNING_SECRET is not set in .env.media; media uploads and private media stay disabled.
Run ./web-deploy-env/scripts/bootstrap.sh to generate it in .env.media. A shell export is not forwarded to the service."
fi

if [[ -z "${MEDIA_API_TOKEN:-}" || -z "${MEDIA_API_TOKEN//[[:space:]]/}" ]]; then
    warn "MEDIA_API_TOKEN is not set; the web app cannot manage media (uploads, signing) until it is set.
Run ./web-deploy-env/scripts/bootstrap.sh to generate it, or set it in .env."
fi

auth_signing_secret="$(env_value .env.auth AUTH_SIGNING_SECRET || true)"
if [[ -z "${auth_signing_secret//[[:space:]]/}" ]]; then
    warn "AUTH_SIGNING_SECRET is not set in .env.auth; login and token issuance stay disabled.
Run ./web-deploy-env/scripts/bootstrap.sh to generate it in .env.auth. A shell export is not forwarded to the service."
fi

if [[ -z "${AUTH_API_TOKEN:-}" || -z "${AUTH_API_TOKEN//[[:space:]]/}" ]]; then
    warn "AUTH_API_TOKEN is not set; the web app cannot use the auth management/introspection APIs until it is set.
Run ./web-deploy-env/scripts/bootstrap.sh to generate it, or set it in .env."
fi

admin_password="$(env_value .env.app ADMIN_PASSWORD || true)"
if [[ -z "${admin_password//[[:space:]]/}" ]]; then
    warn "ADMIN_PASSWORD is not set in .env.app; the one-shot seed will skip account creation. A fresh install will have no admin account until you set it and rerun ./deploy.sh. Existing auth accounts are left untouched."
fi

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

# Data directories are bootstrap.sh's job (validated paths + ownership); apply
# the same small, user-scoped validator here and fail fast instead of mounting
# an unvalidated path.
validate_data_dir_or_fail() {
    local name="$1" value="$2"
    validate_data_dir "$value" "$PROJECT_DIR" "$name"
}
if ! HOST_APP_DATA_DIR="$(validate_data_dir_or_fail HOST_APP_DATA_DIR "${HOST_APP_DATA_DIR:-./data/app}")"; then
    fail "Refusing to use HOST_APP_DATA_DIR as a data directory."
fi
if ! HOST_MEDIA_DATA_DIR="$(validate_data_dir_or_fail HOST_MEDIA_DATA_DIR "${HOST_MEDIA_DATA_DIR:-./data/media}")"; then
    fail "Refusing to use HOST_MEDIA_DATA_DIR as a data directory."
fi
if ! HOST_AUTH_DATA_DIR="$(validate_data_dir_or_fail HOST_AUTH_DATA_DIR "${HOST_AUTH_DATA_DIR:-./data/auth}")"; then
    fail "Refusing to use HOST_AUTH_DATA_DIR as a data directory."
fi

for dir in "$HOST_APP_DATA_DIR" "$HOST_MEDIA_DATA_DIR" "$HOST_AUTH_DATA_DIR"; do
    if [[ ! -d "$dir" ]]; then
        fail "Data directory '$dir' does not exist. Run ./web-deploy-env/scripts/bootstrap.sh first."
    fi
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

# The template provides an optional one-shot seed service. Keep deploy.sh
# compatible with projects that removed it: only take the auth-first path when
# the service exists in the composed model.
seed_services="$("${compose_cmd[@]}" --profile seed config --services)"
SEED_SERVICE=false
if grep -qx seed <<<"$seed_services"; then
    SEED_SERVICE=true
fi

if [[ "$SEED_SERVICE" == true ]]; then
    info "Starting auth and waiting for it to become healthy..."
    if ! "${compose_cmd[@]}" up -d --wait --wait-timeout 120 auth; then
        fail "Auth did not become healthy; the seed job was not run."
    fi

    info "Initializing the configured account..."
    if ! "${compose_cmd[@]}" --profile seed run --rm seed; then
        fail "Account initialization failed; the new app release was not started. A previously running release, if any, is still serving. Inspect the seed output above, fix .env.app or auth state, then rerun ./deploy.sh."
    fi
fi

info "Starting services..."
"${compose_cmd[@]}" up -d
success "Services started."

########################################
# Health Check
########################################

info "Waiting for services to become healthy (up to 90s)..."
if wait_for_services 90 "${compose_cmd[@]}"; then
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
