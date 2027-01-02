#!/usr/bin/env bash
#
# Regression tests for the K3s bounded idempotency contract:
# - generic file convergence/atomic replace helpers and setup convergence
#   decision/observed-state helpers;
# - Secret/ConfigMap compare-before-apply and role metadata convergence;
# - host timer first install/no-op/changed/inactive/period-off behavior;
# - auth provision no-op validation (valid/absent/invalid/conflict cases);
# - restore target marker current shape and restore flag-drift comparisons;
# - static convergence contracts on the stage scripts.
#
# No cluster, Docker, systemd, or network is required; kubectl and systemctl
# are stubbed in a temporary PATH.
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
# shellcheck source=../lib/k3s-config.sh
# shellcheck disable=SC1091
source "${ROOT}/scripts/lib/k3s-config.sh"
# shellcheck source=../lib/k3s-idempotency.sh
# shellcheck disable=SC1091
source "${ROOT}/scripts/lib/k3s-idempotency.sh"
# shellcheck source=../lib/k3s-ops.sh
# shellcheck disable=SC1091
source "${ROOT}/scripts/lib/k3s-ops.sh"
# shellcheck source=../lib/backup-config.sh
# shellcheck disable=SC1091
source "${ROOT}/scripts/lib/backup-config.sh"
# shellcheck source=../lib/host-timer.sh
# shellcheck disable=SC1091
source "${ROOT}/scripts/lib/host-timer.sh"
# shellcheck source=../lib/key-ops.sh
# shellcheck disable=SC1091
source "${ROOT}/scripts/lib/key-ops.sh"
# shellcheck source=../lib/state.sh
# shellcheck disable=SC1091
source "${ROOT}/scripts/lib/state.sh"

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

assert_file_contains() {
    local file="$1" pattern="$2" label="$3"
    grep -Fq -- "$pattern" "$file" || fail_test "${label}: missing '${pattern}' in ${file}"
}

assert_file_not_contains() {
    local file="$1" pattern="$2" label="$3"
    if grep -Fq -- "$pattern" "$file"; then
        fail_test "${label}: unexpected '${pattern}' in ${file}"
    fi
}

# ---------------------------------------------------------------------------
# Generic file convergence and atomic replace
# ---------------------------------------------------------------------------
mkdir -p "${tmp_dir}/idem"
rendered="${tmp_dir}/idem/rendered"
target="${tmp_dir}/idem/target"
printf 'line-one\n' >"$rendered"

(
    umask 022
    idempotency_write_if_changed "$target" "$rendered" 600 ||
        fail_test "initial idempotency write failed"
    [[ "$IDEMPOTENCY_CHANGED" == true ]] || fail_test "initial write should report changed"
)
assert_eq "$(stat -c '%a' "$target")" "600" "initial write mode"
first_inode="$(stat -c '%i' "$target")"

idempotency_write_if_changed "$target" "$rendered" 600 ||
    fail_test "no-op idempotency write failed"
[[ "$IDEMPOTENCY_CHANGED" == false ]] || fail_test "unchanged write should be a no-op"
assert_eq "$(stat -c '%i' "$target")" "$first_inode" "no-op write must not replace inode"

printf 'line-two\n' >"$rendered"
idempotency_write_if_changed "$target" "$rendered" 600 ||
    fail_test "changed-content write failed"
[[ "$IDEMPOTENCY_CHANGED" == true ]] || fail_test "content change should report changed"
[[ "$(stat -c '%i' "$target")" != "$first_inode" ]] || fail_test "atomic replace should replace inode"
assert_eq "$(cat "$target")" "line-two" "changed content"
assert_eq "$(find "${tmp_dir}/idem" -maxdepth 1 -name 'target.*' -print | wc -l)" "0" "no leftover temp files"

chmod 644 "$target"
idempotency_write_if_changed "$target" "$rendered" 600 ||
    fail_test "mode-drift write failed"
[[ "$IDEMPOTENCY_CHANGED" == true ]] || fail_test "mode drift should report changed"
assert_eq "$(stat -c '%a' "$target")" "600" "mode drift corrected"

if idempotency_file_matches "$target" "$rendered" 600 0:0; then
    fail_test "owner mismatch should not match"
fi
if idempotency_normalize_mode 999 >/dev/null 2>&1; then
    fail_test "invalid octal mode should fail"
fi
assert_eq "$(idempotency_normalize_mode 0600)" "600" "mode normalization"

symlink_target="${tmp_dir}/idem/symlink-target"
ln -s "$target" "$symlink_target"
if idempotency_file_matches "$symlink_target" "$rendered" 600; then
    fail_test "symlink target must not match regular file predicate"
fi

# ---------------------------------------------------------------------------
# K3s setup convergence decision and observed-state helpers
# ---------------------------------------------------------------------------
assert_eq "$(k3s_setup_install_decision true true true true true true true false)" "noop" "healthy converged"
assert_eq "$(k3s_setup_install_decision false false false true true true true false)" "adopt" "missing marker adoption"
assert_eq "$(k3s_setup_install_decision true true true true false true true false)" "start" "disabled unit start"
assert_eq "$(k3s_setup_install_decision true true true true true false true false)" "start" "inactive unit start"
assert_eq "$(k3s_setup_install_decision false false false true true false true false)" "start" "stopped unmarked start"
assert_eq "$(k3s_setup_install_decision true true true false true true true false)" "install" "unusable binary install"
assert_eq "$(k3s_setup_install_decision true false true true true true true false)" "install" "marker config drift install"
assert_eq "$(k3s_setup_install_decision true true false true true true true false)" "install" "files drift install"
assert_eq "$(k3s_setup_install_decision false false false true true true false false)" "install" "observed mismatch install"
assert_eq "$(k3s_setup_install_decision true true true true true true true true)" "install" "force install"

