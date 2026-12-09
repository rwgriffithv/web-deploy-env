#!/usr/bin/env bash
#
# Regression tests for scripts/lib/health.sh.
#
# The compose command is a stub so this runs without Docker. The wait loop's
# sleep is replaced with a no-op so failure cases finish immediately.

set -euo pipefail

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=../lib/health.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/../lib/health.sh"

tmp_dir="$(mktemp -d)"
trap 'rm -rf "$tmp_dir"' EXIT

stub="${tmp_dir}/compose"
cat >"$stub" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
if [[ "${1:-}" != "ps" || "${2:-}" != "--all" || "${3:-}" != "--format" ]]; then
    printf 'stub compose: expected ps --all --format, got: %s\n' "$*" >&2
    exit 2
fi
printf '%s\n' "${STUB_ROWS:-}"
STUB
chmod +x "$stub"

# The helper sleeps three seconds between polls; tests must not.
sleep() { :; }

fail() {
    printf 'FAIL: %s\n' "$*" >&2
    exit 1
}

# Healthy services, plus a service without a healthcheck that is running.
STUB_ROWS=$'app|running|healthy\ncaddy|running|<no value>'
export STUB_ROWS
wait_for_services 1 "$stub" || fail "healthy set should pass"

# A stopped service must fail even when the rest are healthy.
STUB_ROWS=$'app|running|healthy\ncaddy|exited|'
export STUB_ROWS
if wait_for_services 1 "$stub" 2>"$tmp_dir/err"; then
    fail "exited service should fail the wait"
fi
grep -q 'caddy (exited)' "$tmp_dir/err" ||
    fail "failure should name the stopped service"

# A service that is still starting must fail.
STUB_ROWS='app|running|starting'
export STUB_ROWS
if wait_for_services 1 "$stub" 2>"$tmp_dir/err"; then
    fail "starting health should fail the wait"
fi
grep -q 'app (health: starting)' "$tmp_dir/err" ||
    fail "failure should report the health state"

# A service that was created but never started must fail.
STUB_ROWS='app|created|'
export STUB_ROWS
if wait_for_services 1 "$stub" 2>"$tmp_dir/err"; then
    fail "created service should fail the wait"
fi
grep -q 'app (created)' "$tmp_dir/err" ||
    fail "failure should name the created service"

# An empty service list is not success; an empty project cannot be ready.
STUB_ROWS=''
export STUB_ROWS
if wait_for_services 1 "$stub" 2>"$tmp_dir/err"; then
    fail "empty service list should fail the wait"
fi

printf 'health.sh tests passed\n'
