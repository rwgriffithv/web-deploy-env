#!/usr/bin/env bash
#
# Regression tests for the full-lifecycle K3s fleet commander
# (scripts/k3s-fleet.sh + scripts/lib/k3s-fleet.sh):
# - profile/template/schema/allowlist/preflight-matrix drift checks;
# - profile parsing/precedence/validation and relative path resolution;
# - CLI flag/stage gating, dry-run local-only behavior, and strict SSH/local
#   transport builders;
# - execution order, token isolation, restore/schema-reset/backup guards,
#   fail-fast/ambiguous transport outcomes, locking, and local identity;
# - standalone layout and relative values/config resolution.
#
# No real SSH/kubectl/helm/docker/systemd/network is used; ssh, kubectl,
# systemctl, sudo, and hostname are stubbed. Stages in the temporary project
# layouts are fake executors that record their arguments/environment.
#
set -euo pipefail

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd -- "${SCRIPT_DIR}/../.." && pwd)"
TEMPLATE="${ROOT}/deploy/k3s/.env.k3s-fleet.example"
STARTER_VALUES="${ROOT}/deploy/k3s/values/starter-values.yaml"
TOKEN_SECRET="cluster-token-SECRET-123"

tmp_dir="$(mktemp -d)"
trap 'rm -rf "$tmp_dir"' EXIT

for ambient_var in K3S_HOSTNAME RESET_SCHEMAS_CONFIRM K3S_TOKEN K3S_SERVER_ARGS K3S_AGENT_ARGS \
    K3S_FLEET_REMOTE_DIR K3S_FLEET_WAIT_TIMEOUT_SECONDS K3S_FLEET_SSH_USER K3S_FLEET_SSH_PORT \
    K3S_FLEET_SSH_IDENTITY_FILE K3S_FLEET_SSH_PROXY_JUMP K3S_FLEET_KUBECONFIG KUBECONFIG \
    DATABASE_MAX_OPEN_CONNS DATABASE_MAX_IDLE_CONNS DATABASE_LOCK_MAX_CONNS BACKUP_DIR \
    KUBECTL_BIN HELM_BIN SYSTEMCTL_BIN WEB_DEPLOY_SYSTEMD_DIR HOST_TIMER_KUBECONFIG \
    K3S_SERVER_URL K3S_NFS_CLIENT_CIDR K3S_KEY_UID_GID K3S_BACKUP_PV K3S_PG_MAX_CONNECTIONS \
    POSTGRES_UPSTREAM_IMAGE TUNNEL_UPSTREAM_IMAGE POSTGRES_IMAGE; do
    unset "$ambient_var" 2>/dev/null || true
done

fail_test() {
    printf 'FAIL: %s\n' "$*" >&2
    exit 1
}

assert_eq() {
    local actual="$1" expected="$2" label="$3"
    [[ "$actual" == "$expected" ]] || fail_test "${label}: got '${actual}', expected '${expected}'"
}

assert_contains() {
    local file="$1" pattern="$2" label="$3"
    grep -Fq -- "$pattern" "$file" || fail_test "${label}: missing '${pattern}' in ${file}"
}

assert_not_contains() {
    local file="$1" pattern="$2" label="$3"
    if grep -Fq -- "$pattern" "$file"; then
        fail_test "${label}: unexpected '${pattern}' in ${file}"
    fi
}

assert_line() {
    local expected="$1" actual="$2" label="$3"
    [[ "$actual" == "$expected" ]] || fail_test "${label}: got '${actual}', expected '${expected}'"
}

# shellcheck source=../lib/logging.sh
# shellcheck disable=SC1091
source "${ROOT}/scripts/lib/logging.sh"
# shellcheck source=../lib/env.sh
# shellcheck disable=SC1091
source "${ROOT}/scripts/lib/env.sh"
# shellcheck source=../lib/k3s-config.sh
# shellcheck disable=SC1091
source "${ROOT}/scripts/lib/k3s-config.sh"
# shellcheck source=../lib/k3s-fleet.sh
# shellcheck disable=SC1091
source "${ROOT}/scripts/lib/k3s-fleet.sh"

# ---------------------------------------------------------------------------
# Template/schema/allowlist/template drift checks
# ---------------------------------------------------------------------------
mapfile -t DECLARED_HOSTS < <(k3s_hosts "$STARTER_VALUES")
[[ "${#DECLARED_HOSTS[@]}" -eq 3 ]] || fail_test "starter values should declare three hosts"
declare -A K3S_FLEET_HOST_IDS=()
K3S_FLEET_HOST_IDS=()
for host in "${DECLARED_HOSTS[@]}"; do
    # shellcheck disable=SC2034 # read by sourced lib/k3s-fleet.sh functions
    K3S_FLEET_HOST_IDS["$host"]="$(k3s_fleet_normalize_host_id "$host")"
done
declare -A PROFILE_VALUE=()
k3s_fleet_build_allowed_profile_map

if grep -Eq '^[[:space:]]*[A-Za-z_][A-Za-z0-9_]*=' "$TEMPLATE"; then
    fail_test "template must contain only commented optional/default keys"
fi
cp "$TEMPLATE" "${tmp_dir}/template-profile"
chmod 600 "${tmp_dir}/template-profile"
k3s_fleet_parse_profile "${tmp_dir}/template-profile" ||
    fail_test "template should parse cleanly as an empty optional profile"

for key in $K3S_FLEET_GLOBAL_KEYS; do
    assert_contains "$TEMPLATE" "# ${key}=" "template global key ${key}"
done
for field in $K3S_FLEET_HOST_FIELDS; do
    assert_contains "$TEMPLATE" "# K3S_FLEET_HOST_<ID>_${field}=" "template per-host field ${field}"
done
while IFS= read -r key; do
    [[ -n "$key" ]] || continue
    assert_contains "$TEMPLATE" "# ${key}=" "template stage-env key ${key}"
    if [[ " ${K3S_FLEET_EXCLUDED_ENV} " == *" ${key} "* ]]; then
        fail_test "allowlist key ${key} is also classified excluded"
    fi
    if [[ ! -f "${ROOT}/scripts/${key}" ]] &&
        ! grep -Rqw --exclude-dir=tests --exclude='k3s-fleet.sh' -- "$key" "${ROOT}/scripts"; then
        fail_test "allowlist key ${key} is not consumed by any delegated script/lib"
    fi
done < <(k3s_fleet_all_allowlist_keys)
for key in $K3S_FLEET_EXCLUDED_ENV; do
    if grep -Eq "^[[:space:]]*#?[[:space:]]*${key}=" "$TEMPLATE"; then
        fail_test "template must not assign excluded key ${key}"
    fi
done
if grep -Fq 'K3S_FLEET_ADMIN_HOST' "$TEMPLATE" || grep -Fq 'K3S_FLEET_ADMIN_HOST' "${ROOT}/scripts/k3s-fleet.sh" ||
    grep -Fq 'K3S_FLEET_ADMIN_HOST' "${ROOT}/scripts/lib/k3s-fleet.sh"; then
    fail_test "fleet must not define an admin-host override key"
fi

write_profile() {
    local path="$1" body="$2"
    printf '%s\n' "$body" >"$path"
    chmod 600 "$path"
}

for forbidden_profile in \
    'POSTGRES_PASSWORD=secret' \
    'K3S_FLEET_ADMIN_HOST=node-b' \
    'RESET_SCHEMAS_CONFIRM=reset auth' \
    'K3S_TOKEN=cluster-secret' \
    'K3S_FLEET_HOST_NODE_Z_ADDRESS=192.0.2.99' \
    'UNKNOWN_FLEET_KEY=value'; do
    write_profile "${tmp_dir}/bad-profile" "$forbidden_profile"
    if k3s_fleet_parse_profile "${tmp_dir}/bad-profile" >/dev/null 2>"${tmp_dir}/profile.err"; then
        fail_test "profile with forbidden key '${forbidden_profile}' should fail"
    fi
    assert_contains "${tmp_dir}/profile.err" "unknown or not allowed" "forbidden profile key diagnostic"
done

write_profile "${tmp_dir}/profile-mode" 'K3S_FLEET_SSH_PORT=22'
chmod 644 "${tmp_dir}/profile-mode"
if k3s_fleet_parse_profile "${tmp_dir}/profile-mode" >/dev/null 2>"${tmp_dir}/profile-mode.err"; then
    fail_test "profile mode 644 should fail"
fi
assert_contains "${tmp_dir}/profile-mode.err" "must be mode 600" "profile mode diagnostic"

ln -s "${tmp_dir}/profile-mode" "${tmp_dir}/profile-link"
chmod 600 "${tmp_dir}/profile-mode"
if k3s_fleet_parse_profile "${tmp_dir}/profile-link" >/dev/null 2>"${tmp_dir}/profile-link.err"; then
    fail_test "symlink profile should fail"
fi
assert_contains "${tmp_dir}/profile-link.err" "regular file, not a symlink" "profile symlink diagnostic"

write_profile "${tmp_dir}/profile-parse" $'# comment\nexport K3S_FLEET_SSH_USER="deploy"\nK3S_FLEET_SSH_PORT=2200\nK3S_FLEET_SSH_PORT=2300\nK3S_SERVER_ARGS=\'--disable=traefik\'\n'
k3s_fleet_parse_profile "${tmp_dir}/profile-parse" || fail_test "valid profile with export/quotes/duplicate should parse"
assert_eq "${PROFILE_VALUE[K3S_FLEET_SSH_USER]}" "deploy" "profile export/quoted value"
assert_eq "${PROFILE_VALUE[K3S_FLEET_SSH_PORT]}" "2300" "profile duplicate last wins"
assert_eq "${PROFILE_VALUE[K3S_SERVER_ARGS]}" "--disable=traefik" "profile single-quoted value"

