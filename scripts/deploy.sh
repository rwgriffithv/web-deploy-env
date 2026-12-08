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
# Committed helper; CI runs plain shellcheck without -x.
# shellcheck source=lib/deployment-name.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/deployment-name.sh"
# shellcheck source=lib/project-root.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/project-root.sh"
# shellcheck source=lib/env.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/env.sh"
# shellcheck source=lib/data-dir.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/data-dir.sh"

# Anchor relative paths (.env, data/, backups/) to the parent project root even
# when this script is invoked through a symlink or from another directory.
PROJECT_DIR="$(project_root "${BASH_SOURCE[0]}")"
pushd "$PROJECT_DIR" >/dev/null
trap 'popd >/dev/null 2>&1 || true' EXIT

# Load .env without overriding values already set in the shell.
load_env .env

########################################
# Logging
########################################

GREEN="\033[0;32m"
YELLOW="\033[1;33m"
BLUE="\033[0;34m"
RED="\033[0;31m"
NC="\033[0m"

info()    { echo -e "${BLUE}==>${NC} $*"; }
success() { echo -e "${GREEN}*${NC} $*"; }
warn()    { echo -e "${YELLOW}*${NC} $*"; }
fail()    { echo -e "${RED}*${NC} $*" >&2; exit 1; }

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
# Environment Variables
########################################

REQUIRED_VARS=("DOMAIN" "TUNNEL_TOKEN")
missing_vars=false

for var in "${REQUIRED_VARS[@]}"; do
    if [[ -z "${!var:-}" ]]; then
        warn "Required environment variable '$var' is not set.
Please ensure it is defined in your .env file or set manually."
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
# Compose prefers COMPOSE_PROJECT_NAME over the template's name: value; pin it so a
# value exported elsewhere in the shell cannot rename this deployment.
export COMPOSE_PROJECT_NAME="$DEPLOYMENT_NAME"

persist_env_value() {
    local key="$1" value="$2"
    if [[ ! -f .env ]]; then
        (umask 077; : > .env)
    fi
    if grep -qE "^[[:space:]]*(export )?${key}=" .env; then
        sed -i -E "s|^[[:space:]]*(export )?${key}=.*|\1${key}=${value}|" .env
    else
        printf '%s=%s\n' "$key" "$value" >> .env
    fi
    chmod 600 .env
}

media_signing_secret="${MEDIA_SIGNING_SECRET:-}"
if [[ -z "${media_signing_secret//[[:space:]]/}" ]]; then
    media_signing_secret="$(env_value .env.media MEDIA_SIGNING_SECRET || true)"
fi
if [[ -z "${media_signing_secret//[[:space:]]/}" ]]; then
    warn "MEDIA_SIGNING_SECRET is not set; media uploads and private media stay disabled.
Run ./web-deploy-env/scripts/bootstrap.sh to generate it in .env.media."
fi

if [[ -z "${MEDIA_API_TOKEN:-}" || -z "${MEDIA_API_TOKEN//[[:space:]]/}" ]]; then
    warn "MEDIA_API_TOKEN is not set; the web app cannot manage media (uploads, signing) until it is set.
Run ./web-deploy-env/scripts/bootstrap.sh to generate it, or set it in .env."
fi

auth_signing_secret="${AUTH_SIGNING_SECRET:-}"
if [[ -z "${auth_signing_secret//[[:space:]]/}" ]]; then
    auth_signing_secret="$(env_value .env.auth AUTH_SIGNING_SECRET || true)"
fi
if [[ -z "${auth_signing_secret//[[:space:]]/}" ]]; then
    warn "AUTH_SIGNING_SECRET is not set; login and token issuance stay disabled.
Run ./web-deploy-env/scripts/bootstrap.sh to generate it in .env.auth."
fi

if [[ -z "${AUTH_API_TOKEN:-}" || -z "${AUTH_API_TOKEN//[[:space:]]/}" ]]; then
    warn "AUTH_API_TOKEN is not set; the web app cannot use the auth management/introspection APIs until it is set.
Run ./web-deploy-env/scripts/bootstrap.sh to generate it, or set it in .env."
fi

########################################
# Devcontainer guard
########################################

if [[ -n "${REMOTE_CONTAINERS:-}" ]] || [[ -n "${CODESPACES:-}" ]]; then
    fail "Devcontainer environment detected. Deploy must run on host."
fi

# Persist the derived name so `docker compose` in any host shell targets this
# deployment. deploy.sh is the only writer; repeated runs replace the same
# value idempotently.
persist_env_value DEPLOYMENT_NAME "$DEPLOYMENT_NAME"

########################################
# Compose Command Detection
########################################

command -v docker >/dev/null 2>&1 || fail "Docker not found. Please install Docker."
docker info >/dev/null 2>&1 || fail "Docker daemon is not reachable."

compose_cmd=(docker compose)
if ! "${compose_cmd[@]}" version >/dev/null 2>&1; then
    fail "Docker Compose v2 plugin not found. Install the 'docker compose' plugin."
fi
info "Using: ${compose_cmd[*]}"

########################################
# Build
########################################

# Data directories are bootstrap.sh's job (validated paths + ownership); apply
# the same small, user-scoped validator here and fail fast instead of mounting
# an unvalidated path.
validate_data_dir_or_fail() {
    local name="$1" value="$2" resolved
    if ! resolved="$(validate_data_dir "$value" "$PROJECT_DIR" "$name")"; then
        fail "Refusing to use ${name}='${value}' as a data directory."
    fi
    printf '%s' "$resolved"
}
HOST_APP_DATA_DIR="$(validate_data_dir_or_fail HOST_APP_DATA_DIR "${HOST_APP_DATA_DIR:-./data/app}")"
HOST_MEDIA_DATA_DIR="$(validate_data_dir_or_fail HOST_MEDIA_DATA_DIR "${HOST_MEDIA_DATA_DIR:-./data/media}")"
HOST_AUTH_DATA_DIR="$(validate_data_dir_or_fail HOST_AUTH_DATA_DIR "${HOST_AUTH_DATA_DIR:-./data/auth}")"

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

info "Starting services..."
"${compose_cmd[@]}" up -d
success "Services started."

########################################
# Health Check
########################################

# Services with a healthcheck must reach `healthy`; services without one (for
# example the third-party cloudflared tunnel) only need to be running. Compose
# exposes both State and Health through `ps --format`.
wait_for_services() {
    local timeout="$1" elapsed=0 count name state health
    local -a pending=()
    while (( elapsed < timeout )); do
        pending=()
        count=0
        while IFS='|' read -r name state health; do
            [[ -z "$name" ]] && continue
            count=$((count + 1))
            [[ "$health" == "<no value>" ]] && health=""
            if [[ "$state" != "running" ]]; then
                pending+=("${name} (${state:-unknown})")
            elif [[ -n "$health" && "$health" != "healthy" ]]; then
                pending+=("${name} (health: ${health})")
            fi
        done < <("${compose_cmd[@]}" ps --format '{{.Name}}|{{.State}}|{{.Health}}' 2>/dev/null)
        if (( count > 0 )) && (( ${#pending[@]} == 0 )); then
            return 0
        fi
        sleep 3
        elapsed=$((elapsed + 3))
    done
    for entry in "${pending[@]}"; do
        warn "Not ready: ${entry}"
    done
    return 1
}

info "Waiting for services to become healthy (up to 90s)..."
if wait_for_services 90; then
    success "All services are ready."
    HEALTHY=true
else
    warn "Some services did not become ready."
    "${compose_cmd[@]}" ps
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
    info "Check health with: ${compose_cmd[*]} ps"
    exit 1
fi
