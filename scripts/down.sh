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
# Committed helper; CI runs plain shellcheck without -x.
# shellcheck source=lib/project-root.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/project-root.sh"
# shellcheck source=lib/env.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/env.sh"
# shellcheck source=lib/deployment-name.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/deployment-name.sh"

# Anchor relative paths (.env, data/, backups/) to the parent project root even
# when this script is invoked through a symlink or from another directory.
PROJECT_DIR="$(project_root "${BASH_SOURCE[0]}")"
pushd "$PROJECT_DIR" >/dev/null
trap 'popd >/dev/null 2>&1 || true' EXIT

# Load .env without overriding values already set in the shell (deploy.sh
# writes DEPLOYMENT_NAME there).
load_env .env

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
# Deployment Identity
########################################

# deploy.sh writes this to .env, so teardown targets the same project from any
# host shell. On a fresh checkout (or a lost .env) derive it deterministically
# from the project directory and DOMAIN, exactly like deploy.sh does.
if [[ -z "${DEPLOYMENT_NAME:-}" ]]; then
    down_domain="$(env_value .env DOMAIN || true)"
    [[ -n "$down_domain" ]] || fail "DEPLOYMENT_NAME is not set and DOMAIN is missing; cannot identify the deployment. Set DOMAIN in .env (or run ./deploy.sh once)."
    DEPLOYMENT_NAME="$(deployment_name "$(basename "$PROJECT_DIR")" "$down_domain")" \
        || fail "Unable to derive DEPLOYMENT_NAME (sha256sum is required)."
fi
export DEPLOYMENT_NAME
export COMPOSE_PROJECT_NAME="$DEPLOYMENT_NAME"

########################################
# Devcontainer guard
########################################

if [[ -n "${REMOTE_CONTAINERS:-}" ]] || [[ -n "${CODESPACES:-}" ]]; then
    fail "Devcontainer environment detected. Must run on host."
fi

########################################
# Compose Command Detection
########################################

command -v docker >/dev/null 2>&1 || fail "Docker not found. Please install Docker."
docker info >/dev/null 2>&1 || fail "Docker daemon is not reachable."
if ! docker compose version >/dev/null 2>&1; then
    fail "Docker Compose v2 plugin not found. Install the 'docker compose' plugin."
fi
compose_cmd=(docker compose)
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
