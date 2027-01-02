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
# the service table, env wiring, and health checks deliberately. The toolkit
# composition is split into root include + base + per-service fragments.
root_compose="${ROOT}/deploy/compose/docker-compose.yml"
compose="${tmp_dir}/compose-combined.yml"
{
    cat "$root_compose"
    printf '\n'
    cat "${ROOT}/deploy/compose/base.yml"
    for fragment in auth-keys auth media message seed speech; do
        printf '\n'
        cat "${ROOT}/deploy/compose/services/${fragment}.yml"
    done
} >"$compose"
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
expected_services="$(printf '%s\n' app auth auth-keys caddy media message postgres seed speech tunnel | sort)"
[[ "$actual_services" == "$expected_services" ]] ||
    fail_test "unexpected Compose services: expected '${expected_services//$'\n'/ }', got '${actual_services//$'\n'/ }'"

# A4-C container resource-cap standard: every long-running service block sets
# both mem_limit and cpus through the service-prefixed optional interpolation
# expressions; the one-shot seed job is excluded.
service_block() {
    local service="$1"
    awk -v header="  ${service}:" '
        $0 == header { inside = 1; next }
        inside && /^  [a-zA-Z0-9_-]+:$/ { exit }
        inside { print }
    ' "$compose"
}

assert_service_caps() {
    local service="$1" prefix="$2" mem="$3" cpu="$4" block
    block="$(service_block "$service")"
    [[ -n "$block" ]] || fail_test "Compose service block not found: ${service}"
    [[ "$(grep -Ec '^[[:space:]]+mem_limit:' <<<"$block")" == "1" ]] ||
        fail_test "${service} must set exactly one mem_limit"
    [[ "$(grep -Ec '^[[:space:]]+cpus:' <<<"$block")" == "1" ]] ||
        fail_test "${service} must set exactly one cpus"
    grep -Fqx -- "    mem_limit: \"\${${prefix}_MEM_LIMIT:-${mem}}\"" <<<"$block" ||
        fail_test "${service} mem_limit must be \"\${${prefix}_MEM_LIMIT:-${mem}}\""
    grep -Fqx -- "    cpus: \"\${${prefix}_CPUS:-${cpu}}\"" <<<"$block" ||
        fail_test "${service} cpus must be \"\${${prefix}_CPUS:-${cpu}}\""
    [[ "$(grep -Fc -- "${prefix}_MEM_LIMIT" "$compose")" == "1" ]] ||
        fail_test "${prefix}_MEM_LIMIT must appear only in the ${service} mem_limit expression"
    [[ "$(grep -Fc -- "${prefix}_CPUS" "$compose")" == "1" ]] ||
        fail_test "${prefix}_CPUS must appear only in the ${service} cpus expression"
}

assert_service_caps app APP 768m 1.0
assert_service_caps auth AUTH 512m 1.0
assert_service_caps media MEDIA 2g 2.0
assert_service_caps message MESSAGE 512m 1.0
assert_service_caps speech SPEECH 2g 2.0
assert_service_caps caddy CADDY 256m 0.5
assert_service_caps tunnel TUNNEL 256m 0.5
assert_service_caps postgres POSTGRES 1g 1.0

seed_block="$(service_block seed)"
if grep -Eq '^[[:space:]]+(mem_limit|cpus):' <<<"$seed_block"; then
    fail_test "seed is a one-shot job and must not set container resource caps"
fi

capped_services="$(
    while IFS= read -r service; do
        [[ -n "$service" ]] || continue
        block="$(service_block "$service")"
        if grep -Eq '^[[:space:]]+(mem_limit|cpus):' <<<"$block"; then
            printf '%s\n' "$service"
        fi
    done <<<"$actual_services" | sort
)"
expected_capped="$(printf '%s\n' app auth caddy media message postgres speech tunnel | sort)"
[[ "$capped_services" == "$expected_capped" ]] ||
    fail_test "resource caps must be set for exactly the long-running services; got '${capped_services//$'\n'/ }'"

# The optional cap keys are documented commented with the same defaults in
# .env.example and nowhere in service runtime env templates.
env_example="${ROOT}/deploy/compose/.env.example"
while read -r prefix mem cpu; do
    assert_grep "^# ${prefix}_MEM_LIMIT=${mem}$" "$env_example" "deploy/compose/.env.example (${prefix}_MEM_LIMIT)"
    assert_grep "^# ${prefix}_CPUS=${cpu}$" "$env_example" "deploy/compose/.env.example (${prefix}_CPUS)"
    if grep -Eq "^[[:space:]]*(export[[:space:]]+)?${prefix}_(MEM_LIMIT|CPUS)=" "$env_example"; then
        fail_test "deploy/compose/.env.example must document ${prefix} cap keys as optional comments"
    fi
