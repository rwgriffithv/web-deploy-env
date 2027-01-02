#!/usr/bin/env bash
#
# scripts/bootstrap.sh
#
# Stable bootstrap for a parent repository using the committed web-deploy-env
# submodule: selection validation, env-init, bounded .state/compose selection
# state, host data dirs, base images, and toolkit template links. Bootstrap
# owns stable configuration only; deploy.sh derives identity and reconciles the
# host backup timer.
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
# shellcheck source=lib/catalog.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/catalog.sh"
# shellcheck source=lib/data-dir.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/data-dir.sh"
# shellcheck source=lib/docker.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/docker.sh"
# shellcheck source=lib/base-images.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/base-images.sh"
# shellcheck source=lib/host-guard.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/host-guard.sh"
# shellcheck source=lib/backup-config.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/backup-config.sh"

PROJECT_DIR="$(project_root "${BASH_SOURCE[0]}")"
if [[ "$PROJECT_DIR" == "$SUBMODULE_DIR" || "$PROJECT_DIR" == "$SUBMODULE_DIR"/* ]]; then
    PROJECT_DIR="$(dirname -- "$SUBMODULE_DIR")"
fi
SUBMODULE_REL="${SUBMODULE_DIR#"${PROJECT_DIR}/"}"
CATALOG="${SUBMODULE_DIR}/deploy/service-catalog.json"
ENV_FILE="${PROJECT_DIR}/.env"

[[ -d "$PROJECT_DIR" ]] || fail "Cannot resolve the parent repository from '$SUBMODULE_DIR'."
pushd "$PROJECT_DIR" >/dev/null
trap 'popd >/dev/null 2>&1 || true' EXIT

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
            cat <<'EOF'
Usage: bootstrap.sh [options]

Options:
  --copy              Replace toolkit symlinks with project-owned copies
  --symlink           Symlink templates from the submodule (default)
  --force             Force refresh toolkit-owned templates / rebuild the
                      toolkit base images (never overwrites env files, data,
                      a differing parent docker-compose.yml/Caddyfile, or
                      Dockerfile)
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
# 1) Compose root template + selection validation (Compose lifecycle is K3s-unaware)
########################################

STARTER_ROOT="${SUBMODULE_DIR}/deploy/compose/docker-compose.yml"
ROOT_COMPOSE="${PROJECT_DIR}/docker-compose.yml"
compose_state_helper() {
    python3 "${SUBMODULE_DIR}/scripts/lib/compose_state.py" "$@"
}

write_toolkit_template() {
    local template="$1" target="$2" label="$3"
    if [[ "$MODE" == "symlink" ]]; then
        mkdir -p "$(dirname -- "$target")"
        ln -sfn "${SUBMODULE_REL}/deploy/compose/${template#"${SUBMODULE_DIR}"/deploy/compose/}" "$target" 2>/dev/null ||
            ln -sfn "$template" "$target"
    else
        cp -- "$template" "$target"
        success "Copied template: ${label}"
    fi
}

# Compose root copy predicate: symlink to starter or regular byte-identical to
# the current starter template is toolkit-owned; any differing regular root is
# parent-owned and preserved even with --force.
if [[ ! -e "$ROOT_COMPOSE" && ! -L "$ROOT_COMPOSE" ]]; then
    ln -sfn "${SUBMODULE_REL}/deploy/compose/docker-compose.yml" "$ROOT_COMPOSE"
    success "Created toolkit Compose root: docker-compose.yml"
else
    copy_rc=0
    compose_state_helper toolkit-copy "$STARTER_ROOT" "$ROOT_COMPOSE" || copy_rc=$?
    if (( copy_rc == 0 )); then
        if [[ -L "$ROOT_COMPOSE" ]]; then
            if [[ "$MODE" == "copy" ]]; then
                rm -f "$ROOT_COMPOSE"
                cp -- "$STARTER_ROOT" "$ROOT_COMPOSE"
                success "Copied toolkit-owned Compose root."
            else
                ln -sfn "${SUBMODULE_REL}/deploy/compose/docker-compose.yml" "$ROOT_COMPOSE"
            fi
        elif [[ "$FORCE_OVERWRITE" == true && "$MODE" == "symlink" ]]; then
            rm -f "$ROOT_COMPOSE"
            ln -sfn "${SUBMODULE_REL}/deploy/compose/docker-compose.yml" "$ROOT_COMPOSE"
            success "Refreshed toolkit-owned Compose root copy as symlink."
        elif [[ "$FORCE_OVERWRITE" == true && "$MODE" == "copy" ]]; then
            cp -- "$STARTER_ROOT" "$ROOT_COMPOSE"
        else
            info "Keeping existing toolkit-owned Compose root copy: docker-compose.yml"
        fi
    else
        info "Preserving parent-owned docker-compose.yml selection."
    fi
fi

# Parse/validate the parent Compose root selection before any env/data mutation.
mapfile -t SELECTED_OPTIONAL < <(compose_state_helper selected-optional "$PROJECT_DIR" "$SUBMODULE_DIR") ||
    fail "Compose root selection validation failed."
compose_state_helper validate-root "$PROJECT_DIR" "$SUBMODULE_DIR" ||
    fail "Compose root selection validation failed."

# Root Caddyfile predicate: toolkit-owned symlink/byte-equal is refreshed; a
# differing regular root fails named (move custom policy to Caddyfile.app).
SHARED_CADDYFILE="${SUBMODULE_DIR}/deploy/compose/Caddyfile"
ROOT_CADDYFILE="${PROJECT_DIR}/Caddyfile"
if [[ ! -e "$ROOT_CADDYFILE" && ! -L "$ROOT_CADDYFILE" ]]; then
    if [[ "$MODE" == "symlink" ]]; then
        ln -sfn "${SUBMODULE_REL}/deploy/compose/Caddyfile" "$ROOT_CADDYFILE"
    else
        cp -- "$SHARED_CADDYFILE" "$ROOT_CADDYFILE"
    fi
else
    copy_rc=0
    compose_state_helper toolkit-copy "$SHARED_CADDYFILE" "$ROOT_CADDYFILE" || copy_rc=$?
    if (( copy_rc == 0 )); then
        if [[ -L "$ROOT_CADDYFILE" ]]; then
            if [[ "$MODE" == "copy" ]]; then
                rm -f "$ROOT_CADDYFILE"
                cp -- "$SHARED_CADDYFILE" "$ROOT_CADDYFILE"
            else
                ln -sfn "${SUBMODULE_REL}/deploy/compose/Caddyfile" "$ROOT_CADDYFILE"
            fi
        elif [[ "$FORCE_OVERWRITE" == true && "$MODE" == "symlink" ]]; then
            rm -f "$ROOT_CADDYFILE"
            ln -sfn "${SUBMODULE_REL}/deploy/compose/Caddyfile" "$ROOT_CADDYFILE"
        elif [[ "$FORCE_OVERWRITE" == true && "$MODE" == "copy" ]]; then
            cp -- "$SHARED_CADDYFILE" "$ROOT_CADDYFILE"
        fi
    else
        fail "Project root Caddyfile differs from the shared toolkit Caddyfile. Project custom route policy belongs in parent-owned Caddyfile.app; restore/diff the root Caddyfile and rerun bootstrap."
    fi
fi

# Canonical k3s-values.yaml is the sole per-project K3s-support declaration.
# Bootstrap refreshes only a toolkit-owned starter symlink/copy; absence means
# Compose-only and differing regular files are parent-owned.
STARTER_VALUES="${SUBMODULE_DIR}/deploy/k3s/values/starter-values.yaml"
ROOT_VALUES="${PROJECT_DIR}/k3s-values.yaml"
if [[ -e "$ROOT_VALUES" || -L "$ROOT_VALUES" ]]; then
    copy_rc=0
    compose_state_helper toolkit-copy "$STARTER_VALUES" "$ROOT_VALUES" || copy_rc=$?
    if (( copy_rc == 0 )); then
        if [[ -L "$ROOT_VALUES" ]]; then
            if [[ "$MODE" == "copy" ]]; then
                rm -f "$ROOT_VALUES"
                cp -- "$STARTER_VALUES" "$ROOT_VALUES"
            else
                ln -sfn "${SUBMODULE_REL}/deploy/k3s/values/starter-values.yaml" "$ROOT_VALUES"
            fi
        elif [[ "$FORCE_OVERWRITE" == true && "$MODE" == "symlink" ]]; then
            rm -f "$ROOT_VALUES"
            ln -sfn "${SUBMODULE_REL}/deploy/k3s/values/starter-values.yaml" "$ROOT_VALUES"
        elif [[ "$FORCE_OVERWRITE" == true && "$MODE" == "copy" ]]; then
            cp -- "$STARTER_VALUES" "$ROOT_VALUES"
        fi
    fi
fi

# Load .env without overriding values already set in the shell.
load_env "$ENV_FILE"

########################################
# 2) Stable env-init + backup policy validation
########################################

if ! backup_config_env_validate "$ENV_FILE"; then
    fail "Invalid backup configuration syntax in .env."
fi
if ! backup_config_init; then
    fail "Invalid backup configuration in .env."
fi

init_deployment_env_files "${SUBMODULE_DIR}" "${PROJECT_DIR}" "${SELECTED_OPTIONAL[@]}"

########################################
# 3) Render bounded .state/compose selection state (stamp last)
########################################

compose_state_helper render "$PROJECT_DIR" "$SUBMODULE_DIR" ||
    fail "Could not render .state/compose selection state."

########################################
# 4) Active host data directories from catalog storage metadata
########################################

validate_or_fail() {
    local name="$1" value="$2"
    validate_data_dir "$value" "$PROJECT_DIR" "$name"
}

while IFS= read -r storage_entry; do
    [[ -n "$storage_entry" ]] || continue
    storage_kind="$(python3 -c 'import json,sys; print(json.loads(sys.argv[1]).get("kind",""))' "$storage_entry")"
    host_env="$(python3 -c 'import json,sys; print(json.loads(sys.argv[1]).get("hostEnv",""))' "$storage_entry")"
    default_dir="$(python3 -c 'import json,sys; print(json.loads(sys.argv[1]).get("default",""))' "$storage_entry")"
    storage_mode="$(python3 -c 'import json,sys; print(json.loads(sys.argv[1]).get("mode",""))' "$storage_entry")"
    raw_dir="${!host_env:-$default_dir}"
    if ! resolved_dir="$(validate_or_fail "$host_env" "$raw_dir")"; then
        fail "Refusing to use ${host_env} as a data directory."
    fi
    printf -v "$host_env" '%s' "$resolved_dir"
    # shellcheck disable=SC2163 # $host_env holds the variable name to export
    export "$host_env"
    case "$storage_kind" in
        postgres)
            mkdir -p "$resolved_dir"
            if chown 1000:1000 "$resolved_dir" 2>/dev/null; then
                chmod 700 "$resolved_dir"
            elif [[ -O "$resolved_dir" ]]; then
                chmod 700 "$resolved_dir"
                warn "Could not chown ${resolved_dir} to 1000:1000."
                warn "Run: sudo chown 1000:1000 ${resolved_dir}"
            else
                fail "PostgreSQL data directory '${resolved_dir}' exists but is not owned by the current host user or 1000:1000. This release runs PostgreSQL as 1000:1000 so the data directory stays host-user-owned; remove the old incompatible directory and rerun bootstrap."
            fi
            ;;
        auth-keys)
            mkdir -p "$resolved_dir"
            if chown -R 1000:1000 "$resolved_dir" 2>/dev/null; then :; else
                warn "Could not chown ${resolved_dir} to 1000:1000."
                warn "Run: sudo chown -R 1000:1000 ${resolved_dir}"
            fi
            chmod 700 "$resolved_dir"
            umask 077
            : >>"${resolved_dir}/.key-ops.lock"
            chmod 600 "${resolved_dir}/.key-ops.lock"
            umask 022
            find "$resolved_dir" -maxdepth 1 -type f -exec chmod 600 {} +
            ;;
        media)
            mkdir -p "${resolved_dir}/data" "${resolved_dir}/tmp"
            if chown -R 1000:1000 "$resolved_dir" 2>/dev/null; then :; else
                warn "Could not chown ${resolved_dir} to 1000:1000."
                warn "Run: sudo chown -R 1000:1000 ${resolved_dir}"
            fi
            find "$resolved_dir" -type d -exec chmod "${storage_mode:-770}" {} +
            find "$resolved_dir" -type f -exec chmod 660 {} +
            ;;
        *)
            fail "Unsupported catalog storage kind '${storage_kind}' for ${host_env}."
            ;;
    esac
done < <(catalog_storage_active "$CATALOG" "${SELECTED_OPTIONAL[@]}")

########################################
# 5) Build toolkit base images
########################################

IMAGE_REGISTRY="${IMAGE_REGISTRY:-local}"
build_toolkit_base_images "${SUBMODULE_DIR}" "${IMAGE_REGISTRY}"

########################################
# 6) Sync remaining infrastructure templates and utility script links
########################################

sync_template() {
    local source="$1" target="$2"
    local target_path="${PROJECT_DIR}/${target}"
    if [[ "$MODE" == "symlink" ]]; then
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
sync_template "templates/.dockerignore" ".dockerignore"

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

info "Linking utility scripts..."
for script in deploy backup restore down; do
    target_path="${PROJECT_DIR}/${script}.sh"
    if [[ -e "$target_path" && ! -L "$target_path" ]]; then
        if [[ "$FORCE_OVERWRITE" == true ]]; then
            rm -rf "$target_path"
        else
            warn "Skipping ${script}.sh (project-owned file exists, use --force to replace it with a symlink)."
            continue
        fi
    fi
    ln -sfn "${SUBMODULE_REL}/scripts/${script}.sh" "$target_path"
done
success "Utility scripts linked."

########################################
# Final Summary
########################################

echo -e "\n----------------------------------------"
success "Bootstrap complete."
echo "  Next steps:"
echo "   1. Create a Cloudflare tunnel and set DOMAIN + TUNNEL_TOKEN in .env"
echo "   2. Run ./deploy.sh to derive identity, build and start"
echo "      Use ./deploy.sh --skip-build to restart with existing images"
echo "   3. Run ./down.sh to stop all services"