hash_a="$(k3s_setup_desired_config_hash server node-a "" "--disable=traefik")"
hash_b="$(K3S_TOKEN=secret-token-value k3s_setup_desired_config_hash server node-a "" "--disable=traefik")"
assert_eq "$hash_a" "$hash_b" "desired config hash must ignore token/env"
[[ "$hash_b" != *secret-token-value* ]] || fail_test "desired config hash leaked token"

setup_files="${tmp_dir}/setup-state"
mkdir -p "$setup_files"
cat >"${setup_files}/server.service" <<'UNIT'
[Service]
ExecStart=/usr/local/bin/k3s server --secrets-encryption --write-kubeconfig-mode 0600 --node-name node-a --disable=traefik
UNIT
cat >"${setup_files}/server.env" <<'ENVF'
K3S_URL=https://node-a:6443
K3S_TOKEN=ignored-token-value
ENVF
k3s_setup_observed_matches_desired server node-a "https://node-a:6443" "--disable=traefik" \
    "${setup_files}/server.service" "${setup_files}/server.env" ||
    fail_test "matching server observed state should converge"
if k3s_setup_observed_matches_desired server node-b "https://node-a:6443" "--disable=traefik" \
    "${setup_files}/server.service" "${setup_files}/server.env"; then
    fail_test "server node mismatch should not converge"
fi
if k3s_setup_observed_matches_desired server node-a "https://node-a:6443" "--missing-arg" \
    "${setup_files}/server.service" "${setup_files}/server.env"; then
    fail_test "server args mismatch should not converge"
fi
if k3s_setup_observed_matches_desired server node-a "https://other:6443" "--disable=traefik" \
    "${setup_files}/server.service" "${setup_files}/server.env"; then
    fail_test "server URL mismatch should not converge"
fi
cat >"${setup_files}/agent.service" <<'UNIT'
[Service]
ExecStart=/usr/local/bin/k3s agent --node-name node-b --node-label=example=true
UNIT
cat >"${setup_files}/agent.env" <<'ENVF'
K3S_URL=https://node-a:6443
K3S_TOKEN=ignored-token-value
ENVF
k3s_setup_observed_matches_desired agent node-b "https://node-a:6443" "--node-label=example=true" \
    "${setup_files}/agent.service" "${setup_files}/agent.env" ||
    fail_test "matching agent observed state should converge"
printf 'K3S_URL=https://other:6443\n' >"${setup_files}/agent-mismatch.env"
if k3s_setup_observed_matches_desired agent node-b "https://node-a:6443" "--node-label=example=true" \
    "${setup_files}/agent.service" "${setup_files}/agent-mismatch.env"; then
    fail_test "agent URL mismatch should not converge"
fi
cat >"${setup_files}/marker.json" <<'JSON'
{
  "role": "server",
  "nodeName": "node-a",
  "desiredConfigHash": "abc123",
  "serviceFileSha256": "def456",
  "envFileSha256": "ghi789"
}
JSON
assert_eq "$(k3s_setup_marker_field "${setup_files}/marker.json" role)" "server" "marker role"
assert_eq "$(k3s_setup_marker_field "${setup_files}/marker.json" envFileSha256)" "ghi789" "marker env hash"
missing_marker_field="$(k3s_setup_marker_field "${setup_files}/marker.json" missing || true)"
assert_eq "$missing_marker_field" "" "missing marker field should print nothing"

# ---------------------------------------------------------------------------
# Secrets, ConfigMaps, and role metadata convergence with a kubectl stub
# ---------------------------------------------------------------------------
stub_bin="${tmp_dir}/bin"
mkdir -p "$stub_bin" "${tmp_dir}/stub-state" "${tmp_dir}/tmp"
cat >"${stub_bin}/kubectl" <<'PYSTUB'
#!/usr/bin/env python3
import base64
import os
import re
import sys
from pathlib import Path

args = sys.argv[1:]
log = Path(os.environ["STUB_KUBECTL_LOG"])
with log.open("a", encoding="utf-8") as handle:
    handle.write(" ".join(args) + "\n")
state = Path(os.environ["STUB_KUBECTL_STATE"])

namespace = None
rest = []
i = 0
while i < len(args):
    if args[i] == "-n":
        namespace = args[i + 1]
        i += 2
        continue
    rest.append(args[i])
    i += 1

def option(flag):
    if flag in rest:
        idx = rest.index(flag)
        return rest[idx + 1] if idx + 1 < len(rest) else ""
    for item in rest:
        if item.startswith(flag + "="):
            return item[len(flag) + 1:]
    return ""

cmd = rest[0] if rest else ""
if cmd == "create" and len(rest) >= 2 and rest[1] == "secret":
    name = rest[2]
    data = {}
    for item in rest[3:]:
        if item.startswith("--from-env-file="):
            path = Path(item.split("=", 1)[1])
            for line in path.read_text(encoding="utf-8").splitlines():
                if "=" in line and not line.lstrip().startswith("#"):
                    key, value = line.split("=", 1)
                    data[key] = base64.b64encode(value.encode()).decode()
        elif item.startswith("--from-file="):
            path = Path(item.split("=", 1)[1])
            data[path.name] = base64.b64encode(path.read_bytes()).decode()
    print("apiVersion: v1")
    print("kind: Secret")
    print("metadata:")
    print(f"  name: {name}")
    print("data:")
    for key in sorted(data):
        print(f"  {key}: {data[key]}")
    sys.exit(0)

if cmd == "create" and len(rest) >= 2 and rest[1] == "configmap":
    name = rest[2]
    data = {}
    for item in rest[3:]:
        if item.startswith("--from-file="):
            spec = item.split("=", 1)[1]
            if "=" in spec:
                key, path = spec.split("=", 1)
                data[key] = Path(path).read_text(encoding="utf-8")
            else:
                path = Path(spec)
                data[path.name] = path.read_text(encoding="utf-8")
    print("apiVersion: v1")
    print("kind: ConfigMap")
    print("metadata:")
    print(f"  name: {name}")
    print("data:")
    for key in sorted(data):
        print(f"  {key}: |")
        for line in data[key].splitlines():
            print(f"    {line}")
    sys.exit(0)

