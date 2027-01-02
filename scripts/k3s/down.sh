#!/usr/bin/env bash
#
# scripts/k3s/down.sh
#
# Stops the K3s workload releases for this project (app and platform). Data
# PVC/PV objects, the PGO PostgresCluster, host key material, backups, and the
# namespace are retained.
#
set -euo pipefail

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

usage() {
    cat <<'EOF'
Usage: k3s/down.sh [--values FILE]

Removes the app and platform Helm releases (workloads/config). PostgreSQL,
retained PVCs/PVs, media/auth-key data, and backups are untouched.
EOF
}

VALUES_ARG=""
while [[ $# -gt 0 ]]; do
    case "$1" in
        --values)
            [[ $# -ge 2 ]] || fail "--values requires a file path."
            VALUES_ARG="$2"
            shift
            ;;
        -h|--help) usage; exit 0 ;;
        *) fail "Unknown argument: $1" ;;
    esac
    shift
done

k3s_runtime_init "$VALUES_ARG"
k3s_ops_require_values
k3s_ops_require_cluster_tools
require_host "K3s teardown"

k3s_ops_verify_namespace ||
    fail "Refusing to uninstall releases: namespace ${NAMESPACE} is missing or its identity markers do not match this deployment."
k3s_ops_verify_bootstrap_prereqs || true

for release in app platform; do
    if "$HELM_BIN" status "$release" --namespace "$NAMESPACE" >/dev/null 2>&1; then
        info "Uninstalling Helm release ${release}..."
        "$HELM_BIN" uninstall "$release" --namespace "$NAMESPACE" --wait >/dev/null ||
            fail "Failed to uninstall ${release}."
    else
        info "Helm release ${release} is not installed."
    fi
done

success "K3s workload releases stopped."
info "PostgreSQL, retained storage, auth keys, backups, and the host backup timer are untouched."
info "To stop scheduled backups, set BACKUP_PERIOD=off in .env and run k3s/deploy.sh before/while stopping workloads."
