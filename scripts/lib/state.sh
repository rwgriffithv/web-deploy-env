#!/usr/bin/env bash
#
# scripts/lib/state.sh
#
# Unified lifecycle state/report/manifest JSON helpers. Source this file;
# defines functions only. Records are written atomically with mode 600 through
# the narrow stdlib-only scripts/lib/state_helper.py (python3 is a host
# prerequisite shared with lib/catalog.sh).

state_require_python3() {
    command -v python3 >/dev/null 2>&1 || {
        printf 'state: python3 is required for lifecycle state/manifest handling.\n' >&2
        return 1
    }
}

state_helper() {
    local lib_dir
    state_require_python3 || return 1
    lib_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
    python3 "${lib_dir}/state_helper.py" "$@"
}

state_utc_now() {
    date -u +%Y-%m-%dT%H:%M:%SZ
}

state_prepare_dir() {
    local dir="${1:?state_prepare_dir: directory required}"
    mkdir -p "$dir" || return 1
    chmod 700 "$dir" 2>/dev/null || true
}

state_json_get() {
    local file="${1:?state_json_get: file required}"
    local key="${2:?state_json_get: key required}"
    state_helper json-get "$file" "$key"
}

state_write_reset_record() {
    local path="$1" deployment="$2" targets_csv="$3" databases_csv="$4"
    local started_at="$5" status="$6" failed_at="$7" error="$8"
    local recorded_at="${9:-$(state_utc_now)}"
    state_prepare_dir "$(dirname -- "$path")" || return 1
    state_helper write-reset "$path" "$deployment" "$targets_csv" "$databases_csv" \
        "$started_at" "$status" "$failed_at" "$error" "$recorded_at"
}

state_write_restore_report() {
    local path="$1" deployment="$2" form="$3" backup_id="$4" selected_csv="$5"
    local status="$6" started_at="$7" failed_at="$8" error="$9"
    local media_reconcile="${10:-skipped}" refs_reconcile="${11:-skipped}"
    local key_archive="${12:-}" release="${13:-}" drift_accepted="${14:-false}"
    local recorded_at="${15:-$(state_utc_now)}"
    state_prepare_dir "$(dirname -- "$path")" || return 1
    state_helper write-restore-report "$path" "$deployment" "$form" "$backup_id" \
        "$selected_csv" "$status" "$started_at" "$failed_at" "$error" \
        "$media_reconcile" "$refs_reconcile" "$key_archive" "$release" \
        "$drift_accepted" "$recorded_at"
}

state_write_restore_target() {
    local path="$1" backup_id="$2" target="$3" started_at="$4" target_time="${5:-}"
    local accept_drift="${6:-}" age_identity_secret="${7:-}"
    state_prepare_dir "$(dirname -- "$path")" || return 1
    if [[ -n "$accept_drift" ]]; then
        state_helper write-target "$path" "$backup_id" "$target" "$started_at" "$target_time" "$accept_drift" "$age_identity_secret"
    else
        state_helper write-target "$path" "$backup_id" "$target" "$started_at" "$target_time"
    fi
}
