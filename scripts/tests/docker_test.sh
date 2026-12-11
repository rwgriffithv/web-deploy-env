#!/usr/bin/env bash
#
# Regression tests for scripts/lib/docker.sh's Compose-image extraction.
#
# No Docker is needed; the helper only reads a Compose file.
#
set -euo pipefail

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=../lib/docker.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/../lib/docker.sh"

tmp_dir="$(mktemp -d)"
trap 'rm -rf "$tmp_dir"' EXIT

fail_test() {
    printf 'FAIL: %s\n' "$*" >&2
    exit 1
}

compose_file="${tmp_dir}/docker-compose.yml"
cat >"$compose_file" <<'YAML'
services:
  caddy:
    image: caddy:2.11.9-alpine
  tunnel:
    image: "cloudflare/cloudflared:2026.12.0"
  local:
    image: 'local/app:latest'
  built:
    image: ${IMAGE_REGISTRY:-local}/${DEPLOYMENT_NAME}-app:latest
  duplicate:
    image: caddy:2.11.9-alpine
YAML

expected=$'caddy:2.11.9-alpine\ncloudflare/cloudflared:2026.12.0\nlocal/app:latest'
actual="$(compose_literal_images "$compose_file")"
[[ "$actual" == "$expected" ]] ||
    fail_test "unexpected literal images: ${actual}"

# Only interpolated images means no output, not an error.
cat >"$compose_file" <<'YAML'
services:
  app:
    image: ${IMAGE_REGISTRY:-local}/${DEPLOYMENT_NAME}-app:latest
YAML
[[ -z "$(compose_literal_images "$compose_file")" ]] ||
    fail_test "interpolated images should be skipped"

# A missing file is a failure, not empty output.
if compose_literal_images "${tmp_dir}/missing.yml" >/dev/null 2>&1; then
    fail_test "a missing Compose file should fail"
fi

# image_exists is a side-effect-free predicate; stub Docker to prove both
# branches without needing a daemon.
docker() {
    [[ "$1" == "image" && "$2" == "inspect" && "$3" == "present:latest" ]]
}
image_exists "present:latest" || fail_test "image_exists should find an existing image"
if image_exists "missing:latest"; then
    fail_test "image_exists should report a missing image"
fi

printf 'docker tests passed\n'
