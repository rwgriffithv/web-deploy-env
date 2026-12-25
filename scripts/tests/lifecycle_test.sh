#!/usr/bin/env bash
#
# Regression tests for the lifecycle service-set contract:
# - deploy.sh starts/health-waits only backend services present in Compose and
#   runs the optional seed service only when present;
# - deploy.sh requires data directories only for present data-owning services;
# - backup.sh/restore.sh cover exactly the data paths of present data-owning
#   services and reject missing service dirs or mismatched archive shapes.
#
# No Docker daemon is needed; a stubbed docker binary provides Compose service
# lists, healthy service rows, and a stop check.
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

assert_file_contains() {
    local file="$1" pattern="$2" label="$3"
    grep -Fq -- "$pattern" "$file" || fail_test "${label}: missing '${pattern}' in ${file}"
}

assert_log_line_end() {
    local log="$1" pattern="$2" label="$3"
    grep -Eq -- "${pattern}\$" "$log" || fail_test "${label}: missing line ending '${pattern}' in ${log}"
}

assert_not_contains() {
    local file="$1" pattern="$2" label="$3"
    if grep -Fq -- "$pattern" "$file"; then
        fail_test "${label}: unexpected '${pattern}' in ${file}"
    fi
}

setup_project() {
    local dir="$1"
    mkdir -p "$dir/web-deploy-env" "$dir/bin"
    cp -a "$ROOT/scripts" "$dir/web-deploy-env/scripts"
    cat >"$dir/docker-compose.yml" <<'YAML'
services: {}
YAML
    cat >"$dir/.env" <<'ENV'
DOMAIN=example.test
ENV
    cat >"$dir/bin/docker" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$*" >>"${LIFECYCLE_TEST_STUB_LOG:?}"
if [[ "${1:-}" == "info" || "${1:-}" == "ps" ]]; then
    exit 0
fi
if [[ "${1:-}" != "compose" ]]; then
    printf 'unexpected docker call: %s\n' "$*" >&2
    exit 2
fi
case " $* " in
    *" config --services "*)
        while IFS= read -r service; do
            [[ -n "$service" ]] || continue
            printf '%s\n' "$service"
        done <<<"${LIFECYCLE_TEST_SERVICES:-}"
        exit 0
        ;;
    *" ps --all --format "*)
        while IFS= read -r service; do
            [[ -n "$service" && "$service" != "seed" ]] || continue
            printf '%s|running|healthy\n' "$service"
        done <<<"${LIFECYCLE_TEST_SERVICES:-}"
        exit 0
        ;;
esac
exit 0
STUB
    chmod +x "$dir/bin/docker"
}

run_in_project() {
    local dir="$1" services="$2"
    shift 2
    : >"$dir/docker.log"
    env PATH="$dir/bin:$PATH" \
        LIFECYCLE_TEST_SERVICES="$services" \
        LIFECYCLE_TEST_STUB_LOG="$dir/docker.log" \
        "$@"
}

# deploy: full shape starts all four backends, runs seed, then starts the stack.
full="$tmp_dir/deploy-full"
setup_project "$full"
mkdir -p "$full"/data/{app,media,auth,speech,message}
full_services=$'app\nauth\nmedia\nspeech\nmessage\nseed\ncaddy\ntunnel'
run_in_project "$full" "$full_services" \
    bash "$full/web-deploy-env/scripts/deploy.sh" --skip-build >"$full/out" 2>&1 \
    || fail_test "full deploy failed: $(cat "$full/out")"
assert_file_contains "$full/docker.log" "up -d --wait --wait-timeout 300 auth media speech message" "full deploy"
assert_file_contains "$full/docker.log" "--profile seed run --rm seed" "full deploy"
assert_log_line_end "$full/docker.log" "up -d" "full deploy"