# ---------------------------------------------------------------------------
# Preflight matrix and target/helper contracts
# ---------------------------------------------------------------------------
assert_eq "$(k3s_fleet_preflight_spec setup-host)" 'k3s-setup-host.sh|true|true|role|false|none' "setup-host spec"
assert_eq "$(k3s_fleet_preflight_spec readiness)" 'lib/k3s-readiness.sh|false|false|true|false|config' "readiness spec"
assert_eq "$(k3s_fleet_preflight_spec bootstrap)" 'k3s-bootstrap.sh|true|false|true|false|none' "bootstrap spec"
assert_eq "$(k3s_fleet_preflight_spec deploy)" 'k3s-deploy.sh|true|false|true|true|none' "deploy spec"
assert_eq "$(k3s_fleet_preflight_spec schema-reset)" 'k3s-deploy.sh|true|false|true|true|none' "schema-reset spec"
assert_eq "$(k3s_fleet_preflight_spec backup)" 'k3s-backup.sh|true|false|true|true|none' "backup spec"
assert_eq "$(k3s_fleet_preflight_spec down)" 'k3s-down.sh|true|false|true|false|none' "down spec"
assert_eq "$(k3s_fleet_preflight_spec restore)" 'k3s-restore.sh|true|false|true|true|none' "restore spec"
for action in auth-keys-provision auth-keys-rotate auth-keys-prune auth-keys-emergency-rotate; do
    assert_eq "$(k3s_fleet_preflight_spec "$action")" "k3s-${action}.sh|true|false|true|true|none" "${action} spec"
done
for action in setup-host readiness bootstrap auth-keys-provision auth-keys-rotate auth-keys-prune \
    auth-keys-emergency-rotate deploy schema-reset backup down restore; do
    IFS='|' read -r spec_file spec_exec _ _ _ _ <<<"$(k3s_fleet_preflight_spec "$action")"
    target="${ROOT}/scripts/${spec_file}"
    [[ -f "$target" ]] || fail_test "preflight spec file missing for ${action}: ${spec_file}"
    if [[ "$spec_exec" == true ]]; then
        [[ -x "$target" ]] || fail_test "preflight executable file not executable for ${action}: ${spec_file}"
    else
        [[ -r "$target" ]] || fail_test "preflight library not readable for ${action}: ${spec_file}"
    fi
done

assert_eq "$(k3s_fleet_first_control_plane "$STARTER_VALUES")" "node-a" "first control plane"
assert_eq "$(k3s_fleet_admin_target "$STARTER_VALUES")" "node-b" "admin target"
assert_eq "$(k3s_fleet_auth_key_target "$STARTER_VALUES")" "node-a" "auth-key target"
if k3s_fleet_host_is_joiner "$STARTER_VALUES" node-a node-a; then
    fail_test "first control plane is not a joiner"
fi
[[ "$(k3s_fleet_host_is_joiner "$STARTER_VALUES" node-b node-a && echo yes)" == "yes" ]] ||
    fail_test "node-b control-plane joiner"
[[ "$(k3s_fleet_host_is_joiner "$STARTER_VALUES" node-c node-a && echo yes)" == "yes" ]] ||
    fail_test "node-c control-plane joiner"
[[ "$(k3s_fleet_host_requires_kubectl_role "$STARTER_VALUES" node-a && echo yes)" == "yes" ]] ||
    fail_test "node-a auth/oci role requires kubectl"
if k3s_fleet_host_requires_kubectl_role "$STARTER_VALUES" node-c; then
    fail_test "node-c should not require kubectl role"
fi

mismatch_values="${tmp_dir}/mismatch-values.yaml"
sed 's/^  backupTimer: node-b$/  backupTimer: node-c/' "$STARTER_VALUES" >"$mismatch_values"
if k3s_fleet_admin_target "$mismatch_values" >/dev/null 2>&1; then
    fail_test "admin target/role mismatch should fail"
fi
sed 's/^  authKeys: node-a$/  authKeys: node-c/' "$STARTER_VALUES" >"$mismatch_values"
if k3s_fleet_auth_key_target "$mismatch_values" >/dev/null 2>&1; then
    fail_test "auth-key target/role mismatch should fail"
fi

# Validation helpers.
k3s_fleet_validate_reset_targets "auth,media" || fail_test "valid reset list rejected"
for bad_reset in "" "auth, media" "auth,,media" "auth,auth" "Auth" "auth/sql"; do
    if k3s_fleet_validate_reset_targets "$bad_reset" >/dev/null 2>&1; then
        fail_test "invalid reset list '${bad_reset}' accepted"
    fi
done
k3s_fleet_validate_restore_target "full_20270101T000000Z_1" || fail_test "valid restore target rejected"
for bad_target in "" "-evil" $'line\ntwo'; do
    if k3s_fleet_validate_restore_target "$bad_target" >/dev/null 2>&1; then
        fail_test "invalid restore target '${bad_target}' accepted"
    fi
done
k3s_fleet_validate_restore_time "2027-01-01T00:00:00Z" || fail_test "valid restore time rejected"
for bad_time in "2027-01-01 00:00:00" "2027-01-01T00:00:00+00:00" "2027-13-40T99:99:99Z"; do
    if k3s_fleet_validate_restore_time "$bad_time" >/dev/null 2>&1; then
        fail_test "invalid restore time '${bad_time}' accepted"
    fi
done
k3s_fleet_validate_restore_age_secret "custom-age" || fail_test "valid age secret rejected"
for bad_age in "Bad_Name" "-bad" "a..b"; do
    if k3s_fleet_validate_restore_age_secret "$bad_age" >/dev/null 2>&1; then
        fail_test "invalid age secret '${bad_age}' accepted"
    fi
done
for good_address in local 192.0.2.10 node-a.example.invalid; do
    k3s_fleet_validate_address "$good_address" test || fail_test "valid address ${good_address} rejected"
done
for bad_address in "-bad" "bad host" "999.1.1.1" "node..a" "http://x"; do
    if k3s_fleet_validate_address "$bad_address" test >/dev/null 2>&1; then
        fail_test "invalid address '${bad_address}' accepted"
    fi
done
for good_port in 1 22 65535; do
    k3s_fleet_validate_port "$good_port" test || fail_test "valid port ${good_port} rejected"
done
for bad_port in 0 65536 abc 022; do
    if k3s_fleet_validate_port "$bad_port" test >/dev/null 2>&1; then
        fail_test "invalid port '${bad_port}' accepted"
    fi
done

k3s_fleet_validate_stage_env_value K3S_SERVER_URL "https://node-a.example.invalid:6443" || fail_test "valid server URL rejected"
k3s_fleet_validate_stage_env_value K3S_REGISTRY_IMAGE "registry.example.invalid/registry@sha256:$(printf '0%.0s' {1..64})" ||
    fail_test "valid digest-pinned image rejected"
k3s_fleet_validate_stage_env_value K3S_PINNED_IMAGES "registry.example.invalid/a@sha256:$(printf '0%.0s' {1..64}),registry.example.invalid/b@sha256:$(printf '1%.0s' {1..64})" ||
    fail_test "valid pinned image list rejected"
k3s_fleet_validate_stage_env_value DATABASE_MAX_IDLE_CONNS 0 || fail_test "zero idle conns rejected"
k3s_fleet_validate_stage_env_value K3S_BACKUP_REL_ROOT backups || fail_test "relative backup root rejected"
for bad_case in \
    'K3S_SERVER_URL|http://node-a:6443' \
    'K3S_REGISTRY_IMAGE|registry.example/registry:latest' \
    'K3S_PG_MAX_CONNECTIONS|0' \
    'DATABASE_MAX_IDLE_CONNS|-1' \
    'K3S_BACKUP_REL_ROOT|/absolute' \
    'K3S_BACKUP_REL_ROOT|../escape' \
    'K3S_NFS_CLIENT_CIDR|192.0.2.0/33' \
    'K3S_KEY_UID_GID|1000' \
    'K3S_REGISTRY_NAMESPACE|Bad_Name'; do
    key="${bad_case%%|*}"
    value="${bad_case#*|}"
    if k3s_fleet_validate_stage_env_value "$key" "$value" >/dev/null 2>&1; then
        fail_test "invalid stage env ${key}=${value} accepted"
    fi
done

# Strict SSH argv builder (strict options first, validated fields only).
declare -A CFG_VALUE=()
CFG_VALUE["node-b|ADDRESS"]="192.0.2.20"
CFG_VALUE["node-b|USER"]="deploy"
CFG_VALUE["node-b|PORT"]="2222"
CFG_VALUE["node-b|IDENTITY_FILE"]="/home/deploy/.ssh/id_ed25519"
CFG_VALUE["node-b|PROXY_JUMP"]="bastion.example.invalid"
k3s_fleet_build_ssh_argv node-b
ssh_argv="$(printf '%s\n' "${K3S_FLEET_SSH_ARGV[@]}" | paste -sd'|' -)"
assert_eq "$ssh_argv" \
    'ssh|-T|-o|BatchMode=yes|-o|StrictHostKeyChecking=yes|-i|/home/deploy/.ssh/id_ed25519|-p|2222|-l|deploy|-J|bastion.example.invalid|-o|HostName=192.0.2.20|node-b|bash|-s' \
    "strict SSH argv"
