#!/usr/bin/env bash
#
# scripts/deploy.sh
#
# Builds (or skips build with --skip-build) and deploys the web app.
#   ./deploy.sh          — full build + deploy
#   ./deploy.sh --skip-build — quick restart using existing images
#
set -euo pipefail

# Load .env file if it exists
set -a
# Guarded source; following scripting standards.
# shellcheck disable=SC1091
[[ -f .env ]] && . .env
set +a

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
fail()    { echo -e "${RED}*${NC} $*"; exit 1; }

########################################
# Parse Arguments
########################################

SKIP_BUILD=false
PULL=false
NO_CACHE=false
for arg in "$@"; do
    case "$arg" in
        --skip-build) SKIP_BUILD=true ;;
        --pull) PULL=true ;;
        --no-cache) NO_CACHE=true ;;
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
        *) fail "Unknown argument: $arg" ;;
    esac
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

media_signing_secret="${MEDIA_SIGNING_SECRET:-}"
if [[ -z "$media_signing_secret" && -f .env.media ]]; then
    media_signing_secret="$(sed -n 's/^[[:space:]]*\(export \)\{0,1\}MEDIA_SIGNING_SECRET=//p' .env.media | tail -1)"
fi
if [[ -z "$media_signing_secret" ]]; then
    warn "MEDIA_SIGNING_SECRET is not set; media uploads and private media stay disabled.
Run ./web-deploy-env/scripts/bootstrap.sh to generate it in .env.media."
fi

if [[ -z "${MEDIA_API_TOKEN:-}" ]]; then
    warn "MEDIA_API_TOKEN is not set; the web app cannot manage media (uploads, signing) until it is set.
Run ./web-deploy-env/scripts/bootstrap.sh to generate it, or set it in .env."
fi

auth_signing_secret="${AUTH_SIGNING_SECRET:-}"
if [[ -z "$auth_signing_secret" && -f .env.auth ]]; then
    auth_signing_secret="$(sed -n 's/^[[:space:]]*\(export \)\{0,1\}AUTH_SIGNING_SECRET=//p' .env.auth | tail -1)"
fi
if [[ -z "$auth_signing_secret" ]]; then
    warn "AUTH_SIGNING_SECRET is not set; login and token issuance stay disabled.
Run ./web-deploy-env/scripts/bootstrap.sh to generate it in .env.auth."
fi

if [[ -z "${AUTH_API_TOKEN:-}" ]]; then
    warn "AUTH_API_TOKEN is not set; the web app cannot use the auth management/introspection APIs until it is set.
Run ./web-deploy-env/scripts/bootstrap.sh to generate it, or set it in .env."
fi

########################################
# Devcontainer guard
########################################

if [[ -n "${REMOTE_CONTAINERS:-}" ]] || [[ -n "${CODESPACES:-}" ]]; then
    fail "Devcontainer environment detected. Deploy must run on host."
fi

########################################
# Compose Command Detection
########################################

command -v docker >/dev/null 2>&1 || fail "Docker not found. Please install Docker."
docker info >/dev/null 2>&1 || fail "Docker daemon is not reachable."

COMPOSE_CMD=""
if docker compose version &>/dev/null; then
    COMPOSE_CMD="docker compose"
elif command -v docker-compose &>/dev/null; then
    COMPOSE_CMD="docker-compose"
else
    fail "Docker Compose not found. Please install Docker Compose."
fi
info "Using: ${COMPOSE_CMD}"

########################################
# Build
########################################

# Data directories are bootstrap.sh's job (validated paths + ownership);
# fail fast here instead of creating unvalidated directories deploy-side.
for dir in "${HOST_APP_DATA_DIR:-./data/app}" "${HOST_MEDIA_DATA_DIR:-./data/media}" "${HOST_AUTH_DATA_DIR:-./data/auth}"; do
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
    info "Building images for ${DOMAIN}..."
    $COMPOSE_CMD "${build_args[@]}"
    success "Build complete."
fi

########################################
# Deploy
########################################

info "Starting services..."
$COMPOSE_CMD up -d
success "Services started."

########################################
# Health Check
########################################

info "Waiting for services to settle..."
sleep 5

SERVICES=$($COMPOSE_CMD ps --services 2>/dev/null)
HEALTHY=true
for svc in $SERVICES; do
    status=$($COMPOSE_CMD ps "$svc" --format '{{.Status}}' 2>/dev/null || true)
    if grep -q "^Up" <<< "$status"; then
        success "$svc is running. (${status})"
        if grep -qi "unhealthy" <<< "$status"; then
            warn "$svc reported unhealthy."
            HEALTHY=false
        fi
    else
        warn "$svc is not running (status: ${status:-unknown})."
        HEALTHY=false
    fi
done

########################################
# Final Summary
########################################

echo -e "\n----------------------------------------"
if [[ "$HEALTHY" == true ]]; then
    success "Deployment complete."
else
    warn "Deployment finished but some services are not healthy/running."
    info "Check logs with: $COMPOSE_CMD logs <service>"
    info "Check health with: $COMPOSE_CMD ps"
    exit 1
fi