if cmd == "get" and len(rest) >= 3:
    kind, name = rest[1], rest[2]
    if kind == "secret":
        path = state / f"current-secret-{name}.yaml"
        if not path.exists():
            sys.exit(1)
        sys.stdout.write(path.read_text(encoding="utf-8"))
        sys.exit(0)
    if kind == "configmap":
        directory = state / f"configmap-{name}"
        template = option("-o")
        if "range" in template:
            if not directory.exists():
                sys.exit(1)
            for entry in sorted(directory.iterdir()):
                print(entry.name)
            sys.exit(0)
        match = re.search(r'index \.data "([^"]+)"', template)
        if match:
            path = directory / match.group(1)
            if not path.exists():
                sys.exit(1)
            sys.stdout.write(path.read_text(encoding="utf-8"))
            sys.exit(0)
        sys.exit(1)

if cmd == "apply":
    source = option("-f")
    if source == "-":
        content = sys.stdin.read()
        mode = "stdin"
    else:
        path = Path(source)
        content = path.read_text(encoding="utf-8")
        mode = format(path.stat().st_mode & 0o777, "03o")
    (state / "applied.yaml").write_text(content, encoding="utf-8")
    (state / "applied.mode").write_text(mode, encoding="utf-8")
    sys.exit(0)

if cmd == "patch" and len(rest) >= 3:
    kind = rest[1]
    payload = option("-p")
    (state / f"last-patch-{kind}.json").write_text(payload, encoding="utf-8")
    sys.exit(0)

sys.stderr.write("unexpected kubectl invocation: " + " ".join(args) + "\n")
sys.exit(2)
PYSTUB
chmod +x "${stub_bin}/kubectl"

export KUBECTL_BIN="${stub_bin}/kubectl"
export STUB_KUBECTL_LOG="${tmp_dir}/stub-state/kubectl.log"
export STUB_KUBECTL_STATE="${tmp_dir}/stub-state"
export TMPDIR="${tmp_dir}/tmp"
NAMESPACE="test-ns"
: >"$STUB_KUBECTL_LOG"

secret_env="${tmp_dir}/desired-secret.env"
printf 'A=alpha\nB=beta\n' >"$secret_env"
chmod 600 "$secret_env"
alpha_b64="$(printf alpha | base64 -w0)"
beta_b64="$(printf beta | base64 -w0)"

write_secret_fixture() {
    local name="$1" body="$2"
    cat >"${STUB_KUBECTL_STATE}/current-secret-${name}.yaml" <<YAML
apiVersion: v1
kind: Secret
metadata:
  name: ${name}
  annotations:
    kubectl.kubernetes.io/last-applied-configuration: |
      {"data":{"extra":"ignored"}}
data:
${body}
YAML
}

write_secret_fixture "app-db-credentials" "  A: ${alpha_b64}
  B: ${beta_b64}"
rm -f "${STUB_KUBECTL_STATE}/applied.yaml" "${STUB_KUBECTL_STATE}/applied.mode"
k3s_ops_apply_secret_if_changed "app-db-credentials" "$secret_env" ||
    fail_test "equal secret compare failed"
assert_eq "${K3S_OPS_CHANGED}" "false" "equal Secret must not apply"
[[ ! -e "${STUB_KUBECTL_STATE}/applied.yaml" ]] || fail_test "equal Secret should not call kubectl apply"

write_secret_fixture "app-db-credentials" "  A: ${alpha_b64}
  B: ${beta_b64}
  EXTRA: ${alpha_b64}"
rm -f "${STUB_KUBECTL_STATE}/last-patch-secret.json"
k3s_ops_apply_secret_if_changed "app-db-credentials" "$secret_env" ||
    fail_test "extra-key secret apply failed"
assert_eq "${K3S_OPS_CHANGED}" "true" "extra Secret key is drift"
secret_patch="$(cat "${STUB_KUBECTL_STATE}/last-patch-secret.json")"
[[ "$secret_patch" == *'"EXTRA":null'* ]] ||
    fail_test "extra Secret key patch must explicitly null stale EXTRA: ${secret_patch}"
[[ "$secret_patch" == *"\"A\":\"${alpha_b64}\""* ]] ||
    fail_test "extra Secret key patch must preserve desired A: ${secret_patch}"
[[ "$secret_patch" == *"\"B\":\"${beta_b64}\""* ]] ||
    fail_test "extra Secret key patch must preserve desired B: ${secret_patch}"

write_secret_fixture "app-db-credentials" "  A: ${beta_b64}
  B: ${beta_b64}"
rm -f "${STUB_KUBECTL_STATE}/last-patch-secret.json"
k3s_ops_apply_secret_if_changed "app-db-credentials" "$secret_env" ||
    fail_test "changed-value secret apply failed"
assert_eq "${K3S_OPS_CHANGED}" "true" "changed Secret value is drift"
secret_patch="$(cat "${STUB_KUBECTL_STATE}/last-patch-secret.json")"
[[ "$secret_patch" == *"\"A\":\"${alpha_b64}\""* ]] ||
    fail_test "changed Secret value patch must update A: ${secret_patch}"

rm -f "${STUB_KUBECTL_STATE}/current-secret-missing.yaml"
k3s_ops_apply_secret_if_changed "missing" "$secret_env" ||
    fail_test "missing secret apply failed"
assert_eq "${K3S_OPS_CHANGED}" "true" "missing Secret is drift"