CFG_VALUE=()
# shellcheck disable=SC2034 # read by sourced lib/k3s-fleet.sh functions
CFG_VALUE=()
# shellcheck disable=SC2034 # read by sourced lib/k3s-fleet.sh functions
CFG_VALUE["node-b|ADDRESS"]="node-b"
# shellcheck disable=SC2034 # read by sourced lib/k3s-fleet.sh functions
CFG_VALUE["node-b|USER"]=""
k3s_fleet_build_ssh_argv node-b
ssh_argv="$(printf '%s\n' "${K3S_FLEET_SSH_ARGV[@]}" | paste -sd'|' -)"
assert_eq "$ssh_argv" \
    'ssh|-T|-o|BatchMode=yes|-o|StrictHostKeyChecking=yes|-o|HostName=node-b|node-b|bash|-s' \
    "minimal SSH argv"

relative_script="$(k3s_fleet_relative_script /srv/project /srv/project/scripts/k3s-deploy.sh)"
assert_eq "$relative_script" "scripts/k3s-deploy.sh" "relative script path"
if k3s_fleet_relative_script /srv/project /opt/outside/k3s-deploy.sh >/dev/null 2>&1; then
    fail_test "script outside project directory should fail"
fi
k3s_fleet_validate_wait_timeout 180 || fail_test "default wait timeout rejected"
for bad_timeout in 0 3601 abc; do
    if k3s_fleet_validate_wait_timeout "$bad_timeout" >/dev/null 2>&1; then
        fail_test "invalid wait timeout '${bad_timeout}' accepted"
    fi
done
assert_eq "$(k3s_fleet_action_class setup-host false)" "convergent" "setup-host action class"
assert_eq "$(k3s_fleet_action_class deploy false)" "rebuild-convergent (rebuilds images every run; not a no-op)" "deploy class"
assert_eq "$(k3s_fleet_action_class deploy true)" "convergent (--skip-build)" "deploy skip-build class"
assert_eq "$(k3s_fleet_action_class restore false)" "destructive-guarded" "restore class"

# ---------------------------------------------------------------------------
# Fake transport/command binaries and temporary project layouts
# ---------------------------------------------------------------------------
fake_bin="${tmp_dir}/fakebin"
mkdir -p "$fake_bin"

cat >"${fake_bin}/ssh" <<'FAKESSH'
#!/usr/bin/env bash
set -euo pipefail
records="${FAKE_SSH_RECORDS:?}"
state="${FAKE_SSH_STATE:?}"
mkdir -p "$records" "$state"
args=("$@")
host=""
i=1
while (( i < ${#args[@]} )); do
    case "${args[$i]}" in
        -T) i=$((i + 1)) ;;
        -i|-p|-l|-J|-o) i=$((i + 2)) ;;
        bash) break ;;
        -*) printf 'unexpected ssh option %s\n' "${args[$i]}" >&2; exit 250 ;;
        *) host="${args[$i]}"; i=$((i + 1)) ;;
    esac
done
[[ -n "$host" ]] || { printf 'fake ssh could not identify target host\n' >&2; exit 250; }
next=0
[[ -f "${state}/counter" ]] && next="$(cat "${state}/counter")"
next=$((next + 1))
printf '%s\n' "$next" >"${state}/counter"
idx="$(printf '%04d' "$next")"
printf '%s\n' "$host" >"${records}/${idx}.meta"
for arg in "$@"; do
    printf 'ARG:%s\n' "$arg" >>"${records}/${idx}.meta"
done
cat >"${records}/${idx}.stdin"
if [[ -n "${FAKE_SSH_FAIL_HOST:-}" && "${FAKE_SSH_FAIL_HOST}" == "$host" && -n "${FAKE_SSH_FAIL_PATTERN:-}" ]] &&
    grep -Fq -- "${FAKE_SSH_FAIL_PATTERN}" "${records}/${idx}.stdin"; then
    printf 'simulated ssh transport failure on %s\n' "$host" >&2
    exit 255
fi
if grep -Fq 'token_file=/var/lib/rancher/k3s/server/node-token' "${records}/${idx}.stdin"; then
    case "${FAKE_TOKEN_MODE:-}" in
        permission)
            printf 'cluster token file is present but unreadable\n' >&2
            exit 45
            ;;
        multi)
            printf 'line-one\nline-two\n'
            exit 0
            ;;
        spaces)
            printf 'bad token with space\n'
            exit 0
            ;;
    esac
    calls=0
    [[ -f "${state}/token-calls" ]] && calls="$(cat "${state}/token-calls")"
    calls=$((calls + 1))
    printf '%s\n' "$calls" >"${state}/token-calls"
    ready_after="${FAKE_TOKEN_READY_AFTER:-1}"
    if (( calls < ready_after )); then
        printf 'cluster token file is not present yet\n' >&2
        exit 44
    fi
    printf '%s\n' "${FAKE_TOKEN_VALUE:-cluster-token-SECRET-123}"
    exit 0
fi
PATH="${FAKE_BIN:?}:${PATH}" FAKE_REMOTE_HOST="$host" bash -s <"${records}/${idx}.stdin"
FAKESSH
chmod +x "${fake_bin}/ssh"

cat >"${fake_bin}/hostname" <<'FAKEHOST'
#!/usr/bin/env bash
printf '%s\n' "${FAKE_REMOTE_HOST:-${FAKE_LOCAL_HOSTNAME:-unexpected-hostname}}"
FAKEHOST
chmod +x "${fake_bin}/hostname"

cat >"${fake_bin}/sudo" <<'FAKESUDO'
#!/usr/bin/env bash
printf 'sudo %s\n' "$*" >>"${FAKE_SUDO_LOG:-/dev/null}"
exit 0
FAKESUDO
chmod +x "${fake_bin}/sudo"

cat >"${fake_bin}/kubectl" <<'FAKEKUBECTL'
#!/usr/bin/env bash
set -euo pipefail
if [[ "${1:-}" == "get" && "${2:-}" == "nodes" ]]; then
    if [[ -n "${FAKE_READINESS_OUTPUT:-}" ]]; then
        printf '%b' "${FAKE_READINESS_OUTPUT}"
    else
        printf 'node-a True\nnode-b True\nnode-c True\nnode-d True\n'
    fi
    exit 0
fi
printf 'unexpected fake kubectl: %s\n' "$*" >&2 >&2
exit 2
FAKEKUBECTL
chmod +x "${fake_bin}/kubectl"

export PATH="${fake_bin}:${PATH}"
export FAKE_BIN="$fake_bin"
export FAKE_SSH_RECORDS="${tmp_dir}/ssh-records"
export FAKE_SSH_STATE="${tmp_dir}/ssh-state"
export FAKE_STAGE_LOG="${tmp_dir}/stage.log"
export FAKE_TOKEN_READY_AFTER=1
export FAKE_STAGE_FAIL=""
export FAKE_STAGE_EXIT=7
export FAKE_SSH_FAIL_HOST=""
export FAKE_SSH_FAIL_PATTERN=""
export FAKE_TOKEN_MODE=""

reset_records() {
    rm -rf "$FAKE_SSH_RECORDS" "$FAKE_SSH_STATE"
    mkdir -p "$FAKE_SSH_RECORDS" "$FAKE_SSH_STATE"
    : >"$FAKE_STAGE_LOG"
}

make_fleet_layout() {
    local dir="$1" wde_name="${2:-web-deploy-env}" with_compose="${3:-yes}"
    local stage
    mkdir -p "${dir}/${wde_name}/scripts/lib" "${dir}/${wde_name}/deploy/k3s/values" "${dir}/backups"
    cp "${ROOT}/scripts/k3s-fleet.sh" "${dir}/${wde_name}/scripts/k3s-fleet.sh"
    cp -a "${ROOT}/scripts/lib/." "${dir}/${wde_name}/scripts/lib/"
    cp "$STARTER_VALUES" "${dir}/${wde_name}/deploy/k3s/values/starter-values.yaml"
    cp "$TEMPLATE" "${dir}/${wde_name}/deploy/k3s/.env.k3s-fleet.example"
    chmod +x "${dir}/${wde_name}/scripts/k3s-fleet.sh"
    if [[ "$with_compose" == "yes" ]]; then
        printf 'services: {}\n' >"${dir}/docker-compose.yml"
    fi
    for stage in k3s-setup-host.sh k3s-bootstrap.sh k3s-auth-keys-provision.sh k3s-auth-keys-rotate.sh \
        k3s-auth-keys-prune.sh k3s-auth-keys-emergency-rotate.sh k3s-deploy.sh k3s-backup.sh \
        k3s-down.sh k3s-restore.sh; do
        cat >"${dir}/${wde_name}/scripts/${stage}" <<'FAKESTAGE'
#!/usr/bin/env bash
set -euo pipefail
script="$(basename "$0")"
host="${K3S_HOSTNAME:-${FAKE_REMOTE_HOST:-unset}}"
printf 'STAGE\t%s\t%s\t%s\n' "$script" "$host" "$PWD" >>"${FAKE_STAGE_LOG:?}"
for arg in "$@"; do
    printf 'ARG\t%s\t%s\t%s\n' "$script" "$host" "$arg" >>"${FAKE_STAGE_LOG}"
done
env | LC_ALL=C sort |
    grep -E '^(K3S_|DATABASE_|BACKUP_DIR=|KUBECTL_BIN=|HELM_BIN=|SYSTEMCTL_BIN=|WEB_DEPLOY_SYSTEMD_DIR=|HOST_TIMER_KUBECONFIG=|POSTGRES_UPSTREAM_IMAGE=|TUNNEL_UPSTREAM_IMAGE=|POSTGRES_IMAGE=|RESET_SCHEMAS_CONFIRM=|KUBECONFIG=)' |
    while IFS= read -r line; do
        printf 'ENVLINE\t%s\t%s\t%s\n' "$script" "$host" "$line" >>"${FAKE_STAGE_LOG}"
    done || true
if [[ -n "${FAKE_STAGE_FAIL:-}" && "$script" == "$FAKE_STAGE_FAIL" ]]; then
    exit "${FAKE_STAGE_EXIT:-7}"
fi
exit 0
FAKESTAGE
        chmod +x "${dir}/${wde_name}/scripts/${stage}"
    done
    cat >"${dir}/.env" <<'ENV'
DOMAIN=example.test
AUTH_KEY_ARCHIVE_RECIPIENT=age1testrecipient0000000000000000000000000000000000000000000000000000
ENV
    chmod 600 "${dir}/.env"
    : >"${dir}/kubeconfig"
    chmod 600 "${dir}/kubeconfig"
}

