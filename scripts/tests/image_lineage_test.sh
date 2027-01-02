#!/usr/bin/env bash
# shellcheck disable=SC2016,SC2317
#
# Source-mutation coverage for image-lineage ownership/checking:
# - Node/Go/Debian runtime owners and ts-build/go-build/dev-base lineage;
# - portable Node/Go/dev tooling ownership and pins (yq/Helm/Docker CLI/Compose);
# - template/service/ops-tools consumers and production builders never using dev-base;
# - service-catalog external refs and derived Compose/Helm/template literals;
# - production-only K3s base build order plus host --force support;
# - CI tool pins and build order;
# - optional parent and agent/remote-dev derived declarations.
#
# No Docker daemon or Helm install is needed; the checker reads source files
# and the base-image helper runs against a stubbed builder.
#
set -euo pipefail

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd -- "${SCRIPT_DIR}/../.." && pwd)"
CHECKER="${ROOT}/scripts/validators/image-lineage.sh"

tmp_dir="$(mktemp -d)"
trap 'rm -rf "$tmp_dir"' EXIT

fail_test() {
    printf 'FAIL: %s\n' "$*" >&2
    exit 1
}

replace_once() {
    local file="$1" old="$2" new="$3"
    python3 - "$file" "$old" "$new" <<'PY'
import sys
from pathlib import Path

path = Path(sys.argv[1])
old = sys.argv[2]
new = sys.argv[3]
text = path.read_text()
if old not in text:
    raise SystemExit(f"replace_once: pattern not found in {path}: {old!r}")
path.write_text(text.replace(old, new, 1))
PY
}

arg_value() {
    sed -nE "s/^ARG $2=([^[:space:]]+).*$/\\1/p" "$1" | head -n 1
}

node_version="$(arg_value "${ROOT}/docker/Dockerfile.ts-base" NODE_VERSION)"
go_version="$(arg_value "${ROOT}/docker/Dockerfile.go-build" GO_VERSION)"
yq_version="$(arg_value "${ROOT}/docker/Dockerfile.dev-base" YQ_VERSION)"
helm_version="$(arg_value "${ROOT}/docker/Dockerfile.dev-base" HELM_VERSION)"
docker_cli_version="$(arg_value "${ROOT}/docker/Dockerfile.dev-base" DOCKER_CLI_VERSION)"
docker_compose_version="$(arg_value "${ROOT}/docker/Dockerfile.dev-base" DOCKER_COMPOSE_VERSION)"
[[ -n "$node_version" && -n "$go_version" && -n "$yq_version" && -n "$helm_version" && -n "$docker_cli_version" && -n "$docker_compose_version" ]] ||
    fail_test "could not read owner versions from Dockerfiles"
node_major="${node_version%%.*}"
next_node_major=$((node_major + 1))

