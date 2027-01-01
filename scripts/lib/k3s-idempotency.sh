#!/usr/bin/env bash
#
# scripts/lib/k3s-idempotency.sh
#
# Generic file convergence helpers and the pure K3s setup convergence
# decision helper. Source this file; defines functions only.
#
# Callers keep `set -euo pipefail` and own root/sudo execution. Functions that
# write set IDEMPOTENCY_CHANGED=true|false for the last operation.

idempotency_normalize_mode() {
    local mode="${1:?idempotency_normalize_mode: mode required}"
    [[ "$mode" =~ ^0?[0-7]{3,4}$ ]] || {
        printf 'idempotency: invalid mode %q\n' "$mode" >&2
        return 1
    }
    printf '%o' "$((8#$mode))"
}

idempotency_sha256_file() {
    local file="${1:?idempotency_sha256_file: file required}"
    sha256sum "$file" | cut -d' ' -f1
}

# idempotency_file_matches <target> <rendered> <mode> [owner]
# Success when target is a regular non-symlink file with exact bytes, mode,
# and (when supplied) numeric owner:group.
idempotency_file_matches() {
    local target="$1" rendered="$2" mode="$3" owner="${4:-}"
    local want_mode actual_mode
    want_mode="$(idempotency_normalize_mode "$mode")" || return 1
    [[ -f "$target" && ! -L "$target" ]] || return 1
    [[ -f "$rendered" ]] || return 1
    actual_mode="$(stat -c '%a' "$target" 2>/dev/null || true)"
    [[ "$actual_mode" == "$want_mode" ]] || return 1
    if [[ -n "$owner" ]]; then
        [[ "$(stat -c '%u:%g' "$target" 2>/dev/null || true)" == "$owner" ]] || return 1
    fi
    cmp -s -- "$rendered" "$target"
}

# idempotency_atomic_replace <target> <rendered> <mode> [owner]
# Atomically replace target from an existing rendered file (mode/owner set on
# the temporary before rename).
idempotency_atomic_replace() {
    local target="$1" rendered="$2" mode="$3" owner="${4:-}"
    local dir tmp
    [[ -f "$rendered" ]] || {
        printf 'idempotency: rendered file missing: %s\n' "$rendered" >&2
        return 1
    }
    dir="$(dirname -- "$target")"
    mkdir -p "$dir" || return 1
    # Secret-bearing callers may use this helper; create the temp 0600 from
    # the start and set the final mode/owner before the atomic rename.
    tmp="$(umask 077; mktemp "${target}.XXXXXX")" || return 1
    if ! cat -- "$rendered" >"$tmp"; then
        rm -f "$tmp"
        return 1
    fi
    if ! chmod "$(idempotency_normalize_mode "$mode")" "$tmp"; then
        rm -f "$tmp"
        return 1
    fi
    if [[ -n "$owner" ]]; then
        if ! chown "$owner" "$tmp"; then
            rm -f "$tmp"
            return 1
        fi
    fi
    if ! mv -f "$tmp" "$target"; then
        rm -f "$tmp"
        return 1
    fi
    return 0
}

# idempotency_write_if_changed <target> <rendered> <mode> [owner]
# Skip write when bytes/mode/owner already match. Sets IDEMPOTENCY_CHANGED.
idempotency_write_if_changed() {
    local target="$1" rendered="$2" mode="$3" owner="${4:-}"
    if idempotency_file_matches "$target" "$rendered" "$mode" "$owner"; then
        IDEMPOTENCY_CHANGED=false
        return 0
    fi
    idempotency_atomic_replace "$target" "$rendered" "$mode" "$owner" || return 1
    # shellcheck disable=SC2034 # read by callers to decide reload/restart actions
    IDEMPOTENCY_CHANGED=true
    return 0
}

