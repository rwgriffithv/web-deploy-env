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
                      (never overwrites env files, data, Dockerfile, or
                      Caddyfile.app)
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

# Local base images are latest-only. There is no image version tag and no
# release process: after pulling toolkit updates, rerun bootstrap.sh --force.
DEFAULT_TS_BASE_IMAGE="${IMAGE_REGISTRY}/web-deploy-ts-base:latest"
build_image_if_needed "app base image" "${DEFAULT_TS_BASE_IMAGE}" \
    "${SUBMODULE_DIR}/docker/Dockerfile.ts-base" "${SUBMODULE_DIR}"

# Go service runtime base (never the Node app image).
DEFAULT_GO_BASE_IMAGE="${IMAGE_REGISTRY}/web-deploy-go-base:latest"
build_image_if_needed "Go service base image" "${DEFAULT_GO_BASE_IMAGE}" \
    "${SUBMODULE_DIR}/docker/Dockerfile.go-base" "${SUBMODULE_DIR}"

# Development/toolchain base (TS + Go + libvips). Built from the app base and
# never deployed. The media service uses it as its cgo builder, and parent
# devcontainers may inherit it. The name is fixed and registry-relative;
# IMAGE_REGISTRY relocates it. Consumers own any custom base they choose.
DEV_BASE_REF="${IMAGE_REGISTRY}/web-deploy-dev-base:latest"
build_image_if_needed "development base image" "${DEV_BASE_REF}" \
    "${SUBMODULE_DIR}/docker/Dockerfile.dev-base" "${SUBMODULE_DIR}" \
    --build-arg IMAGE_REGISTRY="${IMAGE_REGISTRY}"

########################################
# Create data directories
########################################

HOST_APP_DATA_DIR="${HOST_APP_DATA_DIR:-./data/app}"
HOST_MEDIA_DATA_DIR="${HOST_MEDIA_DATA_DIR:-./data/media}"
HOST_AUTH_DATA_DIR="${HOST_AUTH_DATA_DIR:-./data/auth}"
HOST_SPEECH_DATA_DIR="${HOST_SPEECH_DATA_DIR:-./data/speech}"
HOST_MESSAGE_DATA_DIR="${HOST_MESSAGE_DATA_DIR:-./data/message}"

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
if ! HOST_SPEECH_DATA_DIR="$(validate_or_fail HOST_SPEECH_DATA_DIR "$HOST_SPEECH_DATA_DIR")"; then
    fail "Refusing to use HOST_SPEECH_DATA_DIR as a data directory."
fi
if ! HOST_MESSAGE_DATA_DIR="$(validate_or_fail HOST_MESSAGE_DATA_DIR "$HOST_MESSAGE_DATA_DIR")"; then
    fail "Refusing to use HOST_MESSAGE_DATA_DIR as a data directory."
fi

mkdir -p "${HOST_APP_DATA_DIR}/sqlite" "${HOST_MEDIA_DATA_DIR}" "${HOST_AUTH_DATA_DIR}" "${HOST_AUTH_DATA_DIR}/keys" "${HOST_SPEECH_DATA_DIR}" "${HOST_MESSAGE_DATA_DIR}"

set_data_permissions() {
    local dir
    for dir in "$@"; do
        find "$dir" -type d -exec chmod 770 {} +
        find "$dir" -type f -exec chmod 660 {} +
    done
}

# Signing keys are stricter than ordinary auth data: the service requires a
# 0700 key directory and 0600 private key files, and fails closed otherwise.
secure_auth_keys() {
    chmod 700 "${HOST_AUTH_DATA_DIR}/keys"
    find "${HOST_AUTH_DATA_DIR}/keys" -type f -exec chmod 600 {} +
}

if chown -R 1000:1000 "${HOST_APP_DATA_DIR}" "${HOST_MEDIA_DATA_DIR}" "${HOST_AUTH_DATA_DIR}" "${HOST_SPEECH_DATA_DIR}" "${HOST_MESSAGE_DATA_DIR}" 2>/dev/null; then
    set_data_permissions "${HOST_APP_DATA_DIR}" "${HOST_MEDIA_DATA_DIR}" "${HOST_AUTH_DATA_DIR}" "${HOST_SPEECH_DATA_DIR}" "${HOST_MESSAGE_DATA_DIR}"