base_dir="${tmp_dir}/base"
build_fixture() {
    local dir="$1"
    local wde="${dir}/web-deploy-env"
    mkdir -p \
        "${wde}/docker" \
        "${wde}/templates" \
        "${wde}/deploy/compose" \
        "${wde}/deploy/k3s/charts/templates" \
        "${wde}/.github/workflows" \
        "${wde}/scripts/lib" \
        "${wde}/scripts/k3s" \
        "${wde}/services/media-server" \
        "${wde}/services/speech-server" \
        "${dir}/parent/server" \
        "${dir}/parent/.github/workflows" \
        "${dir}/agent/.devcontainer/base" \
        "${dir}/agent/remote-dev"

    cp "${ROOT}/docker/Dockerfile.ts-base" \
        "${ROOT}/docker/Dockerfile.ts-build" \
        "${ROOT}/docker/Dockerfile.go-build" \
        "${ROOT}/docker/Dockerfile.go-base" \
        "${ROOT}/docker/Dockerfile.dev-base" \
        "${ROOT}/docker/Dockerfile.ops-tools" \
        "${ROOT}/docker/Dockerfile.go-service" \
        "${wde}/docker/"
    cp "${ROOT}/templates/Dockerfile.vite-go" \
        "${ROOT}/templates/Dockerfile.ts" \
        "${wde}/templates/"
    cp "${ROOT}/services/media-server/Dockerfile" "${wde}/services/media-server/Dockerfile"
    cp "${ROOT}/services/speech-server/Dockerfile" "${wde}/services/speech-server/Dockerfile"
    cp "${ROOT}/scripts/bootstrap.sh" \
        "${ROOT}/scripts/setup-host.sh" \
        "${wde}/scripts/"
    cp "${ROOT}/scripts/k3s/bootstrap.sh" \
        "${ROOT}/scripts/k3s/deploy.sh" \
        "${wde}/scripts/k3s/"
    cp "${ROOT}/scripts/lib/base-images.sh" "${wde}/scripts/lib/base-images.sh"
    cp "${ROOT}/.github/workflows/ci.yml" "${wde}/.github/workflows/ci.yml"

    cat >"${wde}/deploy/service-catalog.json" <<'JSON'
{
  "images": {
    "postgres": "postgres:17.6-trixie",
    "cloudflared": "cloudflare/cloudflared:2026.12.2",
    "caddy": "caddy:2.11.9-alpine"
  }
}
JSON

    cat >"${wde}/deploy/compose/docker-compose.yml" <<'YAML'
services:
  postgres:
    image: postgres:17.6-trixie
  tunnel:
    image: cloudflare/cloudflared:2026.12.2
  app:
    build:
      args:
        TS_BUILD_IMAGE=${TS_BUILD_IMAGE:-web-deploy-ts-build:latest}
        APP_PROD_BASE_IMAGE=${APP_PROD_BASE_IMAGE:-web-deploy-go-base:latest}
        GO_BUILD_IMAGE=${GO_BUILD_IMAGE:-web-deploy-go-build:latest}
        CADDY_IMAGE=${CADDY_IMAGE:-caddy:2.11.9-alpine}
YAML

    cat >"${wde}/deploy/compose/.env.example" <<'ENV'
# TS_BUILD_IMAGE=web-deploy-ts-build:latest
# APP_PROD_BASE_IMAGE=web-deploy-go-base:latest
# GO_BUILD_IMAGE=web-deploy-go-build:latest
# CADDY_IMAGE=caddy:2.11.9-alpine
ENV

    cat >"${wde}/deploy/k3s/charts/templates/sample.yaml" <<'YAML'
apiVersion: apps/v1
kind: Deployment
metadata:
  name: sample
spec:
  template:
    spec:
      containers:
        - name: sample
          image: "{{ .Values.image.repository }}@{{ .Values.image.digest }}"
YAML

    printf '%s\n' "$node_version" >"${dir}/parent/.nvmrc"
    cat >"${dir}/parent/package.json" <<JSON
{
  "name": "fixture-parent",
  "engines": {
    "node": ">=${node_major}.0.0 <${next_node_major}.0.0"
  }
}
JSON
    cat >"${dir}/parent/server/go.mod" <<MOD
module example.com/fixture-parent/server

go ${go_version}
MOD
    cat >"${dir}/parent/.github/workflows/ci.yml" <<YAML
name: Fixture Parent CI
on: push
jobs:
  test:
    runs-on: ubuntu-latest
    services:
      postgres:
        image: postgres:17.6-trixie
    steps:
      - name: Build bases
        run: |
          docker build -t local/web-deploy-ts-base:latest -f web-deploy-env/docker/Dockerfile.ts-base web-deploy-env
          docker build -t local/web-deploy-go-base:latest -f web-deploy-env/docker/Dockerfile.go-base web-deploy-env
          docker build -t local/web-deploy-ts-build:latest --build-arg IMAGE_REGISTRY=local -f web-deploy-env/docker/Dockerfile.ts-build web-deploy-env
          docker build -t local/web-deploy-go-build:latest --build-arg IMAGE_REGISTRY=local -f web-deploy-env/docker/Dockerfile.go-build web-deploy-env
          docker build -t local/web-deploy-dev-base:latest --build-arg IMAGE_REGISTRY=local -f web-deploy-env/docker/Dockerfile.dev-base web-deploy-env
      - name: Install pinned tools
        run: |
          curl -fsSL "https://get.helm.sh/helm-v${helm_version}-linux-amd64.tar.gz" -o /tmp/helm.tar.gz
          curl -fsSL "https://github.com/mikefarah/yq/releases/download/v${yq_version}/yq_linux_amd64" -o /tmp/yq
      - uses: actions/setup-node@v7.0.1
        with:
          node-version-file: .nvmrc
      - uses: actions/setup-go@v7.1.0
        with:
          go-version-file: server/go.mod
YAML
    ln -s ../web-deploy-env/templates/Dockerfile.vite-go "${dir}/parent/Dockerfile"

    cat >"${dir}/agent/.devcontainer/base/Dockerfile" <<'DOCKER'
ARG IMAGE_REGISTRY=local
ARG AGENT_DEV_BASE_IMAGE=web-deploy-dev-base:latest
FROM ${IMAGE_REGISTRY}/${AGENT_DEV_BASE_IMAGE}
USER developer
DOCKER
    cat >"${dir}/agent/remote-dev/Dockerfile" <<'DOCKER'
ARG IMAGE_REGISTRY=local
ARG GO_BUILD_IMAGE=web-deploy-go-build:latest
ARG REMOTE_DEV_BASE_IMAGE=local/agent-dev-env:latest
FROM ${IMAGE_REGISTRY}/${GO_BUILD_IMAGE} AS build
USER root
RUN install -d -m 0755 -o developer -g developer /src
USER developer
WORKDIR /src
COPY --chown=developer:developer go.mod go.sum ./
FROM ${REMOTE_DEV_BASE_IMAGE} AS runtime
USER developer
DOCKER
    cat >"${dir}/agent/remote-dev/docker-compose.yml" <<'YAML'
services:
  postgres:
    image: postgres:17.6-trixie
  tunnel:
    image: cloudflare/cloudflared:2026.12.2
  caddy:
    image: caddy:2.11.9-alpine
YAML
}