# deploy: subset shape starts only present backends and requires only their dirs.
subset="$tmp_dir/deploy-subset"
setup_project "$subset"
mkdir -p "$subset/data/app" "$subset/data/auth"
subset_services=$'app\nauth\nseed\ncaddy\ntunnel'
run_in_project "$subset" "$subset_services" \
    bash "$subset/web-deploy-env/scripts/deploy.sh" --skip-build >"$subset/out" 2>&1 \
    || fail_test "subset deploy failed: $(cat "$subset/out")"
assert_log_line_end "$subset/docker.log" "up -d --wait --wait-timeout 300 auth" "subset deploy"
assert_file_contains "$subset/docker.log" "--profile seed run --rm seed" "subset deploy"
assert_not_contains "$subset/docker.log" "media" "subset deploy"
assert_not_contains "$subset/docker.log" "speech" "subset deploy"
assert_not_contains "$subset/docker.log" "message" "subset deploy"

# deploy: no seed service skips the seed stage entirely.
no_seed="$tmp_dir/deploy-no-seed"
setup_project "$no_seed"
mkdir -p "$no_seed/data/app" "$no_seed/data/auth"
no_seed_services=$'app\nauth\ncaddy\ntunnel'
run_in_project "$no_seed" "$no_seed_services" \
    bash "$no_seed/web-deploy-env/scripts/deploy.sh" --skip-build >"$no_seed/out" 2>&1 \
    || fail_test "no-seed deploy failed: $(cat "$no_seed/out")"
assert_not_contains "$no_seed/docker.log" "run --rm seed" "no-seed deploy"
assert_log_line_end "$no_seed/docker.log" "up -d" "no-seed deploy"

# deploy: a present service with a missing data dir fails before startup.
missing="$tmp_dir/deploy-missing"
setup_project "$missing"
mkdir -p "$missing/data/app" "$missing/data/auth"
missing_services=$'app\nauth\nspeech\nseed\ncaddy\ntunnel'
if run_in_project "$missing" "$missing_services" \
    bash "$missing/web-deploy-env/scripts/deploy.sh" --skip-build >"$missing/out" 2>&1; then
    fail_test "deploy should fail when a present service's data dir is missing"
fi
assert_file_contains "$missing/out" "service 'speech'" "missing data dir"

# backup/restore: subset archive contains exactly the present service paths.
source_proj="$tmp_dir/backup-subset"
setup_project "$source_proj"
mkdir -p "$source_proj/data/app/sqlite" "$source_proj/data/auth/db" "$source_proj/data/auth/keys"
printf 'app note\n' >"$source_proj/data/app/note.txt"
printf 'key material\n' >"$source_proj/data/auth/keys/signing.key"
source_services=$'app\nauth\ncaddy\ntunnel'
run_in_project "$source_proj" "$source_services" \
    bash "$source_proj/web-deploy-env/scripts/backup.sh" >"$source_proj/out" 2>&1 \
    || fail_test "subset backup failed: $(cat "$source_proj/out")"

expected_deployment="$(
    cd "$source_proj" && bash -c 'source web-deploy-env/scripts/lib/deployment-name.sh; deployment_name "$(basename "$PWD")" example.test'
)"
assert_file_contains "$source_proj/docker.log" "-p ${expected_deployment}" "backup compose identity"

