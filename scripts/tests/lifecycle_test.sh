#!/usr/bin/env bash
#
# Lifecycle service-set tests for the single-server Compose deployment:
# - deploy requires only present data directories (media root + auth keys),
#   starts PostgreSQL before provisioning/seeding, and starts present backends;
# - backup is online/no-outage, runs pg_dump for present DB services, copies
#   durable media data/ excluding tmp/, and captures an encrypted key archive;
# - restore verifies manifest/checksums/release pairing, restores PostgreSQL,
#   durable media, and keys offline, leaves the deployment down, and never
#   starts application services or runs deploy/seed.
#
# Docker, systemctl, and age are stubbed; no daemon or network is required.
set -euo pipefail

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd -- "${SCRIPT_DIR}/../.." && pwd)"
FIXED_DIGEST="sha256:1111111111111111111111111111111111111111111111111111111111111111"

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

write_keys() {
    local dir="$1"
    mkdir -p "$dir"
    chmod 700 "$dir"
    cat >"${dir}/keys.json" <<'JSON'
{
  "version": 1,
  "activeKid": "kid-active",
  "keys": [
    {"kid":"kid-active","status":"active","createdAt":1,"activatedAt":1}
  ],
  "lastOperationId": "test-op",
  "lastOperationKind": "provision"
}
JSON
    printf 'PRIVATE KEY TEST\n' >"${dir}/kid-active.pem"
    chmod 600 "${dir}"/*.json "${dir}"/*.pem
}

setup_project() {
    local dir="$1"
    mkdir -p "$dir/web-deploy-env/deploy" "$dir/bin"
    cp -a "$ROOT/scripts" "$dir/web-deploy-env/scripts"
    cp -a "$ROOT/deploy/service-catalog.json" "$dir/web-deploy-env/deploy/service-catalog.json"
    cat >"$dir/docker-compose.yml" <<'YAML'
services: {}
YAML
    cat >"$dir/.env" <<'ENV'
DOMAIN=example.test
AUTH_KEY_ARCHIVE_RECIPIENT=age1testrecipient
ENV
    cat >"$dir/bin/docker" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$*" >>"${LIFECYCLE_TEST_STUB_LOG:?}"
digest="${LIFECYCLE_IMAGE_DIGEST:-sha256:1111111111111111111111111111111111111111111111111111111111111111}"
if [[ "${1:-}" == "info" ]]; then
    exit 0
fi
if [[ "${1:-}" == "inspect" ]]; then
    printf '%s\n' "$digest"
    exit 0
fi
if [[ "${1:-}" == "image" && "${2:-}" == "inspect" ]]; then
    printf '%s\n' "$digest"
    exit 0
fi
if [[ "${1:-}" == "build" ]]; then
    exit 0
fi
if [[ "${1:-}" == "ps" ]]; then
    if [[ -n "${LIFECYCLE_DOCKER_RUNNING:-}" ]]; then
        printf '%s\n' "$LIFECYCLE_DOCKER_RUNNING"
    fi
    exit 0
fi
if [[ "${1:-}" != "compose" ]]; then
    printf 'unexpected docker call: %s\n' "$*" >&2
    exit 2
fi
if [[ " $* " == *" version "* ]]; then
    exit 0
fi
if [[ " $* " == *" config --services "* ]]; then
    while IFS= read -r service; do
        [[ -n "$service" ]] || continue
        printf '%s\n' "$service"
    done <<<"${LIFECYCLE_TEST_SERVICES:-}"
    exit 0
fi
if [[ " $* " == *" config --images "* ]]; then
    printf 'local/example-app:latest\nlocal/example-caddy:latest\n'
    exit 0
fi
if [[ " $* " == *" ps -q "* ]]; then
    printf 'cid\n'
    exit 0
fi
if [[ " $* " == *" ps --all --format "* ]]; then
    while IFS= read -r service; do
        [[ -n "$service" && "$service" != "seed" && "$service" != "auth-keys" ]] || continue
        printf '%s|running|healthy\n' "$service"
    done <<<"${LIFECYCLE_TEST_SERVICES:-}"
    exit 0
fi
if [[ " $* " == *" exec -T media /app/server backup-hold "* ]]; then
    printf '{"action":"hold"}\n'
    exit 0
fi
if [[ " $* " == *" pg_dump "* ]]; then
    db=""
    prev=""
    for arg in "$@"; do
        if [[ "$prev" == "-d" ]]; then db="$arg"; fi
        prev="$arg"
    done
    printf 'PGDUMP-%s\n' "${db:-unknown}"
    exit 0
fi
if [[ " $* " == *" pg_restore "* ]]; then
    cat >/dev/null
    exit 0
fi
if [[ " $* " == *" psql "* ]]; then
    args="$*"
    if [[ "$args" == *"to_char(clock_timestamp()"* ]]; then
        printf '2026-12-31T00:00:00Z\n'
    fi
    exit 0
fi
exit 0
STUB
    chmod +x "$dir/bin/docker"
    cat >"$dir/bin/age" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
out=""
input=""
while [[ $# -gt 0 ]]; do
    case "$1" in
        -o) out="$2"; shift 2 ;;
        -r|-i) shift 2 ;;
        -d) shift ;;
        *) input="$1"; shift ;;
    esac
done
if [[ -n "$out" ]]; then
    cat >"$out"
elif [[ -n "$input" && -f "$input" ]]; then
    cat "$input"
else
    cat
fi
STUB
    chmod +x "$dir/bin/age"
}

run_in_project() {
    local dir="$1" services="$2"
    shift 2
    : >"$dir/docker.log"
    env -u WEB_DEPLOY_SYSTEMD_DIR -u SYSTEMCTL_BIN -u REMOTE_CONTAINERS -u CODESPACES \
        PATH="$dir/bin:$PATH" \
        HOME="$dir/home" \
        LIFECYCLE_TEST_SERVICES="$services" \
        LIFECYCLE_TEST_STUB_LOG="$dir/docker.log" \
        "$@"
}

# deploy: full shape starts PostgreSQL, skips existing key provisioning, runs
# seed against present backends, then starts the full stack.
full="$tmp_dir/deploy-full"
setup_project "$full"
mkdir -p "$full/data/media/data" "$full/data/media/tmp" "$full/data/postgres" "$full/data/auth-keys"
write_keys "$full/data/auth-keys"
full_services=$'postgres\napp\nauth\nmedia\nspeech\nmessage\nseed\ncaddy\ntunnel'
run_in_project "$full" "$full_services" \
    bash "$full/web-deploy-env/scripts/deploy.sh" --skip-build >"$full/out" 2>&1 \
    || fail_test "full deploy failed: $(cat "$full/out")"
assert_file_contains "$full/docker.log" "up -d --wait --wait-timeout 300 postgres" "full deploy"
assert_file_contains "$full/out" "Initial auth signing keys are already provisioned" "full deploy"
assert_file_contains "$full/docker.log" "up -d --wait --wait-timeout 300 auth media speech message" "full deploy"
assert_file_contains "$full/docker.log" "--profile seed run --rm seed" "full deploy"
assert_log_line_end "$full/docker.log" "up -d" "full deploy"
assert_not_contains "$full/docker.log" "stop auth" "full deploy"

# deploy: subset shape starts only present backends and requires only their dirs.
subset="$tmp_dir/deploy-subset"
setup_project "$subset"
mkdir -p "$subset/data/auth-keys"
write_keys "$subset/data/auth-keys"
subset_services=$'postgres\napp\nauth\nseed\ncaddy\ntunnel'
run_in_project "$subset" "$subset_services" \
    bash "$subset/web-deploy-env/scripts/deploy.sh" --skip-build >"$subset/out" 2>&1 \
    || fail_test "subset deploy failed: $(cat "$subset/out")"
assert_file_contains "$subset/docker.log" "up -d --wait --wait-timeout 300 postgres" "subset deploy"
assert_log_line_end "$subset/docker.log" "up -d --wait --wait-timeout 300 auth" "subset deploy"
assert_file_contains "$subset/docker.log" "--profile seed run --rm seed" "subset deploy"
assert_not_contains "$subset/docker.log" "media" "subset deploy"
assert_not_contains "$subset/docker.log" "speech" "subset deploy"
assert_not_contains "$subset/docker.log" "message" "subset deploy"

# deploy: no seed service skips the seed stage entirely.
no_seed="$tmp_dir/deploy-no-seed"
setup_project "$no_seed"
mkdir -p "$no_seed/data/auth-keys"
write_keys "$no_seed/data/auth-keys"
no_seed_services=$'postgres\napp\nauth\ncaddy\ntunnel'
run_in_project "$no_seed" "$no_seed_services" \
    bash "$no_seed/web-deploy-env/scripts/deploy.sh" --skip-build >"$no_seed/out" 2>&1 \
    || fail_test "no-seed deploy failed: $(cat "$no_seed/out")"
assert_not_contains "$no_seed/docker.log" "run --rm seed" "no-seed deploy"
assert_log_line_end "$no_seed/docker.log" "up -d" "no-seed deploy"

# deploy: a present service with a missing data dir fails before startup.
missing="$tmp_dir/deploy-missing"
setup_project "$missing"
mkdir -p "$missing/data/auth-keys"
write_keys "$missing/data/auth-keys"
missing_services=$'postgres\napp\nauth\nmedia\nspeech\nseed\ncaddy\ntunnel'
if run_in_project "$missing" "$missing_services" \
    bash "$missing/web-deploy-env/scripts/deploy.sh" --skip-build >"$missing/out" 2>&1; then
    fail_test "deploy should fail when a present service's data dir is missing"
fi
assert_file_contains "$missing/out" "service 'media'" "missing data dir"
assert_not_contains "$missing/docker.log" "up -d" "missing data dir"

# backup: online/no-outage capture of PostgreSQL dumps, durable media data/
# (excluding tmp/), and age-encrypted key archive with manifest/content.
backup_proj="$tmp_dir/backup-full"
setup_project "$backup_proj"
mkdir -p "$backup_proj/data/media/data/originals" "$backup_proj/data/media/tmp/uploads" "$backup_proj/data/auth-keys" "$backup_proj/data/postgres"
printf 'durable media\n' >"$backup_proj/data/media/data/originals/original.txt"
printf 'scratch only\n' >"$backup_proj/data/media/tmp/uploads/upload.part"
write_keys "$backup_proj/data/auth-keys"
backup_services=$'postgres\napp\nauth\nmedia\nspeech\nmessage\ncaddy\ntunnel'
restore_services=$'postgres\napp\nauth\nmedia\nspeech\nmessage\nseed\ncaddy\ntunnel'
run_in_project "$backup_proj" "$backup_services" \
    bash "$backup_proj/web-deploy-env/scripts/backup.sh" >"$backup_proj/out" 2>&1 \
    || fail_test "full backup failed: $(cat "$backup_proj/out")"
assert_not_contains "$backup_proj/docker.log" " stop " "online backup must not stop services"
assert_file_contains "$backup_proj/docker.log" "backup-hold acquire" "backup media hold"
assert_file_contains "$backup_proj/docker.log" "backup-hold release" "backup media hold"
shopt -s nullglob
manifests=("$backup_proj"/backups/manifests/full_*.json)
shopt -u nullglob
(( ${#manifests[@]} == 1 )) || fail_test "expected one backup manifest, found ${#manifests[@]}"
manifest="${manifests[0]}"
backup_id="$(basename "$manifest" .json)"
assert_file_contains "$manifest" '"backupId":"'"$backup_id"'"' "manifest"
assert_file_contains "$manifest" '"database":"auth"' "manifest"
assert_file_contains "$manifest" '"database":"app"' "manifest"
assert_file_contains "$manifest" '"keyArchiveEntry":"'"$backup_id"'-keys.json"' "manifest"
assert_file_contains "$manifest" "$FIXED_DIGEST" "manifest image digest"
[[ -f "$backup_proj/backups/artifacts/$backup_id/db/auth.dump" ]] || fail_test "missing auth dump"
[[ -f "$backup_proj/backups/catalog/entries/full-$backup_id.json" ]] || fail_test "missing full catalog entry"
[[ -f "$backup_proj/backups/catalog/entries/$backup_id-keys.json" ]] || fail_test "missing key catalog entry"
key_archive="$backup_proj/backups/artifacts/keys/key_archive_${backup_id}-keys.tar.gz.age"
[[ -f "$key_archive" ]] || fail_test "missing key archive"
key_entries="$(tar -tzf "$backup_proj/backups/artifacts/$backup_id/media/data.tar.gz")"
grep -Fq 'data/originals/original.txt' <<<"$key_entries" || fail_test "backup missing durable media"
if grep -Fq 'tmp/' <<<"$key_entries"; then fail_test "backup must exclude media tmp/"; fi
key_listing="$(tar -tzf "$key_archive")"
grep -Fq './keys.json' <<<"$key_listing" || fail_test "key archive missing keys.json"
grep -Fq './kid-active.pem' <<<"$key_listing" || fail_test "key archive missing pem file"

# backup: crash rerun discards incomplete prior artifacts and starts cleanly.
crash_proj="$tmp_dir/backup-crash"
setup_project "$crash_proj"
mkdir -p "$crash_proj/data/media/data" "$crash_proj/data/auth-keys" "$crash_proj/backups/artifacts/full_OLD/keys" "$crash_proj/backups/catalog/entries"
write_keys "$crash_proj/data/auth-keys"
printf '{"backupId":"full_OLD","windowId":"full_OLD","state":"in-progress"}\n' >"$crash_proj/backups/.in-progress.json"
printf 'partial\n' >"$crash_proj/backups/artifacts/full_OLD/partial"
printf 'entry\n' >"$crash_proj/backups/catalog/entries/full-full_OLD.json"
printf 'entry\n' >"$crash_proj/backups/catalog/entries/full_OLD-keys.json"
run_in_project "$crash_proj" "$backup_services" \
    bash "$crash_proj/web-deploy-env/scripts/backup.sh" >"$crash_proj/out" 2>&1 \
    || fail_test "rerun backup failed: $(cat "$crash_proj/out")"
[[ ! -e "$crash_proj/backups/artifacts/full_OLD" ]] || fail_test "incomplete prior artifacts not discarded"
[[ ! -e "$crash_proj/backups/catalog/entries/full-full_OLD.json" ]] || fail_test "incomplete prior catalog not discarded"
assert_file_contains "$crash_proj/out" "Discarding incomplete prior backup full_OLD" "crash rerun"

# backup: rerun reaps prune tombstones and orphaned artifacts left by a crash.
reap_proj="$tmp_dir/backup-reap"
setup_project "$reap_proj"
mkdir -p "$reap_proj/data/media/data" "$reap_proj/data/auth-keys" \
    "$reap_proj/backups/manifests" "$reap_proj/backups/artifacts/full_PRUNED" \
    "$reap_proj/backups/artifacts/full_ORPHAN" "$reap_proj/backups/artifacts/keys" \
    "$reap_proj/backups/catalog/entries"
write_keys "$reap_proj/data/auth-keys"
printf 'tombstone\n' >"$reap_proj/backups/manifests/full_PRUNED.json.pruned"
printf 'partial\n' >"$reap_proj/backups/artifacts/full_PRUNED/db.dump"
printf 'partial\n' >"$reap_proj/backups/artifacts/full_ORPHAN/db.dump"
printf 'key\n' >"$reap_proj/backups/artifacts/keys/key_archive_full_PRUNED-keys.tar.gz.age"
printf 'entry\n' >"$reap_proj/backups/catalog/entries/full-full_PRUNED.json"
printf 'entry\n' >"$reap_proj/backups/catalog/entries/full_PRUNED-keys.json"
printf 'entry\n' >"$reap_proj/backups/catalog/entries/full-full_ORPHAN.json"
printf 'entry\n' >"$reap_proj/backups/catalog/entries/full_ORPHAN-keys.json"
run_in_project "$reap_proj" "$backup_services" \
    bash "$reap_proj/web-deploy-env/scripts/backup.sh" >"$reap_proj/out" 2>&1 \
    || fail_test "rerun backup after interrupted prune failed: $(cat "$reap_proj/out")"
[[ ! -e "$reap_proj/backups/manifests/full_PRUNED.json.pruned" ]] || fail_test "tombstone not reaped"
[[ ! -e "$reap_proj/backups/artifacts/full_PRUNED" ]] || fail_test "tombstoned artifacts not reaped"
[[ ! -e "$reap_proj/backups/artifacts/full_ORPHAN" ]] || fail_test "orphan artifacts not reaped"
[[ ! -e "$reap_proj/backups/artifacts/keys/key_archive_full_PRUNED-keys.tar.gz.age" ]] ||
    fail_test "tombstoned key archive not reaped"
[[ ! -e "$reap_proj/backups/catalog/entries/full-full_ORPHAN.json" ]] ||
    fail_test "orphan catalog entry not reaped"
assert_file_contains "$reap_proj/out" "Reaped interrupted prune tombstone full_PRUNED" "prune tombstone reap"
assert_file_contains "$reap_proj/out" "Reaped orphaned backup artifacts full_ORPHAN" "orphan reap"

# backup: invalid prior backup id in the in-progress marker is rejected safely.
badmarker_proj="$tmp_dir/backup-badmarker"
setup_project "$badmarker_proj"
mkdir -p "$badmarker_proj/data/media/data" "$badmarker_proj/data/auth-keys" \
    "$badmarker_proj/backups" "$badmarker_proj/outside"
write_keys "$badmarker_proj/data/auth-keys"
printf 'keep\n' >"$badmarker_proj/outside/keep.txt"
printf '{"backupId":"../../outside","windowId":"../../outside","state":"in-progress"}\n' \
    >"$badmarker_proj/backups/.in-progress.json"
if run_in_project "$badmarker_proj" "$backup_services" \
    bash "$badmarker_proj/web-deploy-env/scripts/backup.sh" >"$badmarker_proj/out" 2>&1; then
    fail_test "backup should reject invalid prior backup id"
fi
assert_file_contains "$badmarker_proj/out" "Invalid prior backup id" "invalid prior id rejection"
[[ -f "$badmarker_proj/outside/keep.txt" ]] || fail_test "invalid prior id must not delete paths outside backups"

# restore: offline data-only replacement of DBs, durable media data, and keys;
# never starts application services or runs deploy/seed, and leaves the stack down.
restore_proj="$tmp_dir/restore-full"
setup_project "$restore_proj"
mkdir -p "$restore_proj/data/media/data/originals" "$restore_proj/data/media/tmp/uploads" "$restore_proj/data/auth-keys" "$restore_proj/data/postgres" "$restore_proj/identity"
printf 'old media\n' >"$restore_proj/data/media/data/originals/old.txt"
printf 'old scratch\n' >"$restore_proj/data/media/tmp/uploads/stale.part"
printf 'old key\n' >"$restore_proj/data/auth-keys/kid-active.pem"
cp -a "$backup_proj/backups" "$restore_proj/backups"
printf 'AGE-SECRET-KEY-TEST\n' >"$restore_proj/identity/identity.txt"
printf '\nAGE_IDENTITY_FILE=%s\n' "$restore_proj/identity/identity.txt" >>"$restore_proj/.env"
run_in_project "$restore_proj" "$restore_services" \
    bash "$restore_proj/web-deploy-env/scripts/restore.sh" "$backup_id" --yes >"$restore_proj/out" 2>&1 \
    || fail_test "full restore failed: $(cat "$restore_proj/out")"
[[ "$(cat "$restore_proj/data/media/data/originals/original.txt")" == "durable media" ]] ||
    fail_test "restore did not restore durable media"
[[ ! -e "$restore_proj/data/media/data/originals/old.txt" ]] ||
    fail_test "restore must replace prior durable media"
[[ -d "$restore_proj/data/media/tmp" ]] || fail_test "restore did not recreate disposable scratch root"
[[ -z "$(find "$restore_proj/data/media/tmp" -mindepth 1 -print -quit)" ]] ||
    fail_test "restore must clear prior media scratch"
[[ "$(cat "$restore_proj/data/auth-keys/kid-active.pem")" == "PRIVATE KEY TEST" ]] ||
    fail_test "restore did not restore auth key file"
[[ ! -e "$restore_proj/.state/restore-target.json" ]] || fail_test "restore marker not cleared"
assert_file_contains "$restore_proj/docker.log" "pg_restore" "restore db"
assert_file_contains "$restore_proj/docker.log" "up -d --wait --wait-timeout 300 postgres" "offline restore provisions only postgres"
assert_file_contains "$restore_proj/docker.log" "stop postgres" "offline restore stops temporary postgres"
assert_not_contains "$restore_proj/docker.log" "up -d --wait --wait-timeout 300 auth" "restore must not start auth"
assert_not_contains "$restore_proj/docker.log" "--profile seed run --rm seed" "restore must not run seed"
assert_not_contains "$restore_proj/docker.log" "deploy.sh" "restore must not call deploy"
assert_file_contains "$restore_proj/out" "Verified release pairing" "restore release pairing"
assert_file_contains "$restore_proj/out" "Offline data-only restore complete" "restore complete"
assert_file_contains "$restore_proj/out" "Deployment remains down" "restore leaves deployment down"
[[ -f "$restore_proj/.state/restore-report-${DEPLOYMENT_NAME:-}-${backup_id}.json" ]] ||
    ls "$restore_proj/.state"/restore-report-*"${backup_id}".json >/dev/null 2>&1 ||
    fail_test "restore report not written"

# restore: refuse when the target deployment is already running.
running_proj="$tmp_dir/restore-running"
setup_project "$running_proj"
mkdir -p "$running_proj/data/media/data" "$running_proj/data/auth-keys" "$running_proj/identity"
cp -a "$backup_proj/backups" "$running_proj/backups"
printf 'AGE-SECRET-KEY-TEST\n' >"$running_proj/identity/identity.txt"
printf '\nAGE_IDENTITY_FILE=%s\n' "$running_proj/identity/identity.txt" >>"$running_proj/.env"
if env -u WEB_DEPLOY_SYSTEMD_DIR -u SYSTEMCTL_BIN -u REMOTE_CONTAINERS -u CODESPACES \
    PATH="$running_proj/bin:$PATH" HOME="$running_proj/home" \
    LIFECYCLE_TEST_SERVICES="$restore_services" \
    LIFECYCLE_TEST_STUB_LOG="$running_proj/docker.log" \
    LIFECYCLE_DOCKER_RUNNING="restore-running-media-1" \
    bash "$running_proj/web-deploy-env/scripts/restore.sh" "$backup_id" --yes >"$running_proj/out" 2>&1; then
    fail_test "restore should refuse a running target deployment"
fi
assert_file_contains "$running_proj/out" "is running" "running-target refusal"
assert_not_contains "$running_proj/docker.log" "pg_restore" "running-target refusal must fail before touching data"

# restore: explicit selection is required; implicit newest is unsupported.
noarg_proj="$tmp_dir/restore-noarg"
setup_project "$noarg_proj"
if run_in_project "$noarg_proj" "$restore_services" \
    bash "$noarg_proj/web-deploy-env/scripts/restore.sh" --yes >"$noarg_proj/out" 2>&1; then
    fail_test "restore without an explicit backup selection should fail"
fi
assert_file_contains "$noarg_proj/out" "explicitly selected backup" "explicit selection required"

# restore: tampered artifact checksum fails before touching targets.
tamper_proj="$tmp_dir/restore-tamper"
setup_project "$tamper_proj"
mkdir -p "$tamper_proj/data/media/data" "$tamper_proj/data/auth-keys" "$tamper_proj/identity"
printf 'existing\n' >"$tamper_proj/data/media/data/keep.txt"
cp -a "$backup_proj/backups" "$tamper_proj/backups"
printf 'corrupt' >>"$tamper_proj/backups/artifacts/$backup_id/media/data.tar.gz"
printf '\nAGE_IDENTITY_FILE=%s\n' "$tamper_proj/identity/identity.txt" >>"$tamper_proj/.env"
if run_in_project "$tamper_proj" "$restore_services" \
    bash "$tamper_proj/web-deploy-env/scripts/restore.sh" "$backup_id" --yes >"$tamper_proj/out" 2>&1; then
    fail_test "restore should fail on artifact checksum mismatch"
fi
assert_file_contains "$tamper_proj/out" "Artifact size mismatch" "tamper rejection"
[[ -f "$tamper_proj/data/media/data/keep.txt" ]] || fail_test "failed restore must not touch targets"

# restore: release pairing mismatch fails before touching targets.
pair_proj="$tmp_dir/restore-pair"
setup_project "$pair_proj"
mkdir -p "$pair_proj/data/media/data" "$pair_proj/data/auth-keys" "$pair_proj/identity"
cp -a "$backup_proj/backups" "$pair_proj/backups"
printf '\nAGE_IDENTITY_FILE=%s\n' "$pair_proj/identity/identity.txt" >>"$pair_proj/.env"
if env -u WEB_DEPLOY_SYSTEMD_DIR -u SYSTEMCTL_BIN \
    PATH="$pair_proj/bin:$PATH" HOME="$pair_proj/home" \
    LIFECYCLE_TEST_SERVICES="$restore_services" \
    LIFECYCLE_TEST_STUB_LOG="$pair_proj/docker.log" \
    LIFECYCLE_IMAGE_DIGEST="sha256:2222222222222222222222222222222222222222222222222222222222222222" \
    bash "$pair_proj/web-deploy-env/scripts/restore.sh" "$backup_id" --yes >"$pair_proj/out" 2>&1; then
    fail_test "restore should fail on release pairing mismatch"
fi
assert_file_contains "$pair_proj/out" "Release pairing mismatch" "pair rejection"
assert_not_contains "$pair_proj/docker.log" "pg_restore" "pair mismatch must fail before target restore"

# backup: missing media durable data directory fails loudly.
missing_backup="$tmp_dir/backup-missing"
setup_project "$missing_backup"
mkdir -p "$missing_backup/data/media" "$missing_backup/data/auth-keys"
write_keys "$missing_backup/data/auth-keys"
if run_in_project "$missing_backup" $'postgres\napp\nauth\nmedia\ncaddy' \
    bash "$missing_backup/web-deploy-env/scripts/backup.sh" >"$missing_backup/out" 2>&1; then
    fail_test "backup should fail when durable media data/ is missing"
fi
assert_file_contains "$missing_backup/out" "Media durable data directory missing" "missing media data"

printf 'lifecycle service-set tests passed\n'
