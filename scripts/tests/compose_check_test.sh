#!/usr/bin/env bash
#
# Real-render source-mutation tests for scripts/validators/compose-deploy.sh and
# scripts/validators/caddy-policy.sh. Builds a parent-like deployment root with
# real Compose include files and env stand-ins, renders the real Compose model
# with Docker Compose, and mutates current source files one at a time. The
# check is K3s-unaware: no Helm, yq, or k3s-values.yaml is used.
#
set -euo pipefail

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd -- "${SCRIPT_DIR}/../.." && pwd)"

strict_tools="${PARITY_REQUIRE_TOOLS:-0}"
fail_test() {
    printf 'FAIL: %s\n' "$*" >&2
    exit 1
}
skip_or_fail() {
    if [[ "$strict_tools" == "1" ]]; then
        fail_test "required Compose check tooling unavailable: $*"
    fi
    printf 'SKIP: %s; Compose check mutations not run locally.\n' "$*"
    exit 0
}
for tool in docker python3; do
    command -v "$tool" >/dev/null 2>&1 || skip_or_fail "$tool unavailable"
done
docker compose version >/dev/null 2>&1 || skip_or_fail "Docker Compose plugin unavailable"

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

make_project_tree() {
    local dest="$1"
    mkdir -p "$dest/web-deploy-env"
    cp -a "${ROOT}/scripts" "${ROOT}/deploy" "${ROOT}/docker" "$dest/web-deploy-env/"
    ln -s web-deploy-env/deploy/compose/docker-compose.yml "$dest/docker-compose.yml"
    ln -s web-deploy-env/deploy/compose/Caddyfile "$dest/Caddyfile"
    cp "${ROOT}/scripts/tests/fixtures/Caddyfile.app" "$dest/Caddyfile.app"
    cat >"$dest/.env" <<'ENV'
DOMAIN=starter.example.invalid
TUNNEL_TOKEN=compose-test-token
DEPLOYMENT_NAME=compose-test
POSTGRES_PASSWORD=compose-test-postgres
AUTH_DB_PASSWORD=compose-test-auth
MEDIA_DB_PASSWORD=compose-test-media
MESSAGE_DB_PASSWORD=compose-test-message
SPEECH_DB_PASSWORD=compose-test-speech
APP_DB_PASSWORD=compose-test-app
AUTH_DATABASE_URL=postgres://auth_app:compose-test-auth@postgres:5432/auth?sslmode=disable
MEDIA_DATABASE_URL=postgres://media_app:compose-test-media@postgres:5432/media?sslmode=disable
MESSAGE_DATABASE_URL=postgres://message_app:compose-test-message@postgres:5432/message?sslmode=disable
SPEECH_DATABASE_URL=postgres://speech_app:compose-test-speech@postgres:5432/speech?sslmode=disable
APP_DATABASE_URL=postgres://app_app:compose-test-app@postgres:5432/app?sslmode=disable
AUTH_API_TOKEN=compose-test-auth-token
MEDIA_API_TOKEN=compose-test-media-token
MESSAGE_API_TOKEN=compose-test-message-token
SPEECH_API_TOKEN=compose-test-speech-token
MESSAGE_CONTENT_KEY=compose-test-message-content-key-000000
MEDIA_MAX_UPLOAD_MB=100
ENV
    local name
    for name in app seed media auth speech message; do
        : >"$dest/.env.${name}"
    done
    chmod 600 "$dest"/.env "$dest"/.env.*
}

run_compose_check() {
    local tree="$1"
    bash "${tree}/web-deploy-env/scripts/validators/compose-deploy.sh" \
        --root "${tree}/web-deploy-env" --project-dir "$tree"
}

make_project_tree "$tmp/base"
run_compose_check "$tmp/base" >/dev/null || fail_test "baseline Compose deployment check failed"
printf 'Compose check baseline passed\n'

