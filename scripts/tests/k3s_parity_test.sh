#!/usr/bin/env bash
#
# Real-render source-mutation tests for scripts/validators/k3s-parity.sh.
# Builds a dual-mode parent-like deployment root (canonical k3s-values.yaml,
# real Compose include files, Compose/Caddy/env stand-ins), renders Compose and
# both Helm charts with real tools, and mutates current sources/templates one
# at a time. Every mutation must fail for its intended parity reason.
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
        fail_test "required K3s parity tooling unavailable: $*"
    fi
    printf 'SKIP: %s; K3s parity mutations not run locally.\n' "$*"
    exit 0
}
for tool in docker helm yq python3; do
    command -v "$tool" >/dev/null 2>&1 || skip_or_fail "$tool unavailable"
done
docker compose version >/dev/null 2>&1 || skip_or_fail "Docker Compose plugin unavailable"

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

make_project_tree() {
    local dest="$1"
    mkdir -p "$dest/web-deploy-env"
    cp -a "${ROOT}/scripts" "${ROOT}/deploy" "${ROOT}/docker" "$dest/web-deploy-env/"
    cp "${ROOT}/deploy/compose/docker-compose.yml" "$dest/docker-compose.yml"
    cp "${ROOT}/deploy/compose/Caddyfile" "$dest/Caddyfile"
    cp "${ROOT}/scripts/tests/fixtures/Caddyfile.app" "$dest/Caddyfile.app"
    ln -s web-deploy-env/deploy/k3s/values/starter-values.yaml "$dest/k3s-values.yaml"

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
MEDIA_MAX_UPLOAD_MB=100
ENV
    local name
    for name in app seed media auth speech message; do
        : >"$dest/.env.${name}"
    done
    chmod 600 "$dest"/.env "$dest"/.env.*
}

run_parity() {
    local tree="$1"
    bash "${tree}/web-deploy-env/scripts/validators/k3s-parity.sh" \
        --root "${tree}/web-deploy-env" --project-dir "$tree"
}

make_project_tree "$tmp/base"
run_parity "$tmp/base" >/dev/null || fail_test "baseline real-render K3s parity check failed"
printf 'K3s parity baseline passed\n'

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
        fail_test "mutation '${label}' unexpectedly passed K3s parity check"
    fi
    if ! grep -Eq -- "$expected" "$stderr_file"; then
        printf 'k3s-parity stderr for mutation %s:\n' "$label" >&2
        cat "$stderr_file" >&2
        fail_test "mutation '${label}' failed for an unexpected reason; expected /${expected}/"
    fi
    printf 'mutation rejected: %s\n' "$label"
}

m_missing_canonical_declaration() {
    rm -f "$1/k3s-values.yaml"
}

m_removed_values_public_origin() {
    printf '\npublicOrigin: "https://other.example.invalid"\n' \
        >>"$1/web-deploy-env/deploy/k3s/values/starter-values.yaml"
}

m_selection_drift() {
    sed -i 's/services: \[media, message, speech\]/services: [media, message]/' \
        "$1/web-deploy-env/deploy/k3s/values/starter-values.yaml"
}

m_compose_seed_omitted() {
    python3 - "$1" <<'PY'
import sys
from pathlib import Path
p = Path(sys.argv[1]) / "docker-compose.yml"
text = p.read_text()
block = "  - path: web-deploy-env/deploy/compose/services/seed.yml\n    project_directory: .\n"
assert block in text
p.write_text(text.replace(block, ""))
PY
}

m_public_origin_helper_mismatch() {
    python3 - "$1" <<'PY'
import sys
from pathlib import Path
p = Path(sys.argv[1]) / "web-deploy-env/scripts/lib/deployment-name.sh"
s = p.read_text()
old = "printf 'https://%s' \"$domain\""
assert old in s
p.write_text(s.replace(old, "printf 'https://other.%s' \"$domain\""))
PY
}

m_stray_origin_concat() {
    # shellcheck disable=SC2016 # literal shell source pattern
    printf '\nBAD_ORIGIN="https://${DOMAIN}"\n' \
        >>"$1/web-deploy-env/scripts/k3s/deploy.sh"
}

