#!/usr/bin/env bash
#
# Regression tests for the stack-neutral app-service contract:
# - Dockerfile template catalog targets and app-image contract markers;
# - shared Compose/Caddy/template pin agreement;
# - bootstrap preserves a parent-selected Dockerfile and never manages
#   Caddyfile.app;
# - Caddyfile + fixture parent Caddyfile.app validate with Caddy when Docker is
#   available.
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

# shellcheck source=../lib/docker.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/../lib/docker.sh"

assert_grep() {
    local pattern="$1" file="$2" label="$3"
    [[ -f "$file" ]] || fail_test "${label}: missing file ${file}"
    grep -Eq -- "$pattern" "$file" || fail_test "${label}: missing pattern '${pattern}' in ${file}"
}

stage_lines() {
    local file="$1" stage="$2"
    awk -v stage="$stage" '
        $0 ~ "^FROM .* AS " stage "$" { inside = 1; next }
        /^FROM / { inside = 0 }
        inside && $0 !~ /^[[:space:]]*#/ && $0 !~ /^[[:space:]]*$/ { print }
    ' "$file"
}

vite_go="${ROOT}/templates/Dockerfile.vite-go"
dockerfile_ts="${ROOT}/templates/Dockerfile.ts"
compose="${ROOT}/deploy/compose/base.yml"
env_example="${ROOT}/deploy/compose/.env.example"

for file in "$vite_go" "$dockerfile_ts"; do
    for pattern in \
        '^FROM .* AS caddy$' \
        '^FROM .* AS prod$' \
        '^ARG CADDY_IMAGE=caddy:2\.11\.9-alpine$' \
        '/app/start' \
        '/app/healthcheck' \
        '/app/seed'; do
        assert_grep "$pattern" "$file" "$(basename "$file")"
    done
done

# Vue/Vite + Go template: build stages compile the SPA and Go server; final
# caddy/prod stages contain no Node/npm (and no Go toolchain in caddy).
for pattern in \
    'AS web-build' \
    'npm ci' \
    'npm run build' \
    'AS server-build' \
    'CGO_ENABLED=0 go build' \
    './cmd/app-server' \
    '/app/server'; do
    assert_grep "$pattern" "$vite_go" "Dockerfile.vite-go"
done
for stage in caddy prod; do
    active="$(stage_lines "$vite_go" "$stage")"
    if grep -Eq '(^|[[:space:]])(node|npm|npx)([[:space:]]|$)' <<<"$active"; then
        fail_test "Dockerfile.vite-go ${stage} stage must not contain Node tooling"
    fi
done
if grep -Eq '(^|[[:space:]])(node|npm|npx)([[:space:]]|$)' <<<"$(stage_lines "$vite_go" caddy)"; then
    fail_test "Dockerfile.vite-go caddy stage must not contain Node tooling"
fi
if grep -Eq '(^|[[:space:]])(ts-base|golang)' <<<"$(stage_lines "$vite_go" caddy | head -n 1)"; then
    fail_test "Dockerfile.vite-go caddy stage must use CADDY_IMAGE"
fi

# Node/Next template: build compiles Next; prod maps APP_SERVER_PORT to PORT
# for the standalone server and adds a conditional seed wrapper; caddy stays
# bare.
for pattern in \
    'AS build' \
    'npm ci' \
    'npm run build' \
    'dist/scripts/seed\.js' \
    'APP_SERVER_PORT' \
    'export PORT="\$\{APP_SERVER_PORT:-3000\}"' \
    'exec node server\.js'; do
    assert_grep "$pattern" "$dockerfile_ts" "Dockerfile.ts"
done
assert_grep '^FROM .* AS caddy$' "$dockerfile_ts" "Dockerfile.ts caddy stage"
if grep -Eq '/srv/app|file_server|COPY --from|RUN ' <<<"$(stage_lines "$dockerfile_ts" caddy)"; then
    fail_test "Dockerfile.ts caddy stage must stay a bare Caddy target"
fi

# Build-arg default agreement: Compose, templates, and .env.example comments.
caddy_base="$(dockerfile_arg_default "$vite_go" CADDY_IMAGE)"
[[ "$caddy_base" == "caddy:2.11.9-alpine" ]] ||
    fail_test "unexpected CADDY_IMAGE default: ${caddy_base}"
[[ "$(dockerfile_arg_default "$dockerfile_ts" CADDY_IMAGE)" == "$caddy_base" ]] ||
    fail_test "Dockerfile templates must agree on CADDY_IMAGE"
go_toolchain="$(dockerfile_arg_default "$vite_go" GO_TOOLCHAIN_IMAGE)"
[[ "$go_toolchain" == "web-deploy-go-toolchain:latest" ]] ||
    fail_test "unexpected GO_TOOLCHAIN_IMAGE default: ${go_toolchain}"