# Pure setup-host convergence decision for the K3s install/join block.
# Inputs are boolean strings ("true"/"false"):
#   marker_present, marker_desired_match, marker_files_match, binary_ok,
#   unit_enabled, unit_active, observed_matches_desired, force
# Prints one action:
#   noop       marker + observed files + active unit all converged
#   adopt      marker missing, observed config matches and unit active
#   start      config matches but unit is stopped/disabled (no token/installer)
#   install    partial/drifted/missing state; run installer (token if joiner)
# For a missing marker with a stopped matching unit, prints "start"; the caller
# writes the marker after the unit becomes active.
k3s_setup_install_decision() {
    local marker_present="$1" marker_desired_match="$2" marker_files_match="$3"
    local binary_ok="$4" unit_enabled="$5" unit_active="$6"
    local observed_matches_desired="$7" force="$8"

    if [[ "$force" == "true" ]]; then
        printf 'install'
        return 0
    fi
    if [[ "$binary_ok" != "true" || "$observed_matches_desired" != "true" ]]; then
        printf 'install'
        return 0
    fi
    if [[ "$marker_present" == "true" ]]; then
        if [[ "$marker_desired_match" != "true" || "$marker_files_match" != "true" ]]; then
            printf 'install'
            return 0
        fi
        if [[ "$unit_enabled" == "true" && "$unit_active" == "true" ]]; then
            printf 'noop'
        else
            printf 'start'
        fi
        return 0
    fi
    if [[ "$unit_enabled" == "true" && "$unit_active" == "true" ]]; then
        printf 'adopt'
    else
        printf 'start'
    fi
}

# Canonical non-secret desired config hash for the K3s install block.
# Never includes K3S_TOKEN.
k3s_setup_desired_config_hash() {
    local role="$1" node="$2" server_url="$3" args="$4"
    printf 'role=%s\nnode=%s\nserver_url=%s\nargs=%s\n' "$role" "$node" "$server_url" "$args" |
        sha256sum | cut -d' ' -f1
}

# Extract a simple string field from the non-secret install-state marker.
k3s_setup_marker_field() {
    local file="$1" key="$2"
    [[ -f "$file" ]] || return 1
    sed -nE "s/.*\"${key}\"[[:space:]]*:[[:space:]]*\"([^\"]*)\".*/\\1/p" "$file" | head -n1
}

# Returns success when the installer-generated unit/env files match the
# desired role/node/URL/args shape (never checks or stores the token).
k3s_setup_observed_matches_desired() {
    local role="$1" node="$2" server_url="$3" args="$4" service_file="$5" env_file="$6"
    local service_content env_content token
    [[ -f "$service_file" && ! -L "$service_file" ]] || return 1
    [[ -f "$env_file" && ! -L "$env_file" ]] || return 1
    service_content="$(cat -- "$service_file" 2>/dev/null || true)"
    env_content="$(cat -- "$env_file" 2>/dev/null || true)"
    # Role and node identity must be present in ExecStart.
    if [[ "$role" == "server" ]]; then
        grep -Eq '^ExecStart=.*/k3s[[:space:]]+server([[:space:]]|$)' <<<"$service_content" || return 1
        grep -Fq -- '--secrets-encryption' <<<"$service_content" || return 1
        grep -Fq -- '--write-kubeconfig-mode 0600' <<<"$service_content" || return 1
    else
        grep -Eq '^ExecStart=.*/k3s[[:space:]]+agent([[:space:]]|$)' <<<"$service_content" || return 1
    fi
    grep -Fq -- "--node-name ${node}" <<<"$service_content" || return 1
    if [[ -n "$args" ]]; then
        for token in $args; do
            [[ -z "$token" ]] && continue
            grep -Fq -- "$token" <<<"$service_content" || return 1
        done
    fi
    # Joiner env carries the declared server URL (value only; token ignored).
    if [[ -n "$server_url" ]]; then
        [[ "$env_content" == *"K3S_URL"* ]] || return 1
        local line key value
        while IFS= read -r line || [[ -n "$line" ]]; do
            [[ "$line" == *=* ]] || continue
            key="${line%%=*}"
            key="${key#export }"
            [[ "${key//[[:space:]]/}" == "K3S_URL" ]] || continue
            value="${line#*=}"
            value="${value#"${value%%[![:space:]]*}"}"
            value="${value%"${value##*[![:space:]]}"}"
            if [[ "$value" == \"*\" || "$value" == \'*\' ]]; then
                value="${value:1:${#value}-2}"
            fi
            [[ "$value" == "$server_url" ]] || return 1
            return 0
        done <<<"$env_content"
        return 1
    fi
    return 0
}
