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
# Pathing and shared libraries
########################################

SCRIPT_DIR="$(cd -- "$(dirname -- "$(readlink -f "${BASH_SOURCE[0]}")")" && pwd)"
SUBMODULE_DIR="$(cd -- "${SCRIPT_DIR}/.." && pwd)"
# Committed helpers; CI runs plain shellcheck without -x.
# shellcheck source=lib/logging.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/logging.sh"
# shellcheck source=lib/docker.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/docker.sh"
# shellcheck source=lib/host-guard.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/host-guard.sh"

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
# Host guard
########################################

require_host "Host setup"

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

require_docker
success "Docker installed and daemon reachable."

require_compose
success "Docker Compose v2 plugin available."

########################################
# Pre-cache Images
########################################

pull_image() {
    local image="$1"

    if [[ "$FORCE_OVERWRITE" == false ]] && docker image inspect "$image" >/dev/null 2>&1; then
        success "Image $image already cached."
    else
        info "Pulling $image..."
        docker pull "$image"
        changed=true
    fi
}

# The Compose template is the single source of truth for pinned infrastructure
# images. Interpolated references are built or resolved by bootstrap/deploy.
# The Caddy service is built from the parent Dockerfile target `caddy`; its
# pinned base image comes from the Dockerfile template catalog and is cached
# here so the first build does not pull it unexpectedly.
compose_file="${SUBMODULE_DIR}/deploy/compose/docker-compose.yml"
[[ -f "$compose_file" ]] || fail "Missing Compose template: ${compose_file}."
caddy_base="$(dockerfile_arg_default "${SUBMODULE_DIR}/templates/Dockerfile.vite-go" CADDY_IMAGE 2>/dev/null || true)"
if [[ -z "$caddy_base" ]]; then
    fail "Could not read CADDY_IMAGE default from templates/Dockerfile.vite-go."
fi
mapfile -t images < <(
    {
        compose_literal_images "$compose_file"
        printf '%s\n' "$caddy_base"
    } | sed '/^$/d' | sort -u
)
((${#images[@]} > 0)) || fail "No deployment images found for ${compose_file}."

info "Caching deployment infrastructure images (Force: ${FORCE_OVERWRITE})..."
for image in "${images[@]}"; do
    pull_image "$image"
done

########################################
# Final Summary
########################################

echo -e "\n----------------------------------------"
if [[ "$changed" == true ]] || [[ "$FORCE_OVERWRITE" == true ]]; then
    success "Host setup completed."
else
    success "Host already configured."
fi
