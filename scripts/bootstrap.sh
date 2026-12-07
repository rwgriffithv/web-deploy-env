#!/usr/bin/env bash
#
# scripts/bootstrap.sh
#
# Bootstraps a parent repository using the shared web-deploy-env submodule.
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
fail()    { echo -e "${RED}*${NC} $*" >&2; exit 1; }

########################################
# Pathing
########################################

SUBMODULE_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
PROJECT_DIR="$(pwd)"
SUBMODULE_REL="${SUBMODULE_DIR#"${PROJECT_DIR}/"}"

[[ "$PROJECT_DIR" == "$SUBMODULE_DIR" ]] && fail "Bootstrap must be run from the parent repository."

########################################
# Parse Arguments
########################################

FORCE_OVERWRITE=false
if [[ "${1:-}" == "--force" ]]; then
    FORCE_OVERWRITE=true
    info "Forcing overwrites..."
fi

########################################
# Devcontainer guard
########################################

if [[ -n "${REMOTE_CONTAINERS:-}" ]] || [[ -n "${CODESPACES:-}" ]]; then
    fail "Devcontainer environment detected. Bootstrap must run on host."
fi

########################################
# Build Base Images
########################################

IMAGE_REGISTRY="${IMAGE_REGISTRY:-local}"

# Webapp deployment base (Node/TypeScript runtime).
DEFAULT_TS_BASE_IMAGE="${IMAGE_REGISTRY}/web-deploy-ts-base:latest"
if [[ "$FORCE_OVERWRITE" == true ]] || [[ -z "$(docker images -q "${DEFAULT_TS_BASE_IMAGE}")" ]]; then
    info "Building webapp base image: ${DEFAULT_TS_BASE_IMAGE}..."
    docker build -t "${DEFAULT_TS_BASE_IMAGE}" -f "${SUBMODULE_DIR}/Dockerfile.ts-base" "${SUBMODULE_DIR}"
    success "Built webapp base image."
else
    success "Webapp base image ${DEFAULT_TS_BASE_IMAGE} already exists."
fi

# Go service runtime base (never the Node webapp image).
DEFAULT_GO_BASE_IMAGE="${IMAGE_REGISTRY}/web-deploy-go-base:latest"
if [[ "$FORCE_OVERWRITE" == true ]] || [[ -z "$(docker images -q "${DEFAULT_GO_BASE_IMAGE}")" ]]; then
    info "Building Go service base image: ${DEFAULT_GO_BASE_IMAGE}..."
    docker build -t "${DEFAULT_GO_BASE_IMAGE}" -f "${SUBMODULE_DIR}/Dockerfile.go-base" "${SUBMODULE_DIR}"
    success "Built Go service base image."
else
    success "Go service base image ${DEFAULT_GO_BASE_IMAGE} already exists."
fi

# Development base for parent-project devcontainers (TS + Go toolchains).
# Built from the webapp base and never deployed.
DEFAULT_DEV_BASE_IMAGE="${IMAGE_REGISTRY}/web-deploy-dev-base:latest"
if [[ "$FORCE_OVERWRITE" == true ]] || [[ -z "$(docker images -q "${DEFAULT_DEV_BASE_IMAGE}")" ]]; then
    info "Building development base image: ${DEFAULT_DEV_BASE_IMAGE}..."
    docker build -t "${DEFAULT_DEV_BASE_IMAGE}" \
        --build-arg IMAGE_REGISTRY="${IMAGE_REGISTRY}" \
        -f "${SUBMODULE_DIR}/Dockerfile.dev-base" "${SUBMODULE_DIR}"
    success "Built development base image."
else
    success "Development base image ${DEFAULT_DEV_BASE_IMAGE} already exists."
fi

########################################
# Create data directories
########################################

HOST_APP_DATA_DIR="${HOST_APP_DATA_DIR:-./data/app}"
HOST_MEDIA_DATA_DIR="${HOST_MEDIA_DATA_DIR:-./data/media}"
HOST_AUTH_DATA_DIR="${HOST_AUTH_DATA_DIR:-./data/auth}"

