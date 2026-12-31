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
# Committed helper libraries; ShellCheck runs with -x to follow sourced files.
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
# shellcheck source=lib/deployment-name.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/deployment-name.sh"
# shellcheck source=lib/host-timer.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/host-timer.sh"
# shellcheck source=lib/backup-config.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/backup-config.sh"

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

HOST_POSTGRES_DATA_DIR="${HOST_POSTGRES_DATA_DIR:-./data/postgres}"
HOST_MEDIA_DATA_DIR="${HOST_MEDIA_DATA_DIR:-./data/media}"
HOST_AUTH_KEY_DIR="${HOST_AUTH_KEY_DIR:-./data/auth-keys}"

# Keep host paths inside the operator's own account. The validator explains the
# small, user-scoped rule; it is not a system-directory blocklist.
validate_or_fail() {
    local name="$1" value="$2"
    validate_data_dir "$value" "$PROJECT_DIR" "$name"
}
if ! HOST_POSTGRES_DATA_DIR="$(validate_or_fail HOST_POSTGRES_DATA_DIR "$HOST_POSTGRES_DATA_DIR")"; then
    fail "Refusing to use HOST_POSTGRES_DATA_DIR as a data directory."
fi
if ! HOST_MEDIA_DATA_DIR="$(validate_or_fail HOST_MEDIA_DATA_DIR "$HOST_MEDIA_DATA_DIR")"; then
    fail "Refusing to use HOST_MEDIA_DATA_DIR as a data directory."
fi
if ! HOST_AUTH_KEY_DIR="$(validate_or_fail HOST_AUTH_KEY_DIR "$HOST_AUTH_KEY_DIR")"; then
    fail "Refusing to use HOST_AUTH_KEY_DIR as a key directory."
fi

# Shared media filesystem: durable data/ and ephemeral tmp/ (including tus)
# are siblings under one host root. Scratch is not wiped on deployment.
mkdir -p "${HOST_MEDIA_DATA_DIR}/data" "${HOST_MEDIA_DATA_DIR}/tmp/tus"
mkdir -p "${HOST_AUTH_KEY_DIR}" "${HOST_POSTGRES_DATA_DIR}"

set_data_permissions() {
    local dir
    for dir in "$@"; do
        find "$dir" -type d -exec chmod 770 {} +
        find "$dir" -type f -exec chmod 660 {} +
    done
}

if chown -R 1000:1000 "${HOST_MEDIA_DATA_DIR}" "${HOST_AUTH_KEY_DIR}" 2>/dev/null; then
    set_data_permissions "${HOST_MEDIA_DATA_DIR}"
else
    warn "Could not chown ${HOST_MEDIA_DATA_DIR} and ${HOST_AUTH_KEY_DIR} to 1000:1000."
    warn "Run: sudo chown -R 1000:1000 ${HOST_MEDIA_DATA_DIR} ${HOST_AUTH_KEY_DIR}"
    set_data_permissions "${HOST_MEDIA_DATA_DIR}"
fi
# Signing keys are stricter than ordinary media data: 0700 directory; key
# files are 0600 and checked by the auth runtime/CLI.
chmod 700 "${HOST_AUTH_KEY_DIR}"
umask 077
: >>"${HOST_AUTH_KEY_DIR}/.key-ops.lock"
chmod 600 "${HOST_AUTH_KEY_DIR}/.key-ops.lock"
umask 022
find "${HOST_AUTH_KEY_DIR}" -maxdepth 1 -type f -exec chmod 600 {} +
# PostgreSQL's official image runs its entrypoint as root and manages the
# bind-mount ownership (UID/GID 999 on Debian) on first boot. The host user
# cannot chown to that UID, and after the first boot the directory is no
# longer host-owned; keep it private only while the host user owns it.
if [[ -O "${HOST_POSTGRES_DATA_DIR}" ]]; then
    chmod 700 "${HOST_POSTGRES_DATA_DIR}"
