#!/usr/bin/env bash
#
# scripts/lib/schema-reset.sh
#
# Shared guarded schema-reset contract: target validation from
# deploy/service-catalog.json, unified confirmation, unified state record
# (mode 600 JSON), shared lifecycle lock, and form-specific hook orchestration.
# Source this file; defines functions only.
#
# Form adapters define these hooks before calling schema_reset_orchestrate:
#   reset_assert_stopped    fail when application workloads are running
#   reset_prepare_primary   bring up/wait for the PostgreSQL target only
#   reset_primary_ready     assert exactly one ready primary (K3s) / healthy
#   reset_run_pre_backup    run the pre-reset backup; nonzero aborts reset
#   reset_drop_db <db>      drop one logical database WITH (FORCE)
#   reset_run_initdb        run the single current-shape initdb owner
#   reset_record_path       print the reset state-record path
#
# Caller sets:
#   RESET_SHELL_CONFIRM     shell-only RESET_SCHEMAS_CONFIRM captured before
#                           .env was loaded (env-file values are ignored)
#   RESET_DEPLOYMENT_NAME   deployment identity recorded in state
#   RESET_STATE_ROOT        documented state root for the form
#
# Result globals: RESET_TARGETS_ARR, RESET_DATABASES_ARR, RESET_RECORD_PATH.

schema_reset_require_python3() {
    command -v python3 >/dev/null 2>&1 || {
        printf 'schema reset: python3 is required.\n' >&2
        return 1
    }
}

schema_reset_targets_from_catalog() {
    local catalog="${1:?schema_reset_targets_from_catalog: catalog required}"
    state_helper reset-targets "$catalog"
}

