#!/usr/bin/env bash
#
# scripts/validators/deploy-contract.sh
#
# Thin project/CI deployment-contract orchestrator: always runs the mandatory
# Compose baseline check, and runs K3s parity only when the project declares
# K3s support via the canonical <project-root>/k3s-values.yaml file/symlink.
# Compose-only projects never invoke Helm/yq/K3s parity.
set -euo pipefail

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
ROOT="${DEPLOY_CONTRACT_ROOT:-$(cd -- "${SCRIPT_DIR}/../.." && pwd)}"
PROJECT_DIR="${DEPLOY_CONTRACT_PROJECT_DIR:-$(dirname -- "$ROOT")}"

usage() {
    cat <<'USAGE'
Usage: deploy-contract.sh [options]

Options:
  --root DIR           web-deploy-env root (default DEPLOY_CONTRACT_ROOT or script parent)
  --project-dir DIR    deployment project root (default parent of --root)
  -h, --help           Show this help and exit
USAGE
}

while [[ $# -gt 0 ]]; do
    case "$1" in
        --root) [[ $# -ge 2 ]] || { printf 'deploy-contract: --root requires a path\n' >&2; exit 2; }; ROOT="$2"; shift ;;
        --project-dir) [[ $# -ge 2 ]] || { printf 'deploy-contract: --project-dir requires a path\n' >&2; exit 2; }; PROJECT_DIR="$2"; shift ;;
        -h|--help) usage; exit 0 ;;
        *) printf 'deploy-contract: unknown option: %s\n' "$1" >&2; exit 2 ;;
    esac
    shift
done

ROOT="$(cd -- "$ROOT" && pwd)"
PROJECT_DIR="$(cd -- "$PROJECT_DIR" && pwd)"

bash "${ROOT}/scripts/validators/compose-deploy.sh" --root "$ROOT" --project-dir "$PROJECT_DIR"
if [[ -e "${PROJECT_DIR}/k3s-values.yaml" || -L "${PROJECT_DIR}/k3s-values.yaml" ]]; then
    bash "${ROOT}/scripts/validators/k3s-parity.sh" --root "$ROOT" --project-dir "$PROJECT_DIR"
else
    printf 'deploy-contract: OK (Compose-only; no canonical k3s-values.yaml declaration)\n'
fi