fi

# Validate deployment backup configuration early (single owner: backup-config).
if ! backup_config_init; then
    fail "Invalid backup configuration in .env."
fi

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

ensure_env_secret "$ENV_FILE" POSTGRES_PASSWORD
ensure_env_secret "$ENV_FILE" AUTH_DB_PASSWORD
ensure_env_secret "$ENV_FILE" MEDIA_DB_PASSWORD
ensure_env_secret "$ENV_FILE" MESSAGE_DB_PASSWORD
ensure_env_secret "$ENV_FILE" SPEECH_DB_PASSWORD
ensure_env_secret "$ENV_FILE" APP_DB_PASSWORD

# Generate per-service PostgreSQL DSNs when missing. Existing non-empty DSNs
# (potentially operator-tuned TLS parameters) are never overwritten.
ensure_db_dsn() {
    local key="$1" role="$2" db="$3" password_key="$4" password current
    current="$(env_value "$ENV_FILE" "$key" || true)"
    [[ -n "$current" ]] && return 0
    password="$(env_value "$ENV_FILE" "$password_key" || true)"
    [[ -n "$password" ]] || fail "${password_key} is required to build ${key}."
    persist_env_value "$ENV_FILE" "$key" "postgres://${role}:${password}@postgres:5432/${db}?sslmode=disable"
    info "Generated ${key} in .env."
}
ensure_db_dsn AUTH_DATABASE_URL auth_app auth AUTH_DB_PASSWORD
ensure_db_dsn MEDIA_DATABASE_URL media_app media MEDIA_DB_PASSWORD
ensure_db_dsn MESSAGE_DATABASE_URL message_app message MESSAGE_DB_PASSWORD
ensure_db_dsn SPEECH_DATABASE_URL speech_app speech SPEECH_DB_PASSWORD
ensure_db_dsn APP_DATABASE_URL app_app app APP_DB_PASSWORD

ensure_env_secret "$ENV_FILE" MEDIA_API_TOKEN
ensure_env_secret "$ENV_FILE" AUTH_API_TOKEN
ensure_env_secret "$ENV_FILE" SPEECH_API_TOKEN
ensure_env_secret "$ENV_FILE" MESSAGE_API_TOKEN
ensure_env_secret "$ENV_FILE" MESSAGE_CONTENT_KEY
ensure_env_secret "$MESSAGE_ENV_FILE" MESSAGE_CURSOR_KEY

for var in DOMAIN TUNNEL_TOKEN AUTH_KEY_ARCHIVE_RECIPIENT; do
    # Use the same parser as the services: `VAR= # comment` is unset.
    if ! env_value "$ENV_FILE" "$var" >/dev/null 2>&1; then
        warn "${var} is not set in .env (required before deploying/backing up)."
    fi
done

# Install/remove the host backup timer when systemd unit access is available.
# setup-host.sh installs it on hosts it prepares; bootstrap/deploy re-assert
# the rendered timer after configuration exists.
if [[ -w "$(host_timer_unit_dir)" || -n "${WEB_DEPLOY_SYSTEMD_DIR:-}" || -n "${SYSTEMCTL_BIN:-}" ]]; then
    if timer_domain="$(env_value "$ENV_FILE" DOMAIN)"; then
        timer_deployment="$(deployment_name "$(basename "$PROJECT_DIR")" "$timer_domain")"
        if ! install_host_backup_timer "web-deploy-backup-${timer_deployment}" "${SUBMODULE_DIR}/scripts/backup.sh"; then
            fail "Could not render/install the host backup timer."
        fi
    else
        warn "DOMAIN is not set; host backup timer installation deferred until deploy.sh."
    fi
else
    warn "Host backup timer install skipped (run setup-host.sh as root or set WEB_DEPLOY_SYSTEMD_DIR)."
fi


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
for script in deploy backup restore down setup-host; do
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