[[ "$(dockerfile_arg_default "$vite_go" APP_DEV_BASE_IMAGE)" == "web-deploy-ts-base:latest" ]] ||
    fail_test "unexpected APP_DEV_BASE_IMAGE default"
[[ "$(dockerfile_arg_default "$vite_go" APP_PROD_BASE_IMAGE)" == "web-deploy-go-base:latest" ]] ||
    fail_test "unexpected APP_PROD_BASE_IMAGE default"
[[ "$(dockerfile_arg_default "$dockerfile_ts" APP_PROD_BASE_IMAGE)" == "web-deploy-ts-base:latest" ]] ||
    fail_test "Dockerfile.ts must keep its ts-base prod default for standalone Node builds"

for pattern in \
    "CADDY_IMAGE=.*CADDY_IMAGE:-${caddy_base}}" \
    'GO_TOOLCHAIN_IMAGE=.*GO_TOOLCHAIN_IMAGE:-web-deploy-go-toolchain:latest}' \
    'APP_DEV_BASE_IMAGE=.*APP_DEV_BASE_IMAGE:-web-deploy-ts-base:latest}' \
    'APP_PROD_BASE_IMAGE=.*APP_PROD_BASE_IMAGE:-web-deploy-go-base:latest}'; do
    assert_grep "$pattern" "$compose" "deploy/compose/base.yml"
done
for line in \
    "# CADDY_IMAGE=${caddy_base}" \
    "# GO_TOOLCHAIN_IMAGE=web-deploy-go-toolchain:latest" \
    "# APP_DEV_BASE_IMAGE=web-deploy-ts-base:latest" \
    "# APP_PROD_BASE_IMAGE=web-deploy-go-base:latest"; do
    grep -Fqx -- "$line" "$env_example" ||
        fail_test "deploy/compose/.env.example must document '${line}'"
done

# --- Bootstrap preservation behavior (stubbed Docker, no daemon) -----------
setup_bootstrap_project() {
    local dir="$1"
    mkdir -p "$dir/web-deploy-env" "$dir/bin"
    cp -a "$ROOT/scripts" "$ROOT/templates" "$ROOT/docker" "$ROOT/deploy" "$dir/web-deploy-env/"
    cat >"$dir/bin/docker" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$*" >>"${BOOTSTRAP_DOCKER_LOG:?}"
case "${1:-}" in
    info|image|build|pull)
        exit 0
        ;;
    compose)
        if [[ " $* " == *" version "* ]]; then
            exit 0
        fi
        printf 'unexpected docker compose call: %s\n' "$*" >&2
        exit 2
        ;;
    *)
        printf 'unexpected docker call: %s\n' "$*" >&2
        exit 2
        ;;
esac
STUB
    chmod +x "$dir/bin/docker"
}

run_bootstrap() {
    local dir="$1"
    shift
    : >"$dir/docker.log"
    env PATH="$dir/bin:$PATH" \
        BOOTSTRAP_DOCKER_LOG="$dir/docker.log" \
        REMOTE_CONTAINERS= \
        CODESPACES= \
        bash "$dir/web-deploy-env/scripts/bootstrap.sh" "$@" >"$dir/out" 2>&1
}

fresh="$tmp_dir/fresh"
setup_bootstrap_project "$fresh"
run_bootstrap "$fresh" || fail_test "fresh bootstrap failed: $(cat "$fresh/out")"
[[ -L "$fresh/Dockerfile" && "$(readlink "$fresh/Dockerfile")" == "web-deploy-env/templates/Dockerfile.ts" ]] ||
    fail_test "fresh bootstrap must create the default Dockerfile template symlink"
for target in docker-compose.yml Caddyfile .dockerignore; do
    [[ -L "$fresh/$target" ]] || fail_test "fresh bootstrap must symlink ${target}"
done
[[ ! -e "$fresh/Caddyfile.app" ]] ||
    fail_test "bootstrap must not create Caddyfile.app"

# Existing selected symlink and Caddyfile.app survive --force and --copy.
ln -sfn web-deploy-env/templates/Dockerfile.vite-go "$fresh/Dockerfile"
printf '# parent-owned route policy\n' >"$fresh/Caddyfile.app"
run_bootstrap "$fresh" --force || fail_test "forced bootstrap failed: $(cat "$fresh/out")"
[[ -L "$fresh/Dockerfile" && "$(readlink "$fresh/Dockerfile")" == "web-deploy-env/templates/Dockerfile.vite-go" ]] ||
    fail_test "--force must preserve a parent-selected Dockerfile symlink"
[[ "$(cat "$fresh/Caddyfile.app")" == "# parent-owned route policy" ]] ||
    fail_test "--force must not modify Caddyfile.app"
run_bootstrap "$fresh" --copy || fail_test "--copy bootstrap failed: $(cat "$fresh/out")"
[[ -L "$fresh/Dockerfile" && "$(readlink "$fresh/Dockerfile")" == "web-deploy-env/templates/Dockerfile.vite-go" ]] ||
    fail_test "--copy must preserve a parent-selected Dockerfile symlink"
