#!/usr/bin/env bash
#
# scripts/lib/lifecycle-lock.sh
#
# Shared per-deployment lifecycle lock serializing deploy, schema reset,
# backup, and restore. Source this file; defines functions only.
#
# Lock file: <state-root>/lifecycle-<sanitized-key>.lock (mode 600).
# Compose key is DEPLOYMENT_NAME; K3s key is the target NAMESPACE.
# Reentrant within the same invocation tree (for example reset invoking its
# pre-reset backup) via exported LIFECYCLE_LOCK_HELD/LIFECYCLE_LOCK_KEY.

lifecycle_lock_safe_key() {
    printf '%s' "${1:?lifecycle_lock_safe_key: key required}" |
        tr -c 'A-Za-z0-9_.-' '_'
}

lifecycle_lock_path() {
    local state_root="${1:?lifecycle_lock_path: state root required}"
    local key="${2:?lifecycle_lock_path: key required}"
    printf '%s/lifecycle-%s.lock' "$state_root" "$(lifecycle_lock_safe_key "$key")"
}

# lifecycle_lock_acquire <state-root> <key>
# Returns 1 when the lock is busy. Callers decide whether a scheduled run skips
# or a manual/destructive operation fails closed.
lifecycle_lock_acquire() {
    local state_root="${1:?lifecycle_lock_acquire: state root required}"
    local key="${2:?lifecycle_lock_acquire: key required}"
    local lock
    command -v flock >/dev/null 2>&1 || {
        printf 'lifecycle lock: flock is required.\n' >&2
        return 1
    }
    if [[ "${LIFECYCLE_LOCK_HELD:-false}" == "true" ]]; then
        if [[ "${LIFECYCLE_LOCK_KEY:-}" == "$key" ]]; then
            return 0
        fi
        printf 'lifecycle lock: already held for %q; refusing to acquire %q in the same process tree.\n' \
            "${LIFECYCLE_LOCK_KEY:-}" "$key" >&2
        return 1
    fi
    mkdir -p "$state_root" || return 1
    chmod 700 "$state_root" 2>/dev/null || true
    lock="$(lifecycle_lock_path "$state_root" "$key")"
    if ! exec 9>"$lock"; then
        printf 'lifecycle lock: cannot open %s.\n' "$lock" >&2
        return 1
    fi
    chmod 600 "$lock" 2>/dev/null || true
    if ! flock -n 9; then
        { exec 9>&-; } 2>/dev/null || true
        return 1
    fi
    LIFECYCLE_LOCK_HELD=true
    LIFECYCLE_LOCK_KEY="$key"
    LIFECYCLE_LOCK_PATH="$lock"
    LIFECYCLE_LOCK_OWNER_PID="$$"
    export LIFECYCLE_LOCK_HELD LIFECYCLE_LOCK_KEY LIFECYCLE_LOCK_PATH LIFECYCLE_LOCK_OWNER_PID
    return 0
}

lifecycle_lock_release() {
    if [[ "${LIFECYCLE_LOCK_HELD:-false}" == "true" &&
        "${LIFECYCLE_LOCK_OWNER_PID:-}" == "$$" ]]; then
        flock -u 9 2>/dev/null || true
        { exec 9>&-; } 2>/dev/null || true
    fi
    if [[ "${LIFECYCLE_LOCK_OWNER_PID:-}" == "$$" ]]; then
        unset LIFECYCLE_LOCK_HELD LIFECYCLE_LOCK_KEY LIFECYCLE_LOCK_PATH LIFECYCLE_LOCK_OWNER_PID
    fi
    return 0
}