build_fixture "$base_dir"

work_dir="${tmp_dir}/work"
prepare_case() {
    rm -rf "$work_dir"
    cp -a "$base_dir" "$work_dir"
}

run_checker() {
    local dir="$1"
    bash "$CHECKER" \
        --root "${dir}/web-deploy-env" \
        --parent-root "${dir}/parent" \
        --agent-root "${dir}/agent"
}

assert_check_passes() {
    local label="$1" output
    if ! output="$(run_checker "$work_dir" 2>&1)"; then
        fail_test "${label}: baseline check failed:\n${output}"
    fi
}

assert_check_fails() {
    local label="$1" expected="$2" output status
    set +e
    output="$(run_checker "$work_dir" 2>&1)"
    status=$?
    set -e
    [[ $status -ne 0 ]] || fail_test "${label}: check unexpectedly passed"
    grep -Fq -- "$expected" <<<"$output" ||
        fail_test "${label}: expected '${expected}' in checker output:\n${output}"
}

prepare_case
assert_check_passes "baseline fixture"

# --- Catalog owner / external derived refs ---------------------------------
prepare_case
rm "${work_dir}/web-deploy-env/deploy/service-catalog.json"
assert_check_fails "missing catalog owner" "missing canonical owner deploy/service-catalog.json"

prepare_case
replace_once "${work_dir}/web-deploy-env/deploy/service-catalog.json" \
    $',\n    "caddy": "caddy:2.11.9-alpine"' ''
assert_check_fails "catalog missing caddy ref" "missing external image reference for caddy"

prepare_case
replace_once "${work_dir}/web-deploy-env/deploy/service-catalog.json" \
    'caddy:2.11.9-alpine' 'caddy:2.10.0-alpine'
assert_check_fails "catalog derived literal drift" "must equal catalog"

prepare_case
replace_once "${work_dir}/web-deploy-env/deploy/service-catalog.json" \
    'caddy:2.11.9-alpine' 'caddy:latest'
assert_check_fails "catalog floating external tag" "must be version-pinned"

# --- Owner Dockerfiles / lineage -------------------------------------------
prepare_case
replace_once "${work_dir}/web-deploy-env/docker/Dockerfile.ts-base" \
    'FROM node:${NODE_VERSION}-trixie-slim' 'FROM node:26-trixie-slim'
assert_check_fails "Node owner mutation" "must build FROM node:"

prepare_case
printf 'FROM node:26-trixie-slim\n' >>"${work_dir}/web-deploy-env/templates/Dockerfile.ts"
assert_check_fails "Node literal outside owner" "Node version/base literal"

prepare_case
replace_once "${work_dir}/web-deploy-env/docker/Dockerfile.ts-build" \
    'FROM ${IMAGE_REGISTRY}/web-deploy-ts-base:latest' \
    'FROM ${IMAGE_REGISTRY}/web-deploy-go-base:latest'
assert_check_fails "ts-build inheritance" "Dockerfile.ts-build must inherit"

prepare_case
replace_once "${work_dir}/web-deploy-env/docker/Dockerfile.ts-build" \
    'ARG IMAGE_REGISTRY=local' $'ARG IMAGE_REGISTRY=local\nARG NODE_VERSION=26.0.0'
assert_check_fails "ts-build independent Node version" "Dockerfile.ts-build must not own Node"

prepare_case
replace_once "${work_dir}/web-deploy-env/docker/Dockerfile.go-build" \
    'FROM golang:${GO_VERSION}-trixie' 'FROM golang:1.27-trixie'
assert_check_fails "Go owner mutation" "must build FROM golang:"

prepare_case
replace_once "${work_dir}/web-deploy-env/docker/Dockerfile.go-build" \
    'FROM ${IMAGE_REGISTRY}/web-deploy-go-base:latest' \
    'FROM ${IMAGE_REGISTRY}/web-deploy-dev-base:latest'
assert_check_fails "go-build inheritance" "Dockerfile.go-build must inherit"

prepare_case
replace_once "${work_dir}/web-deploy-env/docker/Dockerfile.go-build" \
    'COPY --from=go-toolchain /usr/local/go /usr/local/go' \
    'COPY --from=go-toolchain /usr/local/go/bin/go /usr/local/go/bin/go'
assert_check_fails "go-build Go copy source" "must copy /usr/local/go"

prepare_case
printf 'RUN apt-get install -y golang-go\n' >>"${work_dir}/web-deploy-env/docker/Dockerfile.go-build"
assert_check_fails "go-build Go package reinstall" "must not reinstall Go packages"

prepare_case
replace_once "${work_dir}/web-deploy-env/docker/Dockerfile.dev-base" \
    'ARG IMAGE_REGISTRY=local' $'ARG IMAGE_REGISTRY=local\nARG GO_VERSION=1.27.5'
assert_check_fails "dev-base independent Go version" "must not declare an independent Go version"