# App runtime Secret projection: active key required when message is selected;
# optional rotation keys are emitted only when non-empty.
runtime_env="${tmp_dir}/app-runtime.env"
(
    unset MESSAGE_CONTENT_PREVIOUS_KEYS MESSAGE_CONTENT_MAX_KEYS
    MESSAGE_CONTENT_KEY=active-key k3s_ops_render_app_runtime_env "$runtime_env" true
) || fail_test "app runtime projection failed with active key only"
assert_eq "$(cat "$runtime_env")" "MESSAGE_CONTENT_KEY=active-key" "active-only runtime env"

(
    MESSAGE_CONTENT_KEY=active-key MESSAGE_CONTENT_PREVIOUS_KEYS="previous-key" \
        MESSAGE_CONTENT_MAX_KEYS="6" k3s_ops_render_app_runtime_env "$runtime_env" true
) || fail_test "app runtime projection failed with rotation keys"
assert_eq "$(cat "$runtime_env")" \
    $'MESSAGE_CONTENT_KEY=active-key\nMESSAGE_CONTENT_PREVIOUS_KEYS=previous-key\nMESSAGE_CONTENT_MAX_KEYS=6' \
    "rotation-key runtime env"

(
    MESSAGE_CONTENT_KEY=active-key MESSAGE_CONTENT_PREVIOUS_KEYS="   " \
        MESSAGE_CONTENT_MAX_KEYS="" k3s_ops_render_app_runtime_env "$runtime_env" true
) || fail_test "app runtime projection failed with empty optional rotation keys"
assert_eq "$(cat "$runtime_env")" "MESSAGE_CONTENT_KEY=active-key" "empty optional keys must be omitted"

(
    unset MESSAGE_CONTENT_KEY MESSAGE_CONTENT_PREVIOUS_KEYS MESSAGE_CONTENT_MAX_KEYS
    k3s_ops_render_app_runtime_env "$runtime_env" false
) || fail_test "app runtime projection should allow core-only selection"
assert_eq "$(wc -c <"$runtime_env")" "0" "core-only runtime env must be empty"

if (
    unset MESSAGE_CONTENT_KEY MESSAGE_CONTENT_PREVIOUS_KEYS MESSAGE_CONTENT_MAX_KEYS
    k3s_ops_render_app_runtime_env "$runtime_env" true
) >/dev/null 2>"${tmp_dir}/runtime-missing.err"; then
    fail_test "message-selected app runtime projection without active key should fail"
fi
assert_file_contains "${tmp_dir}/runtime-missing.err" "MESSAGE_CONTENT_KEY is required" \
    "missing active content key diagnostic"

if k3s_ops_render_app_runtime_env "$runtime_env" maybe >/dev/null 2>&1; then
    fail_test "invalid message flag should fail"
fi

runtime_digest() {
    python3 -c 'import json,sys; print(json.load(sys.stdin)["expectedObjects"]["secrets"]["app-runtime-secrets"])' <<<"$1"
}
expected_keys_digest() {
    python3 -c 'import hashlib,sys; print(hashlib.sha256(("\n".join(sorted(sys.argv[1:])) + "\n").encode()).hexdigest())' "$@"
}
bootstrap_project="${tmp_dir}/bootstrap-state-project"
mkdir -p "$bootstrap_project"
bootstrap_state="$(
    unset MESSAGE_CONTENT_PREVIOUS_KEYS MESSAGE_CONTENT_MAX_KEYS
    MESSAGE_CONTENT_KEY=active-key k3s_ops_expected_bootstrap_state_json \
        "${ROOT}/deploy/service-catalog.json" "$ROOT" "$bootstrap_project" message
)" || fail_test "bootstrap state failed with active content key only"
assert_eq "$(runtime_digest "$bootstrap_state")" \
    "$(expected_keys_digest MESSAGE_CONTENT_KEY)" \
    "bootstrap state runtime key set without rotation keys"

bootstrap_state="$(
    MESSAGE_CONTENT_KEY=active-key MESSAGE_CONTENT_PREVIOUS_KEYS=previous-key \
        MESSAGE_CONTENT_MAX_KEYS=6 k3s_ops_expected_bootstrap_state_json \
        "${ROOT}/deploy/service-catalog.json" "$ROOT" "$bootstrap_project" message
)" || fail_test "bootstrap state failed with rotation keys"
assert_eq "$(runtime_digest "$bootstrap_state")" \
    "$(expected_keys_digest MESSAGE_CONTENT_KEY MESSAGE_CONTENT_PREVIOUS_KEYS MESSAGE_CONTENT_MAX_KEYS)" \
    "bootstrap state runtime key set includes rotation keys"

bootstrap_state="$(
    MESSAGE_CONTENT_KEY=active-key MESSAGE_CONTENT_PREVIOUS_KEYS="   " \
        MESSAGE_CONTENT_MAX_KEYS="" k3s_ops_expected_bootstrap_state_json \
        "${ROOT}/deploy/service-catalog.json" "$ROOT" "$bootstrap_project" message
)" || fail_test "bootstrap state failed with blank rotation keys"
assert_eq "$(runtime_digest "$bootstrap_state")" \
    "$(expected_keys_digest MESSAGE_CONTENT_KEY)" \
    "bootstrap state ignores blank optional rotation keys"

bootstrap_state="$(
    unset MESSAGE_CONTENT_KEY MESSAGE_CONTENT_PREVIOUS_KEYS MESSAGE_CONTENT_MAX_KEYS
    k3s_ops_expected_bootstrap_state_json \
        "${ROOT}/deploy/service-catalog.json" "$ROOT" "$bootstrap_project"
)" || fail_test "bootstrap state failed for core-only selection"
assert_eq "$(runtime_digest "$bootstrap_state")" "$(expected_keys_digest)" \
    "core-only bootstrap state has empty runtime key set"

