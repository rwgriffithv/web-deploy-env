#!/usr/bin/env bash
#
# scripts/bootstrap.sh
#
# Bootstraps a parent repository using the shared web-deploy-env submodule.
#
set -euo pipefail

########################################
# Pathing and shared libraries
########################################

SUBMODULE_DIR="$(cd -- "$(dirname -- "$(readlink -f "${BASH_SOURCE[0]}")")/.." && pwd)"
# Committed helpers; CI runs plain shellcheck without -x.
# shellcheck source=lib/logging.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/logging.sh"
# shellcheck source=lib/project-root.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/project-root.sh"
# shellcheck source=lib/env.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/env.sh"
# shellcheck source=lib/env-init.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/env-init.sh"
# shellcheck source=lib/data-dir.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/data-dir.sh"
# shellcheck source=lib/docker.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/docker.sh"
# shellcheck source=lib/host-guard.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/host-guard.sh"

# Prefer the shared project-root helper (it handles invocation from a
# subdirectory). On a first run the compose file does not exist yet, so the
# helper falls back to the script directory; in that case the submodule's parent
# is the project root.
PROJECT_DIR="$(project_root "${BASH_SOURCE[0]}")"
if [[ "$PROJECT_DIR" == "$SUBMODULE_DIR" || "$PROJECT_DIR" == "$SUBMODULE_DIR"/* ]]; then
    PROJECT_DIR="$(dirname -- "$SUBMODULE_DIR")"
fi
SUBMODULE_REL="${SUBMODULE_DIR#"${PROJECT_DIR}/"}"

[[ -d "$PROJECT_DIR" ]] || fail "Cannot resolve the parent repository from '$SUBMODULE_DIR'."
pushd "$PROJECT_DIR" >/dev/null
trap 'popd >/dev/null 2>&1 || true' EXIT

# Load .env without overriding values already set in the shell.
load_env "${PROJECT_DIR}/.env"

########################################
# Parse Arguments
########################################

MODE="symlink"
FORCE_OVERWRITE=false
while [[ $# -gt 0 ]]; do
    case "$1" in
        --copy)
            MODE="copy"
            shift
            ;;
        --symlink)
            MODE="symlink"
            shift
            ;;
        --force)
            FORCE_OVERWRITE=true
            info "Forcing overwrites..."
            shift
            ;;
        --help|-h)
            cat <<EOF
Usage: bootstrap.sh [options]

Options:
  --copy              Replace toolkit symlinks with project-owned copies
  --symlink           Symlink templates from the submodule (default)
  --force             Force overwrite existing templates / rebuild base images
                      (never overwrites env files or data)
EOF
            exit 0
            ;;
        *)
            fail "Unknown option: $1"
            ;;
    esac
done

########################################
# Host guard
########################################

require_host "Bootstrap"

require_docker

########################################
# Build Base Images
########################################

IMAGE_REGISTRY="${IMAGE_REGISTRY:-local}"

# The Node runtime pin lives in the production base Dockerfile. Derived bases
# carry the same `node-<version>` tag so a runtime bump cannot silently reuse
# an existing `:latest` image.
NODE_VERSION="$(sed -nE 's/^ARG NODE_VERSION=([^[:space:]]+).*$/\1/p' "${SUBMODULE_DIR}/Dockerfile.ts-base" | head -n 1)"
if [[ -z "$NODE_VERSION" ]]; then
    fail "Cannot read NODE_VERSION from ${SUBMODULE_DIR}/Dockerfile.ts-base."
fi

# Build a base that inherits the Node runtime. The version tag is the cache
# key; `:latest` is always re-pointed at it so consumers cannot keep a stale
# base after the pin changes. Extra arguments are passed to `docker build`.
build_node_base() {
    local name="$1" dockerfile="$2"
    shift 2
    local latest="${IMAGE_REGISTRY}/${name}:latest"
    local versioned="${IMAGE_REGISTRY}/${name}:node-${NODE_VERSION}"

    if [[ "$FORCE_OVERWRITE" == true ]] || ! image_exists "$versioned"; then
        info "Building ${latest} (node-${NODE_VERSION})..."
        docker build -t "${versioned}" "$@" -f "${dockerfile}" "${SUBMODULE_DIR}"
        docker tag "${versioned}" "${latest}"
        success "Built ${latest}."
    else
        docker tag "${versioned}" "${latest}"
        success "${latest} is current (node-${NODE_VERSION})."
    fi
}

# App deployment base (Node/TypeScript runtime).
build_node_base "web-deploy-ts-base" "${SUBMODULE_DIR}/Dockerfile.ts-base"

# Go service runtime base (never the Node app image).
DEFAULT_GO_BASE_IMAGE="${IMAGE_REGISTRY}/web-deploy-go-base:latest"
if [[ "$FORCE_OVERWRITE" == true ]] || ! image_exists "${DEFAULT_GO_BASE_IMAGE}"; then
    info "Building Go service base image: ${DEFAULT_GO_BASE_IMAGE}..."
    docker build -t "${DEFAULT_GO_BASE_IMAGE}" -f "${SUBMODULE_DIR}/Dockerfile.go-base" "${SUBMODULE_DIR}"
    success "Built Go service base image."
else
    success "Go service base image ${DEFAULT_GO_BASE_IMAGE} already exists."
fi

# Development/toolchain base (TS + Go + libvips). Built from the app base and
# never deployed. The media service uses it as its cgo builder, and parent
# devcontainers may inherit it. The name is fixed and registry-relative;
# IMAGE_REGISTRY relocates it. Consumers own any custom base they choose.
build_node_base "web-deploy-dev-base" "${SUBMODULE_DIR}/Dockerfile.dev-base" \
    --build-arg IMAGE_REGISTRY="${IMAGE_REGISTRY}"

########################################
# Create data directories
########################################

HOST_APP_DATA_DIR="${HOST_APP_DATA_DIR:-./data/app}"
HOST_MEDIA_DATA_DIR="${HOST_MEDIA_DATA_DIR:-./data/media}"
HOST_AUTH_DATA_DIR="${HOST_AUTH_DATA_DIR:-./data/auth}"

# Keep data paths inside the operator's own account. The validator explains the
# small, user-scoped rule; it is not a system-directory blocklist.
validate_or_fail() {
    local name="$1" value="$2"
    validate_data_dir "$value" "$PROJECT_DIR" "$name"
}
if ! HOST_APP_DATA_DIR="$(validate_or_fail HOST_APP_DATA_DIR "$HOST_APP_DATA_DIR")"; then
    fail "Refusing to use HOST_APP_DATA_DIR as a data directory."
fi
if ! HOST_MEDIA_DATA_DIR="$(validate_or_fail HOST_MEDIA_DATA_DIR "$HOST_MEDIA_DATA_DIR")"; then
    fail "Refusing to use HOST_MEDIA_DATA_DIR as a data directory."
fi
if ! HOST_AUTH_DATA_DIR="$(validate_or_fail HOST_AUTH_DATA_DIR "$HOST_AUTH_DATA_DIR")"; then
    fail "Refusing to use HOST_AUTH_DATA_DIR as a data directory."
fi

mkdir -p "${HOST_APP_DATA_DIR}/sqlite" "${HOST_MEDIA_DATA_DIR}" "${HOST_AUTH_DATA_DIR}"

set_data_permissions() {
    local dir
    for dir in "$@"; do
        find "$dir" -type d -exec chmod 770 {} +
        find "$dir" -type f -exec chmod 660 {} +
    done
}

if chown -R 1000:1000 "${HOST_APP_DATA_DIR}" "${HOST_MEDIA_DATA_DIR}" "${HOST_AUTH_DATA_DIR}" 2>/dev/null; then
    set_data_permissions "${HOST_APP_DATA_DIR}" "${HOST_MEDIA_DATA_DIR}" "${HOST_AUTH_DATA_DIR}"
else
    warn "Could not chown ${HOST_APP_DATA_DIR}, ${HOST_MEDIA_DATA_DIR}, and ${HOST_AUTH_DATA_DIR} to 1000:1000."
    warn "Run: sudo chown -R 1000:1000 ${HOST_APP_DATA_DIR} ${HOST_MEDIA_DATA_DIR} ${HOST_AUTH_DATA_DIR}"
    set_data_permissions "${HOST_APP_DATA_DIR}" "${HOST_MEDIA_DATA_DIR}" "${HOST_AUTH_DATA_DIR}"
fi

########################################
# Ensure secrets
########################################

ENV_FILE="${PROJECT_DIR}/.env"
APP_ENV_FILE="${PROJECT_DIR}/.env.app"
SEED_ENV_FILE="${PROJECT_DIR}/.env.seed"
MEDIA_ENV_FILE="${PROJECT_DIR}/.env.media"
AUTH_ENV_FILE="${PROJECT_DIR}/.env.auth"

# Real env files are provisioned from the authoritative examples on first run.
# Existing files are never overwritten, blanked, or merged.
init_env_file_from_example "${SUBMODULE_DIR}/templates/.env.example" "$ENV_FILE"
init_env_file_from_example "${SUBMODULE_DIR}/templates/.env.app.example" "$APP_ENV_FILE"
init_env_file_from_example "${SUBMODULE_DIR}/templates/.env.seed.example" "$SEED_ENV_FILE"
init_env_file_from_example "${SUBMODULE_DIR}/templates/.env.media.example" "$MEDIA_ENV_FILE"
init_env_file_from_example "${SUBMODULE_DIR}/templates/.env.auth.example" "$AUTH_ENV_FILE"

ensure_env_secret "$ENV_FILE" MEDIA_API_TOKEN
ensure_env_secret "$MEDIA_ENV_FILE" MEDIA_SIGNING_SECRET
ensure_env_secret "$ENV_FILE" AUTH_API_TOKEN
ensure_env_secret "$AUTH_ENV_FILE" AUTH_SIGNING_SECRET

for var in DOMAIN TUNNEL_TOKEN; do
    # Use the same parser as the services: `VAR= # comment` is unset.
    if ! env_value "$ENV_FILE" "$var" >/dev/null 2>&1; then
        warn "${var} is not set in .env (required before deploying)."
    fi
done


########################################
# Sync infrastructure templates
########################################

sync_template() {
    local source="$1" target="$2"
    local target_path="${PROJECT_DIR}/${target}"
    if [[ "$MODE" == "symlink" ]]; then
        # Do not silently replace a project-owned copy from a previous --copy run.
        if [[ -e "$target_path" && ! -L "$target_path" ]]; then
            if [[ "$FORCE_OVERWRITE" == true ]]; then
                rm -rf "$target_path"
            else
                warn "Skipping ${target} (project-owned file exists, use --force to replace it with a symlink)."
                return
            fi
        fi
        ln -sfn "${SUBMODULE_REL}/${source}" "$target_path"
    else
        # A symlink is toolkit-owned, so --copy replaces it without --force.
        # A regular file or directory is project-owned and needs --force.
        if [[ -L "$target_path" ]]; then
            rm -f "$target_path"
        elif [[ -e "$target_path" ]]; then
            if [[ "$FORCE_OVERWRITE" == true ]]; then
                rm -rf "$target_path"
            else
                warn "Skipping ${target} (project-owned file exists, use --force to overwrite)."
                return
            fi
        fi
        cp "${SUBMODULE_DIR}/${source}" "$target_path"
        success "Copied template: ${target}"
    fi
}

info "Syncing infrastructure templates (${MODE})..."
sync_template "templates/Dockerfile.ts" "Dockerfile"
sync_template "templates/docker-compose.yml" "docker-compose.yml"
sync_template "templates/Caddyfile" "Caddyfile"
sync_template "templates/.dockerignore" ".dockerignore"
success "Templates synchronized."

########################################
# Expose utility scripts
########################################

info "Linking utility scripts..."
for script in deploy backup restore down; do
    target_path="${PROJECT_DIR}/${script}.sh"
    # The names are reserved, but never silently replace a project-owned file.
    # A symlink (including one from a previous run) is toolkit-owned.
    if [[ -e "$target_path" && ! -L "$target_path" ]]; then
        if [[ "$FORCE_OVERWRITE" == true ]]; then
            rm -rf "$target_path"
        else
            warn "Skipping ${script}.sh (project-owned file exists, use --force to replace it with a symlink)."
            continue
        fi
    fi
    ln -sfn "${SUBMODULE_REL}/scripts/${script}.sh" "$target_path"
    chmod +x "${SUBMODULE_DIR}/scripts/${script}.sh"
done
success "Utility scripts linked."

########################################
# Final Summary
########################################

echo -e "\n----------------------------------------"
success "Bootstrap complete."
echo "  Next steps:"
echo "   1. Create a Cloudflare tunnel and set DOMAIN + TUNNEL_TOKEN in .env"
echo "   2. Run ./deploy.sh to build and start"
echo "      Use ./deploy.sh --skip-build to restart with existing images"
echo "   3. Run ./down.sh to stop all services"