prepare_case
replace_once "${work_dir}/web-deploy-env/docker/Dockerfile.dev-base" \
    'FROM ${IMAGE_REGISTRY}/web-deploy-go-build:latest' \
    'FROM ${IMAGE_REGISTRY}/web-deploy-go-base:latest'
assert_check_fails "dev-base inheritance" "Dockerfile.dev-base must inherit"

prepare_case
replace_once "${work_dir}/web-deploy-env/docker/Dockerfile.dev-base" \
    'FROM ${IMAGE_REGISTRY}/web-deploy-ts-build:latest AS ts-build' \
    'FROM ${IMAGE_REGISTRY}/web-deploy-ts-base:latest AS ts-build'
assert_check_fails "dev-base Node copy source" "Dockerfile.dev-base must copy Node from"

prepare_case
replace_once "${work_dir}/web-deploy-env/docker/Dockerfile.dev-base" \
    "    postgresql-17 \\" "    postgresql \\"
assert_check_fails "dev-base PostgreSQL server package" "must install PostgreSQL 17 server"

prepare_case
replace_once "${work_dir}/web-deploy-env/docker/Dockerfile.dev-base" \
    "ARG YQ_VERSION=${yq_version}" 'ARG YQ_VERSION=latest'
assert_check_fails "yq owner pin" "ARG YQ_VERSION=<X.Y.Z>"

prepare_case
replace_once "${work_dir}/web-deploy-env/docker/Dockerfile.dev-base" \
    "ARG HELM_VERSION=${helm_version}" 'ARG HELM_VERSION=latest'
assert_check_fails "Helm owner pin" "ARG HELM_VERSION=<X.Y.Z>"

prepare_case
replace_once "${work_dir}/web-deploy-env/docker/Dockerfile.dev-base" \
    "ARG DOCKER_CLI_VERSION=${docker_cli_version}" 'ARG DOCKER_CLI_VERSION=latest'
assert_check_fails "Docker CLI owner pin" "ARG DOCKER_CLI_VERSION=<X.Y.Z>"

prepare_case
replace_once "${work_dir}/web-deploy-env/docker/Dockerfile.dev-base" \
    "ARG DOCKER_COMPOSE_VERSION=${docker_compose_version}" 'ARG DOCKER_COMPOSE_VERSION=latest'
assert_check_fails "Compose owner pin" "ARG DOCKER_COMPOSE_VERSION=<X.Y.Z>"

prepare_case
printf 'FROM golang:1.27.5-trixie AS leaked\n' >>"${work_dir}/web-deploy-env/templates/Dockerfile.vite-go"
assert_check_fails "golang literal outside owner" "golang: literal is only allowed"

prepare_case
replace_once "${work_dir}/web-deploy-env/docker/Dockerfile.go-base" \
    'FROM debian:trixie-20261218-slim' 'FROM debian:13-slim'
assert_check_fails "Debian runtime owner floating tag" "must pin a dated debian:trixie"

prepare_case
replace_once "${work_dir}/web-deploy-env/docker/Dockerfile.ops-tools" \
    'FROM ${IMAGE_REGISTRY}/web-deploy-go-base:latest' 'FROM debian:13-slim'
assert_check_fails "ops-tools own Debian base" 'must inherit ${IMAGE_REGISTRY}/web-deploy-go-base:latest'

# --- Template/service consumers --------------------------------------------
prepare_case
replace_once "${work_dir}/web-deploy-env/templates/Dockerfile.vite-go" \
    'ARG GO_BUILD_IMAGE=web-deploy-go-build:latest' \
    'ARG GO_BUILD_IMAGE=web-deploy-go-base:latest'
assert_check_fails "template GO_BUILD_IMAGE default drift" \
    "templates/Dockerfile.vite-go must default GO_BUILD_IMAGE=web-deploy-go-build:latest"

prepare_case
replace_once "${work_dir}/web-deploy-env/templates/Dockerfile.vite-go" \
    'FROM ${IMAGE_REGISTRY}/${GO_BUILD_IMAGE} AS server-build' \
    'FROM web-deploy-go-build:latest AS server-build'
assert_check_fails "template non-registry toolkit ref" "must be registry-relative"

prepare_case
replace_once "${work_dir}/web-deploy-env/templates/Dockerfile.vite-go" \
    'ARG TS_BUILD_IMAGE=web-deploy-ts-build:latest' \
    'ARG TS_BUILD_IMAGE=web-deploy-dev-base:latest'
assert_check_fails "template dev-base build base" "must not consume the development base"

prepare_case
replace_once "${work_dir}/web-deploy-env/templates/Dockerfile.vite-go" \
    'COPY --chown=developer:developer server/go.mod server/go.sum ./' \
    'COPY server/go.mod server/go.sum ./'
assert_check_fails "template Go build COPY ownership" \
    "templates/Dockerfile.vite-go server-build stage source COPY must use --chown=developer:developer"

prepare_case
replace_once "${work_dir}/web-deploy-env/templates/Dockerfile.vite-go" \
    'RUN install -d -m 0755 -o developer -g developer /src' \
    'RUN mkdir -p /src'