m_helm_liveness_http() {
    python3 - "$1" <<'PY'
import sys
from pathlib import Path
p = Path(sys.argv[1]) / "web-deploy-env/deploy/k3s/charts/platform/templates/resources.yaml"
s = p.read_text()
old = """          livenessProbe:
            tcpSocket:
              port: http"""
new = """          livenessProbe:
            httpGet:
              path: /healthz
              port: http"""
assert old in s
p.write_text(s.replace(old, new))
PY
}

m_helm_pdb_blocks_drain() {
    python3 - "$1" <<'PY'
import sys
from pathlib import Path
p = Path(sys.argv[1]) / "web-deploy-env/deploy/k3s/charts/platform/templates/resources.yaml"
s = p.read_text()
old = "minAvailable: {{ max 0 (sub (int $replicas) 1) }}"
assert old in s
p.write_text(s.replace(old, "minAvailable: 2"))
PY
}

m_helm_env_drift() {
    sed -i 's/^- name: AUTH_PORT$/- name: AUTH_PORT_DRIFT/' \
        "$1/web-deploy-env/deploy/k3s/charts/platform/templates/_helpers.tpl"
}

m_digest_placeholder_zero() {
    sed -i '0,/sha256:[0-9a-f]\{64\}/s//sha256:0000000000000000000000000000000000000000000000000000000000000000/' \
        "$1/web-deploy-env/deploy/k3s/values/starter-values.yaml"
}

m_k3s_max_connections_drift() {
    sed -i 's/K3S_PG_MAX_CONNECTIONS:-400/K3S_PG_MAX_CONNECTIONS:-100/' \
        "$1/web-deploy-env/scripts/k3s/deploy.sh"
}

m_caddy_renderer_mismatch() {
    python3 - "$1" <<'PY'
import sys
from pathlib import Path
p = Path(sys.argv[1]) / "web-deploy-env/deploy/k3s/charts/app/templates/configmaps.yaml"
s = p.read_text()
old = 'Caddyfile: {{ include "webdeploy.required" (dict "msg" "caddy.caddyfile is required (pass --set-file from deploy/compose/Caddyfile)" "value" .Values.caddy.caddyfile) | quote }}'
assert old in s
p.write_text(s.replace(old, 'Caddyfile: "tampered"'))
PY
}

m_missing_seed_job_template() {
    rm -f "$1/web-deploy-env/deploy/k3s/charts/app/templates/seed-job.yaml"
}

m_helper_automount_missing() {
    sed -i '/^      automountServiceAccountToken: false$/d' \
        "$1/web-deploy-env/deploy/k3s/jobs/backup-helper-job.yaml.tmpl"
}

expect_failure "missing canonical K3s declaration" "canonical .*k3s-values.yaml is missing" m_missing_canonical_declaration
expect_failure "removed values publicOrigin" "top-level K3s values-file publicOrigin is removed" m_removed_values_public_origin
expect_failure "selection drift between Compose and K3s" "composition.services declaration drift" m_selection_drift
expect_failure "Compose root missing standardized seed include" "missing required core include: .*services/seed.yml" m_compose_seed_omitted
expect_failure "public-origin helper mismatch" "public-origin derivation mismatch" m_public_origin_helper_mismatch
expect_failure "stray K3s shell origin concatenation" "concatenates a K3s origin from DOMAIN" m_stray_origin_concat
expect_failure "Helm liveness changed to httpGet" "auth Helm livenessProbe must be TCP" m_helm_liveness_http
expect_failure "Helm PDB blocks drain" "auth PDB minAvailable must be max\\(0, replicas-1\\)" m_helm_pdb_blocks_drain
expect_failure "Helm auth env drift" "auth Helm env missing catalog keys: \\['AUTH_PORT'\\]" m_helm_env_drift
expect_failure "Helm zero image digest placeholder" "image is not digest-pinned" m_digest_placeholder_zero
expect_failure "K3s connection-budget drift" "K3S_PG_MAX_CONNECTIONS default differs from catalog" m_k3s_max_connections_drift
expect_failure "Helm Caddy ConfigMap drift" "rendered caddy-config Caddyfile differs from shared filtered Caddyfile renderer output" m_caddy_renderer_mismatch
expect_failure "missing K3s seed Job template" "standardized K3s seed Job template is missing" m_missing_seed_job_template
expect_failure "helper Job automount token enabled" "backup-helper-job.yaml.tmpl must disable service-account token automount" m_helper_automount_missing

printf 'K3s parity tests passed\n'