done <<'CAPS'
APP 768m 1.0
AUTH 512m 1.0
MEDIA 2g 2.0
MESSAGE 512m 1.0
SPEECH 2g 2.0
CADDY 256m 0.5
TUNNEL 256m 0.5
POSTGRES 1g 1.0
CAPS
for example in "$ROOT"/deploy/compose/.env.*.example; do
    [[ -f "$example" ]] || continue
    [[ "$(basename "$example")" == ".env.example" ]] && continue
    if grep -Eq '(APP|AUTH|MEDIA|MESSAGE|SPEECH|CADDY|TUNNEL)_(MEM_LIMIT|CPUS)=' "$example"; then
        fail_test "$(basename "$example") must not document or assign Compose cap interpolation keys"
    fi
done

# Message service wiring in Compose: build, own volume, own env file, backend
# network plus message-only SMTP egress, auth dependency, healthcheck, and
# explicit token forwarding; PUBLIC_ORIGIN is forwarded for verification-link
# origin validation and is not used to derive SMTP sender identity.
message_block="$(awk '/^  message:$/{flag=1} flag && /^  [a-zA-Z0-9_-]+:$/ && !/^  message:$/{exit} flag{print}' "$compose")"
[[ -n "$message_block" ]] || fail_test "message service block not found"
for pattern in \
    'SERVICE_DIR=services/message-server' \
    'DATABASE_URL=\$\{MESSAGE_DATABASE_URL:-\}' \
    '\.env\.message' \
    'MESSAGE_PORT=\$\{MESSAGE_PORT:-8084\}' \
    'MESSAGE_API_TOKEN=\$\{MESSAGE_API_TOKEN:-\}' \
    'AUTH_SERVICE_URL=http://auth:\$\{AUTH_PORT:-8082\}' \
    'PUBLIC_ORIGIN=https://\$\{DOMAIN\}' \
    'stop_grace_period: 75s' \
    'condition: service_healthy' \
    '/app/server.*healthcheck' \
    '^      - backend$' \
    '^      - egress$'; do
    grep -Eq -- "$pattern" <<<"$message_block" ||
        fail_test "message service block missing '${pattern}'"
done
# The shared public origin is derived from DOMAIN and forwarded to app, seed,
# message, and speech; no service-prefixed origin variables remain.
[[ "$(grep -Ec -- '^      - PUBLIC_ORIGIN=https://\$\{DOMAIN\}$' "$compose")" == "4" ]] ||
    fail_test "app, seed, message, and speech must each receive PUBLIC_ORIGIN=https://\${DOMAIN}"
if grep -Eq '^[[:space:]]*- (APP|MESSAGE|SPEECH)_PUBLIC_ORIGIN=' "$compose"; then
    fail_test "Compose must use the shared PUBLIC_ORIGIN variable name"
fi

# Egress is non-internal and private to message: only message attaches to it.
assert_grep '^  egress:$' "$compose" "Compose egress network"
egress_block="$(awk '/^  egress:$/{flag=1; next} flag && /^[^[:space:]]/{exit} flag{print}' "$compose")"
grep -Eq '^    internal: false$' <<<"$egress_block" ||
    fail_test "egress network must be non-internal"
[[ "$(grep -Ec '^      - egress$' "$compose")" == "1" ]] ||
    fail_test "only message may attach to the egress network"

# The static app/seed definitions carry only core auth/DB/origin wiring;
# optional provider URLs/tokens/content keys and health dependencies are
# generated into bootstrap-owned .state/compose/selection.yml for selected
# optional services only.
app_block="$(service_block app)"
seed_block="$(service_block seed)"
for key in MEDIA_API_TOKEN MEDIA_SERVICE_URL MESSAGE_API_TOKEN MESSAGE_SERVICE_URL \
    MESSAGE_CONTENT_KEY MESSAGE_CONTENT_MAX_KEYS MESSAGE_CONTENT_PREVIOUS_KEYS \
    SPEECH_API_TOKEN SPEECH_SERVICE_URL; do
    if grep -Eq "^[[:space:]]*- ${key}=" <<<"$app_block"$'\n'"$seed_block"; then
        fail_test "static app/seed must not carry optional provider wiring ${key}"
    fi
done
for optional in media message speech; do
    if grep -Eq "^      ${optional}:$" <<<"$app_block"$'\n'"$seed_block"; then
        fail_test "static app/seed must not depend on optional ${optional}"
    fi
done
if ! grep -Eq -- '^      auth:$' <<<"$seed_block" ||
    ! awk '/^      auth:$/{flag=1} flag && /condition: service_healthy/{found=1} flag && /^      [a-zA-Z0-9_-]+:$/ && !/^      auth:$/{flag=0} END{exit !found}' <<<"$seed_block"; then
    fail_test "seed must depend on core auth health"
fi