write_default_profile() {
    local dir="$1" wde_name="${2:-web-deploy-env}"
    cat >"${dir}/.env.k3s-fleet" <<PROFILE
K3S_FLEET_REMOTE_DIR=${dir}
K3S_FLEET_KUBECONFIG=${dir}/kubeconfig
PROFILE
    chmod 600 "${dir}/.env.k3s-fleet"
}

LAST_RC=0
LAST_OUT=""
run_cmd() {
    LAST_OUT="${tmp_dir}/last.out"
    set +e
    "$@" >"$LAST_OUT" 2>&1
    LAST_RC=$?
    set -e
}

expect_ok() {
    local label="$1"
    shift
    run_cmd "$@"
    if (( LAST_RC != 0 )); then
        cat "$LAST_OUT" >&2
        fail_test "${label} failed (rc=${LAST_RC})"
    fi
}

expect_fail_literal() {
    local label="$1" pattern="$2"
    shift 2
    run_cmd "$@"
    if (( LAST_RC == 0 )); then
        cat "$LAST_OUT" >&2
        fail_test "${label} unexpectedly succeeded"
    fi
    if ! grep -Fq -- "$pattern" "$LAST_OUT"; then
        cat "$LAST_OUT" >&2
        fail_test "${label} did not report: ${pattern}"
    fi
}

