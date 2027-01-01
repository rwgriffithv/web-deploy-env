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

init_deployment_env_files "${submodule}" "${project}" >/dev/null 2>&1 ||
    fail_test "init_deployment_env_files failed on a fresh project"

for name in .env .env.app .env.seed .env.media .env.auth .env.speech .env.message; do
    file="${project}/${name}"
    [[ -f "$file" ]] || fail_test "missing initialized env file: $name"
    assert_eq "$(stat -c '%a' "$file")" "600" "mode of $name"
done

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
init_deployment_env_files "${submodule}" "${project}" >/dev/null 2>&1 ||
    fail_test "second init_deployment_env_files run failed"
cmp -s "${tmp_dir}/env.before" "${project}/.env" ||
    fail_test "init_deployment_env_files rewrote an existing .env"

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
