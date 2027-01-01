#!/usr/bin/env bash
#
# scripts/lib/backup-state.sh
#
# Shared backup free-space/manifest/catalog selection helpers. Source this file;
# defines functions only. Requires lib/state.sh and lib/catalog.sh sourced first
# (or callers source them before this file).

backup_bytes_is_uint() {
    [[ "${1:-}" =~ ^[0-9]+$ ]]
}

backup_free_bytes() {
    local path="${1:?backup_free_bytes: path required}"
    local avail_kb
    if [[ -n "${BACKUP_FREE_BYTES_OVERRIDE:-}" ]]; then
        backup_bytes_is_uint "$BACKUP_FREE_BYTES_OVERRIDE" || {
            printf 'backup free space: BACKUP_FREE_BYTES_OVERRIDE must be a non-negative integer.\n' >&2
            return 1
        }
        printf '%s' "$BACKUP_FREE_BYTES_OVERRIDE"
        return 0
    fi
    [[ -e "$path" ]] || {
        printf 'backup free space: path does not exist: %s\n' "$path" >&2
        return 1
    }
    avail_kb="$(LC_ALL=C df -Pk -- "$path" 2>/dev/null | awk 'NR == 2 { print $4 }')" || true
    backup_bytes_is_uint "$avail_kb" || {
        printf 'backup free space: could not determine free bytes for %s.\n' "$path" >&2
        return 1
    }
    printf '%s' "$((avail_kb * 1024))"
}

backup_newest_manifest() {
    local backup_root="${1:?backup_newest_manifest: backup root required}"
    local -a manifests=()
    shopt -s nullglob
    manifests=("${backup_root}"/manifests/full_*.json)
    shopt -u nullglob
    (( ${#manifests[@]} > 0 )) || return 1
    printf '%s\n' "${manifests[@]}" | LC_ALL=C sort | tail -n 1
}

backup_manifest_set_bytes() {
    local manifest="${1:?backup_manifest_set_bytes: manifest required}"
    local backup_root="${2:?backup_manifest_set_bytes: backup root required}"
    state_helper set-bytes "$manifest" "$backup_root"
}

# backup_estimate_new_set_bytes <backup-root> <live-db-plus-media-bytes>
# Uses the newest complete backup set when one exists; otherwise uses the live
# database + durable media estimate plus the 64 MiB manifest/key overhead.
backup_estimate_new_set_bytes() {
    local backup_root="${1:?backup_estimate_new_set_bytes: backup root required}"
    local live_bytes="${2:-0}"
    local newest=""
    if newest="$(backup_newest_manifest "$backup_root")"; then
        backup_manifest_set_bytes "$newest" "$backup_root" || return 1
        return 0
    fi
    backup_bytes_is_uint "$live_bytes" || {
        printf 'backup estimate: live byte estimate must be a non-negative integer.\n' >&2
        return 1
    }
    local manifest_overhead_bytes=67108864
    printf '%s' "$((live_bytes + manifest_overhead_bytes))"
}

# backup_check_pre_capture <backup-root> <estimated-new-set-bytes> <max-bytes> [free-bytes]
backup_check_pre_capture() {
    local backup_root="${1:?backup_check_pre_capture: backup root required}"
    local estimated="${2:?backup_check_pre_capture: estimate required}"
    local max_bytes="${3:?backup_check_pre_capture: max bytes required}"
    local free_bytes="${4:-}"
    backup_bytes_is_uint "$estimated" || {
        printf 'backup free space: estimated new set bytes must be a non-negative integer.\n' >&2
        return 1
    }
    backup_bytes_is_uint "$max_bytes" || {
        printf 'backup free space: BACKUP_MAX_BYTES must be a non-negative integer.\n' >&2
        return 1
    }
    if (( estimated > max_bytes )); then
        printf 'backup free space: estimated new backup set (%s bytes) exceeds BACKUP_MAX_BYTES (%s bytes); raise BACKUP_MAX_BYTES or free space before capture.\n' \
            "$estimated" "$max_bytes" >&2
        return 1
    fi
    if [[ -z "$free_bytes" ]]; then
        free_bytes="$(backup_free_bytes "$backup_root")" || return 1
    fi
    backup_bytes_is_uint "$free_bytes" || {
        printf 'backup free space: free bytes must be a non-negative integer.\n' >&2
        return 1
    }
    local reserve_bytes=1073741824
    local required=$((estimated + reserve_bytes))
    if (( free_bytes < required )); then
        printf 'backup free space: %s bytes free is below required %s bytes (estimated new set %s + 1 GiB reserve); failing before capture.\n' \
            "$free_bytes" "$required" "$estimated" >&2
        return 1
    fi
    return 0
}

# backup_check_post_capture <backup-root> [free-bytes]
backup_check_post_capture() {
    local backup_root="${1:?backup_check_post_capture: backup root required}"
    local free_bytes="${2:-}"
    if [[ -z "$free_bytes" ]]; then
        free_bytes="$(backup_free_bytes "$backup_root")" || return 1
    fi
    backup_bytes_is_uint "$free_bytes" || {
        printf 'backup free space: free bytes must be a non-negative integer.\n' >&2
        return 1
    }
    local reserve_bytes=1073741824
    if (( free_bytes < reserve_bytes )); then
        printf 'backup free space: %s bytes free after capture is below the required 1 GiB reserve.\n' "$free_bytes" >&2
        return 1
    fi
    return 0
}

backup_db_services() {
    local catalog="${1:?backup_db_services: catalog required}"
    shift
    state_helper db-services "$catalog" "$@"
}

backup_validate_manifest() {
    local manifest="${1:?backup_validate_manifest: manifest required}"
    local catalog="${2:?backup_validate_manifest: catalog required}"
    local form="${3:?backup_validate_manifest: form required}"
    state_helper validate-manifest "$manifest" "$catalog" "$form"
}