configmap_source="${tmp_dir}/initdb-provision.sh"
printf '#!/bin/sh\necho initdb\n' >"$configmap_source"
configmap_dir="${STUB_KUBECTL_STATE}/configmap-initdb-owner"
mkdir -p "$configmap_dir"
cp "$configmap_source" "${configmap_dir}/01-provision.sh"
rm -f "${STUB_KUBECTL_STATE}/applied.yaml" "${STUB_KUBECTL_STATE}/applied.mode"
k3s_ops_apply_configmap_from_file "initdb-owner" "01-provision.sh" "$configmap_source" ||
    fail_test "equal configmap compare failed"
assert_eq "${K3S_OPS_CHANGED}" "false" "equal ConfigMap must not apply"
[[ ! -e "${STUB_KUBECTL_STATE}/applied.yaml" ]] || fail_test "equal ConfigMap should not call kubectl apply"

printf 'extra\n' >"${configmap_dir}/extra.txt"
k3s_ops_apply_configmap_from_file "initdb-owner" "01-provision.sh" "$configmap_source" ||
    fail_test "extra-key configmap apply failed"
assert_eq "${K3S_OPS_CHANGED}" "true" "extra ConfigMap key is drift"
rm -f "${configmap_dir}/extra.txt"
printf 'different\n' >"${configmap_dir}/01-provision.sh"
k3s_ops_apply_configmap_from_file "initdb-owner" "01-provision.sh" "$configmap_source" ||
    fail_test "changed configmap apply failed"
assert_eq "${K3S_OPS_CHANGED}" "true" "changed ConfigMap value is drift"

if command -v yq >/dev/null 2>&1; then
    : >"$STUB_KUBECTL_LOG"
    # shellcheck disable=SC2034 # read by sourced k3s-ops/state functions
    VALUES_FILE="${ROOT}/deploy/k3s/values/starter-values.yaml"
    # shellcheck disable=SC2034 # read by sourced k3s-ops functions
    STATE_DIR="${tmp_dir}/project/.state"
    # shellcheck disable=SC2034 # read by sourced k3s-ops functions
    NAMESPACE="test-ns"
    k3s_ops_write_role_metadata || fail_test "role metadata first write failed"
    [[ "$IDEMPOTENCY_CHANGED" == true ]] || fail_test "first role metadata write should report changed"
    role_meta="$(k3s_ops_role_metadata_path)"
    assert_eq "$(stat -c '%a' "$role_meta")" "600" "role metadata mode"
    assert_file_contains "$role_meta" '"node-a"' "role metadata hosts"
    role_meta_inode="$(stat -c '%i' "$role_meta")"
    k3s_ops_write_role_metadata || fail_test "role metadata second write failed"
    [[ "$IDEMPOTENCY_CHANGED" == false ]] || fail_test "unchanged role metadata should be no-op"
    assert_eq "$(stat -c '%i' "$role_meta")" "$role_meta_inode" "role metadata no-op inode"
    assert_file_not_contains "$STUB_KUBECTL_LOG" "apply -f -" "role metadata should not call kubectl"
else
    printf 'SKIP: yq not available; role metadata convergence check deferred to CI/host.\n'
fi

# ---------------------------------------------------------------------------
# Host timer convergence with a systemctl stub
# ---------------------------------------------------------------------------
cat >"${stub_bin}/systemctl" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$*" >>"${HOST_TIMER_STUB_LOG:?}"
case "${1:-}" in
    is-enabled|is-active)
        if [[ -e "${HOST_TIMER_STUB_STATE:?}/inactive" ]]; then
            exit 1
        fi
        exit 0
        ;;
    start|restart)
        rm -f "${HOST_TIMER_STUB_STATE}/inactive"
        exit 0
        ;;
    daemon-reload|stop|disable|enable)
        exit 0
        ;;
    list-timers)
        printf 'now %s now - %s\n' "${HOST_TIMER_STUB_UNIT:?}" "${HOST_TIMER_STUB_UNIT:?}"
        exit 0
        ;;
    *)
        exit 0
        ;;
esac
STUB
chmod +x "${stub_bin}/systemctl"

export HOST_TIMER_STUB_LOG="${tmp_dir}/systemctl.log"
export HOST_TIMER_STUB_STATE="${tmp_dir}/systemctl-state"
mkdir -p "$HOST_TIMER_STUB_STATE"
# shellcheck disable=SC2034 # read by sourced host-timer functions
SYSTEMCTL_BIN="${stub_bin}/systemctl"
WEB_DEPLOY_SYSTEMD_DIR="${tmp_dir}/systemd"
SUBMODULE_DIR="$ROOT"
PROJECT_DIR="${tmp_dir}/timer-project"
# shellcheck disable=SC2034 # read by sourced host-timer functions
DEPLOYMENT_NAME="timer-test"
timer_base="web-deploy-k3s-backup-${DEPLOYMENT_NAME}"
export HOST_TIMER_STUB_UNIT="${timer_base}.timer"
values_file="${ROOT}/deploy/k3s/values/starter-values.yaml"
mkdir -p "$PROJECT_DIR" "$WEB_DEPLOY_SYSTEMD_DIR"
# shellcheck disable=SC2034 # read by sourced backup-config functions
BACKUP_PERIOD="24h"
: >"$HOST_TIMER_STUB_LOG"

install_k3s_backup_timer "$timer_base" "${ROOT}/scripts/k3s/backup.sh" "$values_file" >/dev/null ||
    fail_test "first timer install failed"
assert_file_contains "$HOST_TIMER_STUB_LOG" "daemon-reload" "first timer install reload"
assert_file_contains "$HOST_TIMER_STUB_LOG" "restart ${timer_base}.timer" "first timer install restart"
assert_eq "$(stat -c '%a' "${WEB_DEPLOY_SYSTEMD_DIR}/${timer_base}.service")" "644" "service unit mode"
service_inode="$(stat -c '%i' "${WEB_DEPLOY_SYSTEMD_DIR}/${timer_base}.service")"
timer_inode="$(stat -c '%i' "${WEB_DEPLOY_SYSTEMD_DIR}/${timer_base}.timer")"