schema_reset_parse_targets() {
    local catalog="${1:?schema_reset_parse_targets: catalog required}"
    local raw="${2:-}"
    local present_services="${3:-}"
    local target db allowed
    RESET_TARGETS_ARR=()
    RESET_DATABASES_ARR=()

    [[ -n "$raw" ]] || {
        printf 'schema reset: --reset-schemas requires an explicit comma-separated target list.\n' >&2
        return 1
    }
    local -a raw_targets=()
    IFS=',' read -r -a raw_targets <<<"$raw"
    (( ${#raw_targets[@]} > 0 )) || {
        printf 'schema reset: --reset-schemas requires at least one target.\n' >&2
        return 1
    }
    allowed="$(schema_reset_targets_from_catalog "$catalog")" || return 1
    declare -A seen=()
    for target in "${raw_targets[@]}"; do
        [[ -n "$target" ]] || {
            printf 'schema reset: --reset-schemas contains an empty target.\n' >&2
            return 1
        }
        [[ "$target" =~ ^[a-z][a-z0-9_]*$ ]] || {
            printf 'schema reset: invalid target %q.\n' "$target" >&2
            return 1
        }
        if [[ -n "${seen[$target]:-}" ]]; then
            printf 'schema reset: duplicate target %q.\n' "$target" >&2
            return 1
        fi
        seen["$target"]=1
        if ! grep -Fxq -- "$target" <<<"$allowed"; then
            printf 'schema reset: unknown target %q (allowed: %s).\n' "$target" "$(printf '%s' "$allowed" | paste -sd, -)" >&2
            return 1
        fi
        if [[ -n "$present_services" ]] && ! grep -Fxq -- "$target" <<<"$present_services"; then
            printf 'schema reset: target %q is not part of the current deployment selection.\n' "$target" >&2
            return 1
        fi
        db="$(state_helper db-name "$catalog" "$target")" || return 1
        RESET_TARGETS_ARR+=("$target")
        RESET_DATABASES_ARR+=("$db")
    done
    return 0
}

schema_reset_phrase() {
    printf 'reset %s' "${RESET_TARGETS_ARR[*]}"
}

schema_reset_confirm() {
    local shell_confirm="${1:-}"
    local phrase
    phrase="$(schema_reset_phrase)"
    if [[ -n "$shell_confirm" ]]; then
        if [[ "$shell_confirm" != "$phrase" ]]; then
            printf 'schema reset: RESET_SCHEMAS_CONFIRM did not match the required exact phrase "%s".\n' "$phrase" >&2
            return 1
        fi
        return 0
    fi
    if [[ ! -t 0 ]]; then
        printf 'schema reset: non-interactive confirmation requires shell-only RESET_SCHEMAS_CONFIRM="%s" (env-file values are ignored).\n' "$phrase" >&2
        return 1
    fi
    local reply=""
    printf 'Type exactly "%s" to confirm: ' "$phrase"
    read -r reply || {
        printf '\nschema reset: no confirmation received; aborted.\n' >&2
        return 1
    }
    if [[ "$reply" != "$phrase" ]]; then
        printf 'schema reset: confirmation did not match; aborted.\n' >&2
        return 1
    fi
    return 0
}

schema_reset_default_record_path() {
    local state_root="${1:?schema_reset_default_record_path: state root required}"
    local stamp path n=1
    state_prepare_dir "$state_root" || return 1
    stamp="$(date -u +%Y%m%dT%H%M%SZ)"
    path="${state_root}/reset-schemas-${stamp}.json"
    while [[ -e "$path" ]]; do
        path="${state_root}/reset-schemas-${stamp}-${n}.json"
        n=$((n + 1))
    done
    printf '%s' "$path"
}

schema_reset_write_record() {
    local path="$1" status="$2" started_at="$3" failed_at="${4:-}" error="${5:-}"
    state_write_reset_record "$path" "$RESET_DEPLOYMENT_NAME" \
        "${RESET_TARGETS_ARR[*]}" "${RESET_DATABASES_ARR[*]}" \
        "$started_at" "$status" "$failed_at" "$error"
}

schema_reset_orchestrate() {
    local record_path="" started_at=""

    for hook in reset_assert_stopped reset_prepare_primary reset_primary_ready \
        reset_run_pre_backup reset_drop_db reset_run_initdb reset_record_path; do
        declare -F "$hook" >/dev/null 2>&1 || {
            printf 'schema reset: form adapter missing hook %s.\n' "$hook" >&2
            return 1
        }
    done
    schema_reset_require_python3 || return 1
    (( ${#RESET_TARGETS_ARR[@]} > 0 && ${#RESET_DATABASES_ARR[@]} == ${#RESET_TARGETS_ARR[@]} )) || {
        printf 'schema reset: parsed targets/databases are empty or inconsistent.\n' >&2
        return 1
    }

    reset_assert_stopped || return 1
    schema_reset_confirm "${RESET_SHELL_CONFIRM:-}" || return 1

    record_path="$(reset_record_path)" || return 1
    [[ -n "$record_path" ]] || {
        printf 'schema reset: adapter returned an empty state record path.\n' >&2
        return 1
    }
    started_at="$(state_utc_now)"
    # shellcheck disable=SC2034 # exported contract result for callers
    RESET_RECORD_PATH="$record_path"
    schema_reset_write_record "$record_path" "in-progress" "$started_at" "" "" || return 1

    schema_reset_mark_failed() {
        local message="$1"
        schema_reset_write_record "$record_path" "failed" "$started_at" "$(state_utc_now)" "$message" >/dev/null 2>&1 || true
        printf 'schema reset: %s\n' "$message" >&2
        return 1
    }
    # shellcheck disable=SC2317 # invoked from INT/TERM traps
    schema_reset_on_signal() {
        local signal="$1"
        schema_reset_write_record "$record_path" "failed" "$started_at" "$(state_utc_now)" "interrupted by ${signal}" >/dev/null 2>&1 || true
        printf 'schema reset: interrupted by %s; partial state recorded in %s.\n' "$signal" "$record_path" >&2
        trap - INT TERM
        exit 130
    }
    trap 'schema_reset_on_signal INT' INT
    trap 'schema_reset_on_signal TERM' TERM

    if ! reset_prepare_primary; then
        schema_reset_mark_failed "failed to prepare PostgreSQL primary" || true
        trap - INT TERM
        return 1
    fi
    if ! reset_primary_ready; then
        schema_reset_mark_failed "PostgreSQL primary readiness check failed" || true
        trap - INT TERM
        return 1
    fi
    if ! reset_run_pre_backup; then
        schema_reset_mark_failed "pre-reset backup failed; no target database was dropped" || true
        trap - INT TERM
        return 1
    fi
    local db
    for db in "${RESET_DATABASES_ARR[@]}"; do
        if ! reset_drop_db "$db"; then
            schema_reset_mark_failed "failed to drop/recreate database ${db}" || true
            trap - INT TERM
            return 1
        fi
    done
    if ! reset_run_initdb; then
        schema_reset_mark_failed "initdb owner failed to recreate reset databases; rerun is idempotent" || true
        trap - INT TERM
        return 1
    fi
    if ! schema_reset_write_record "$record_path" "complete" "$started_at" "" ""; then
        trap - INT TERM
        return 1
    fi
    trap - INT TERM
    return 0
}
