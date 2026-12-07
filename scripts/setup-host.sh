#!/usr/bin/env bash
#
# scripts/setup-host.sh
#
# Sets up a host environment to support web-deploy-env deployment.
#
set -euo pipefail

########################################
# State
########################################

changed=false

########################################
# Logging
########################################

GREEN="\033[0;32m"
YELLOW="\033[1;33m"
RED="\033[0;31m"
BLUE="\033[0;34m"
NC="\033[0m"

info()    { echo -e "${BLUE}==>${NC} $*"; }
success() { echo -e "${GREEN}*${NC} $*"; }
warn()    { echo -e "${YELLOW}*${NC} $*"; }
fail()    { echo -e "${RED}*${NC} $*" >&2; exit 1; }

########################################
# Parse Arguments
########################################

FORCE_OVERWRITE=false
while [[ $# -gt 0 ]]; do
    case "$1" in
        --force)
            FORCE_OVERWRITE=true
            info "Forcing overwrites..."
            ;;
        --help|-h)
            cat <<EOF
Usage: setup-host.sh [options]

Options:
  --force       Re-pull cached images even when they already exist
  --help        Show this help message
EOF
            exit 0
            ;;
        *)
            fail "Unknown option: $1"
            ;;
    esac
    shift
done

########################################
# Devcontainer guard
########################################

if [[ -n "${REMOTE_CONTAINERS:-}" ]] || [[ -n "${CODESPACES:-}" ]]; then
    fail "Devcontainer environment detected. Host setup must run on host."
fi

########################################
# Detect OS
########################################

if [[ ! -f /etc/os-release ]]; then fail "Unsupported Linux distribution."; fi
# Guarded source; following scripting standards.
# shellcheck disable=SC1091
source /etc/os-release
[[ "$ID" =~ ^(debian|ubuntu)$ ]] || fail "This script currently supports Debian and Ubuntu."

########################################
# Docker
########################################

command -v docker >/dev/null 2>&1 || fail "Docker not found. Please install Docker."
docker info >/dev/null 2>&1 || fail "Docker is installed but the daemon is not reachable. Ensure Docker is running and your user has access."
success "Docker installed and daemon reachable."

docker compose version >/dev/null 2>&1 || fail "Docker Compose v2 plugin not found. Install the 'docker compose' plugin."
success "Docker Compose v2 plugin available."

########################################
# Pre-cache Images
########################################

pull_image() {
    local image="$1"

    # If not forcing, check if image exists
    if [ "$FORCE_OVERWRITE" = false ] && docker image inspect "$image" >/dev/null 2>&1; then
        success "Image $image already cached."
    else
        info "Pulling $image..."
        docker pull "$image"
        changed=true
    fi
}

info "Caching deployment infrastructure images (Force: ${FORCE_OVERWRITE})..."
pull_image "caddy:2.11.9-alpine"
pull_image "cloudflare/cloudflared:2026.12.0"

########################################
# Final Summary
########################################

echo -e "\n----------------------------------------"
if [ "$changed" = true ] || [ "$FORCE_OVERWRITE" = true ]; then
    success "Host setup completed."
else
    success "Host already configured."
fi