: >"$HOST_TIMER_STUB_LOG"
install_k3s_backup_timer "$timer_base" "${ROOT}/scripts/k3s/backup.sh" "$values_file" >/dev/null ||
    fail_test "second timer install failed"
assert_file_not_contains "$HOST_TIMER_STUB_LOG" "daemon-reload" "unchanged timer no reload"
assert_file_not_contains "$HOST_TIMER_STUB_LOG" "restart " "unchanged timer no restart"
assert_file_not_contains "$HOST_TIMER_STUB_LOG" "enable " "unchanged timer no enable"
assert_eq "$(stat -c '%i' "${WEB_DEPLOY_SYSTEMD_DIR}/${timer_base}.service")" "$service_inode" \
    "unchanged timer unit must not be rewritten"

: >"$HOST_TIMER_STUB_LOG"
BACKUP_PERIOD="12h"
install_k3s_backup_timer "$timer_base" "${ROOT}/scripts/k3s/backup.sh" "$values_file" >/dev/null ||
    fail_test "changed timer install failed"
assert_file_contains "$HOST_TIMER_STUB_LOG" "daemon-reload" "changed timer reload"
assert_file_contains "$HOST_TIMER_STUB_LOG" "restart ${timer_base}.timer" "changed timer restart"
assert_eq "$(stat -c '%i' "${WEB_DEPLOY_SYSTEMD_DIR}/${timer_base}.service")" "$service_inode" \
    "period change should not rewrite unchanged service unit"
[[ "$(stat -c '%i' "${WEB_DEPLOY_SYSTEMD_DIR}/${timer_base}.timer")" != "$timer_inode" ]] ||
    fail_test "changed timer unit should be rewritten"

touch "${HOST_TIMER_STUB_STATE}/inactive"
: >"$HOST_TIMER_STUB_LOG"
install_k3s_backup_timer "$timer_base" "${ROOT}/scripts/k3s/backup.sh" "$values_file" >/dev/null ||
    fail_test "inactive timer convergence failed"
assert_file_not_contains "$HOST_TIMER_STUB_LOG" "daemon-reload" "inactive unchanged timer no reload"
assert_file_contains "$HOST_TIMER_STUB_LOG" "enable ${timer_base}.timer" "inactive timer enable"
assert_file_contains "$HOST_TIMER_STUB_LOG" "start ${timer_base}.timer" "inactive timer start"

# shellcheck disable=SC2034 # read by sourced backup-config functions
BACKUP_PERIOD="off"
: >"$HOST_TIMER_STUB_LOG"
install_k3s_backup_timer "$timer_base" "${ROOT}/scripts/k3s/backup.sh" "$values_file" >/dev/null ||
    fail_test "first timer disable failed"
assert_file_contains "$HOST_TIMER_STUB_LOG" "disable ${timer_base}.timer" "timer disable"
assert_file_contains "$HOST_TIMER_STUB_LOG" "daemon-reload" "removed timer reload"
[[ ! -e "${WEB_DEPLOY_SYSTEMD_DIR}/${timer_base}.timer" ]] || fail_test "timer unit not removed"
[[ ! -e "${WEB_DEPLOY_SYSTEMD_DIR}/${timer_base}.service" ]] || fail_test "service unit not removed"

: >"$HOST_TIMER_STUB_LOG"
install_k3s_backup_timer "$timer_base" "${ROOT}/scripts/k3s/backup.sh" "$values_file" >/dev/null ||
    fail_test "second timer disable failed"
assert_eq "$(wc -l <"$HOST_TIMER_STUB_LOG")" "0" "off timer rerun should make no systemctl calls"

# ---------------------------------------------------------------------------
# Auth provision no-op validation
# ---------------------------------------------------------------------------
SUBMODULE_DIR="${tmp_dir}/key-project"
PROJECT_DIR="$SUBMODULE_DIR"
mkdir -p "${SUBMODULE_DIR}/.state/key-ops" "$SUBMODULE_DIR/empty-state"
# Use a clean project-local state dir by removing the shared state json check
# directory until needed.
rmdir "${SUBMODULE_DIR}/.state/key-ops"

key_status() {
    local dir="$1"
    HOST_AUTH_KEY_DIR="$dir" key_ops_provision_noop_status "$dir"
}

valid_key_dir() {
    local dir="$1"
    rm -rf "$dir"
    mkdir -p "$dir"
    cat >"${dir}/keys.json" <<'JSON'
{
  "version": 1,
  "activeKid": "kid-active",
  "keys": [
    {"kid": "kid-active", "status": "active", "createdAt": 1, "activatedAt": 1}
  ]
}
JSON
    printf 'PRIVATE KEY TEST\n' >"${dir}/kid-active.pem"
    chmod 600 "${dir}/keys.json" "${dir}/kid-active.pem"
}

expect_status_failure() {
    local dir="$1" pattern="$2" label="$3" err
    err="${tmp_dir}/key-status.err"
    if key_status "$dir" >"${tmp_dir}/key-status.out" 2>"$err"; then
        fail_test "${label}: expected failure"
    fi
    grep -Fq -- "$pattern" "$err" || fail_test "${label}: missing diagnostic '${pattern}' (got: $(cat "$err"))"
    [[ -z "$(cat "${tmp_dir}/key-status.out")" ]] || fail_test "${label}: failure must not print a status"
}

empty_key_dir="${tmp_dir}/keys-empty"
mkdir -p "$empty_key_dir"
assert_eq "$(key_status "$empty_key_dir")" "absent" "empty key dir provision status"
touch "${empty_key_dir}/.key-ops.lock"
assert_eq "$(key_status "$empty_key_dir")" "absent" "lock-only key dir provision status"
touch "${empty_key_dir}/stray.pem"
expect_status_failure "$empty_key_dir" "unexpected file without keys.json" "stray file without keys.json"