shopt -s nullglob
archives=("$source_proj"/backups/db_backup_*.tar.gz)
shopt -u nullglob
(( ${#archives[@]} == 1 )) || fail_test "expected one backup archive, found ${#archives[@]}"
archive="${archives[0]}"
entries="$source_proj/entries.txt"
tar -tzf "$archive" >"$entries"
assert_file_contains "$entries" "data/app/note.txt" "subset backup"
assert_file_contains "$entries" "data/auth/keys/signing.key" "subset backup"
for absent in data/media data/speech data/message; do
    if grep -Fq -- "$absent" "$entries"; then
        fail_test "subset backup unexpectedly included ${absent}"
    fi
done

# backup: a present service with a missing data dir fails loudly.
missing_backup="$tmp_dir/backup-missing"
setup_project "$missing_backup"
mkdir -p "$missing_backup/data/app"
if run_in_project "$missing_backup" $'app\nspeech\ncaddy' \
    bash "$missing_backup/web-deploy-env/scripts/backup.sh" >"$missing_backup/out" 2>&1; then
    fail_test "backup should fail when a present service's data dir is missing"
fi
assert_file_contains "$missing_backup/out" "service 'speech'" "missing backup dir"

# restore: a same-shape subset archive restores exactly app and auth.
restore_proj="$tmp_dir/restore-subset"
setup_project "$restore_proj"
mkdir -p "$restore_proj/backups" "$restore_proj/data/speech"
printf 'unused speech marker\n' >"$restore_proj/data/speech/marker.txt"
cp "$archive" "$archive.sha256" "$restore_proj/backups/"
restore_archive="$restore_proj/backups/$(basename "$archive")"
run_in_project "$restore_proj" "$source_services" \
    bash "$restore_proj/web-deploy-env/scripts/restore.sh" "$restore_archive" --yes >"$restore_proj/out" 2>&1 \
    || fail_test "subset restore failed: $(cat "$restore_proj/out")"
[[ "$(cat "$restore_proj/data/app/note.txt")" == "app note" ]] \
    || fail_test "restore did not restore app data"
[[ "$(cat "$restore_proj/data/auth/keys/signing.key")" == "key material" ]] \
    || fail_test "restore did not restore auth data"
[[ -f "$restore_proj/data/speech/marker.txt" ]] \
    || fail_test "restore must not touch absent-service data dirs"

# restore: archive missing a path required by the current service set fails.
mismatch_missing="$tmp_dir/restore-missing"
setup_project "$mismatch_missing"
mkdir -p "$mismatch_missing/backups"
cp "$archive" "$archive.sha256" "$mismatch_missing/backups/"
mismatch_archive="$mismatch_missing/backups/$(basename "$archive")"
if run_in_project "$mismatch_missing" $'app\nauth\nspeech\ncaddy' \
    bash "$mismatch_missing/web-deploy-env/scripts/restore.sh" "$mismatch_archive" --yes >"$mismatch_missing/out" 2>&1; then
    fail_test "restore should fail when the archive lacks a present service path"
fi
assert_file_contains "$mismatch_missing/out" "missing 'data/speech'" "restore path mismatch"
[[ ! -e "$mismatch_missing/data/app/note.txt" ]] \
    || fail_test "failed restore must not write target data"

# restore: archive with an extra service path not in the current model fails.
extra_proj="$tmp_dir/backup-extra"
setup_project "$extra_proj"
mkdir -p "$extra_proj"/data/{app,auth,speech}
printf 'app note\n' >"$extra_proj/data/app/note.txt"
printf 'speech db\n' >"$extra_proj/data/speech/config.txt"
run_in_project "$extra_proj" $'app\nauth\nspeech' \
    bash "$extra_proj/web-deploy-env/scripts/backup.sh" >"$extra_proj/out" 2>&1 \
    || fail_test "extra path backup failed: $(cat "$extra_proj/out")"
shopt -s nullglob
extra_archives=("$extra_proj"/backups/db_backup_*.tar.gz)
shopt -u nullglob
extra_archive="${extra_archives[0]}"
extra_restore="$tmp_dir/restore-extra"
setup_project "$extra_restore"
mkdir -p "$extra_restore/backups"
cp "$extra_archive" "$extra_archive.sha256" "$extra_restore/backups/"
extra_restore_archive="$extra_restore/backups/$(basename "$extra_archive")"
if run_in_project "$extra_restore" $'app\nauth\ncaddy' \
    bash "$extra_restore/web-deploy-env/scripts/restore.sh" "$extra_restore_archive" --yes >"$extra_restore/out" 2>&1; then
    fail_test "restore should fail when the archive has an unexpected service path"
fi
assert_file_contains "$extra_restore/out" "data/speech" "restore unexpected path"
[[ ! -e "$extra_restore/data/app/note.txt" ]] \
    || fail_test "failed unexpected-shape restore must not write target data"

printf 'lifecycle service-set tests passed\n'
