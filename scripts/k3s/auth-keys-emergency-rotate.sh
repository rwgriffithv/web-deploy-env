#!/usr/bin/env bash
# scripts/k3s/auth-keys-emergency-rotate.sh - K3s emergency-rotate maintenance-window operation.
set -euo pipefail
umask 077

SCRIPT_DIR="$(cd -- "$(dirname -- "$(readlink -f "${BASH_SOURCE[0]}")")" && pwd)"
# shellcheck disable=SC2034
SUBMODULE_DIR="$(cd -- "${SCRIPT_DIR}/../.." && pwd)"
# shellcheck source=lib/logging.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/logging.sh"
# shellcheck source=lib/project-root.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/project-root.sh"
# shellcheck source=lib/env.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/env.sh"
# shellcheck source=lib/host-guard.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/host-guard.sh"
# shellcheck source=lib/k3s-config.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/k3s-config.sh"
# shellcheck source=lib/k3s-runtime.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/k3s-runtime.sh"
# shellcheck source=lib/k3s-idempotency.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/k3s-idempotency.sh"
# shellcheck source=lib/k3s-ops.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/k3s-ops.sh"
# shellcheck source=lib/key-ops.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/key-ops.sh"
# shellcheck source=lib/k3s-auth-key-script.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/k3s-auth-key-script.sh"

VALUES_ARG=""
while [[ $# -gt 0 ]]; do
    case "$1" in
        --values)
            [[ $# -ge 2 ]] || fail "--values requires a file path."
            VALUES_ARG="$2"
            shift
            ;;
        -h|--help)
            printf 'Usage: %s [--values FILE]\n' "$(basename "$0")"
            exit 0
            ;;
        *) fail "Unknown argument: $1" ;;
    esac
    shift
done
k3s_runtime_init "$VALUES_ARG"
k3s_auth_key_run_operation "emergency-rotate" "emergency-rotate" "true" "true"
