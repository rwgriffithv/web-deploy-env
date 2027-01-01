#!/usr/bin/env bash
#
# Real-render source-mutation tests for scripts/check-deploy-parity.sh.
# Builds a parent-like deployment root with real Compose include files and
# mode-600 env stand-ins, renders the actual Compose and Helm sources with
# real tools, then mutates source/template files (never baseline JSON) one at
# a time and requires each mutation to fail for its intended parity reason.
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
        fail_test "required parity tooling unavailable: $*"
    fi
    printf 'SKIP: %s; real-render parity mutations not run locally.\n' "$*"
    exit 0
}
for tool in docker helm yq python3; do
    command -v "$tool" >/dev/null 2>&1 || skip_or_fail "$tool unavailable"
done
docker info >/dev/null 2>&1 || skip_or_fail "Docker daemon unavailable"

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

make_project_tree() {
    local dest="$1"
    mkdir -p "$dest/web-deploy-env/services/auth-server/cmd/server"
    cp -a "${ROOT}/scripts" "${ROOT}/deploy" "${ROOT}/docker" "${ROOT}/templates" "$dest/web-deploy-env/"
    cp "${ROOT}/services/auth-server/cmd/server/keys.go" \
        "$dest/web-deploy-env/services/auth-server/cmd/server/keys.go"
    ln -s web-deploy-env/deploy/compose/docker-compose.yml "$dest/docker-compose.yml"
    ln -s web-deploy-env/deploy/compose/Caddyfile "$dest/Caddyfile"
    cp "${ROOT}/scripts/tests/fixtures/Caddyfile.app" "$dest/Caddyfile.app"

    cat >"$dest/.env" <<'ENV'
DOMAIN=starter.example.invalid
TUNNEL_TOKEN=parity-test-token
DEPLOYMENT_NAME=parity-test
POSTGRES_PASSWORD=parity-test-postgres
AUTH_DB_PASSWORD=parity-test-auth
MEDIA_DB_PASSWORD=parity-test-media
MESSAGE_DB_PASSWORD=parity-test-message
SPEECH_DB_PASSWORD=parity-test-speech
APP_DB_PASSWORD=parity-test-app
AUTH_DATABASE_URL=postgres://auth_app:parity-test-auth@postgres:5432/auth?sslmode=disable
MEDIA_DATABASE_URL=postgres://media_app:parity-test-media@postgres:5432/media?sslmode=disable
MESSAGE_DATABASE_URL=postgres://message_app:parity-test-message@postgres:5432/message?sslmode=disable
SPEECH_DATABASE_URL=postgres://speech_app:parity-test-speech@postgres:5432/speech?sslmode=disable
APP_DATABASE_URL=postgres://app_app:parity-test-app@postgres:5432/app?sslmode=disable
AUTH_API_TOKEN=parity-test-auth-token
MEDIA_API_TOKEN=parity-test-media-token
MESSAGE_API_TOKEN=parity-test-message-token
SPEECH_API_TOKEN=parity-test-speech-token
MESSAGE_CONTENT_KEY=parity-test-message-content-key-000000
ENV
    local name
    for name in app seed media auth speech message; do
        : >"$dest/.env.${name}"
    done
    chmod 600 "$dest"/.env "$dest"/.env.*
}

run_parity() {
    local tree="$1"
    PARITY_ROOT="${tree}/web-deploy-env" \
    PARITY_PROJECT_DIR="${tree}" \
    PARITY_CADDYFILE_APP="${tree}/Caddyfile.app" \
    bash "${tree}/web-deploy-env/scripts/check-deploy-parity.sh"
}

make_project_tree "$tmp/base"
run_parity "$tmp/base" >/dev/null || fail_test "baseline real-render parity check failed"
printf 'parity baseline passed\n'

mutation_index=0
expect_failure() {
    local label="$1" expected="$2" mutate_fn="$3"
    local dir stderr_file
    mutation_index=$((mutation_index + 1))
    dir="$tmp/mut-${mutation_index}"
    cp -a "$tmp/base" "$dir"
    "$mutate_fn" "$dir"
    stderr_file="$dir/parity.stderr"
    if run_parity "$dir" >/dev/null 2>"$stderr_file"; then
        fail_test "mutation '${label}' unexpectedly passed parity check"
    fi
    if ! grep -Eq -- "$expected" "$stderr_file"; then
        printf 'parity stderr for mutation %s:\n' "$label" >&2
        cat "$stderr_file" >&2
        fail_test "mutation '${label}' failed for an unexpected reason; expected /${expected}/"
    fi
    printf 'mutation rejected: %s\n' "$label"
}

