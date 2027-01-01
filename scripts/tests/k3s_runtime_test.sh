#!/usr/bin/env bash
#
# K3s runtime, env provisioning, template rendering, and script-contract tests.
#
set -euo pipefail

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd -- "${SCRIPT_DIR}/../.." && pwd)"

# shellcheck source=../lib/logging.sh
# shellcheck disable=SC1091
source "${ROOT}/scripts/lib/logging.sh"
# shellcheck source=../lib/env.sh
# shellcheck disable=SC1091
source "${ROOT}/scripts/lib/env.sh"
# shellcheck source=../lib/env-init.sh
# shellcheck disable=SC1091
source "${ROOT}/scripts/lib/env-init.sh"
# shellcheck source=../lib/k3s-runtime.sh
# shellcheck disable=SC1091
source "${ROOT}/scripts/lib/k3s-runtime.sh"
# shellcheck source=../lib/k3s-config.sh
# shellcheck disable=SC1091
source "${ROOT}/scripts/lib/k3s-config.sh"
# shellcheck source=../lib/k3s-readiness.sh
# shellcheck disable=SC1091
source "${ROOT}/scripts/lib/k3s-readiness.sh"

tmp_dir="$(mktemp -d)"
trap 'rm -rf "$tmp_dir"' EXIT

fail_test() {
    printf 'FAIL: %s\n' "$*" >&2
    exit 1
}

assert_eq() {
    local actual="$1" expected="$2" label="$3"
    [[ "$actual" == "$expected" ]] || fail_test "${label}: got '${actual}', expected '${expected}'"
}

# init_deployment_env_files provisions the complete stack env contract once.
submodule="${tmp_dir}/web-deploy-env"
project="${tmp_dir}/project"
mkdir -p "${submodule}/deploy" "$project"
cp -R "${ROOT}/deploy/compose" "${submodule}/deploy/compose"
cat >"${project}/.env.example" <<'ENV'
# Parent app guidance
PARENT_APP_REQUIRED=
# OPTIONAL_PARENT_APP=default
ENV
cat >"${project}/.env.seed.example" <<'ENV'
# Parent seed guidance
ADMIN_USERNAME=
ADMIN_PASSWORD=
# OPTIONAL_PARENT_SEED=default
ENV

init_deployment_env_files "${submodule}" "${project}" >/dev/null 2>&1 ||
    fail_test "init_deployment_env_files failed on a fresh project"

for name in .env .env.app .env.seed .env.media .env.auth .env.speech .env.message; do
    file="${project}/${name}"
    [[ -f "$file" ]] || fail_test "missing initialized env file: $name"
    assert_eq "$(stat -c '%a' "$file")" "600" "mode of $name"
done

grep -Fq '# Parent app guidance' "${project}/.env.app" ||
    fail_test ".env.app should include the parent app example guidance"
grep -Fq '# OPTIONAL_PARENT_APP=default' "${project}/.env.app" ||
    fail_test ".env.app should preserve commented parent optional values"
grep -Fq 'PARENT_APP_REQUIRED=' "${project}/.env.app" ||
    fail_test ".env.app should preserve parent active empty keys"
grep -Fq '# .env.app - loaded' "${project}/.env.app" ||
    fail_test ".env.app should preserve the toolkit template guidance"
grep -Fq '# Parent seed guidance' "${project}/.env.seed" ||
    fail_test ".env.seed should include the parent seed example guidance"
grep -Fq '# OPTIONAL_PARENT_SEED=default' "${project}/.env.seed" ||
    fail_test ".env.seed should preserve commented parent optional values"
grep -Fq 'ADMIN_USERNAME=' "${project}/.env.seed" ||
    fail_test ".env.seed should preserve parent active empty keys"
if grep -Fq 'generic fallback template' "${project}/.env.seed"; then
    fail_test ".env.seed should use the parent example rather than the toolkit fallback"
fi