# Guard against destructive roots from a typo or hostile .env (chown -R below).
safe_data_dir() {
    local dir="$1" resolved
    resolved="$(realpath -m "$dir")"
    case "$resolved" in
        /|/bin|/boot|/dev|/etc|/home|/lib|/lib32|/lib64|/proc|/root|/run|/sbin|/sys|/usr|/var)
            fail "Refusing to use '$dir' (resolves to '$resolved') as a data directory."
            ;;
    esac
    if [[ "$PROJECT_DIR" == "$resolved" || "$PROJECT_DIR" == "$resolved"/* ]]; then
        fail "Refusing to use '$dir' (resolves to '$resolved') as a data directory."
    fi
    if [[ "$resolved" != "$PROJECT_DIR" && "$resolved" != "$PROJECT_DIR"/* ]] \
        && [[ "${ALLOW_EXTERNAL_DATA_DIRS:-false}" != "true" ]]; then
        fail "Refusing external data directory '$dir' (resolves to '$resolved'). Set ALLOW_EXTERNAL_DATA_DIRS=true to allow it."
    fi
    printf '%s' "$resolved"
}
HOST_APP_DATA_DIR="$(safe_data_dir "$HOST_APP_DATA_DIR")"
HOST_MEDIA_DATA_DIR="$(safe_data_dir "$HOST_MEDIA_DATA_DIR")"
HOST_AUTH_DATA_DIR="$(safe_data_dir "$HOST_AUTH_DATA_DIR")"

mkdir -p "${HOST_APP_DATA_DIR}/sqlite" "${HOST_MEDIA_DATA_DIR}" "${HOST_AUTH_DATA_DIR}"

if chown -R 1000:1000 "${HOST_APP_DATA_DIR}" "${HOST_MEDIA_DATA_DIR}" "${HOST_AUTH_DATA_DIR}" 2>/dev/null; then
    chmod -R 0775 "${HOST_APP_DATA_DIR}" "${HOST_MEDIA_DATA_DIR}" "${HOST_AUTH_DATA_DIR}"
else
    warn "Could not chown ${HOST_APP_DATA_DIR}, ${HOST_MEDIA_DATA_DIR}, and ${HOST_AUTH_DATA_DIR} to 1000:1000."
    warn "Run: sudo chown -R 1000:1000 ${HOST_APP_DATA_DIR} ${HOST_MEDIA_DATA_DIR} ${HOST_AUTH_DATA_DIR}"
    chmod -R 0775 "${HOST_APP_DATA_DIR}" "${HOST_MEDIA_DATA_DIR}" "${HOST_AUTH_DATA_DIR}"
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
    local file="$1" key="$2"
    grep -qE "^[[:space:]]*(export )?${key}=.+" "$file"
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
    if ! grep -qE "^[[:space:]]*(export )?${var}=.+" "$ENV_FILE"; then
        warn "${var} is not set in .env (required before deploying)."
    fi
done


########################################
# Sync infrastructure templates
########################################

info "Syncing infrastructure templates..."
ln -sf "${SUBMODULE_REL}/templates/Dockerfile.ts" "${PROJECT_DIR}/Dockerfile"
ln -sf "${SUBMODULE_REL}/templates/docker-compose.yml" "${PROJECT_DIR}/docker-compose.yml"
ln -sf "${SUBMODULE_REL}/templates/Caddyfile" "${PROJECT_DIR}/Caddyfile"
ln -sf "${SUBMODULE_REL}/templates/.dockerignore" "${PROJECT_DIR}/.dockerignore"
success "Templates synchronized."

########################################
# Expose utility scripts
########################################

info "Linking utility scripts..."
for script in deploy backup down; do
    ln -sf "${SUBMODULE_REL}/scripts/${script}.sh" "${PROJECT_DIR}/${script}.sh"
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