else
    warn "Could not chown ${HOST_APP_DATA_DIR}, ${HOST_MEDIA_DATA_DIR}, ${HOST_AUTH_DATA_DIR}, ${HOST_SPEECH_DATA_DIR}, and ${HOST_MESSAGE_DATA_DIR} to 1000:1000."
    warn "Run: sudo chown -R 1000:1000 ${HOST_APP_DATA_DIR} ${HOST_MEDIA_DATA_DIR} ${HOST_AUTH_DATA_DIR} ${HOST_SPEECH_DATA_DIR} ${HOST_MESSAGE_DATA_DIR}"
    set_data_permissions "${HOST_APP_DATA_DIR}" "${HOST_MEDIA_DATA_DIR}" "${HOST_AUTH_DATA_DIR}" "${HOST_SPEECH_DATA_DIR}" "${HOST_MESSAGE_DATA_DIR}"
fi
secure_auth_keys

########################################
# Ensure secrets
########################################

ENV_FILE="${PROJECT_DIR}/.env"
APP_ENV_FILE="${PROJECT_DIR}/.env.app"
SEED_ENV_FILE="${PROJECT_DIR}/.env.seed"
MEDIA_ENV_FILE="${PROJECT_DIR}/.env.media"
AUTH_ENV_FILE="${PROJECT_DIR}/.env.auth"
SPEECH_ENV_FILE="${PROJECT_DIR}/.env.speech"
MESSAGE_ENV_FILE="${PROJECT_DIR}/.env.message"

# Real env files are provisioned from the authoritative examples on first run.
# Existing files are never overwritten, modified, merged, or migrated.
init_env_file_from_example "${SUBMODULE_DIR}/deploy/compose/.env.example" "$ENV_FILE"
init_env_file_from_example "${SUBMODULE_DIR}/deploy/compose/.env.app.example" "$APP_ENV_FILE"
init_env_file_from_example "${SUBMODULE_DIR}/deploy/compose/.env.seed.example" "$SEED_ENV_FILE"
init_env_file_from_example "${SUBMODULE_DIR}/deploy/compose/.env.media.example" "$MEDIA_ENV_FILE"
init_env_file_from_example "${SUBMODULE_DIR}/deploy/compose/.env.auth.example" "$AUTH_ENV_FILE"
init_env_file_from_example "${SUBMODULE_DIR}/deploy/compose/.env.speech.example" "$SPEECH_ENV_FILE"
init_env_file_from_example "${SUBMODULE_DIR}/deploy/compose/.env.message.example" "$MESSAGE_ENV_FILE"

ensure_env_secret "$ENV_FILE" MEDIA_API_TOKEN
ensure_env_secret "$ENV_FILE" AUTH_API_TOKEN
ensure_env_secret "$ENV_FILE" SPEECH_API_TOKEN
ensure_env_secret "$ENV_FILE" MESSAGE_API_TOKEN
ensure_env_secret "$ENV_FILE" MESSAGE_CONTENT_KEY
ensure_env_secret "$MESSAGE_ENV_FILE" MESSAGE_CURSOR_KEY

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
sync_template "deploy/compose/docker-compose.yml" "docker-compose.yml"
sync_template "deploy/compose/Caddyfile" "Caddyfile"
sync_template "templates/.dockerignore" ".dockerignore"

# Dockerfile selection is parent-owned. Preserve an existing symlink (to any
# toolkit template) or parent-owned regular file; create the default template
# only when no Dockerfile exists. --force never clobbers the selection.
DOCKERFILE_PATH="${PROJECT_DIR}/Dockerfile"
if [[ -e "$DOCKERFILE_PATH" || -L "$DOCKERFILE_PATH" ]]; then
    info "Preserving existing Dockerfile (parent-selected template symlink or custom file)."
else
    if [[ "$MODE" == "symlink" ]]; then
        ln -sfn "${SUBMODULE_REL}/templates/Dockerfile.ts" "$DOCKERFILE_PATH"
    else
        cp "${SUBMODULE_DIR}/templates/Dockerfile.ts" "$DOCKERFILE_PATH"
    fi
    success "Created default Dockerfile template: templates/Dockerfile.ts (select another template or provide your own Dockerfile; bootstrap preserves it)."
fi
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
