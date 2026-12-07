#!/usr/bin/env bash
#
# scripts/bootstrap.sh
#
# Bootstraps a parent repository using the shared web-deploy-env submodule.
#
set -euo pipefail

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
# Pathing
########################################

SUBMODULE_DIR="$(cd -- "$(dirname -- "$(readlink -f "${BASH_SOURCE[0]}")")/.." && pwd)"
# shellcheck source=lib/project-root.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/project-root.sh"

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
# shellcheck source=lib/env.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/env.sh"
# shellcheck source=lib/data-dir.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/data-dir.sh"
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
EOF
            exit 0
            ;;
        *)
            fail "Unknown option: $1"
            ;;
    esac
done

########################################
# Devcontainer guard
########################################

if [[ -n "${REMOTE_CONTAINERS:-}" ]] || [[ -n "${CODESPACES:-}" ]]; then
    fail "Devcontainer environment detected. Bootstrap must run on host."
fi

command -v docker >/dev/null 2>&1 || fail "Docker not found. Please install Docker."
docker info >/dev/null 2>&1 || fail "Docker daemon is not reachable."

########################################
# Build Base Images
########################################

IMAGE_REGISTRY="${IMAGE_REGISTRY:-local}"

# App deployment base (Node/TypeScript runtime).
DEFAULT_TS_BASE_IMAGE="${IMAGE_REGISTRY}/web-deploy-ts-base:latest"
if [[ "$FORCE_OVERWRITE" == true ]] || [[ -z "$(docker images -q "${DEFAULT_TS_BASE_IMAGE}")" ]]; then
    info "Building app base image: ${DEFAULT_TS_BASE_IMAGE}..."
    docker build -t "${DEFAULT_TS_BASE_IMAGE}" -f "${SUBMODULE_DIR}/Dockerfile.ts-base" "${SUBMODULE_DIR}"
    success "Built app base image."
else
    success "App base image ${DEFAULT_TS_BASE_IMAGE} already exists."
fi

# Go service runtime base (never the Node app image).
DEFAULT_GO_BASE_IMAGE="${IMAGE_REGISTRY}/web-deploy-go-base:latest"
if [[ "$FORCE_OVERWRITE" == true ]] || [[ -z "$(docker images -q "${DEFAULT_GO_BASE_IMAGE}")" ]]; then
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
DEV_BASE_REF="${IMAGE_REGISTRY}/web-deploy-dev-base:latest"
if [[ "$FORCE_OVERWRITE" == true ]] || [[ -z "$(docker images -q "${DEV_BASE_REF}")" ]]; then
    info "Building development base image: ${DEV_BASE_REF}..."
    docker build -t "${DEV_BASE_REF}" \
        --build-arg IMAGE_REGISTRY="${IMAGE_REGISTRY}" \
        -f "${SUBMODULE_DIR}/Dockerfile.dev-base" "${SUBMODULE_DIR}"
    success "Built development base image."
else
    success "Development base image ${DEV_BASE_REF} already exists."
fi

########################################
# Create data directories
########################################

HOST_APP_DATA_DIR="${HOST_APP_DATA_DIR:-./data/app}"
HOST_MEDIA_DATA_DIR="${HOST_MEDIA_DATA_DIR:-./data/media}"
HOST_AUTH_DATA_DIR="${HOST_AUTH_DATA_DIR:-./data/auth}"

# Keep data paths inside the operator's own account. The validator explains the
# small, user-scoped rule; it is not a system-directory blocklist.
validate_or_fail() {
    local name="$1" value="$2" resolved
    if ! resolved="$(validate_data_dir "$value" "$PROJECT_DIR" "$name")"; then
        fail "Refusing to use ${name}='${value}' as a data directory."
    fi
    printf '%s' "$resolved"
}
HOST_APP_DATA_DIR="$(validate_or_fail HOST_APP_DATA_DIR "$HOST_APP_DATA_DIR")"
HOST_MEDIA_DATA_DIR="$(validate_or_fail HOST_MEDIA_DATA_DIR "$HOST_MEDIA_DATA_DIR")"
HOST_AUTH_DATA_DIR="$(validate_or_fail HOST_AUTH_DATA_DIR "$HOST_AUTH_DATA_DIR")"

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
MEDIA_ENV_FILE="${PROJECT_DIR}/.env.media"
AUTH_ENV_FILE="${PROJECT_DIR}/.env.auth"
touch "$ENV_FILE" "$APP_ENV_FILE" "$MEDIA_ENV_FILE" "$AUTH_ENV_FILE"
chmod 600 "$ENV_FILE" "$APP_ENV_FILE" "$MEDIA_ENV_FILE" "$AUTH_ENV_FILE" 2>/dev/null || true

random_hex() {
    if command -v openssl >/dev/null 2>&1; then
        openssl rand -hex 32
    else
        od -An -tx1 -N32 /dev/urandom | tr -d ' \n'
    fi
}

env_secret_set() {
    env_value "$1" "$2" >/dev/null 2>&1
}

ensure_env_secret() {
    local file="$1" key="$2" value
    if env_secret_set "$file" "$key"; then
        success "${key} already set in $(basename "$file")."
        return
    fi
    value="$(random_hex)"
    if grep -qE "^[[:space:]]*(export )?${key}=" "$file"; then
        sed -i -E "s|^[[:space:]]*(export )?${key}=.*|\1${key}=${value}|" "$file"
    else
        printf '%s=%s\n' "$key" "$value" >> "$file"
    fi
    success "Generated ${key} in $(basename "$file")."
}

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