for key in POSTGRES_PASSWORD AUTH_DB_PASSWORD MEDIA_DB_PASSWORD MESSAGE_DB_PASSWORD SPEECH_DB_PASSWORD APP_DB_PASSWORD MEDIA_API_TOKEN AUTH_API_TOKEN SPEECH_API_TOKEN MESSAGE_API_TOKEN MESSAGE_CONTENT_KEY; do
    value="$(env_value "${project}/.env" "$key" || true)"
    [[ "$value" =~ ^[0-9a-f]{64}$ ]] || fail_test "${key} was not generated as 64 hex chars"
done
cursor_key="$(env_value "${project}/.env.message" MESSAGE_CURSOR_KEY || true)"
[[ "$cursor_key" =~ ^[0-9a-f]{64}$ ]] || fail_test "MESSAGE_CURSOR_KEY was not generated in .env.message"

auth_password="$(env_value "${project}/.env" AUTH_DB_PASSWORD)"
auth_dsn="$(env_value "${project}/.env" AUTH_DATABASE_URL)"
[[ "$auth_dsn" == "postgres://auth_app:${auth_password}@postgres:5432/auth?sslmode=disable" ]] ||
    fail_test "AUTH_DATABASE_URL does not match generated password: ${auth_dsn}"

cp "${project}/.env" "${tmp_dir}/env.before"
cp "${project}/.env.app" "${tmp_dir}/env.app.before"
cp "${project}/.env.seed" "${tmp_dir}/env.seed.before"
init_deployment_env_files "${submodule}" "${project}" >/dev/null 2>&1 ||
    fail_test "second init_deployment_env_files run failed"
cmp -s "${tmp_dir}/env.before" "${project}/.env" ||
    fail_test "init_deployment_env_files rewrote an existing .env"
cmp -s "${tmp_dir}/env.app.before" "${project}/.env.app" ||
    fail_test "init_deployment_env_files rewrote an existing .env.app"
cmp -s "${tmp_dir}/env.seed.before" "${project}/.env.seed" ||
    fail_test "init_deployment_env_files rewrote an existing .env.seed"

# Template rendering is literal and fails closed on unresolved placeholders.
template="${tmp_dir}/template.yaml"
printf 'name: __NAME__\nvalue: __VALUE__\n' >"$template"
rendered="${tmp_dir}/rendered.yaml"
k3s_render_template "$template" "$rendered" "NAME=probe" 'VALUE=a&b/c\1' ||
    fail_test "k3s_render_template failed for valid placeholders"
grep -Fq 'name: probe' "$rendered" || fail_test "rendered template missing NAME"
grep -Fq 'value: a&b/c\1' "$rendered" || fail_test "rendered template did not preserve literal value"

unresolved="${tmp_dir}/unresolved.yaml"
if k3s_render_template "$template" "$unresolved" "NAME=probe" >/dev/null 2>&1; then
    fail_test "k3s_render_template accepted an unresolved placeholder"
fi
[[ ! -e "$unresolved" ]] || fail_test "failed template render left an output file"

if k3s_render_template "$template" "$unresolved" "bad-key=x" >/dev/null 2>&1; then
    fail_test "k3s_render_template accepted an invalid placeholder key"
fi

# Declared-node readiness barrier owner.
readiness_bin="${tmp_dir}/readiness-bin"
mkdir -p "$readiness_bin"
cat >"${readiness_bin}/kubectl" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
if [[ "${1:-}" == "get" && "${2:-}" == "nodes" ]]; then
    printf '%b' "${READINESS_STUB_OUTPUT:-}"
    exit 0
fi
exit 2
STUB
chmod +x "${readiness_bin}/kubectl"
readiness_values="${ROOT}/deploy/k3s/values/starter-values.yaml"
healthy_nodes=$'node-a True\nnode-b True\nnode-c True\n'

if ! READINESS_STUB_OUTPUT="$healthy_nodes" \
    k3s_readiness_check_declared_nodes "$readiness_values" "${readiness_bin}/kubectl" >/dev/null 2>"${tmp_dir}/ready.err"; then
    fail_test "healthy declared nodes should pass readiness: $(cat "${tmp_dir}/ready.err")"
fi

if READINESS_STUB_OUTPUT=$'node-a True\nnode-b True\n' \
    k3s_readiness_check_declared_nodes "$readiness_values" "${readiness_bin}/kubectl" >/dev/null 2>"${tmp_dir}/missing-node.err"; then
    fail_test "missing declared node should fail readiness"