assert_check_fails "template Go build directory ownership" \
    "templates/Dockerfile.vite-go server-build stage must create developer-owned build directories"

prepare_case
replace_once "${work_dir}/web-deploy-env/docker/Dockerfile.go-service" \
    'COPY --chown=developer:developer services/go-authkit ./services/go-authkit' \
    'COPY services/go-authkit ./services/go-authkit'
assert_check_fails "go-service Go build COPY ownership" \
    "docker/Dockerfile.go-service build stage source COPY must use --chown=developer:developer"

prepare_case
replace_once "${work_dir}/web-deploy-env/services/media-server/Dockerfile" \
    'COPY --chown=developer:developer services/media-server ./services/media-server' \
    'COPY services/media-server ./services/media-server'
assert_check_fails "media Go build COPY ownership" \
    "services/media-server/Dockerfile build stage source COPY must use --chown=developer:developer"

prepare_case
replace_once "${work_dir}/web-deploy-env/services/speech-server/Dockerfile" \
    'COPY --chown=developer:developer services/speech-server ./services/speech-server' \
    'COPY services/speech-server ./services/speech-server'
assert_check_fails "speech Go build COPY ownership" \
    "services/speech-server/Dockerfile builder stage source COPY must use --chown=developer:developer"

prepare_case
replace_once "${work_dir}/web-deploy-env/templates/Dockerfile.ts" \
    'ARG CADDY_IMAGE=caddy:2.11.9-alpine' 'ARG CADDY_IMAGE=caddy:2.10.0-alpine'
assert_check_fails "template Caddy derived literal" "must equal catalog"

prepare_case
replace_once "${work_dir}/web-deploy-env/templates/Dockerfile.ts" \
    'ARG APP_PROD_BASE_IMAGE=web-deploy-ts-base:latest' \
    'ARG APP_PROD_BASE_IMAGE=web-deploy-go-base:latest'
assert_check_fails "Dockerfile.ts Node prod base default" "templates/Dockerfile.ts must default"

prepare_case
replace_once "${work_dir}/web-deploy-env/docker/Dockerfile.go-service" \
    'FROM ${IMAGE_REGISTRY}/web-deploy-go-base:latest AS prod' \
    'FROM ${IMAGE_REGISTRY}/web-deploy-dev-base:latest AS prod'
assert_check_fails "go-service runtime base" "runtime stage must use"

prepare_case
replace_once "${work_dir}/web-deploy-env/services/media-server/Dockerfile" \
    'FROM ${IMAGE_REGISTRY}/web-deploy-go-build:latest AS build' \
    'FROM ${IMAGE_REGISTRY}/web-deploy-dev-base:latest AS build'
assert_check_fails "media cgo builder lineage" "must not consume the development base"

prepare_case
replace_once "${work_dir}/web-deploy-env/services/media-server/Dockerfile" \
    'FROM ${IMAGE_REGISTRY}/web-deploy-go-build:latest AS build' \
    'FROM ${IMAGE_REGISTRY}/web-deploy-ts-base:latest AS build'
assert_check_fails "media builder wrong family" "builder must inherit"

prepare_case
replace_once "${work_dir}/web-deploy-env/services/speech-server/Dockerfile" \
    'FROM ${IMAGE_REGISTRY}/web-deploy-go-base:latest' \
    'FROM ${IMAGE_REGISTRY}/web-deploy-dev-base:latest'
assert_check_fails "speech runtime base lineage" "runtime must inherit"

# --- Compose / env / Helm derived literals ---------------------------------
prepare_case
replace_once "${work_dir}/web-deploy-env/deploy/compose/docker-compose.yml" \
    'GO_BUILD_IMAGE=${GO_BUILD_IMAGE:-web-deploy-go-build:latest}' \
    'GO_BUILD_IMAGE=${GO_BUILD_IMAGE:-web-deploy-ts-build:latest}'
assert_check_fails "Compose GO_BUILD_IMAGE drift" \
    'must pass GO_BUILD_IMAGE=${GO_BUILD_IMAGE:-web-deploy-go-build:latest}'

prepare_case
replace_once "${work_dir}/web-deploy-env/deploy/compose/docker-compose.yml" \
    'TS_BUILD_IMAGE=${TS_BUILD_IMAGE:-web-deploy-ts-build:latest}' \
    'TS_BUILD_IMAGE=${TS_BUILD_IMAGE:-web-deploy-ts-base:latest}'
assert_check_fails "Compose TS_BUILD_IMAGE drift" \
    'must pass TS_BUILD_IMAGE default web-deploy-ts-build:latest'

prepare_case
replace_once "${work_dir}/web-deploy-env/deploy/compose/docker-compose.yml" \
    'image: postgres:17.6-trixie' 'image: postgres:17.5-trixie'
assert_check_fails "Compose postgres derived literal" "must use catalog postgres image"

prepare_case
replace_once "${work_dir}/web-deploy-env/deploy/compose/docker-compose.yml" \
    'image: cloudflare/cloudflared:2026.12.2' \
    'image: cloudflare/cloudflared:2025.1.0'
