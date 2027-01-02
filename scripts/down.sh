#!/usr/bin/env bash
#
# scripts/down.sh
#
# Tears down the deployment started by deploy.sh in this project directory.
# Counterpart to deploy.sh — stops containers and cleans up.
#
set -euo pipefail

# Resolve the real script directory so the committed helper is found when this
# script is invoked through the root symlink created by bootstrap.sh.
SCRIPT_DIR="$(cd -- "$(dirname -- "$(readlink -f "${BASH_SOURCE[0]}")")" && pwd)"
# Committed helper libraries; ShellCheck runs with -x to follow sourced files.
# shellcheck source=lib/logging.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/logging.sh"
# shellcheck source=lib/project-root.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/project-root.sh"
# shellcheck source=lib/env.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/env.sh"
# shellcheck source=lib/deployment-name.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/deployment-name.sh"
# shellcheck source=lib/docker.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/docker.sh"
# shellcheck source=lib/host-guard.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/host-guard.sh"

# Anchor relative paths (.env, data/, backups/) to the parent project root even
# when this script is invoked through a symlink or from another directory.
PROJECT_DIR="$(project_root "${BASH_SOURCE[0]}")"
pushd "$PROJECT_DIR" >/dev/null
trap 'popd >/dev/null 2>&1 || true' EXIT

# Load .env without overriding values already set in the shell (deploy.sh
# writes DEPLOYMENT_NAME there).
load_env .env

usage() {
    cat <<EOF
Usage: down.sh

Stops the deployment in this project directory. Takes no arguments.
EOF
}

while [[ $# -gt 0 ]]; do
    case "$1" in
        -h|--help)
            usage
            exit 0
            ;;
        *)
            fail "This script takes no arguments."
            ;;
    esac
done

########################################
# Host guard
########################################

require_host "Teardown"

########################################
# Deployment Identity
########################################

# deploy.sh writes this to .env, so teardown targets the same project from any
# host shell. On a fresh checkout (or a lost .env) derive it deterministically
# from the project directory and DOMAIN, exactly like deploy.sh does.
if [[ -z "${DEPLOYMENT_NAME:-}" ]]; then
    deployment_domain_require "${DOMAIN:-}" ||
        fail "DEPLOYMENT_NAME is not set and DOMAIN is missing; cannot identify the deployment. Set DOMAIN in .env (or run ./deploy.sh once)."
    down_basename="$(deployment_project_basename "$PROJECT_DIR")" ||
        fail "Unable to resolve the physical project directory basename."
    DEPLOYMENT_NAME="$(deployment_name "$down_basename" "$DOMAIN")" \
        || fail "Unable to derive DEPLOYMENT_NAME (sha256sum is required)."
fi
export DEPLOYMENT_NAME

########################################
# Compose Command
########################################

COMPOSE_FILE="${PROJECT_DIR}/docker-compose.yml"
ENV_FILE="${PROJECT_DIR}/.env"
[[ -f "$COMPOSE_FILE" ]] || fail "Missing ${COMPOSE_FILE}. Run ./web-deploy-env/scripts/bootstrap.sh first."

require_docker
require_compose

# Teardown must still work when the env file was lost but DEPLOYMENT_NAME is
# exported. The project, file, and directory remain pinned; only the env file
# is conditional.
compose_cmd=(
    docker compose
    -p "$DEPLOYMENT_NAME"
    -f "$COMPOSE_FILE"
    --project-directory "$PROJECT_DIR"
)
if [[ -f "$ENV_FILE" ]]; then
    compose_cmd+=(--env-file "$ENV_FILE")
fi
info "Using: ${compose_cmd[*]}"

########################################
# Stop Services
########################################

info "Stopping deployment ${DEPLOYMENT_NAME}..."
"${compose_cmd[@]}" down
success "Services stopped."

########################################
# Final Summary
########################################

echo -e "\n----------------------------------------"
success "Teardown complete."
info "Deployment ${DEPLOYMENT_NAME} stopped. Data directories and backups are untouched."
info "To restart, run ./deploy.sh"