valid_dir="${tmp_dir}/keys-valid"
valid_key_dir "$valid_dir"
assert_eq "$(key_status "$valid_dir")" "noop" "valid keys provision status"
touch "${valid_dir}/.key-ops.lock"
assert_eq "$(key_status "$valid_dir")" "noop" "valid keys with lock file provide status"

pending_dir="${tmp_dir}/keys-pending"
valid_key_dir "$pending_dir"
touch "${pending_dir}/pending-operation.json"
expect_status_failure "$pending_dir" "pending-operation.json exists" "pending marker"

sentinel_dir="${tmp_dir}/keys-sentinel"
valid_key_dir "$sentinel_dir"
touch "${sentinel_dir}/.k3s-operation-sentinel"
expect_status_failure "$sentinel_dir" "leftover .k3s-operation-sentinel" "sentinel"

mode_dir="${tmp_dir}/keys-mode"
valid_key_dir "$mode_dir"
chmod 644 "${mode_dir}/keys.json"
expect_status_failure "$mode_dir" "keys.json must be mode 0600" "keys.json mode"

pem_mode_dir="${tmp_dir}/keys-pem-mode"
valid_key_dir "$pem_mode_dir"
chmod 640 "${pem_mode_dir}/kid-active.pem"
expect_status_failure "$pem_mode_dir" "key file must be mode 0600" "key file mode"

missing_pem_dir="${tmp_dir}/keys-missing-pem"
valid_key_dir "$missing_pem_dir"
rm -f "${missing_pem_dir}/kid-active.pem"
expect_status_failure "$missing_pem_dir" "referenced key file missing" "missing PEM"

extra_pem_dir="${tmp_dir}/keys-extra-pem"
valid_key_dir "$extra_pem_dir"
printf 'STALE\n' >"${extra_pem_dir}/kid-stale.pem"
chmod 600 "${extra_pem_dir}/kid-stale.pem"
expect_status_failure "$extra_pem_dir" "unexpected unreferenced key file" "extra PEM"

symlink_keys_dir="${tmp_dir}/keys-symlink"
valid_key_dir "$symlink_keys_dir"
mv "${symlink_keys_dir}/keys.json" "${symlink_keys_dir}/keys.real.json"
ln -s "${symlink_keys_dir}/keys.real.json" "${symlink_keys_dir}/keys.json"
expect_status_failure "$symlink_keys_dir" "keys.json is missing or not a regular non-symlink file" "symlink keys.json"
rm -f "${symlink_keys_dir}/keys.json"

bad_json_dir="${tmp_dir}/keys-bad-json"
valid_key_dir "$bad_json_dir"
printf '{not json\n' >"${bad_json_dir}/keys.json"
chmod 600 "${bad_json_dir}/keys.json"
expect_status_failure "$bad_json_dir" "keys.json is not valid JSON" "invalid JSON"

bad_version_dir="${tmp_dir}/keys-bad-version"
valid_key_dir "$bad_version_dir"
sed -i 's/"version": 1/"version": 2/' "${bad_version_dir}/keys.json"
expect_status_failure "$bad_version_dir" "keys.json version must be 1" "bad version"

multi_active_dir="${tmp_dir}/keys-multi-active"
valid_key_dir "$multi_active_dir"
cat >"${multi_active_dir}/keys.json" <<'JSON'
{
  "version": 1,
  "activeKid": "kid-active",
  "keys": [
    {"kid": "kid-active", "status": "active"},
    {"kid": "kid-second", "status": "active"}
  ]
}
JSON
chmod 600 "${multi_active_dir}/keys.json"
printf 'PRIVATE KEY TEST\n' >"${multi_active_dir}/kid-second.pem"
chmod 600 "${multi_active_dir}/kid-second.pem"
expect_status_failure "$multi_active_dir" "exactly one active key" "multiple active keys"

state_root="${SUBMODULE_DIR}/.state/key-ops"
mkdir -p "$state_root"
printf '{"operationId":"op","kind":"provision"}\n' >"${state_root}/op.json"
expect_status_failure "$valid_dir" "run state exists" "run state conflict"
rm -f "${state_root}/op.json"
expect_status_failure "${tmp_dir}/keys-does-not-exist" "key directory is missing" "missing key directory"

# ---------------------------------------------------------------------------
# Restore marker current shape and restore flag-drift checks
# ---------------------------------------------------------------------------
marker_path="${tmp_dir}/restore-target-test-ns.json"
state_write_restore_target "$marker_path" "full_20270101T000000Z_1" "test-ns" \
    "2027-01-01T00:00:01Z" "2027-01-01T00:05:00Z" "true" ||
    fail_test "restore target 6-arg write failed"
assert_eq "$(stat -c '%a' "$marker_path")" "600" "restore marker mode"
assert_eq "$(state_json_get "$marker_path" backupId)" "full_20270101T000000Z_1" "restore marker backupId"
assert_eq "$(state_json_get "$marker_path" target)" "test-ns" "restore marker target"
assert_eq "$(state_json_get "$marker_path" targetTime)" "2027-01-01T00:05:00Z" "restore marker targetTime"
assert_eq "$(state_json_get "$marker_path" acceptDrift)" "true" "restore marker acceptDrift"
assert_file_not_contains "$marker_path" "ageIdentitySecret" "restore marker removed age secret"

legacy_marker="${tmp_dir}/restore-target-legacy.json"
state_write_restore_target "$legacy_marker" "full_20270101T000000Z_2" "legacy" \
    "2027-01-01T00:00:01Z" "2027-01-01T00:06:00Z" ||
    fail_test "restore target 5-arg write failed"
