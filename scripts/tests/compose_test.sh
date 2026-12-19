#!/usr/bin/env bash
#
# Regression tests for deployment wiring drift: the Compose service set and
# message service env, the Caddy edge boundary, message env-template seeds,
# and the lifecycle scripts' message data-dir/token handling.
#
set -euo pipefail

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd -- "${SCRIPT_DIR}/../.." && pwd)"

tmp_dir="$(mktemp -d)"
trap 'rm -rf "$tmp_dir"' EXIT

fail_test() {
    printf 'FAIL: %s\n' "$*" >&2
    exit 1
}

assert_grep() {
    local pattern="$1" file="$2" label="$3"
    grep -Eq -- "$pattern" "$file" || fail_test "${label}: missing pattern '${pattern}' in ${file}"
}

assert_file_grep() {
    local pattern="$1" file="$2" label="$3"
    [[ -f "$file" ]] || fail_test "${label}: missing file ${file}"
    assert_grep "$pattern" "$file" "$label"
}

# Compose's top-level service set is exact; adding a service requires updating
# the service table, env wiring, and health checks deliberately.
compose="${ROOT}/templates/docker-compose.yml"
actual_services="$(
    awk '
        /^services:/ { in_services = 1; next }
        in_services && /^[^[:space:]]/ { in_services = 0 }
        in_services && /^  [[:alnum:]_-]+:$/ {
            name = $0
            sub(/^  /, "", name)
            sub(/:$/, "", name)
            print name
        }
    ' "$compose" | sort
)"
expected_services="$(printf '%s\n' app auth caddy media message seed speech tunnel | sort)"
[[ "$actual_services" == "$expected_services" ]] ||
    fail_test "unexpected Compose services: expected '${expected_services//$'\n'/ }', got '${actual_services//$'\n'/ }'"

# Message service wiring in Compose: build, own volume, own env file, backend
# network, auth dependency, healthcheck, and explicit token forwarding.
message_block="$(awk '/^  message:$/{flag=1} flag && /^  [a-zA-Z0-9_-]+:$/ && !/^  message:$/{exit} flag{print}' "$compose")"
[[ -n "$message_block" ]] || fail_test "message service block not found"
for pattern in \
    'SERVICE_DIR=message-server' \
    'HOST_MESSAGE_DATA_DIR:-\./data/message}:/app/data/message' \
    '\.env\.message' \
    'MESSAGE_PORT=\$\{MESSAGE_PORT:-8084\}' \
    'MESSAGE_API_TOKEN=\$\{MESSAGE_API_TOKEN:-\}' \
    'AUTH_SERVICE_URL=http://auth:\$\{AUTH_PORT:-8082\}' \
    'stop_grace_period: 60s' \
    'condition: service_healthy' \
    '/app/server.*healthcheck' \
    '^      - backend$'; do
    grep -Eq -- "$pattern" <<<"$message_block" ||
        fail_test "message service block missing '${pattern}'"
done

# App and seed receive the message URL/token; seed waits for message health.
[[ "$(grep -Ec -- 'MESSAGE_SERVICE_URL=http://message:\$\{MESSAGE_PORT:-8084\}' "$compose")" -ge 2 ]] ||
    fail_test "app and seed must both receive MESSAGE_SERVICE_URL"
[[ "$(grep -Ec -- '- MESSAGE_API_TOKEN=\$\{MESSAGE_API_TOKEN:-\}' "$compose")" -ge 2 ]] ||
    fail_test "app and seed must both receive MESSAGE_API_TOKEN"
seed_block="$(awk '/^  seed:$/{flag=1} flag && /^  [a-zA-Z0-9_-]+:$/ && !/^  seed:$/{exit} flag{print}' "$compose")"
if ! grep -Eq -- '^      message:$' <<<"$seed_block" ||
    ! awk '/^      message:$/{flag=1} flag && /condition: service_healthy/{found=1} flag && /^      [a-zA-Z0-9_-]+:$/ && !/^      message:$/{flag=0} END{exit !found}' <<<"$seed_block"; then
    fail_test "seed must depend on message health"
fi

# Caddy keeps /message/* behind an explicit 404 boundary.
caddy="${ROOT}/templates/Caddyfile"
message_route="$(awk '/handle \/message\/\*/{flag=1} flag{print} flag && /^\t}$/{exit}' "$caddy")"
grep -Eq -- 'respond "not found" 404' <<<"$message_route" ||
    fail_test "Caddy must return 404 for /message/*"

