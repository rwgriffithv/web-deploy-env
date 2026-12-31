#!/usr/bin/env bash
# scripts/auth-keys-provision.sh - Compose provision maintenance-window operation.
set -euo pipefail
umask 077

SCRIPT_DIR="$(cd -- "$(dirname -- "$(readlink -f "${BASH_SOURCE[0]}")")" && pwd)"
SUBMODULE_DIR="$(cd -- "${SCRIPT_DIR}/.." && pwd)"
export SUBMODULE_DIR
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
# shellcheck source=lib/services.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/services.sh"
# shellcheck source=lib/key-ops.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/key-ops.sh"
# shellcheck source=lib/auth-key-script.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/auth-key-script.sh"

auth_key_script_parse_args "provision" "$@"
require_host "Auth key provision"
auth_key_script_init
auth_key_run_operation "provision" "provision" "false" "false"