assert_check_fails "Compose cloudflared derived literal" "does not match deploy/service-catalog.json"

prepare_case
replace_once "${work_dir}/web-deploy-env/deploy/compose/.env.example" \
    '# GO_BUILD_IMAGE=web-deploy-go-build:latest' \
    '# GO_BUILD_IMAGE=web-deploy-ts-build:latest'
assert_check_fails "env example GO_BUILD_IMAGE drift" \
    "must document '# GO_BUILD_IMAGE=web-deploy-go-build:latest'"

prepare_case
printf '          image: caddy:2.10.0-alpine\n' >>"${work_dir}/web-deploy-env/deploy/k3s/charts/templates/sample.yaml"
assert_check_fails "Helm Caddy derived literal" "does not match deploy/service-catalog.json"

prepare_case
replace_once "${work_dir}/web-deploy-env/scripts/k3s/deploy.sh" \
    'cloudflare/cloudflared:2026.12.2' 'cloudflare/cloudflared:2025.1.0'
assert_check_fails "K3s script external literal" "does not match deploy/service-catalog.json"

# --- Base-image build order and script wiring ------------------------------
prepare_case
python3 - "${work_dir}/web-deploy-env/scripts/lib/base-images.sh" <<'PY'
import sys
from pathlib import Path
path = Path(sys.argv[1])
text = path.read_text()
text = text.replace(
    '"${image_registry}/web-deploy-go-base:latest"', "__GO_TOKEN__"
)
text = text.replace(
    '"${image_registry}/web-deploy-ts-build:latest"',
    '"${image_registry}/web-deploy-go-base:latest"',
)
text = text.replace("__GO_TOKEN__", '"${image_registry}/web-deploy-ts-build:latest"')
path.write_text(text)
PY
assert_check_fails "production base build order swap" "must build production bases in order"

prepare_case
python3 - "${work_dir}/web-deploy-env/scripts/lib/base-images.sh" <<'PY'
import sys
from pathlib import Path
path = Path(sys.argv[1])
text = path.read_text()
marker = '    build_image_if_needed "Go build image"'
idx = text.index(marker)
text = text[:idx] + '    build_dev_base_image "${submodule_dir}" "${image_registry}"\n' + text[idx:]
path.write_text(text)
PY
assert_check_fails "production base helper builds dev-base" "must not build the development base"

prepare_case
replace_once "${work_dir}/web-deploy-env/scripts/k3s/deploy.sh" \
    'build_production_base_images "${SUBMODULE_DIR}" "$(k3s_ops_repo_prefix)"' \
    'build_toolkit_base_images "${SUBMODULE_DIR}" "$(k3s_ops_repo_prefix)"'
assert_check_fails "K3s deploy requires dev-base" "must not require/build the development base"

prepare_case
replace_once "${work_dir}/web-deploy-env/scripts/k3s/deploy.sh" \
    'build_production_base_images "${SUBMODULE_DIR}" "$(k3s_ops_repo_prefix)"' \
    'true'
assert_check_fails "K3s deploy production base build wiring" "must build/preload production base images"

prepare_case
python3 - "${work_dir}/web-deploy-env/scripts/setup-host.sh" <<'PY'
import sys
from pathlib import Path
path = Path(sys.argv[1])
path.write_text(path.read_text().replace("FORCE_OVERWRITE", "FORCE_FLAG"))
PY
assert_check_fails "setup-host --force support" "must support --force base image rebuilds"

# --- CI image build order, tool pins, and duplicated pins ------------------
prepare_case
replace_once "${work_dir}/web-deploy-env/.github/workflows/ci.yml" \
    "curl -fsSL \"https://get.helm.sh/helm-v${helm_version}-linux-amd64.tar.gz\" -o /tmp/helm.tar.gz" \
    'curl -fsSL https://raw.githubusercontent.com/helm/helm/main/scripts/get-helm-3 | bash -s -- --version v3.16.2'
assert_check_fails "CI unpinned Helm installer" "unpinned Helm get-helm-3 installer fetch"

prepare_case
replace_once "${work_dir}/web-deploy-env/.github/workflows/ci.yml" \
    "https://github.com/mikefarah/yq/releases/download/v${yq_version}/yq_linux_amd64" \
    "https://github.com/mikefarah/yq/releases/download/v9.9.9/yq_linux_amd64"
assert_check_fails "CI yq version drift" "yq download v9.9.9 must equal yq owner"

prepare_case
replace_once "${work_dir}/web-deploy-env/.github/workflows/ci.yml" \
    "https://get.helm.sh/helm-v${helm_version}-linux-amd64.tar.gz" \
    "https://get.helm.sh/helm-v9.9.9-linux-amd64.tar.gz"
assert_check_fails "CI Helm version drift" "Helm download v9.9.9 must equal Helm owner"

prepare_case
replace_once "${work_dir}/web-deploy-env/.github/workflows/ci.yml" \
    "HELM_VERSION: \"${helm_version}\"" 'HELM_VERSION: "9.9.9"'