[[ ! -L "$fresh/docker-compose.yml" ]] ||
    fail_test "--copy must convert toolkit-owned shared symlinks to copies"

# Existing parent-owned regular Dockerfile is preserved byte-for-byte.
custom="$tmp_dir/custom"
setup_bootstrap_project "$custom"
printf 'FROM scratch\n' >"$custom/Dockerfile"
run_bootstrap "$custom" --force || fail_test "custom Dockerfile bootstrap failed: $(cat "$custom/out")"
[[ ! -L "$custom/Dockerfile" && "$(cat "$custom/Dockerfile")" == "FROM scratch" ]] ||
    fail_test "bootstrap must preserve a parent-owned regular Dockerfile"

# --- setup-host/bootstrap do not reconcile the deploy-owned backup timer ---
if [[ ! -w /etc/systemd/system && -z "${WEB_DEPLOY_SYSTEMD_DIR:-}" && -z "${SYSTEMCTL_BIN:-}" ]]; then
    timer_project="$tmp_dir/timer"
    setup_bootstrap_project "$timer_project"
    cat >"$timer_project/.env" <<'ENV'
DOMAIN=example.test
TUNNEL_TOKEN=test-token
ENV
    chmod 600 "$timer_project/.env"
    env PATH="$timer_project/bin:$PATH" \
        BOOTSTRAP_DOCKER_LOG="$timer_project/docker.log" \
        REMOTE_CONTAINERS= \
        CODESPACES= \
        bash "$timer_project/web-deploy-env/scripts/setup-host.sh" >"$timer_project/setup-host.out" 2>&1 ||
        fail_test "stub setup-host.sh failed: $(cat "$timer_project/setup-host.out")"
    run_bootstrap "$timer_project" || fail_test "stub bootstrap.sh failed: $(cat "$timer_project/out")"
    timer_warnings="$({ grep -h 'Host backup timer install skipped' \
        "$timer_project/setup-host.out" "$timer_project/out" 2>/dev/null || true; } | awk 'END { print NR }')"
    [[ "$timer_warnings" == "0" ]] ||
        fail_test "setup-host/bootstrap must not attempt deploy-owned timer reconciliation, got ${timer_warnings} warning(s)"
    if grep -Fq 'install_host_backup_timer' \
        "$timer_project/web-deploy-env/scripts/setup-host.sh" \
        "$timer_project/web-deploy-env/scripts/bootstrap.sh"; then
        fail_test "Compose deploy owns backup timer reconciliation; setup-host/bootstrap must not install timers"
    fi

    off_project="$tmp_dir/timer-off"
    setup_bootstrap_project "$off_project"
    cat >"$off_project/.env" <<'ENV'
DOMAIN=example.test
TUNNEL_TOKEN=test-token
BACKUP_PERIOD=off
ENV
    chmod 600 "$off_project/.env"
    env PATH="$off_project/bin:$PATH" \
        BOOTSTRAP_DOCKER_LOG="$off_project/docker.log" \
        REMOTE_CONTAINERS= \
        CODESPACES= \
        bash "$off_project/web-deploy-env/scripts/setup-host.sh" >"$off_project/setup-host.out" 2>&1 ||
        fail_test "stub setup-host.sh with backups off failed: $(cat "$off_project/setup-host.out")"
    run_bootstrap "$off_project" || fail_test "stub bootstrap.sh with backups off failed: $(cat "$off_project/out")"
    off_warnings="$({ grep -h 'Host backup timer install skipped' \
        "$off_project/setup-host.out" "$off_project/out" 2>/dev/null || true; } | awk 'END { print NR }')"
    [[ "$off_warnings" == "0" ]] ||
        fail_test "expected no host backup timer skip warning with BACKUP_PERIOD=off, got ${off_warnings}"
else
    printf 'SKIP: systemd unit directory writable; setup-host/bootstrap timer ownership not exercised locally.\n'
fi

# --- Caddy validation with a fixture parent Caddyfile.app -------------------
if command -v docker >/dev/null 2>&1 && docker info >/dev/null 2>&1; then
    fixture="$tmp_dir/Caddyfile.app"
    cat >"$fixture" <<'CADDY'
handle /api/* {
	import app_proxy
}

handle {
	root * /srv/app
	try_files {path} /index.html
	file_server
}
CADDY
    docker run --rm \
        -v "${ROOT}/deploy/compose/Caddyfile:/etc/caddy/Caddyfile:ro" \
        -v "${fixture}:/etc/caddy/Caddyfile.app:ro" \
        caddy:2.11.9-alpine \
        caddy validate --config /etc/caddy/Caddyfile >/dev/null ||
        fail_test "Caddy validation failed for toolkit Caddyfile + fixture Caddyfile.app"
else
    printf 'SKIP: Docker unavailable; Caddy validation not run locally.\n'
fi

printf 'template tests passed\n'