assert_eq "$(state_json_get "$legacy_marker" targetTime)" "2027-01-01T00:06:00Z" "5-arg marker targetTime"

# shellcheck disable=SC2016 # literal shell source patterns
assert_file_contains "${ROOT}/scripts/k3s/restore.sh" 'marker_time="$(state_json_get "$MARKER" targetTime' \
    "restore marker targetTime comparison"
# shellcheck disable=SC2016 # literal shell source patterns
assert_file_contains "${ROOT}/scripts/k3s/restore.sh" 'marker_drift="$(state_json_get "$MARKER" acceptDrift' \
    "restore marker acceptDrift comparison"
# shellcheck disable=SC2016 # literal shell source patterns
assert_file_contains "${ROOT}/scripts/k3s/restore.sh" 'marker_removed_age="$(state_json_get "$MARKER" ageIdentitySecret' \
    "restore marker rejects removed age field"
assert_file_not_contains "${ROOT}/scripts/k3s/restore.sh" "--age-identity-secret" "restore removed age flag"
# shellcheck disable=SC2016 # literal shell source patterns
assert_file_contains "${ROOT}/scripts/k3s/restore.sh" 'state_write_restore_target "$MARKER" "$BACKUP_ID" "$NAMESPACE" "$STARTED_AT" "$TARGET_TIME"' \
    "restore marker writes current shape"

# ---------------------------------------------------------------------------
# Static convergence contracts on stage scripts/libs
# ---------------------------------------------------------------------------
setup_script="${ROOT}/scripts/k3s/setup-host.sh"
assert_file_contains "$setup_script" 'k3s_setup_install_decision' "setup-host decision helper"
assert_file_contains "$setup_script" 'INSTALL_MARKER="/etc/web-deploy/k3s-install-state.json"' "setup-host marker path"
assert_file_contains "$setup_script" 'root_install_if_changed' "setup-host compare-before-write"
assert_file_contains "$setup_script" 'Pinned upstream image already present' "setup-host pinned skip"
assert_file_contains "$setup_script" 'exportfs -v' "setup-host export verification"
# shellcheck disable=SC2016 # literal shell source pattern
assert_file_contains "$setup_script" 'if [[ "$REGISTRY_CHANGED" == true && "$installer_restarted" != true && "$unit_was_active" == true ]]; then' \
    "setup-host registry restart is conditional"
# shellcheck disable=SC2016 # literal shell source pattern
assert_eq "$(grep -Fc 'run_root systemctl restart "$k3s_unit"' "$setup_script")" "1" \
    "setup-host single conditional K3s restart site"
assert_eq "$(grep -Fc 'run_root exportfs -ra' "$setup_script")" "1" \
    "setup-host single conditional exportfs reload site"
# shellcheck disable=SC2016 # literal shell source pattern
assert_file_contains "$setup_script" 'if [[ "$exports_changed" == true || "$export_active" != true ]]; then' \
    "setup-host export reload is conditional"
if grep -Eq '^\s*run_root (tee|install).*registries\.yaml' "$setup_script"; then
    fail_test "setup-host must not unconditionally overwrite registries.yaml"
fi

bootstrap_script="${ROOT}/scripts/k3s/bootstrap.sh"
assert_file_contains "$bootstrap_script" 'k3s_readiness_check_declared_nodes' "bootstrap readiness owner"
assert_file_contains "$bootstrap_script" 'k3s_ops_apply_secret_if_changed' "bootstrap secret convergence"
assert_file_contains "$bootstrap_script" 'k3s_ops_render_app_runtime_env' "bootstrap app runtime projection owner"
assert_file_contains "$bootstrap_script" 'k3s_ops_apply_configmap_files' "bootstrap configmap convergence"
assert_file_contains "$bootstrap_script" 'cleanup_bootstrap' "bootstrap probe cleanup trap"
assert_file_not_contains "$bootstrap_script" 'install_host_backup_timer' "bootstrap must not own host backup timer"
readiness_line="$(grep -n 'k3s_readiness_check_declared_nodes' "$bootstrap_script" | head -n1 | cut -d: -f1)"
role_meta_line="$(grep -n 'k3s_ops_write_role_metadata' "$bootstrap_script" | tail -n1 | cut -d: -f1)"
(( readiness_line < role_meta_line )) ||
    fail_test "bootstrap must check node readiness before writing role metadata"

deploy_script="${ROOT}/scripts/k3s/deploy.sh"
# shellcheck disable=SC2016 # literal shell source pattern
assert_file_contains "$deploy_script" 'idempotency_write_if_changed "$digest_file"' "deploy digest convergence"
assert_file_contains "$deploy_script" 'install_k3s_backup_timer' "deploy timer owner"

for key_script in k3s/auth-keys-provision.sh k3s/auth-keys-rotate.sh k3s/auth-keys-prune.sh k3s/auth-keys-emergency-rotate.sh; do
    assert_file_contains "${ROOT}/scripts/${key_script}" 'lib/key-ops.sh' "key script key-ops source"
    assert_file_contains "${ROOT}/scripts/${key_script}" 'lib/k3s-auth-key-script.sh' "key script workflow source"
done
assert_file_contains "${ROOT}/scripts/lib/k3s-auth-key-script.sh" 'key_ops_provision_noop_status' "K3s provision no-op parity"
assert_file_contains "${ROOT}/scripts/lib/k3s-auth-key-script.sh" 'k3s_ops_apply_secret_yaml_if_changed' "K3s provision Secret heal compare"
assert_file_contains "${ROOT}/scripts/lib/auth-key-script.sh" 'key_ops_provision_noop_status' "Compose provision no-op parity"
assert_file_contains "${ROOT}/scripts/lib/key-ops.sh" 'key_ops_capture_archive_locked' "key archive lock owner"

printf 'k3s idempotency tests passed\n'