mutation_index=0
expect_failure() {
    local label="$1" expected="$2" mutate_fn="$3"
    local dir stderr_file
    mutation_index=$((mutation_index + 1))
    dir="$tmp/mut-${mutation_index}"
    cp -a "$tmp/base" "$dir"
    "$mutate_fn" "$dir"
    stderr_file="$dir/compose-check.stderr"
    if run_compose_check "$dir" >/dev/null 2>"$stderr_file"; then
        fail_test "mutation '${label}' unexpectedly passed compose-deploy check"
    fi
    if ! grep -Eq -- "$expected" "$stderr_file"; then
        printf 'compose-deploy stderr for mutation %s:\n' "$label" >&2
        cat "$stderr_file" >&2
        fail_test "mutation '${label}' failed for an unexpected reason; expected /${expected}/"
    fi
    printf 'mutation rejected: %s\n' "$label"
}

m_catalog_port_collision() {
    python3 - "$1" <<'PY'
import json, sys
from pathlib import Path
p = Path(sys.argv[1]) / "web-deploy-env/deploy/service-catalog.json"
data = json.loads(p.read_text())
data["services"]["auth"]["port"] = data["services"]["media"]["port"]
p.write_text(json.dumps(data, indent=2) + "\n")
PY
}

# shellcheck disable=SC2016
m_compose_issuer_mismatch() {
    sed -i 's|AUTH_ISSUER=https://${DOMAIN}|AUTH_ISSUER=https://other.example.invalid|' \
        "$1/web-deploy-env/deploy/compose/services/auth.yml"
}

# shellcheck disable=SC2016
m_compose_port_mismatch() {
    sed -i 's|AUTH_PORT=${AUTH_PORT:-8082}|AUTH_PORT=${AUTH_PORT:-9999}|' \
        "$1/web-deploy-env/deploy/compose/services/auth.yml"
}

m_caddy_edge_policy_strips_removed() {
    sed -i 's/header_up -X-Forwarded-For/header_up X-Forwarded-For/' \
        "$1/web-deploy-env/deploy/compose/caddy/snippets/edge-policy.caddy"
}

# shellcheck disable=SC2016
m_caddy_route_snippet_port() {
    sed -i 's|auth:{$AUTH_PORT:8082}|auth:{$AUTH_PORT:9999}|' \
        "$1/web-deploy-env/deploy/compose/caddy/services/auth.caddy"
}

m_missing_seed_file() {
    rm -f "$1/web-deploy-env/deploy/compose/services/seed.yml"
}

m_duplicate_initdb() {
    cp "$1/web-deploy-env/docker/initdb/01-provision.sh" \
        "$1/web-deploy-env/docker/initdb/02-duplicate.sh"
}

m_consumer_guard() {
    python3 - "$1" <<'PY'
import json, sys
from pathlib import Path
p = Path(sys.argv[1]) / "web-deploy-env/deploy/service-catalog.json"
data = json.loads(p.read_text())
data["wiring"]["MEDIA_SERVICE_URL"]["selectionTargets"]["app"] = "${MEDIA_SERVICE_URL:?missing}"
p.write_text(json.dumps(data, indent=2) + "\n")
PY
}

expect_failure "catalog port collision" "catalog port collision" m_catalog_port_collision
expect_failure "Compose auth issuer mismatch" "Compose auth.AUTH_ISSUER=.* expected .*https://starter.example.invalid" m_compose_issuer_mismatch
expect_failure "Compose auth port drift" "auth Compose AUTH_PORT=.* expected 8082" m_compose_port_mismatch
expect_failure "Caddy edge policy stops stripping XFF" "Compose caddy must mount /etc/caddy/Caddyfile.app|Caddy edge-policy check failed" m_caddy_edge_policy_strips_removed
expect_failure "Caddy route snippet port drift" "must proxy auth to auth:.*AUTH_PORT:8082" m_caddy_route_snippet_port
expect_failure "missing standardized seed fragment" "include path does not exist: .*seed.yml" m_missing_seed_file
expect_failure "duplicate init SQL copy" "init SQL must have one owner docker/initdb/01-provision.sh" m_duplicate_initdb
expect_failure "forbidden consumer :? guard" "selection.yml must not use Compose :\\? consumer guards|uses a forbidden consumer :\\? guard" m_consumer_guard

printf 'Compose check tests passed\n'
