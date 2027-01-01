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
# Committed helper libraries; ShellCheck runs with -x to follow sourced files.
# shellcheck source=lib/logging.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/logging.sh"
# shellcheck source=lib/docker.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/docker.sh"
# shellcheck source=lib/base-images.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/base-images.sh"
# shellcheck source=lib/host-guard.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/host-guard.sh"
# shellcheck source=lib/project-root.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/project-root.sh"
# shellcheck source=lib/env.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/env.sh"
# shellcheck source=lib/backup-config.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/backup-config.sh"
# shellcheck source=lib/host-timer.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/host-timer.sh"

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
  --force       Re-pull cached images and rebuild toolkit base images even
                when they already exist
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

PROJECT_DIR="$(project_root "${SCRIPT_DIR}/setup-host.sh")"
if [[ "$PROJECT_DIR" == "$SUBMODULE_DIR" || "$PROJECT_DIR" == "$SUBMODULE_DIR"/* ]]; then
    PROJECT_DIR="$(dirname -- "$SUBMODULE_DIR")"
fi
if [[ -f "${PROJECT_DIR}/.env" ]]; then
    # shellcheck disable=SC1091
    load_env "${PROJECT_DIR}/.env"
fi

########################################
# Build Toolkit Base Images
########################################

# Build in dependency order: ts-base, go-toolchain, go-base, dev-base. Base
# image names are registry-relative and :latest only; --force rebuilds them.
IMAGE_REGISTRY="${IMAGE_REGISTRY:-local}"
info "Building toolkit base images (Force: ${FORCE_OVERWRITE})..."
build_toolkit_base_images "${SUBMODULE_DIR}" "${IMAGE_REGISTRY}"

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
# Host Backup Timer / Prerequisites (Compose)
########################################

if [[ -f "${PROJECT_DIR}/.env" ]]; then
    backup_config_init || fail "Invalid backup configuration in ${PROJECT_DIR}/.env."
    if [[ -w "$(host_timer_unit_dir)" || -n "${WEB_DEPLOY_SYSTEMD_DIR:-}" || -n "${SYSTEMCTL_BIN:-}" ]]; then
        (
            pushd "$PROJECT_DIR" >/dev/null
            trap 'popd >/dev/null 2>&1 || true' EXIT
            DEPLOYMENT_NAME="${DEPLOYMENT_NAME:-}"
            if [[ -z "$DEPLOYMENT_NAME" ]]; then
                domain="$(env_value "${PROJECT_DIR}/.env" DOMAIN || true)"
                [[ -n "$domain" ]] || {
                    echo "DOMAIN is not set; skipping host backup timer until bootstrap/deploy." >&2
                    exit 0
                }
                # shellcheck source=lib/deployment-name.sh
                # shellcheck disable=SC1091
                source "${SCRIPT_DIR}/lib/deployment-name.sh"
                DEPLOYMENT_NAME="$(deployment_name "$(basename "$PROJECT_DIR")" "$domain")"
            fi
            export DEPLOYMENT_NAME
            install_host_backup_timer "web-deploy-backup-${DEPLOYMENT_NAME}" "${SUBMODULE_DIR}/scripts/backup.sh"
        ) || warn "Host backup timer could not be installed; deploy.sh will retry on the host."
    elif [[ "${BACKUP_PERIOD:-}" != "off" ]]; then
        warn "Host backup timer install skipped (run setup-host.sh as root or set WEB_DEPLOY_SYSTEMD_DIR)."
    fi
fi

########################################
# Final Summary
########################################

echo -e "\n----------------------------------------"
if [[ "$changed" == true ]] || [[ "$FORCE_OVERWRITE" == true ]]; then
    success "Host setup completed."
else
    success "Host already configured."
fi
