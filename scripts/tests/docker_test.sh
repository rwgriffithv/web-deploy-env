#!/usr/bin/env bash
#
# Regression tests for scripts/lib/docker.sh's Compose-image extraction and
# image-build policy.
#
# No Docker daemon is needed; the helpers read a Compose file and call a stubbed
# Docker command.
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

# The helper logs through logging.sh in production; keep the test focused.
info() { :; }
success() { :; }

compose_file="${tmp_dir}/docker-compose.yml"
cat >"$compose_file" <<'YAML'
services:
  caddy:
    image: caddy:2.11.9-alpine
  tunnel:
    image: "cloudflare/cloudflared:2026.12.2"
  local:
    image: 'local/app:latest'
  built:
    image: ${IMAGE_REGISTRY:-local}/${DEPLOYMENT_NAME}-app:latest
  duplicate:
    image: caddy:2.11.9-alpine
YAML

expected=$'caddy:2.11.9-alpine\ncloudflare/cloudflared:2026.12.2\nlocal/app:latest'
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

# image_exists and build_image_if_needed are side-effect-free predicates apart
# from the build call; stub Docker to prove the branches without a daemon.
docker_calls=()
docker() {
    docker_calls+=("$*")
    if [[ "$1" == "image" && "$2" == "inspect" ]]; then
        [[ "$3" == "present:latest" ]]
        return
    fi
    [[ "$1" == "build" ]]
}

image_exists "present:latest" || fail_test "image_exists should find an existing image"
if image_exists "missing:latest"; then
    fail_test "image_exists should report a missing image"
fi

# An existing image is reused unless --force is passed.
export FORCE_OVERWRITE=false
docker_calls=()
build_image_if_needed "test image" "present:latest" "Dockerfile.test" "."
[[ ${#docker_calls[@]} -eq 1 ]] ||
    fail_test "an existing image should not be rebuilt: ${docker_calls[*]}"
[[ "${docker_calls[0]}" == "image inspect present:latest" ]] ||
    fail_test "unexpected existing-image calls: ${docker_calls[*]}"

# --force rebuilds an existing image and forwards the extra build arguments.
export FORCE_OVERWRITE=true
docker_calls=()
build_image_if_needed "test image" "present:latest" "Dockerfile.test" "." \
    --build-arg TEST=1
[[ ${#docker_calls[@]} -eq 1 ]] ||
    fail_test "a forced image should be rebuilt once: ${docker_calls[*]}"
[[ "${docker_calls[0]}" == "build -t present:latest --build-arg TEST=1 -f Dockerfile.test ." ]] ||
    fail_test "unexpected forced build call: ${docker_calls[0]}"

# A missing image is built without --force.
export FORCE_OVERWRITE=false
docker_calls=()
build_image_if_needed "test image" "missing:latest" "Dockerfile.test" "."
[[ ${#docker_calls[@]} -eq 2 ]] ||
    fail_test "a missing image should be built: ${docker_calls[*]}"
[[ "${docker_calls[1]}" == "build -t missing:latest -f Dockerfile.test ." ]] ||
    fail_test "unexpected missing-image build call: ${docker_calls[1]}"

# dockerfile_arg_default reads an ARG default and fails when absent.
dockerfile="${tmp_dir}/Dockerfile.test"
cat >"$dockerfile" <<'DOCKER'
ARG IMAGE_REGISTRY=local
ARG CADDY_IMAGE=caddy:2.11.9-alpine
ARG EMPTY=
DOCKER
[[ "$(dockerfile_arg_default "$dockerfile" CADDY_IMAGE)" == "caddy:2.11.9-alpine" ]] ||
    fail_test "dockerfile_arg_default should read CADDY_IMAGE"
if dockerfile_arg_default "$dockerfile" MISSING >/dev/null 2>&1; then
    fail_test "dockerfile_arg_default should fail for a missing ARG"
fi
if dockerfile_arg_default "${tmp_dir}/missing.Dockerfile" CADDY_IMAGE >/dev/null 2>&1; then
    fail_test "dockerfile_arg_default should fail for a missing file"
fi

printf 'docker tests passed\n'