selection_fixture="$tmp_dir/selection-fixture"
mkdir -p "$selection_fixture/project/web-deploy-env/deploy"
cp "$ROOT/deploy/service-catalog.json" "$selection_fixture/project/web-deploy-env/deploy/service-catalog.json"
cp -R "$ROOT/deploy/compose" "$selection_fixture/project/web-deploy-env/deploy/compose"
cp "$ROOT/deploy/compose/docker-compose.yml" "$selection_fixture/project/docker-compose.yml"
selection_all="$tmp_dir/selection-all.yml"
python3 "$ROOT/scripts/lib/compose_state.py" emit-selection \
    "$selection_fixture/project" "$selection_fixture/project/web-deploy-env" "$selection_all" ||
    fail_test "could not render full Compose selection state"
[[ "$(grep -Ec -- '"MESSAGE_SERVICE_URL=http://message:\$\{MESSAGE_PORT:-8084\}"' "$selection_all")" == "2" ]] ||
    fail_test "selection state must wire MESSAGE_SERVICE_URL to app and seed"
[[ "$(grep -Ec -- '"MESSAGE_API_TOKEN=\$\{MESSAGE_API_TOKEN:-\}"' "$selection_all")" == "2" ]] ||
    fail_test "selection state must wire MESSAGE_API_TOKEN to app and seed"
[[ "$(grep -Ec -- '"MESSAGE_CONTENT_KEY=\$\{MESSAGE_CONTENT_KEY:-\}"' "$selection_all")" == "1" ]] ||
    fail_test "selection state must wire MESSAGE_CONTENT_KEY to app only"
for optional in media message speech; do
    [[ "$(grep -Fc -- '      '"$optional"':' "$selection_all")" == "2" ]] ||
        fail_test "selection state must add ${optional} dependency to app and seed"
done
if grep -Eq 'MESSAGE_CURSOR_KEY' "$selection_all"; then
    fail_test "selection state must not forward MESSAGE_CURSOR_KEY"
fi

# Core-only selection emits no optional wiring or dependencies.
cat >"$selection_fixture/project/docker-compose.yml" <<'YAML'
name: "${DEPLOYMENT_NAME:?DEPLOYMENT_NAME is generated by deploy.sh}"
include:
  - path: web-deploy-env/deploy/compose/base.yml
    project_directory: .
  - path: web-deploy-env/deploy/compose/services/seed.yml
    project_directory: .
  - path: web-deploy-env/deploy/compose/services/auth-keys.yml
    project_directory: .
  - path: web-deploy-env/deploy/compose/services/auth.yml
    project_directory: .
YAML
selection_core="$tmp_dir/selection-core.yml"
python3 "$ROOT/scripts/lib/compose_state.py" emit-selection \
    "$selection_fixture/project" "$selection_fixture/project/web-deploy-env" "$selection_core" ||
    fail_test "could not render core-only Compose selection state"
for optional in media message speech; do
    if grep -Fq -- "$optional" "$selection_core"; then
        fail_test "core-only selection state must not mention optional ${optional}"
    fi
done
if grep -Eq '^  (app|seed|caddy|postgres):$' "$selection_core"; then
    fail_test "core-only selection state must not override services"
fi

# Caddy keeps /message/* behind an explicit 404 boundary.
caddy="${ROOT}/deploy/compose/Caddyfile"
message_route="$(awk '/handle \/message\/\*/{flag=1} flag{print} flag && /^\t}$/{exit}' "$caddy")"
if [[ -z "$message_route" ]]; then
    message_route="$(cat "${ROOT}/deploy/compose/caddy/services/message.caddy")"
fi
grep -Eq -- 'respond "not found" 404' <<<"$message_route" ||
    fail_test "Caddy must return 404 for /message/*"
for snippet in media auth speech message; do
    [[ -f "${ROOT}/deploy/compose/caddy/services/${snippet}.caddy" ]] ||
        fail_test "missing route snippet ${snippet}.caddy"
    grep -Fq "import /etc/caddy/services/${snippet}.caddy" "$caddy" ||
        fail_test "Caddyfile must import ${snippet}.caddy"
done

# Shared env template documents the message port, data dir, token, env file,
# and the Compose-derived shared public origin.
env_example="${ROOT}/deploy/compose/.env.example"
for pattern in '# MESSAGE_PORT=8084' '# MESSAGE_API_TOKEN=' '\.env\.message' 'PUBLIC_ORIGIN' 'POSTGRES_PASSWORD=' 'BACKUP_PERIOD=24h' 'BACKUP_RETENTION_DAYS=7' 'BACKUP_MAX_BYTES=107374182400'; do
    assert_grep "$pattern" "$env_example" "deploy/compose/.env.example"
done
# Required values are active empty; generated secrets are commented with the
# standard generation marker so copy-on-create never ships a plausible value.
if grep -Eq 'AUTH_KEY_ARCHIVE_RECIPIENT|AGE_IDENTITY|AGE_RECIPIENT' "$env_example"; then
    fail_test "deploy/compose/.env.example must not document removed age recipient/identity configuration"
fi
for key in POSTGRES_PASSWORD AUTH_DB_PASSWORD MEDIA_DB_PASSWORD MESSAGE_DB_PASSWORD SPEECH_DB_PASSWORD APP_DB_PASSWORD MEDIA_API_TOKEN AUTH_API_TOKEN SPEECH_API_TOKEN MESSAGE_API_TOKEN MESSAGE_CONTENT_KEY; do
    assert_grep "^# ${key}=<openssl rand -hex 32>$" "$env_example" "deploy/compose/.env.example (${key} generated marker)"
done
for key in AUTH_DATABASE_URL MEDIA_DATABASE_URL MESSAGE_DATABASE_URL SPEECH_DATABASE_URL APP_DATABASE_URL; do
    assert_grep "^# ${key}=postgres://" "$env_example" "deploy/compose/.env.example (${key} generated marker)"
done
for example in .env.app.example .env.message.example .env.speech.example; do
    if grep -Eq '^[[:space:]]*(#[[:space:]]*)?(export[[:space:]]+)?PUBLIC_ORIGIN=' "${ROOT}/deploy/compose/${example}"; then
        fail_test "deploy/compose/${example} must not define PUBLIC_ORIGIN; Compose supplies it from DOMAIN"
    fi
done

# Message env template carries all 38 first-boot settings seeds and no active
# MESSAGE_API_TOKEN assignment (the token is owned by .env).
message_example="${ROOT}/deploy/compose/.env.message.example"
for var in \
    MESSAGE_RATE_LIMIT_SEND \
    MESSAGE_RATE_LIMIT_SEND_GLOBAL \
    MESSAGE_RATE_LIMIT_READ \
    MESSAGE_RATE_LIMIT_ADDRESS \
    MESSAGE_RATE_LIMIT_GC \
    MESSAGE_RATE_LIMIT_SETTINGS_WRITE \
    MESSAGE_RATE_LIMIT_WINDOW_SECONDS \
    MESSAGE_RATE_LIMIT_MAX_ENTRIES \
    MESSAGE_RATE_LIMIT_MODERATION_WRITE \
    MESSAGE_SOFT_DELETE_RETENTION_DAYS \
    MESSAGE_DELIVERY_MAX_AGE_DAYS \
    MESSAGE_IDEMPOTENCY_TOMBSTONE_DAYS \
    MESSAGE_EMAIL_JOB_RETENTION_DAYS \
    MESSAGE_GC_INTERVAL_HOURS \
    MESSAGE_MODERATION_HISTORY_RETENTION_DAYS \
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
    MESSAGE_MAX_OPEN_AUDIENCES_PER_PRINCIPAL \
    MESSAGE_GROUP_MEMBERSHIP_RETENTION_DAYS \
    MESSAGE_AUDIENCE_RETENTION_DAYS \
    MESSAGE_RATE_LIMIT_GROUP_MANAGE \
    MESSAGE_RATE_LIMIT_GROUP_SEND \
    MESSAGE_RATE_LIMIT_GROUP_SEND_GLOBAL; do
    assert_grep "^# ${var}=" "$message_example" "deploy/compose/.env.message.example (${var})"
done
if grep -Eq '^MESSAGE_API_TOKEN=' "$message_example"; then
    fail_test "deploy/compose/.env.message.example must not actively assign MESSAGE_API_TOKEN"
fi
# The message-only cursor key is documented as a generated value with the
# standard marker and must not be forwarded to app/seed through Compose.
assert_grep '^# MESSAGE_CURSOR_KEY=<openssl rand -hex 32>$' "$message_example" "deploy/compose/.env.message.example (MESSAGE_CURSOR_KEY)"
assert_grep '# MESSAGE_API_TOKEN=<openssl rand -hex 32>' "$env_example" "deploy/compose/.env.example (MESSAGE_API_TOKEN)"
for var in MESSAGE_SMTP_FROM MESSAGE_SMTP_USERNAME MESSAGE_SMTP_PASSWORD; do
    assert_grep "^# ${var}=.*required to enable SMTP" "$message_example" "deploy/compose/.env.message.example (${var} required to enable SMTP)"
done
assert_grep 'shared canonical PUBLIC_ORIGIN' "$message_example" "deploy/compose/.env.message.example (PUBLIC_ORIGIN requirement)"
if grep -Eq 'MESSAGE_EMAIL_ALLOWED_ORIGINS' "$message_example" "$compose"; then
    fail_test "MESSAGE_EMAIL_ALLOWED_ORIGINS is removed; services/message-server validates against PUBLIC_ORIGIN"
fi
if grep -Eq '^# MESSAGE_SMTP_(FROM|USERNAME|PASSWORD)=.*default:|derives the default Gmail|noreply\.' "$message_example"; then
    fail_test "deploy/compose/.env.message.example must not derive or hardcode Gmail sender defaults"
fi
if grep -Eq 'MESSAGE_CURSOR_KEY' "$compose"; then
    fail_test "Compose must not forward MESSAGE_CURSOR_KEY; .env.message owns it"
fi

# Lifecycle scripts provision and preserve message data and secrets through
# the shared deployment env initializer used by Compose and K3s bootstrap.
bootstrap="${ROOT}/scripts/bootstrap.sh"
env_init="${ROOT}/scripts/lib/env-init.sh"
for pattern in 'catalog_storage_active' 'storage_kind' 'init_deployment_env_files' 'compose_state\.py' 'postgres\)' 'auth-keys\)' 'media\)'; do
    assert_grep "$pattern" "$bootstrap" "scripts/bootstrap.sh"
done
# shellcheck disable=SC2016 # literal shell source patterns
assert_grep 'chown 1000:1000 "\$resolved_dir"' "$bootstrap" \
    "scripts/bootstrap.sh PostgreSQL host ownership"
# shellcheck disable=SC2016 # literal shell source patterns
assert_grep 'chmod 700 "\$resolved_dir"' "$bootstrap" \
    "scripts/bootstrap.sh PostgreSQL directory mode"
# shellcheck disable=SC2016 # literal shell source pattern
if grep -Eq '^if \[\[ -O "\$\{resolved_dir\}" \]\]' "$bootstrap"; then
    fail_test "scripts/bootstrap.sh must not leave the PostgreSQL data directory owned by the container UID"
fi
for pattern in 'catalog_env_files' 'catalog_env_generations' 'ensure_env_secret' 'ensure_deployment_env_db_dsn' 'parentExampleMode'; do
    assert_grep "$pattern" "$env_init" "scripts/lib/env-init.sh"
done
if grep -Eq 'AUTH_KEY_ARCHIVE_RECIPIENT|AGE_IDENTITY|AGE_RECIPIENT' "$env_init"; then
    fail_test "scripts/lib/env-init.sh must not require removed age recipient/identity configuration"
fi
assert_grep "for script in deploy backup restore down" "$bootstrap" "scripts/bootstrap.sh utility links"
if grep -Fq 'for script in deploy backup restore down setup-host' "$bootstrap"; then
    fail_test "scripts/bootstrap.sh must not link setup-host.sh into the project root"
fi
deploy="${ROOT}/scripts/deploy.sh"
for pattern in 'lib/services\.sh' 'compose_services ' 'present_data_services ' 'service_in_list seed ' 'DOMAIN is required to derive DEPLOYMENT_NAME'; do
    assert_grep "$pattern" "$deploy" "scripts/deploy.sh"
done
for forbidden in 'REQUIRED_VARS' 'is_known_placeholder' 'Missing required environment variables' 'TUNNEL_TOKEN'; do
    if grep -Fq -- "$forbidden" "$deploy"; then
        fail_test "scripts/deploy.sh must pass consumer config through instead of preflighting '${forbidden}'"
    fi
done

# Compose `:?` guards are reserved for script-owned identity/path invariants.
# The primary template's only such value is DEPLOYMENT_NAME; consumer-owned
# values must forward empty and fail in their consuming process.
guarded="$(
    { grep -Eo '\$\{[^}]*:\?' "$compose" || true; } | sort -u
)"
[[ "$guarded" == "\${DEPLOYMENT_NAME:?" ]] ||
    fail_test "primary Compose may use :? only for DEPLOYMENT_NAME, found: ${guarded:-none}"

# Backup and restore derive the deployed data set from the Compose model via
# the shared service-set helpers; behavior with full/subset service sets is
# covered by scripts/tests/lifecycle_test.sh.
for script in backup.sh restore.sh; do
    for pattern in 'lib/services\.sh' 'compose_services ' 'service_in_list '; do
        assert_grep "$pattern" "${ROOT}/scripts/${script}" "scripts/${script}"
    done
done
services_lib="${ROOT}/scripts/lib/services.sh"
for pattern in 'service-catalog\.json' 'present_data_services' 'data_service_env_var' 'storage'; do
    assert_grep "$pattern" "$services_lib" "scripts/lib/services.sh"
done
for pattern in 'HOST_POSTGRES_DATA_DIR' 'HOST_MEDIA_DATA_DIR' 'HOST_AUTH_KEY_DIR'; do
    assert_grep "$pattern" "$env_example" "deploy/compose/.env.example (${pattern})"
done
if grep -Eq 'HOST_(APP|MESSAGE|SPEECH|AUTH)_DATA_DIR|_DB_PATH=' "$compose" "$env_example" "$bootstrap"; then
    fail_test "stale SQLite/data-dir keys must not remain in Compose/bootstrap/env templates"
fi
# PostgreSQL and auth-keys are first-class Compose services.
postgres_block="$(service_block postgres)"
for pattern in 'image: postgres:17\.6-trixie' 'user: "1000:1000"' 'HOST_POSTGRES_DATA_DIR' 'docker/initdb' '/var/lib/postgresql/data' '^      - backend$' 'pg_isready' 'AUTH_DB_PASSWORD=' 'APP_DB_PASSWORD='; do
    grep -Eq -- "$pattern" <<<"$postgres_block" || fail_test "postgres service block missing '${pattern}'"
done
auth_keys_block="$(service_block auth-keys)"
for pattern in 'profiles: \["auth-keys"\]' 'HOST_AUTH_KEY_DIR' ':/app/data/auth/keys$' 'AUTH_KEY_DIR=/app/data/auth/keys' 'AUTH_ISSUER=https://\$\{DOMAIN\}' 'AUTH_DATABASE_URL' 'condition: service_healthy'; do
    grep -Eq -- "$pattern" <<<"$auth_keys_block" || fail_test "auth-keys service block missing '${pattern}'"
done
auth_block="$(service_block auth)"
grep -Eq -- ':\/app\/data\/auth\/keys:ro' <<<"$auth_block" || fail_test "auth serving replicas must mount keys read-only"

# The initdb owner must select its login role explicitly. PostgreSQL init
# scripts run under the Compose container's arbitrary UID 1000 (no passwd
# entry), where psql's OS-user default fails; K3s supplies PGUSER, while the
# Compose container supplies POSTGRES_USER.
provision_script="${ROOT}/docker/initdb/01-provision.sh"
provision_bin="${tmp_dir}/provision-bin"
mkdir -p "$provision_bin"
cat >"${provision_bin}/psql" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
cat >/dev/null
printf '%s\n' "$*" >>"${PROVISION_PSQL_LOG:?}"
STUB
chmod +x "${provision_bin}/psql"
roles_all="${tmp_dir}/initdb-roles-all"
cat >"$roles_all" <<'ROLES'
app_app:app:APP_DB_PASSWORD
auth_app:auth:AUTH_DB_PASSWORD
media_app:media:MEDIA_DB_PASSWORD
message_app:message:MESSAGE_DB_PASSWORD
speech_app:speech:SPEECH_DB_PASSWORD
ROLES
roles_core="${tmp_dir}/initdb-roles-core"
cat >"$roles_core" <<'ROLES'
app_app:app:APP_DB_PASSWORD
auth_app:auth:AUTH_DB_PASSWORD
ROLES
run_provision_identity_case() {
    local label="$1" expected="$2" roles_file="$3" expected_calls="$4" log
    log="${tmp_dir}/provision-${label}.log"
    shift 4
    : >"$log"
    env -u PGUSER -u PGHOST -u PGPORT -u PGPASSWORD -u PGDATABASE \
        PATH="${provision_bin}:$PATH" PROVISION_PSQL_LOG="$log" \
        POSTGRES_USER=container_admin \
        INITDB_ROLES_FILE="$roles_file" \
        AUTH_DB_PASSWORD=a MEDIA_DB_PASSWORD=m MESSAGE_DB_PASSWORD=x \
        SPEECH_DB_PASSWORD=s APP_DB_PASSWORD=p "$@" \
        bash "$provision_script" >/dev/null
    [[ "$(wc -l <"$log")" -eq "$expected_calls" ]] ||
        fail_test "initdb ${label}: expected ${expected_calls} psql invocations, got $(wc -l <"$log")"
    while IFS= read -r call; do
        [[ "$call" == "-q "* || "$call" == *" --quiet "* ]] ||
            fail_test "initdb ${label}: psql invocation must suppress command tags: ${call}"
        [[ "$call" == *"--no-password"* ]] ||
            fail_test "initdb ${label}: psql invocation must not prompt: ${call}"
        [[ "$call" == *"--username ${expected} "* ]] ||
            fail_test "initdb ${label}: expected --username ${expected}, got: ${call}"
    done <"$log"
}
run_provision_identity_case "container-fallback" "container_admin" "$roles_all" 10
run_provision_identity_case "pguser-override" "k3s_admin" "$roles_all" 10 env PGUSER=k3s_admin
run_provision_identity_case "core-roles" "container_admin" "$roles_core" 4
# Service-owned PostgreSQL pool/timing and media upload protocol values live in
# each owning .env.<service> template and reach the container through env_file;
# Compose must not re-introduce them as shared interpolation variables.
for service in app auth media message speech seed auth-keys; do
    block="$(service_block "$service")"
    if grep -Eq 'DATABASE_(MAX_OPEN_CONNS|MAX_IDLE_CONNS|LOCK_MAX_CONNS|CONN_MAX_LIFETIME|CONN_MAX_IDLE_TIME|HEALTH_CHECK_PERIOD)' <<<"$block"; then
        fail_test "${service} must not receive service-owned DATABASE_* bounds through Compose environment forwarding"
    fi
done
for key in DATABASE_MAX_OPEN_CONNS DATABASE_MAX_IDLE_CONNS DATABASE_LOCK_MAX_CONNS; do
    for example in .env.app.example .env.auth.example .env.media.example .env.message.example .env.speech.example; do
        assert_grep "^# ${key}=" "${ROOT}/deploy/compose/${example}" "deploy/compose/${example} (${key})"
    done
done
for key in DATABASE_CONN_MAX_LIFETIME DATABASE_CONN_MAX_IDLE_TIME DATABASE_HEALTH_CHECK_PERIOD; do
    for example in .env.media.example .env.message.example .env.speech.example; do
        assert_grep "^# ${key}=" "${ROOT}/deploy/compose/${example}" "deploy/compose/${example} (${key})"
    done
done
for key in MEDIA_UPLOAD_CHUNK_BYTES MEDIA_UPLOAD_STALL_TIMEOUT MEDIA_UPLOAD_REQUEST_MAX_DURATION MEDIA_UPLOAD_FINISH_MAX_DURATION MEDIA_UPLOAD_LEASE_TTL MEDIA_UPLOAD_SESSION_TTL MEDIA_UPLOAD_TERMINAL_RETENTION; do
    assert_grep "^# ${key}=" "${ROOT}/deploy/compose/.env.media.example" "deploy/compose/.env.media.example (${key})"
    if grep -Eq "(^|[[:space:]])${key}=" "$compose" "$env_example"; then
        fail_test "${key} must be documented only in .env.media.example, not shared .env/Compose"
    fi
done
if grep -Eq 'DATABASE_(MAX_OPEN_CONNS|MAX_IDLE_CONNS|LOCK_MAX_CONNS|CONN_MAX_LIFETIME|CONN_MAX_IDLE_TIME|HEALTH_CHECK_PERIOD)=' "$env_example"; then
    fail_test "deploy/compose/.env.example must not document service-owned DATABASE_* runtime bounds"
fi

# --- Stack-neutral app-service contract ------------------------------------
# App/seed/caddy invoke the image contract only; no stack-specific commands.
app_block="$(service_block app)"
app_active="$(grep -v '^[[:space:]]*#' <<<"$app_block" | grep -v '^[[:space:]]*$')"
seed_active="$(service_block seed | grep -v '^[[:space:]]*#' | grep -v '^[[:space:]]*$')"
caddy_block="$(service_block caddy)"
caddy_active="$(grep -v '^[[:space:]]*#' <<<"$caddy_block" | grep -v '^[[:space:]]*$')"

for pattern in \
    'target: prod' \
    'command: \["/app/start"\]' \
    'APP_SERVER_PORT=.*APP_SERVER_PORT:-3000}' \
    'test: \["CMD", "/app/healthcheck"\]' \
    'APP_PROD_BASE_IMAGE=.*APP_PROD_BASE_IMAGE:-web-deploy-go-base:latest}' \
    'GO_TOOLCHAIN_IMAGE=.*GO_TOOLCHAIN_IMAGE:-web-deploy-go-toolchain:latest}'; do
    grep -Eq -- "$pattern" <<<"$app_active" ||
        fail_test "app service block missing '${pattern}'"
done
if grep -Eq '(^|[[:space:]])(node|npm|npx)([[:space:]]|$)|/app/server|dist/scripts|\.next|APP_PORT|[^_]PORT=' <<<"$app_active"; then
    fail_test "app service must not embed Node/Next/Go commands or stale port keys"
fi
if grep -Eq 'command:|entrypoint:' <<<"$seed_active" && ! grep -Eq 'entrypoint: \["/app/seed"\]' <<<"$seed_active"; then
    fail_test "seed must run the /app/seed entrypoint"
fi
if grep -Eq '(^|[[:space:]])(node|npm|npx)([[:space:]]|$)|dist/scripts|\.next|APP_PORT|[^_]PORT=' <<<"$seed_active"; then
    fail_test "seed service must not embed Node/Next commands or stale port keys"
fi
if grep -Eq '^[[:space:]]+command:' <<<"$seed_active"; then
    fail_test "seed must not override the /app/seed entrypoint with a command"
fi

for pattern in \
    'context: \.' \
    'dockerfile: Dockerfile' \
    'target: caddy' \
    'CADDY_IMAGE=.*CADDY_IMAGE:-caddy:2\.11\.9-alpine}' \
    'image: ".*IMAGE_REGISTRY:-local.*DEPLOYMENT_NAME.*-caddy:latest"' \
    './\.state/compose/Caddyfile:/etc/caddy/Caddyfile:ro' \
    './web-deploy-env/deploy/compose/caddy/services:/etc/caddy/services:ro' \
    './web-deploy-env/deploy/compose/caddy/snippets:/etc/caddy/snippets:ro' \
    './Caddyfile\.app:/etc/caddy/Caddyfile\.app:ro' \
    'APP_SERVER_PORT=.*APP_SERVER_PORT:-3000}'; do
    grep -Eq -- "$pattern" <<<"$caddy_active" ||
        fail_test "caddy service block missing '${pattern}'"
done
if grep -Eq '^[[:space:]]+image:[[:space:]]+caddy:|APP_PORT|[^_]PORT=' <<<"$caddy_active"; then
    fail_test "caddy must be built from the app caddy target with APP_SERVER_PORT"
fi
if grep -Eq '\.next|node -e|node dist|dist/scripts' "$compose"; then
    fail_test "Compose must not contain Node/Next app commands or .next tmpfs paths"
fi
if grep -Eq 'APP_PORT|^[[:space:]]*- PORT=' "$compose"; then
    fail_test "Compose must use APP_SERVER_PORT, not PORT/APP_PORT"
fi

# Shared Caddyfile: reusable proxy snippet + parent import, no catch-all app
# route, and the existing boundary blocks preserved.
for pattern in \
    '^import /etc/caddy/snippets/edge-policy\.caddy$' \
    '^\(app_proxy\) \{' \
    'reverse_proxy app:.*APP_SERVER_PORT:3000' \
    '^[[:space:]]*import edge_proxy_headers$' \
    '^[[:space:]]*import edge_security_headers$' \
    '^[[:space:]]*import /etc/caddy/Caddyfile\.app$' \
    '^[[:space:]]*@internal path .*api/health' \
    'respond "not found" 404'; do
    assert_grep "$pattern" "$caddy" "deploy/compose/Caddyfile"
done
edge_policy="${ROOT}/deploy/compose/caddy/snippets/edge-policy.caddy"
for pattern in \
    '^\(edge_proxy_headers\) \{' \
    'header_up CF-Connecting-IP \{http\.request\.header\.CF-Connecting-IP\}' \
    'header_up -X-Client-IP' \
    'header_up -X-Forwarded-For' \
    '^\(edge_security_headers\) \{' \
    'Strict-Transport-Security' \
    'X-Content-Type-Options' \
    'X-Frame-Options' \
    'Permissions-Policy'; do
    assert_grep "$pattern" "$edge_policy" "deploy/compose/caddy/snippets/edge-policy.caddy"
done
if grep -Eq '[$]APP_PORT' "$caddy"; then
    fail_test "deploy/compose/Caddyfile must use APP_SERVER_PORT"
fi
[[ "$(grep -Ec 'reverse_proxy app:' "$caddy")" == "1" ]] ||
    fail_test "deploy/compose/Caddyfile must define the app reverse proxy only in the shared snippet"

# Env example documents the contract keys and drops stale Next/port keys.
for pattern in \
    '^# APP_SERVER_PORT=3000$' \
    '^# APP_PROD_BASE_IMAGE=web-deploy-go-base:latest$' \
    '^# APP_DEV_BASE_IMAGE=web-deploy-ts-base:latest$' \
    '^# GO_TOOLCHAIN_IMAGE=web-deploy-go-toolchain:latest$' \
    '^# CADDY_IMAGE=caddy:2\.11\.9-alpine$' \
    'Caddyfile\.app'; do
    assert_grep "$pattern" "$env_example" "deploy/compose/.env.example"
done
if grep -Eq '^# PORT=3000$' "$env_example"; then
    fail_test "deploy/compose/.env.example must not document the removed PORT key"
fi
if grep -Eq 'APP_VITE_PORT' "$env_example"; then
    fail_test "deploy/compose/.env.example must not document parent-owned local dev port APP_VITE_PORT"
fi

# Bootstrap preserves a parent-selected Dockerfile and never manages
# Caddyfile.app; shared templates are still synced.
# shellcheck disable=SC2016 # literal shell source patterns
for pattern in \
    'DOCKERFILE_PATH=' \
    'Preserving existing Dockerfile' \
    'templates/Dockerfile\.ts' \
    'compose_state_helper toolkit-copy "\$STARTER_ROOT" "\$ROOT_COMPOSE"' \
    'compose_state_helper toolkit-copy "\$SHARED_CADDYFILE" "\$ROOT_CADDYFILE"' \
    'STARTER_VALUES=' \
    'ROOT_VALUES=' \
    'sync_template "templates/\.dockerignore" "\.dockerignore"'; do
    assert_grep "$pattern" "$bootstrap" "scripts/bootstrap.sh"
done
if grep -Eq 'sync_template "templates/Dockerfile\.ts" "Dockerfile"' "$bootstrap"; then
    fail_test "scripts/bootstrap.sh must not manage the root Dockerfile as a synced template"
fi
if grep -Eq 'sync_template .*Caddyfile\.app' "$bootstrap"; then
    fail_test "scripts/bootstrap.sh must never sync Caddyfile.app"
fi

printf 'compose wiring tests passed\n'