# Shared env template documents the message port, data dir, token, and env file.
env_example="${ROOT}/templates/.env.example"
for pattern in '# MESSAGE_PORT=8084' '# HOST_MESSAGE_DATA_DIR=\./data/message' '# MESSAGE_API_TOKEN=' '\.env\.message'; do
    assert_grep "$pattern" "$env_example" "templates/.env.example"
done

# Message env template carries all 34 first-boot settings seeds and no active
# MESSAGE_API_TOKEN assignment (the token is owned by .env).
message_example="${ROOT}/templates/.env.message.example"
for var in \
    MESSAGE_RATE_LIMIT_SEND \
    MESSAGE_RATE_LIMIT_SEND_GLOBAL \
    MESSAGE_RATE_LIMIT_READ \
    MESSAGE_RATE_LIMIT_ADDRESS \
    MESSAGE_RATE_LIMIT_GC \
    MESSAGE_RATE_LIMIT_SETTINGS_WRITE \
    MESSAGE_RATE_LIMIT_WINDOW_SECONDS \
    MESSAGE_RATE_LIMIT_MAX_ENTRIES \
    MESSAGE_SOFT_DELETE_RETENTION_DAYS \
    MESSAGE_DELIVERY_MAX_AGE_DAYS \
    MESSAGE_IDEMPOTENCY_TOMBSTONE_DAYS \
    MESSAGE_EMAIL_JOB_RETENTION_DAYS \
    MESSAGE_GC_INTERVAL_HOURS \
    MESSAGE_VERIFICATION_RESEND_COOLDOWN_SECONDS \
    MESSAGE_EMAIL_MAX_ATTEMPTS \
    MESSAGE_EMAIL_BACKOFF_BASE_SECONDS \
    MESSAGE_EMAIL_BACKOFF_MAX_SECONDS \
    MESSAGE_EMAIL_GLOBAL_PER_MINUTE \
    MESSAGE_EMAIL_PER_RECIPIENT_PER_HOUR \
    MESSAGE_MAX_GROUP_MEMBERS \
    MESSAGE_MAX_GROUP_RECIPIENTS \
    MESSAGE_MAX_GROUP_BATCH_RECIPIENTS \
    MESSAGE_MAX_SYNC_RECIPIENTS \
    MESSAGE_FANOUT_BATCH_SIZE \
    MESSAGE_FANOUT_MAX_ATTEMPTS \
    MESSAGE_FANOUT_RETRY_BASE_SECONDS \
    MESSAGE_FANOUT_RETRY_MAX_SECONDS \
    MESSAGE_FANOUT_FAILED_RETENTION_DAYS \
    MESSAGE_FANOUT_MAX_PENDING_DELIVERIES \
    MESSAGE_FANOUT_MAX_PENDING_JOBS_PER_PRINCIPAL \
    MESSAGE_GROUP_MEMBERSHIP_RETENTION_DAYS \
    MESSAGE_RATE_LIMIT_GROUP_MANAGE \
    MESSAGE_RATE_LIMIT_GROUP_SEND \
    MESSAGE_RATE_LIMIT_GROUP_SEND_GLOBAL; do
    assert_grep "^# ${var}=" "$message_example" "templates/.env.message.example (${var})"
done
if grep -Eq '^MESSAGE_API_TOKEN=' "$message_example"; then
    fail_test "templates/.env.message.example must not actively assign MESSAGE_API_TOKEN"
fi

# Lifecycle scripts provision and preserve message data and secrets.
bootstrap="${ROOT}/scripts/bootstrap.sh"
for pattern in 'HOST_MESSAGE_DATA_DIR' '\.env\.message' 'ensure_env_secret.*MESSAGE_API_TOKEN'; do
    assert_grep "$pattern" "$bootstrap" "scripts/bootstrap.sh"
done
deploy="${ROOT}/scripts/deploy.sh"
for pattern in 'HOST_MESSAGE_DATA_DIR' 'HOST_SPEECH_DATA_DIR' 'up -d --wait --wait-timeout 300 auth media speech message'; do
    assert_grep "$pattern" "$deploy" "scripts/deploy.sh"
done
for script in backup.sh restore.sh; do
    for pattern in 'HOST_MESSAGE_DATA_DIR' 'data/message'; do
        assert_grep "$pattern" "${ROOT}/scripts/${script}" "scripts/${script}"
    done
done

printf 'compose wiring tests passed\n'