py_edit() {
    local dir="$1" script="$2"
    python3 - "$dir" <<PY
import json, re, sys
from pathlib import Path
root = Path(sys.argv[1])
$script
PY
}

m_catalog_port_collision() {
    py_edit "$1" '
p = root/"web-deploy-env/deploy/service-catalog.json"
data = json.loads(p.read_text())
data["services"]["auth"]["port"] = data["services"]["media"]["port"]
p.write_text(json.dumps(data, indent=2) + "\n")'
}

m_starter_selection_mismatch() {
    sed -i 's/services: \[auth, media, message, speech\]/services: [auth, media, message]/' \
        "$1/web-deploy-env/deploy/k3s/values/starter-values.yaml"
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

m_helm_liveness_http() {
    python3 - "$1" <<'PY'
from pathlib import Path
import sys
p = Path(sys.argv[1]) / "web-deploy-env/deploy/k3s/charts/platform/templates/resources.yaml"
s = p.read_text()
s = s.replace("""          livenessProbe:
            tcpSocket:
              port: http""", """          livenessProbe:
            httpGet:
              path: /healthz
              port: http""")
p.write_text(s)
PY
}

# shellcheck disable=SC2016
m_helm_pdb_blocks_drain() {
    sed -i 's/minAvailable: {{ max 0 (sub (int $replicas) 1) }}/minAvailable: 2/' \
        "$1/web-deploy-env/deploy/k3s/charts/platform/templates/resources.yaml"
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

m_k3s_max_connections_drift() {
    sed -i 's/K3S_PG_MAX_CONNECTIONS:-400/K3S_PG_MAX_CONNECTIONS:-100/' \
        "$1/web-deploy-env/scripts/k3s-deploy.sh"
}

m_digest_placeholder_zero() {
    sed -i '0,/sha256:[0-9a-f]\{64\}/s//sha256:0000000000000000000000000000000000000000000000000000000000000000/' \
        "$1/web-deploy-env/deploy/k3s/values/starter-values.yaml"
}

m_duplicate_initdb() {
    cp "$1/web-deploy-env/docker/initdb/01-provision.sh" \
        "$1/web-deploy-env/docker/initdb/02-duplicate.sh"
}

m_sqlite_token() {
    printf '\n# sqlite3 legacy probe\n' >>"$1/web-deploy-env/scripts/deploy.sh"
}

m_backup_scales_writers() {
    printf '\n# kubectl scale deployment media --replicas=0\n' \
        >>"$1/web-deploy-env/scripts/k3s-backup.sh"
}

expect_failure "catalog port collision" "catalog port collision" m_catalog_port_collision
expect_failure "starter values selection drift" "starter-values.yaml composition.services differs from catalog.selection.starter" m_starter_selection_mismatch
expect_failure "Compose auth issuer mismatch" "issuer/public-origin mismatch across forms" m_compose_issuer_mismatch
expect_failure "Compose auth port drift" "auth Compose AUTH_PORT=.* expected 8082" m_compose_port_mismatch
expect_failure "Helm liveness changed to /healthz" "auth liveness probe must be TCP" m_helm_liveness_http
expect_failure "Helm PDB blocks drain" "auth PDB minAvailable=2 expected 1 at replicas=2" m_helm_pdb_blocks_drain
expect_failure "Caddy edge policy stops stripping XFF" "must strip X-Forwarded-For" m_caddy_edge_policy_strips_removed
expect_failure "Caddy route snippet port drift" "Caddy route snippet auth.caddy must proxy to catalog port" m_caddy_route_snippet_port
expect_failure "k3s connection-budget drift" "K3S_PG_MAX_CONNECTIONS default differs from catalog|connection budget overflow" m_k3s_max_connections_drift
expect_failure "Helm zero image digest placeholder" "image is not a real digest reference" m_digest_placeholder_zero
expect_failure "duplicate init SQL copy" "init SQL must have one owner docker/initdb/01-provision.sh|duplicate init SQL copy" m_duplicate_initdb
expect_failure "old SQLite token injected" "SQLite CLI/token token found in scripts/deploy.sh" m_sqlite_token
expect_failure "backup scales writers to zero" "k3s-backup.sh must not scale writers to zero" m_backup_scales_writers

printf 'parity tests passed\n'