assert_check_fails "CI Helm env drift" "workflow HELM_VERSION"

prepare_case
replace_once "${work_dir}/web-deploy-env/.github/workflows/ci.yml" \
    "GO_VERSION: \"${go_version}\"" 'GO_VERSION: "1.26.0"'
assert_check_fails "CI Go version drift" "workflow GO_VERSION"

prepare_case
replace_once "${work_dir}/web-deploy-env/.github/workflows/ci.yml" \
    'staticcheck@2026.2.2' 'staticcheck@latest'
assert_check_fails "CI staticcheck unpinned" "is not explicitly version-pinned"

prepare_case
replace_once "${work_dir}/web-deploy-env/.github/workflows/ci.yml" \
    $'      - name: Build Go build image\n        run: docker build -t local/web-deploy-go-build:latest --build-arg IMAGE_REGISTRY=local -f docker/Dockerfile.go-build .\n      - name: Build development base' \
    $'      - name: Build development base'
assert_check_fails "CI images build order" "images job must build in order"

prepare_case
replace_once "${work_dir}/web-deploy-env/.github/workflows/ci.yml" \
    '--build-arg IMAGE_REGISTRY=local -f docker/Dockerfile.ts-build .' \
    '-f docker/Dockerfile.ts-build .'
assert_check_fails "CI images registry arg" "must pass --build-arg IMAGE_REGISTRY=local to the Dockerfile.ts-build build"

# --- Parent derived declarations -------------------------------------------
prepare_case
printf '0.0.0\n' >"${work_dir}/parent/.nvmrc"
assert_check_fails "parent .nvmrc drift" "parent: .nvmrc"

prepare_case
replace_once "${work_dir}/parent/package.json" \
    ">=${node_major}.0.0 <${next_node_major}.0.0" \
    ">=${next_node_major}.0.0 <$((next_node_major + 1)).0.0"
assert_check_fails "parent engines drift" "engines.node"

prepare_case
replace_once "${work_dir}/parent/server/go.mod" \
    "go ${go_version}" 'go 1.26.0'
assert_check_fails "parent server/go.mod drift" "parent: server/go.mod Go"

prepare_case
replace_once "${work_dir}/parent/.github/workflows/ci.yml" \
    '          node-version-file: .nvmrc' \
    "          node-version: '1.0.0'"
assert_check_fails "parent CI Node literal drift" "parent: CI setup-node node-version"

prepare_case
replace_once "${work_dir}/parent/.github/workflows/ci.yml" \
    '          go-version-file: server/go.mod' \
    $'          go-version-file: server/go.mod\n          go-version: \'1.26.0\''
assert_check_fails "parent CI Go literal drift" "parent: CI setup-go go-version"

prepare_case
replace_once "${work_dir}/parent/.github/workflows/ci.yml" \
    $'          docker build -t local/web-deploy-go-build:latest --build-arg IMAGE_REGISTRY=local -f web-deploy-env/docker/Dockerfile.go-build web-deploy-env\n' ''
assert_check_fails "parent CI base build order" "parent: CI base image build order"

prepare_case
replace_once "${work_dir}/parent/.github/workflows/ci.yml" \
    "https://get.helm.sh/helm-v${helm_version}-linux-amd64.tar.gz" \
    "https://get.helm.sh/helm-v9.9.9-linux-amd64.tar.gz"
assert_check_fails "parent CI Helm version drift" "parent: CI Helm download v9.9.9"

prepare_case
replace_once "${work_dir}/parent/.github/workflows/ci.yml" \
    "https://github.com/mikefarah/yq/releases/download/v${yq_version}/yq_linux_amd64" \
    "https://github.com/mikefarah/yq/releases/download/v9.9.9/yq_linux_amd64"
assert_check_fails "parent CI yq version drift" "parent: CI yq download v9.9.9"

# --- Agent/remote-dev inheritance ------------------------------------------
prepare_case
printf 'ARG GO_VERSION=1.27.5\n' >>"${work_dir}/agent/.devcontainer/base/Dockerfile"
assert_check_fails "agent devcontainer independent Go" "must not declare GO_VERSION"

prepare_case
printf 'ARG HELM_VERSION=9.9.9\n' >>"${work_dir}/agent/.devcontainer/base/Dockerfile"
assert_check_fails "agent devcontainer independent Helm" "must not declare HELM_VERSION"

prepare_case
replace_once "${work_dir}/agent/.devcontainer/base/Dockerfile" \
    'FROM ${IMAGE_REGISTRY}/${AGENT_DEV_BASE_IMAGE}' \
    'FROM node:26-trixie-slim'
assert_check_fails "agent devcontainer base inheritance" 'must inherit ${IMAGE_REGISTRY}/${AGENT_DEV_BASE_IMAGE}'

prepare_case
replace_once "${work_dir}/agent/remote-dev/Dockerfile" \
    'ARG GO_BUILD_IMAGE=web-deploy-go-build:latest' \
    'ARG GO_VERSION=1.27.5'