# Recorded SSH call classification: "<type> <host>" per call in order.
record_types() {
    local meta idx host stdin type
    shopt -s nullglob
    local metas=("${FAKE_SSH_RECORDS}"/*.meta)
    shopt -u nullglob
    for meta in "${metas[@]}"; do
        idx="${meta%.meta}"
        host="$(head -n1 "$meta")"
        stdin="${idx}.stdin"
        if grep -Fq 'WANT_SHA=' "$stdin"; then
            type="preflight"
        elif grep -Fq 'token_file=/var/lib/rancher/k3s/server/node-token' "$stdin"; then
            type="token"
        elif grep -Fq 'k3s_readiness_wait' "$stdin"; then
            type="readiness"
        elif grep -Fq 'exec bash ' "$stdin"; then
            type="stage:$(grep -oE 'k3s-[a-z-]+\.sh' "$stdin" | tail -n1)"
        else
            type="unknown"
        fi
        printf '%s %s\n' "$type" "$host"
    done
}

stage_order() {
    awk -F'\t' '$1 == "STAGE" { print $2 " " $3 }' "$FAKE_STAGE_LOG"
}

assert_stage_args() {
    local script="$1" host="$2" expected="$3" label="$4" actual
    actual="$(awk -F'\t' -v s="$script" -v h="$host" '$1 == "ARG" && $2 == s && $3 == h { print $4 }' "$FAKE_STAGE_LOG" | paste -sd'|' -)"
    assert_eq "$actual" "$expected" "$label"
}

assert_stage_env_line() {
    local script="$1" host="$2" expected="$3" label="$4"
    grep -Fq -- "ENVLINE"$'\t'"${script}"$'\t'"${host}"$'\t'"${expected}" "$FAKE_STAGE_LOG" ||
        fail_test "${label}: missing stage env '${expected}' for ${script} on ${host}"
}

assert_no_stage_env_line() {
    local script="$1" host="$2" expected="$3" label="$4"
    if grep -Fq -- "ENVLINE"$'\t'"${script}"$'\t'"${host}"$'\t'"${expected}" "$FAKE_STAGE_LOG"; then
        fail_test "${label}: unexpected stage env '${expected}' for ${script} on ${host}"
    fi
}

assert_strict_ssh_records() {
    local meta idx ssh_args joined
    shopt -s nullglob
    local metas=("${FAKE_SSH_RECORDS}"/*.meta)
    shopt -u nullglob
    (( ${#metas[@]} > 0 )) || fail_test "expected SSH records"
    for meta in "${metas[@]}"; do
        idx="${meta%.meta}"
        mapfile -t ssh_args < <(sed -n 's/^ARG://p' "$meta")
        joined="$(printf '%s\n' "${ssh_args[@]}" | paste -sd'|' -)"
        if [[ "$joined" != -T\|-o\|BatchMode=yes\|-o\|StrictHostKeyChecking=yes\|* ]]; then
            fail_test "SSH argv on ${idx} missing strict leading options: ${joined}"
        fi
        if [[ "$joined" == *ProxyCommand* || "$joined" == *StrictHostKeyChecking=no* ||
            "$joined" == *StrictHostKeyChecking=accept-new* || "$joined" == *PasswordAuthentication* ]]; then
            fail_test "SSH argv on ${idx} contains a forbidden option: ${joined}"
        fi
    done
}

# ---------------------------------------------------------------------------
# Dry-run/local-validation-only behavior, profile/CLI precedence, and gating
# ---------------------------------------------------------------------------
dry_layout="${tmp_dir}/dry-layout"
make_fleet_layout "$dry_layout"
mkdir -p "${dry_layout}/profiles" "${dry_layout}/custom"
write_profile "${dry_layout}/profiles/custom.env" $'# fleet profile\nK3S_FLEET_REMOTE_DIR=/remote/global\nK3S_FLEET_SSH_USER=globaluser\nK3S_FLEET_SSH_PORT=2200\nK3S_FLEET_KUBECONFIG=/etc/rancher/k3s/k3s.yaml\nK3S_FLEET_WAIT_TIMEOUT_SECONDS=90\nK3S_FLEET_HOST_NODE_B_ADDRESS=192.0.2.20\nK3S_FLEET_HOST_NODE_B_USER=hostuser\nK3S_FLEET_HOST_NODE_B_PROJECT_DIR=/remote/node-b\nK3S_SERVER_ARGS=--from-profile'
cp "$STARTER_VALUES" "${dry_layout}/custom/values.yaml"
sed 's/^  node-a:$/  "node-a":/' "$STARTER_VALUES" >"${dry_layout}/custom/quoted.yaml"

reset_records
expect_ok "precedence dry-run" env \
    K3S_FLEET_SSH_PORT=2300 K3S_SERVER_ARGS='--from-shell value' \
    "${dry_layout}/web-deploy-env/scripts/k3s-fleet.sh" \
    --config profiles/custom.env --stage all --force --skip-build --wait-timeout 45 \
    --host-port node-b=2400 --host-user node-b=cliuser
assert_contains "$LAST_OUT" "DRY RUN (local validation only" "dry-run banner"
assert_contains "$LAST_OUT" "profile: ${dry_layout}/profiles/custom.env" "relative config resolution"
assert_contains "$LAST_OUT" "values: web-deploy-env/deploy/k3s/values/starter-values.yaml (sha256 " "default values forwarding"
assert_contains "$LAST_OUT" "topology: first-control-plane=node-a admin-target=node-b auth-key-target=node-a" "plan topology"
assert_contains "$LAST_OUT" "transport: ssh node-a user=globaluser address=ssh-config/default port=2300 proxy-jump=ssh-config/default" "node-a precedence"
assert_contains "$LAST_OUT" "transport: ssh node-b user=cliuser address=192.0.2.20 port=2400 proxy-jump=ssh-config/default" "node-b precedence"
assert_contains "$LAST_OUT" "transport: ssh node-c user=globaluser address=ssh-config/default port=2300 proxy-jump=ssh-config/default" "node-c precedence"
assert_contains "$LAST_OUT" "project-dir: /remote/global" "global project dir"
assert_contains "$LAST_OUT" "project-dir: /remote/node-b" "per-host project dir"
assert_contains "$LAST_OUT" "stage-env: K3S_SERVER_ARGS" "stage env key name shown"
assert_not_contains "$LAST_OUT" "--from-shell" "dry-run must not print stage env values"
assert_not_contains "$LAST_OUT" "--from-profile" "dry-run must not print profile stage env values"
assert_contains "$LAST_OUT" "bounded wait=45s poll=2s" "dry-run wait timeout"
assert_contains "$LAST_OUT" "--force=true" "dry-run force guard"
assert_contains "$LAST_OUT" "--skip-build=true" "dry-run skip-build guard"
assert_contains "$LAST_OUT" "class: convergent (--skip-build)" "dry-run deploy skip-build class"
assert_contains "$LAST_OUT" "action=readiness host=node-b" "dry-run readiness target"
assert_contains "$LAST_OUT" "action=bootstrap host=node-b" "dry-run bootstrap target"
assert_contains "$LAST_OUT" "action=auth-keys-provision host=node-a" "dry-run auth target"
[[ ! -e "${dry_layout}/web-deploy-env/.state/k3s-fleet.lock" ]] || fail_test "dry-run must not acquire the execute lock"
assert_eq "$(record_types | wc -l)" "0" "dry-run must make no SSH calls"
[[ ! -e "$FAKE_STAGE_LOG" || ! -s "$FAKE_STAGE_LOG" ]] || fail_test "dry-run must not execute stages"

# Empty shell values are unset and fall through to the profile.
write_profile "${tmp_dir}/fallthrough.env" "K3S_FLEET_REMOTE_DIR=${dry_layout}
K3S_FLEET_KUBECONFIG=${dry_layout}/kubeconfig
K3S_FLEET_SSH_PORT=2200"
expect_ok "empty shell fallthrough dry-run" env K3S_FLEET_SSH_PORT= \
    "${dry_layout}/web-deploy-env/scripts/k3s-fleet.sh" --config "${tmp_dir}/fallthrough.env" --stage down
assert_contains "$LAST_OUT" "transport: ssh node-b user=ssh-config/default address=ssh-config/default port=2200" "empty shell falls through"

# Default profile discovery at project root.
write_default_profile "$dry_layout"
expect_ok "default profile dry-run" "${dry_layout}/web-deploy-env/scripts/k3s-fleet.sh" --stage down
assert_contains "$LAST_OUT" "profile: ${dry_layout}/.env.k3s-fleet" "default profile discovery"
rm -f "${dry_layout}/.env.k3s-fleet"

# Relative values resolution from project root and hostname grammar failure.
expect_ok "relative values dry-run" "${dry_layout}/web-deploy-env/scripts/k3s-fleet.sh" \
    --config profiles/custom.env --values custom/values.yaml --stage down
assert_contains "$LAST_OUT" "values: custom/values.yaml (sha256 " "relative values forwarding"
expect_fail_literal "quoted host key values rejected" "bare hostname" \
    "${dry_layout}/web-deploy-env/scripts/k3s-fleet.sh" \
    --config profiles/custom.env --values custom/quoted.yaml --stage down

# Help precedence and parser/flag gating.
expect_ok "help precedence" "${dry_layout}/web-deploy-env/scripts/k3s-fleet.sh" --help --unknown --execute --dry-run
assert_contains "$LAST_OUT" "Usage: k3s-fleet.sh [options]" "help usage"
assert_contains "$LAST_OUT" "VALIDATION ONLY — NOT PREFLIGHT" "help dry-run label"
assert_contains "$LAST_OUT" "there is no admin override" "help no-admin note"
assert_contains "$LAST_OUT" "does not run the parent .env.app/.env.seed append step" "help parent-env note"

fleet_cmd="${dry_layout}/web-deploy-env/scripts/k3s-fleet.sh"
expect_fail_literal "equals-form unsupported" "unknown option: --stage=all" "$fleet_cmd" --config profiles/custom.env --stage=all
expect_fail_literal "missing stage value" "requires a non-empty value" "$fleet_cmd" --config profiles/custom.env --stage
expect_fail_literal "flag-like stage value" "does not start with '-'" "$fleet_cmd" --config profiles/custom.env --stage --force
expect_fail_literal "positional rejected" "unexpected positional argument" "$fleet_cmd" --config profiles/custom.env extra
expect_fail_literal "execute dry-run conflict" "cannot be combined" "$fleet_cmd" --config profiles/custom.env --execute --dry-run
expect_fail_literal "dry-run execute conflict" "cannot be combined" "$fleet_cmd" --config profiles/custom.env --dry-run --execute
expect_fail_literal "invalid stage" "invalid --stage" "$fleet_cmd" --config profiles/custom.env --stage nope
expect_fail_literal "deploy force gate" "--force is valid only with --stage setup-host, bootstrap, or all" \
    "$fleet_cmd" --config profiles/custom.env --stage deploy --force
expect_fail_literal "bootstrap skip-build gate" "--skip-build is valid only with --stage deploy or all" \
    "$fleet_cmd" --config profiles/custom.env --stage bootstrap --skip-build
expect_fail_literal "all reset-schemas gate" "--reset-schemas is valid only with --stage schema-reset" \
    "$fleet_cmd" --config profiles/custom.env --stage all --reset-schemas auth
expect_fail_literal "deploy yes gate" "restore flags are valid only with --stage restore" \
    "$fleet_cmd" --config profiles/custom.env --stage deploy --yes
expect_fail_literal "deploy backup-dry-run gate" "--backup-dry-run is valid only with --stage backup" \
    "$fleet_cmd" --config profiles/custom.env --stage deploy --backup-dry-run
expect_fail_literal "restore force gate" "--force is valid only with --stage setup-host, bootstrap, or all" \
    "$fleet_cmd" --config profiles/custom.env --stage restore --restore-backup full_1 --yes --force
expect_fail_literal "repeated stage final gate" "restore flags are valid only with --stage restore" \
    "$fleet_cmd" --config profiles/custom.env --stage restore --stage backup --restore-backup full_1 --yes --dry-run
expect_fail_literal "schema-reset target list required" "requires an explicit --reset-schemas LIST" \
    "$fleet_cmd" --config profiles/custom.env --stage schema-reset
expect_fail_literal "restore backup required" "requires an explicit --restore-backup TARGET" \
    "$fleet_cmd" --config profiles/custom.env --stage restore
expect_fail_literal "restore execute yes required" "--yes before any SSH/preflight or restore mutation" \
    "$fleet_cmd" --config profiles/custom.env --stage restore --restore-backup full_1 --execute
expect_fail_literal "schema-reset execute confirm required" "requires the shell-inherited RESET_SCHEMAS_CONFIRM" \
    env -u RESET_SCHEMAS_CONFIRM "$fleet_cmd" --config profiles/custom.env --stage schema-reset --reset-schemas auth --execute
expect_fail_literal "duplicate reset-schemas" "may be specified only once" \
    "$fleet_cmd" --config profiles/custom.env --stage schema-reset --reset-schemas auth --reset-schemas media
expect_fail_literal "duplicate restore target" "may be specified only once" \
    "$fleet_cmd" --config profiles/custom.env --stage restore --restore-backup full_1 --restore-backup full_2 --yes
expect_fail_literal "duplicate restore yes" "may be specified only once" \
    "$fleet_cmd" --config profiles/custom.env --stage restore --restore-backup full_1 --yes --yes
expect_fail_literal "duplicate accept-drift" "may be specified only once" \
    "$fleet_cmd" --config profiles/custom.env --stage restore --restore-backup full_1 --restore-accept-drift --restore-accept-drift --yes
expect_fail_literal "duplicate target-time" "may be specified only once" \
    "$fleet_cmd" --config profiles/custom.env --stage restore --restore-backup full_1 \
    --restore-target-time 2027-01-01T00:00:00Z --restore-target-time 2027-01-02T00:00:00Z --yes
expect_fail_literal "duplicate age secret" "may be specified only once" \
    "$fleet_cmd" --config profiles/custom.env --stage restore --restore-backup full_1 \
    --restore-age-identity-secret a --restore-age-identity-secret b --yes
expect_fail_literal "duplicate backup-dry-run" "may be specified only once" \
    "$fleet_cmd" --config profiles/custom.env --stage backup --backup-dry-run --backup-dry-run
expect_fail_literal "invalid restore time shape" "ISO-8601 UTC timestamp" \
    "$fleet_cmd" --config profiles/custom.env --stage restore --restore-backup full_1 --restore-target-time "2027-01-01 00:00:00"
expect_fail_literal "invalid restore age secret" "lowercase DNS name" \
    "$fleet_cmd" --config profiles/custom.env --stage restore --restore-backup full_1 --restore-age-identity-secret Bad_Name
expect_fail_literal "missing explicit config" "profile file not found" \
    "$fleet_cmd" --config missing-profile.env --stage down
expect_fail_literal "remote dir must be absolute" "--remote-dir must be an absolute path" \
    "$fleet_cmd" --config profiles/custom.env --remote-dir relative/dir --stage down

# Dry-run guards report presence booleans without values.
expect_ok "schema-reset dry-run with confirmation" env RESET_SCHEMAS_CONFIRM='reset auth media' \
    "$fleet_cmd" --config profiles/custom.env --stage schema-reset --reset-schemas media,auth
assert_contains "$LAST_OUT" "reset-targets=media,auth" "schema-reset order preserved"
assert_contains "$LAST_OUT" "confirmation=present (value not shown)" "schema-reset confirmation presence"
assert_not_contains "$LAST_OUT" "reset auth media" "schema-reset dry-run must not print confirmation value"
expect_ok "schema-reset dry-run missing confirmation" env -u RESET_SCHEMAS_CONFIRM \
    "$fleet_cmd" --config profiles/custom.env --stage schema-reset --reset-schemas auth,media
assert_contains "$LAST_OUT" "confirmation=absent" "schema-reset missing confirmation presence"
assert_contains "$LAST_OUT" "RESET_SCHEMAS_CONFIRM environment value for --execute" "schema-reset missing confirmation warning"
expect_ok "restore dry-run missing yes" "$fleet_cmd" --config profiles/custom.env --stage restore --restore-backup full_1 \
    --restore-target-time 2027-01-01T00:00:00Z --restore-accept-drift --restore-age-identity-secret custom-age
assert_contains "$LAST_OUT" "restore-target=full_1" "restore target plan"
assert_contains "$LAST_OUT" "target-time=2027-01-01T00:00:00Z" "restore target-time plan"
assert_contains "$LAST_OUT" "accept-drift=true" "restore drift plan"
assert_contains "$LAST_OUT" "age-identity-secret=custom-age" "restore age secret plan"
assert_contains "$LAST_OUT" "yes=absent" "restore missing yes plan"
assert_contains "$LAST_OUT" "namespace=stage .env-owned (not read by wrapper)" "restore namespace note"
assert_contains "$LAST_OUT" "restore requires --yes for --execute" "restore missing yes warning"
expect_ok "backup dry-run guard plan" "$fleet_cmd" --config profiles/custom.env --stage backup --backup-dry-run
assert_contains "$LAST_OUT" "backup-dry-run=true" "backup dry-run guard"
expect_ok "down dry-run" "$fleet_cmd" --config profiles/custom.env --stage down
assert_contains "$LAST_OUT" "class: convergent" "down class"

# ---------------------------------------------------------------------------
# Execute-mode routing, flags, guards, and fail-fast behavior
# ---------------------------------------------------------------------------
exec_layout="${tmp_dir}/exec-layout"
make_fleet_layout "$exec_layout"
write_default_profile "$exec_layout"
fleet="${exec_layout}/web-deploy-env/scripts/k3s-fleet.sh"
values_forward="web-deploy-env/deploy/k3s/values/starter-values.yaml"

reset_records
expect_ok "all execute" env FAKE_TOKEN_READY_AFTER=1 "$fleet" --execute
expected_records="$(cat <<'EOF'
preflight node-a
preflight node-b
preflight node-c
stage:k3s-setup-host.sh node-a
token node-a
stage:k3s-setup-host.sh node-b
stage:k3s-setup-host.sh node-c
preflight node-b
preflight node-b
readiness node-b
stage:k3s-bootstrap.sh node-b
preflight node-a
preflight node-b
stage:k3s-auth-keys-provision.sh node-a
stage:k3s-deploy.sh node-b
EOF
)"
assert_eq "$(record_types)" "$expected_records" "all action record order"
expected_stages="$(cat <<'EOF'
k3s-setup-host.sh node-a
k3s-setup-host.sh node-b
k3s-setup-host.sh node-c
k3s-bootstrap.sh node-b
k3s-auth-keys-provision.sh node-a
k3s-deploy.sh node-b
EOF
)"
assert_eq "$(stage_order)" "$expected_stages" "all action stage order"
assert_stage_args k3s-setup-host.sh node-a "--values|${values_forward}" "setup-host node-a args"
assert_stage_args k3s-setup-host.sh node-b "--values|${values_forward}" "setup-host node-b args"
assert_stage_args k3s-bootstrap.sh node-b "--values|${values_forward}" "bootstrap args"
assert_stage_args k3s-auth-keys-provision.sh node-a "--values|${values_forward}" "provision args"
assert_stage_args k3s-deploy.sh node-b "--values|${values_forward}" "deploy args"
assert_stage_env_line k3s-setup-host.sh node-b "K3S_TOKEN=${TOKEN_SECRET}" "joiner node-b token via stdin env"
assert_stage_env_line k3s-setup-host.sh node-c "K3S_TOKEN=${TOKEN_SECRET}" "joiner node-c token via stdin env"
assert_no_stage_env_line k3s-setup-host.sh node-a "K3S_TOKEN=" "first control plane receives no token"
assert_no_stage_env_line k3s-bootstrap.sh node-b "K3S_TOKEN=" "bootstrap receives no token"
assert_no_stage_env_line k3s-deploy.sh node-b "K3S_TOKEN=" "deploy receives no token"
assert_stage_env_line k3s-deploy.sh node-b "KUBECONFIG=${exec_layout}/kubeconfig" "deploy receives profile kubeconfig"
assert_strict_ssh_records
assert_not_contains "$LAST_OUT" "$TOKEN_SECRET" "token must not appear in commander output"
if grep -RIl -- "$TOKEN_SECRET" "${exec_layout}/web-deploy-env/.state" >/dev/null 2>&1; then
    fail_test "token leaked into local state"
fi
for meta in "${FAKE_SSH_RECORDS}"/*.meta; do
    if grep -Fq -- "$TOKEN_SECRET" "$meta"; then
        fail_test "token leaked into SSH argv/log metadata: ${meta}"
    fi
done
token_stdin_hosts="$(for stdin_file in "${FAKE_SSH_RECORDS}"/*.stdin; do
    if grep -Fq -- "$TOKEN_SECRET" "$stdin_file"; then
        idx="${stdin_file%.stdin}"
        head -n1 "${idx}.meta"
    fi
done | sort -u | paste -sd, -)"
assert_eq "$token_stdin_hosts" "node-b,node-c" "token only sent to joiners"
assert_eq "$(stat -c '%a' "${exec_layout}/web-deploy-env/.state/k3s-fleet.lock")" "600" "execute lock mode"
assert_eq "$(stat -c '%a' "${exec_layout}/web-deploy-env/.state")" "700" "state directory mode"
# Setup-host preflight carries the matrix checks (sudo yes, kubeconfig role rule
# false for control planes, env not required, remote identity checked).
setup_preflight_file="$(grep -Fl 'REL_SCRIPT=web-deploy-env/scripts/k3s-setup-host.sh' "${FAKE_SSH_RECORDS}"/*.stdin | head -n1)"
[[ -n "$setup_preflight_file" ]] || fail_test "setup-host preflight script not recorded"
assert_contains "$setup_preflight_file" "CHECK_SUDO=true" "setup-host preflight sudo"
assert_contains "$setup_preflight_file" "CHECK_KUBECONFIG=false" "setup-host preflight kubeconfig role"
assert_contains "$setup_preflight_file" "REQUIRE_ENV=false" "setup-host preflight env"
assert_contains "$setup_preflight_file" "CHECK_IDENTITY=true" "setup-host preflight remote identity"

# --force and --skip-build propagate only to their owning stages in all.
reset_records
expect_ok "all force skip-build" env FAKE_TOKEN_READY_AFTER=1 "$fleet" --execute --force --skip-build
assert_stage_args k3s-setup-host.sh node-a "--values|${values_forward}|--force" "all setup-host force propagation"
assert_stage_args k3s-bootstrap.sh node-b "--values|${values_forward}|--force" "all bootstrap force propagation"
assert_stage_args k3s-auth-keys-provision.sh node-a "--values|${values_forward}" "all provision no force/skip-build"
assert_stage_args k3s-deploy.sh node-b "--values|${values_forward}|--skip-build" "all deploy skip-build propagation"

# Deploy preflight requires .env regular mode 600; no stage may run on failure.
chmod 644 "${exec_layout}/.env"
reset_records
expect_fail_literal "deploy preflight env mode" "must be mode 600" "$fleet" --stage deploy --execute
[[ ! -s "$FAKE_STAGE_LOG" ]] || fail_test "stage must not run after preflight env mode failure"
assert_eq "$(record_types)" $'preflight node-b' "deploy env mode failure stops at preflight"
chmod 600 "${exec_layout}/.env"
mv "${exec_layout}/.env" "${exec_layout}/.env.off"
reset_records
expect_fail_literal "deploy preflight env missing" ".env is missing" "$fleet" --stage deploy --execute
[[ ! -s "$FAKE_STAGE_LOG" ]] || fail_test "stage must not run after preflight env missing failure"
mv "${exec_layout}/.env.off" "${exec_layout}/.env"
chmod 600 "${exec_layout}/.env"

# Deploy preflight matrix contents.
reset_records
expect_ok "deploy preflight record" "$fleet" --stage deploy --execute
deploy_preflight_file="$(grep -Fl 'REL_SCRIPT=web-deploy-env/scripts/k3s-deploy.sh' "${FAKE_SSH_RECORDS}"/*.stdin | head -n1)"
[[ -n "$deploy_preflight_file" ]] || fail_test "deploy preflight script not recorded"
assert_contains "$deploy_preflight_file" "CHECK_SUDO=false" "deploy preflight sudo"
assert_contains "$deploy_preflight_file" "CHECK_KUBECONFIG=true" "deploy preflight kubeconfig"
assert_contains "$deploy_preflight_file" "REQUIRE_ENV=true" "deploy preflight env"
assert_stage_args k3s-deploy.sh node-b "--values|${values_forward}" "deploy-only args"

# Restore guards: explicit target, --yes for execute, shape validation, marker
# namespace note, and verbatim option forwarding.
expect_fail_literal "restore missing target" "--stage restore requires an explicit --restore-backup TARGET" \
    "$fleet" --stage restore --yes --execute
expect_fail_literal "restore missing yes execute" "--yes before any SSH/preflight or restore mutation" \
    "$fleet" --stage restore --restore-backup backup-1 --execute
reset_records
expect_fail_literal "restore invalid time" "ISO-8601 UTC timestamp" \
    "$fleet" --stage restore --restore-backup backup-1 --restore-target-time bad --yes --execute
expect_fail_literal "restore invalid age secret" "lowercase DNS name" \
    "$fleet" --stage restore --restore-backup backup-1 --restore-age-identity-secret Bad_Name --yes --execute
[[ ! -s "$FAKE_STAGE_LOG" ]] || fail_test "restore stage must not run on validation failure"
assert_eq "$(record_types | wc -l)" "0" "restore validation failure must not contact targets"
reset_records
expect_ok "restore execute" "$fleet" --stage restore --execute \
    --restore-backup backup-1 --restore-target-time 2027-01-01T00:00:00Z \
    --restore-accept-drift --restore-age-identity-secret custom-age --yes
assert_eq "$(record_types)" $'preflight node-b\nstage:k3s-restore.sh node-b' "restore record order"
assert_stage_args k3s-restore.sh node-b \
    "--values|${values_forward}|backup-1|--target-time|2027-01-01T00:00:00Z|--accept-drift|--age-identity-secret|custom-age|--yes" \
    "restore args"
assert_no_stage_env_line k3s-restore.sh node-b "K3S_TOKEN=" "restore receives no token"

# Schema-reset guards: inherited confirmation only, verbatim list, pre-SSH
# precondition, no phrase leakage from the wrapper.
reset_records
expect_fail_literal "schema-reset execute missing confirmation" "requires the shell-inherited RESET_SCHEMAS_CONFIRM" \
    env -u RESET_SCHEMAS_CONFIRM "$fleet" --stage schema-reset --execute --reset-schemas auth,media
[[ ! -s "$FAKE_STAGE_LOG" ]] || fail_test "schema-reset stage must not run without confirmation"
assert_eq "$(record_types | wc -l)" "0" "schema-reset missing confirmation must not contact targets"
for bad_list in "auth,,media" "auth, media" "auth,auth" "Auth"; do
    expect_fail_literal "schema-reset invalid list ${bad_list}" "reset-schemas" \
        env RESET_SCHEMAS_CONFIRM='reset auth media' "$fleet" --stage schema-reset --execute --reset-schemas "$bad_list"
done
reset_records
expect_ok "schema-reset execute" env RESET_SCHEMAS_CONFIRM='reset media auth' \
    "$fleet" --stage schema-reset --execute --reset-schemas media,auth
assert_eq "$(record_types)" $'preflight node-b\nstage:k3s-deploy.sh node-b' "schema-reset record order"
assert_stage_args k3s-deploy.sh node-b \
    "--values|${values_forward}|--reset-schemas|media,auth" "schema-reset verbatim args"
assert_stage_env_line k3s-deploy.sh node-b "RESET_SCHEMAS_CONFIRM=reset media auth" "schema-reset env forwarding"
assert_not_contains "$LAST_OUT" "reset media auth" "wrapper must not print confirmation phrase"
if grep -RIl -- 'reset media auth' "${exec_layout}/web-deploy-env/.state" >/dev/null 2>&1; then
    fail_test "confirmation phrase leaked into local state"
fi
# Confirmation from profile/config is rejected rather than used.
write_profile "${tmp_dir}/confirm-profile.env" "K3S_FLEET_REMOTE_DIR=${exec_layout}
RESET_SCHEMAS_CONFIRM=reset media auth"
reset_records
expect_fail_literal "confirmation not accepted from profile" "unknown or not allowed" \
    env RESET_SCHEMAS_CONFIRM='reset media auth' "$fleet" --config "${tmp_dir}/confirm-profile.env" \
    --stage schema-reset --reset-schemas media,auth --execute
assert_eq "$(record_types | wc -l)" "0" "profile confirmation rejection happens before target contact"

# Backup stage flags and explicit new-operation behavior.
reset_records
expect_ok "backup execute dry-run flag" "$fleet" --stage backup --execute --backup-dry-run
assert_stage_args k3s-backup.sh node-b "--values|${values_forward}|--dry-run" "backup dry-run forwarding"
reset_records
expect_ok "backup execute" "$fleet" --stage backup --execute
assert_stage_args k3s-backup.sh node-b "--values|${values_forward}" "backup args"

# Down does not require .env and routes to the admin target.
mv "${exec_layout}/.env" "${exec_layout}/.env.off"
reset_records
expect_ok "down execute without env" "$fleet" --stage down --execute
assert_eq "$(record_types)" $'preflight node-b\nstage:k3s-down.sh node-b' "down record order"
assert_stage_args k3s-down.sh node-b "--values|${values_forward}" "down args"
mv "${exec_layout}/.env.off" "${exec_layout}/.env"
chmod 600 "${exec_layout}/.env"

# Every auth-key action routes to auth-key-host with the matching script.
for auth_stage in auth-keys-provision auth-keys-rotate auth-keys-prune auth-keys-emergency-rotate; do
    reset_records
    expect_ok "${auth_stage} execute" "$fleet" --stage "$auth_stage" --execute
    assert_eq "$(record_types)" "preflight node-a"$'\n'"stage:k3s-${auth_stage}.sh node-a" "${auth_stage} record order"
    assert_stage_args "k3s-${auth_stage}.sh" node-a "--values|${values_forward}" "${auth_stage} args"
done

# Bootstrap runs readiness then bootstrap on the admin target without .env.
mv "${exec_layout}/.env" "${exec_layout}/.env.off"
reset_records
expect_ok "bootstrap execute without env" "$fleet" --stage bootstrap --execute
assert_eq "$(record_types)" $'preflight node-b\npreflight node-b\nreadiness node-b\nstage:k3s-bootstrap.sh node-b' \
    "bootstrap record order"
assert_stage_args k3s-bootstrap.sh node-b "--values|${values_forward}" "bootstrap-only args"
bootstrap_preflight_file="$(grep -Fl 'REL_SCRIPT=web-deploy-env/scripts/k3s-bootstrap.sh' "${FAKE_SSH_RECORDS}"/*.stdin | head -n1)"
[[ -n "$bootstrap_preflight_file" ]] || fail_test "bootstrap preflight script not recorded"
assert_contains "$bootstrap_preflight_file" "REQUIRE_ENV=false" "bootstrap preflight does not require env"
mv "${exec_layout}/.env.off" "${exec_layout}/.env"
chmod 600 "${exec_layout}/.env"

# Setup-host-only stage stops at the barrier before any joins.
reset_records
expect_ok "setup-host execute" env FAKE_TOKEN_READY_AFTER=1 "$fleet" --stage setup-host --execute
assert_eq "$(record_types)" "$(cat <<'EOF'
preflight node-a
preflight node-b
preflight node-c
stage:k3s-setup-host.sh node-a
token node-a
stage:k3s-setup-host.sh node-b
stage:k3s-setup-host.sh node-c
preflight node-b
readiness node-b
EOF
)" "setup-host record order"

# Fail-fast on stage failure: stop at first failure, no auto-retry/cleanup.
reset_records
expect_fail_literal "all bootstrap fail-fast" "Stage failure: action='bootstrap' host='node-b' exit=7" \
    env FAKE_TOKEN_READY_AFTER=1 FAKE_STAGE_FAIL=k3s-bootstrap.sh FAKE_STAGE_EXIT=7 "$fleet" --execute
assert_eq "$LAST_RC" "7" "stage failure propagates exit status"
expected="$(cat <<'EOF'
k3s-setup-host.sh node-a
k3s-setup-host.sh node-b
k3s-setup-host.sh node-c
k3s-bootstrap.sh node-b
EOF
)"
assert_eq "$(stage_order)" "$expected" "all fail-fast stops before auth/deploy"

# Preflight transport failure rejects the whole phase before any stage mutation.
reset_records
expect_fail_literal "preflight transport failure" \
    "Preflight transport failure on node-b for setup-host (ssh exit 255)" \
    env FAKE_SSH_FAIL_HOST=node-b FAKE_SSH_FAIL_PATTERN='WANT_SHA=' "$fleet" --stage setup-host --execute
[[ ! -s "$FAKE_STAGE_LOG" ]] || fail_test "preflight transport failure must not start stage mutation"

# Ambiguous remote stage transport failure reports unknown outcome and never retries.
reset_records
expect_fail_literal "ambiguous remote outcome" \
    "Transport failure or unknown outcome for action='deploy' host='node-b' (ssh exit 255)" \
    env FAKE_SSH_FAIL_HOST=node-b FAKE_SSH_FAIL_PATTERN='exec bash' "$fleet" --stage deploy --execute
assert_eq "$LAST_RC" "255" "ambiguous transport exit status"
[[ ! -s "$FAKE_STAGE_LOG" ]] || fail_test "ambiguous transport stage must not have run locally"
assert_eq "$(record_types)" $'preflight node-b\nstage:k3s-deploy.sh node-b' \
    "ambiguous transport must not be retried"

# Local execute lock serializes same-checkout execute operations; dry-run is
# lock-free.
lock_dir="${exec_layout}/web-deploy-env/.state"
mkdir -p "$lock_dir"
lock_file="${lock_dir}/k3s-fleet.lock"
: >"$lock_file"
chmod 600 "$lock_file"
exec 8>"$lock_file"
flock -n 8 || fail_test "test could not acquire fleet lock"
reset_records
expect_fail_literal "execute lock contention" "another k3s-fleet operation is running" \
    "$fleet" --stage down --execute
[[ ! -s "$FAKE_STAGE_LOG" ]] || fail_test "locked execute must not run stages"
expect_ok "dry-run while execute lock held" "$fleet" --stage down
exec 8>&-

# Local transport: explicit ADDRESS=local requires matching identity and skips
# SSH entirely; token reaches local joiners only via local env/stdin script.
local_layout="${tmp_dir}/local-layout"
make_fleet_layout "$local_layout"
cat >"${local_layout}/.env.k3s-fleet" <<PROFILE
K3S_FLEET_REMOTE_DIR=${local_layout}
K3S_FLEET_KUBECONFIG=${local_layout}/kubeconfig
K3S_FLEET_HOST_NODE_B_ADDRESS=local
PROFILE
chmod 600 "${local_layout}/.env.k3s-fleet"
local_fleet="${local_layout}/web-deploy-env/scripts/k3s-fleet.sh"
reset_records
expect_fail_literal "local identity mismatch" "local identity (K3S_HOSTNAME or hostname -s) is 'wrong'" \
    env K3S_HOSTNAME=wrong "$local_fleet" --stage down --execute
assert_eq "$(record_types | wc -l)" "0" "local identity mismatch must not contact hosts"
reset_records
expect_ok "local down execute" env K3S_HOSTNAME=node-b "$local_fleet" --stage down --execute
assert_eq "$(stage_order)" "k3s-down.sh node-b" "local stage routing"
assert_eq "$(record_types | wc -l)" "0" "local transport must not call ssh"
assert_stage_env_line k3s-down.sh node-b "K3S_HOSTNAME=node-b" "local stage hostname"
assert_eq "$(awk -F'\t' '$1=="STAGE"{print $4}' "$FAKE_STAGE_LOG")" "$local_layout" "local stage cwd pinned to project"
write_profile "${tmp_dir}/multi-local.env" "K3S_FLEET_REMOTE_DIR=${local_layout}
K3S_FLEET_HOST_NODE_A_ADDRESS=local
K3S_FLEET_HOST_NODE_B_ADDRESS=local"
expect_fail_literal "multiple local hosts rejected" "at most one declared host" \
    env K3S_HOSTNAME=node-b "$local_fleet" --config "${tmp_dir}/multi-local.env" --stage down
reset_records
expect_ok "local mixed setup-host execute" env K3S_HOSTNAME=node-b FAKE_TOKEN_READY_AFTER=1 \
    "$local_fleet" --stage setup-host --execute
expected="$(cat <<'EOF'
preflight node-a
preflight node-c
stage:k3s-setup-host.sh node-a
token node-a
stage:k3s-setup-host.sh node-c
EOF
)"
assert_eq "$(record_types)" "$expected" "local mixed setup-host has no ssh for local node-b"
assert_eq "$(stage_order)" "$(cat <<'EOF'
k3s-setup-host.sh node-a
k3s-setup-host.sh node-b
k3s-setup-host.sh node-c
EOF
)" "local mixed setup-host stage order"
assert_stage_env_line k3s-setup-host.sh node-b "K3S_TOKEN=${TOKEN_SECRET}" "local joiner receives token via env"
assert_stage_env_line k3s-setup-host.sh node-b "K3S_HOSTNAME=node-b" "local joiner hostname export"

# Agent joiner + non-control-plane auth-key host preflight role rule.
mkdir -p "${exec_layout}/custom"
agent_values="${exec_layout}/custom/agent-values.yaml"
cat >"$agent_values" <<'YAML'
composition:
  services: [auth, media, message, speech]
publicOrigin: "https://starter.example.invalid"
hostRoles:
  node-a:
    - k3s-control-plane
    - oci-registry-host
  node-b:
    - k3s-control-plane
    - nfs-backup-export
    - backup-timer-host
  node-c:
    - k3s-control-plane
    - nfs-media-export
  node-d:
    - k3s-agent
    - auth-key-host
exportHosts:
  media: node-c
  backup: node-b
  registry: node-a
  authKeys: node-d
  backupTimer: node-b
hostPaths:
  mediaExport: /srv/web-deploy/media
  backupExport: /srv/web-deploy/backup
  registryData: /var/lib/web-deploy/registry
  authKeys: /var/lib/web-deploy/auth-keys
uidGid:
  media: "1000:1000"
  backup: "1000:1000"
  registry: "1000:1000"
YAML
expect_ok "agent fixture dry-run auth target" "$fleet" --values custom/agent-values.yaml --stage auth-keys-provision
assert_contains "$LAST_OUT" "topology: first-control-plane=node-a admin-target=node-b auth-key-target=node-d" \
    "agent fixture topology targets"
reset_records
expect_ok "agent fixture setup-host execute" env FAKE_TOKEN_READY_AFTER=1 \
    "$fleet" --values custom/agent-values.yaml --stage setup-host --execute
expected="$(cat <<'EOF'
preflight node-a
preflight node-b
preflight node-c
preflight node-d
stage:k3s-setup-host.sh node-a
token node-a
stage:k3s-setup-host.sh node-b
stage:k3s-setup-host.sh node-c
stage:k3s-setup-host.sh node-d
preflight node-b
readiness node-b
EOF
)"
assert_eq "$(record_types)" "$expected" "agent fixture preflight/stage order"
node_d_preflight="$(grep -Fl 'WANT_HOST=node-d' "${FAKE_SSH_RECORDS}"/*.stdin | head -n1)"
[[ -n "$node_d_preflight" ]] || fail_test "node-d preflight not recorded"
assert_contains "$node_d_preflight" "CHECK_KUBECONFIG=true" "non-control-plane admin role needs kubeconfig"
assert_contains "$node_d_preflight" "CHECK_IDENTITY=true" "agent preflight identity check"
node_a_preflight="$(grep -Fl 'WANT_HOST=node-a' "${FAKE_SSH_RECORDS}"/*.stdin | head -n1)"
assert_contains "$node_a_preflight" "CHECK_KUBECONFIG=false" "control-plane setup-host preflight skips pre-existing kubeconfig"
assert_stage_args k3s-setup-host.sh node-d "--values|custom/agent-values.yaml" "agent fixture values forwarding"
assert_stage_env_line k3s-setup-host.sh node-d "K3S_TOKEN=${TOKEN_SECRET}" "agent joiner receives token"

# Standalone toolkit-directory layout, relative values, and explicit SSH fields.
standalone="${tmp_dir}/standalone-layout"
make_fleet_layout "$standalone" toolkit no
mkdir -p "${standalone}/custom"
cp "$STARTER_VALUES" "${standalone}/custom/values.yaml"
: >"${standalone}/id_ed25519"
cat >"${standalone}/.env.k3s-fleet" <<PROFILE
K3S_FLEET_REMOTE_DIR=${standalone}
K3S_FLEET_KUBECONFIG=${standalone}/kubeconfig
K3S_FLEET_HOST_NODE_B_IDENTITY_FILE=${standalone}/id_ed25519
K3S_FLEET_HOST_NODE_B_USER=deploy
K3S_FLEET_HOST_NODE_B_PORT=2222
K3S_FLEET_HOST_NODE_B_PROXY_JUMP=bastion.example.invalid
K3S_FLEET_HOST_NODE_B_ADDRESS=192.0.2.20
PROFILE
chmod 600 "${standalone}/.env.k3s-fleet"
reset_records
expect_ok "standalone layout execute" "${standalone}/toolkit/scripts/k3s-fleet.sh" \
    --values custom/values.yaml --stage down --execute
assert_eq "$(record_types)" $'preflight node-b\nstage:k3s-down.sh node-b' "standalone layout record order"
assert_stage_args k3s-down.sh node-b "--values|custom/values.yaml" "standalone relative values args"
assert_eq "$(awk -F'\t' '$1=="STAGE"{print $4}' "$FAKE_STAGE_LOG")" "$standalone" "standalone project cwd"
preflight_file="$(grep -Fl 'REL_SCRIPT=toolkit/scripts/k3s-down.sh' "${FAKE_SSH_RECORDS}"/*.stdin | head -n1)"
[[ -n "$preflight_file" ]] || fail_test "standalone preflight did not use toolkit-relative script path"
meta_file="${preflight_file%.stdin}.meta"
mapfile -t ssh_args < <(sed -n 's/^ARG://p' "$meta_file")
joined="$(printf '%s\n' "${ssh_args[@]}" | paste -sd'|' -)"
assert_eq "$joined" \
    "-T|-o|BatchMode=yes|-o|StrictHostKeyChecking=yes|-i|${standalone}/id_ed25519|-p|2222|-l|deploy|-J|bastion.example.invalid|-o|HostName=192.0.2.20|node-b|bash|-s" \
    "standalone SSH deadline fields"

# Stage-env values are shell-quoted in generated stdin scripts and never
# executed by the local/remote shell, while arriving verbatim at the stage.
pwned="${tmp_dir}/pwned-marker"
rm -f "$pwned"
reset_records
dangerous_value="--disable=traefik \$(touch ${pwned}) ; echo injected"
expect_ok "shell quoting execute" env FAKE_TOKEN_READY_AFTER=1 K3S_SERVER_ARGS="$dangerous_value" \
    "$fleet" --stage setup-host --execute
[[ ! -e "$pwned" ]] || fail_test "stage-env value was executed instead of quoted"
assert_stage_env_line k3s-setup-host.sh node-a "K3S_SERVER_ARGS=${dangerous_value}" \
    "stage env value preserved verbatim through quoting"
assert_strict_ssh_records

# Token fetch retry until present, then single-line validation failure modes.
reset_records
expect_ok "token retry" env FAKE_TOKEN_READY_AFTER=2 "$fleet" --stage setup-host --execute
assert_eq "$(record_types | grep -c '^token node-a$')" "2" "token fetch retried until available"
assert_stage_env_line k3s-setup-host.sh node-b "K3S_TOKEN=${TOKEN_SECRET}" "retried token delivered to joiner"
assert_not_contains "$LAST_OUT" "$TOKEN_SECRET" "retried token not logged"

reset_records
expect_fail_literal "token permission failure fail-fast" "Cluster token fetch failed on node-a (exit 45)" \
    env FAKE_TOKEN_MODE=permission "$fleet" --stage setup-host --execute
assert_eq "$LAST_RC" "45" "token permission failure exit"
assert_eq "$(record_types | grep -c '^token node-a$')" "1" "token permission failure is not retried"

reset_records
expect_fail_literal "multi-line token rejected" "expected a single line" \
    env FAKE_TOKEN_MODE=multi "$fleet" --stage setup-host --execute
assert_eq "$LAST_RC" "1" "multi-line token exit"
reset_records
expect_fail_literal "whitespace token rejected" "whitespace is not allowed in the token" \
    env FAKE_TOKEN_MODE=spaces "$fleet" --stage setup-host --execute
assert_eq "$LAST_RC" "1" "whitespace token exit"

reset_records
expect_fail_literal "token timeout" "Timed out after 1s waiting for a non-empty cluster token from node-a" \
    env FAKE_TOKEN_READY_AFTER=999 "$fleet" --stage setup-host --execute --wait-timeout 1
expected="$(cat <<'EOF'
k3s-setup-host.sh node-a
EOF
)"
assert_eq "$(stage_order)" "$expected" "token timeout stops before joiner setup"

printf 'k3s fleet setup tests passed\n'