fi
grep -Fq "Declared host 'node-c' is not a registered Kubernetes node" "${tmp_dir}/missing-node.err" ||
    fail_test "missing node diagnostic should name node-c"

if READINESS_STUB_OUTPUT=$'node-a True\nnode-b False\nnode-c True\n' \
    k3s_readiness_check_declared_nodes "$readiness_values" "${readiness_bin}/kubectl" >/dev/null 2>"${tmp_dir}/notready.err"; then
    fail_test "NotReady declared node should fail readiness"
fi
grep -Fq "Declared host 'node-b' is NotReady" "${tmp_dir}/notready.err" ||
    fail_test "NotReady diagnostic should name node-b"

if READINESS_STUB_OUTPUT="" \
    k3s_readiness_check_declared_nodes "$readiness_values" "${readiness_bin}/kubectl" >/dev/null 2>"${tmp_dir}/no-nodes.err"; then
    fail_test "empty node list should fail readiness"
fi
grep -Fq "No Kubernetes nodes found" "${tmp_dir}/no-nodes.err" ||
    fail_test "empty node list diagnostic missing"

READINESS_STUB_OUTPUT="$healthy_nodes" \
    k3s_readiness_wait "$readiness_values" "${readiness_bin}/kubectl" 5 1 ||
    fail_test "healthy readiness wait should succeed immediately"

if READINESS_STUB_OUTPUT=$'node-a True\nnode-b False\nnode-c True\n' \
    k3s_readiness_wait "$readiness_values" "${readiness_bin}/kubectl" 1 1 >/dev/null 2>"${tmp_dir}/wait-timeout.err"; then
    fail_test "NotReady readiness wait should time out"
fi
grep -Fq "Declared host 'node-b' is NotReady" "${tmp_dir}/wait-timeout.err" ||
    fail_test "readiness wait timeout should preserve named missing/NotReady diagnostics"
grep -Fq "Timed out after 1s" "${tmp_dir}/wait-timeout.err" ||
    fail_test "readiness wait timeout diagnostic missing"

if k3s_readiness_wait "$readiness_values" "${readiness_bin}/kubectl" 0 1 >/dev/null 2>&1; then
    fail_test "zero readiness timeout should fail"
fi
if k3s_readiness_wait "$readiness_values" "${readiness_bin}/kubectl" 1 0 >/dev/null 2>&1; then
    fail_test "zero readiness poll should fail"
fi

# Script contract regressions.
bootstrap_script="${ROOT}/scripts/k3s-bootstrap.sh"
deploy_script="${ROOT}/scripts/k3s-deploy.sh"
grep -Fq 'lib/env-init.sh' "$bootstrap_script" ||
    fail_test "k3s-bootstrap.sh must source env-init.sh"
grep -Fq 'init_deployment_env_files' "$bootstrap_script" ||
    fail_test "k3s-bootstrap.sh must initialize deployment env files"
if grep -RIn 'k3s_ensure_secret_env\|k3s-secrets\.env\|TUNNEL_TOKEN:-.*random_hex' \
    "${ROOT}"/scripts/k3s-*.sh "${ROOT}/scripts/lib" >/dev/null; then
    fail_test "duplicate K3s secret env/random TUNNEL_TOKEN fallback remains"
fi
for script in "${ROOT}"/scripts/k3s-*.sh; do
    if grep -Fq 'backup_config_init' "$script" && ! grep -Fq 'k3s_backup_config_init' "$script"; then
        fail_test "$(basename "$script") must load fleet backup config from values"
    fi
done
grep -Fq 'k3s_required_images' "$deploy_script" ||
    fail_test "k3s-deploy.sh must derive required images from composition"
grep -Fq 'k3s_postgres_connection_budget' "$deploy_script" ||
    fail_test "k3s-deploy.sh must derive the connection budget from values replicas"
if grep -Fq 'platform_replicas=2' "$deploy_script"; then
    fail_test "k3s-deploy.sh must not hardcode platform replicas"
fi

printf 'k3s runtime tests passed\n'