assert_check_fails "remote-dev independent Go" "must default GO_BUILD_IMAGE"

prepare_case
replace_once "${work_dir}/agent/remote-dev/Dockerfile" \
    'FROM ${REMOTE_DEV_BASE_IMAGE} AS runtime' \
    'FROM local/other:latest AS runtime'
assert_check_fails "remote-dev runtime inheritance" "runtime stage must inherit the agent image"

prepare_case
replace_once "${work_dir}/agent/remote-dev/Dockerfile" \
    'COPY --chown=developer:developer go.mod go.sum ./' \
    'COPY go.mod go.sum ./'
assert_check_fails "remote-dev Go build COPY ownership" \
    "agent-dev-env/remote-dev/Dockerfile build stage source COPY must use --chown=developer:developer"

prepare_case
replace_once "${work_dir}/agent/remote-dev/docker-compose.yml" \
    'image: cloudflare/cloudflared:2026.12.2' \
    'image: cloudflare/cloudflared:2025.1.0'
assert_check_fails "remote-dev external derived literal" "does not match deploy/service-catalog.json"

# --- Base-image helper build order (stubbed builder, no Docker) ------------
helper_dir="${tmp_dir}/helper"
mkdir -p "${helper_dir}/docker"
for dockerfile in Dockerfile.ts-base Dockerfile.ts-build Dockerfile.go-base Dockerfile.go-build Dockerfile.dev-base; do
    : >"${helper_dir}/docker/${dockerfile}"
done
calls_file="${tmp_dir}/base-image-calls"
(
    fail() { printf '%s\n' "$*" >&2; exit 1; }
    build_image_if_needed() {
        local label="$1" image="$2" dockerfile="$3" context="$4"
        shift 4
        printf '%s|%s|%s|%s|%s\n' "$label" "$image" "$dockerfile" "$context" "$*" >>"$calls_file"
    }
    # shellcheck disable=SC2034
    FORCE_OVERWRITE=false
    # shellcheck source=../lib/base-images.sh
    # shellcheck disable=SC1091
    source "${ROOT}/scripts/lib/base-images.sh"
    build_toolkit_base_images "$helper_dir" "registry.example/team/"
)
mapfile -t base_calls <"$calls_file"
[[ ${#base_calls[@]} -eq 5 ]] ||
    fail_test "base helper should build five images, got ${#base_calls[@]}"
[[ "${base_calls[0]}" == *"|registry.example/team/web-deploy-ts-base:latest|"* && "${base_calls[0]}" == *"/Dockerfile.ts-base|"* ]] ||
    fail_test "unexpected ts-base build call: ${base_calls[0]}"
[[ "${base_calls[1]}" == *"|registry.example/team/web-deploy-go-base:latest|"* && "${base_calls[1]}" == *"/Dockerfile.go-base|"* ]] ||
    fail_test "unexpected go-base build call: ${base_calls[1]}"
[[ "${base_calls[2]}" == *"|registry.example/team/web-deploy-ts-build:latest|"* && "${base_calls[2]}" == *"/Dockerfile.ts-build|"* ]] ||
    fail_test "unexpected ts-build build call: ${base_calls[2]}"
[[ "${base_calls[3]}" == *"|registry.example/team/web-deploy-go-build:latest|"* && "${base_calls[3]}" == *"/Dockerfile.go-build|"* ]] ||
    fail_test "unexpected go-build build call: ${base_calls[3]}"
[[ "${base_calls[4]}" == *"|registry.example/team/web-deploy-dev-base:latest|"* && "${base_calls[4]}" == *"/Dockerfile.dev-base|"* ]] ||
    fail_test "unexpected dev-base build call: ${base_calls[4]}"
[[ "${base_calls[4]}" == *"--build-arg IMAGE_REGISTRY=registry.example/team" ]] ||
    fail_test "dev-base build must pass normalized IMAGE_REGISTRY: ${base_calls[4]}"

: >"$calls_file"
(
    fail() { printf '%s\n' "$*" >&2; exit 1; }
    build_image_if_needed() {
        local label="$1" image="$2" dockerfile="$3" context="$4"
        shift 4
        printf '%s|%s|%s|%s|%s\n' "$label" "$image" "$dockerfile" "$context" "$*" >>"$calls_file"
    }
    # shellcheck disable=SC2034
    FORCE_OVERWRITE=false
    # shellcheck source=../lib/base-images.sh
    # shellcheck disable=SC1091
    source "${ROOT}/scripts/lib/base-images.sh"
    build_production_base_images "$helper_dir" "registry.example/team"
)
mapfile -t prod_calls <"$calls_file"
[[ ${#prod_calls[@]} -eq 4 ]] ||
    fail_test "production base helper should build four images, got ${#prod_calls[@]}"
for call in "${prod_calls[@]}"; do
    [[ "$call" != *"Dockerfile.dev-base"* && "$call" != *"web-deploy-dev-base"* ]] ||
        fail_test "production base helper must not build dev-base: ${call}"
done

printf 'image lineage tests passed\n'
