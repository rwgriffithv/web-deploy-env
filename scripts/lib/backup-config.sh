#!/usr/bin/env bash
#
# scripts/lib/backup-config.sh
#
# Single validation/normalization owner for deployment backup settings shared
# by Compose and K3s. Source this file; defines functions only.
#
#   backup_config_env_validate <file>
#       Validate raw BACKUP_* assignment lines in an env file against the
#       systemd EnvironmentFile intersection grammar (plain KEY=value lines,
#       no export/quotes/escapes/inline comments/continuation/expansion;
#       value [A-Za-z0-9]+ or empty; duplicates last-wins; full-line comments
#       allowed). Fails closed with a named error.
#   backup_config_init                    validate/normalize env values
#   backup_period_seconds                 normalized period in seconds or "off"
#   backup_period_systemd                 normalized period (Nh/Nd) or "off"
#   backup_retention_days                 positive integer
#   backup_max_bytes                      positive integer bytes
#
# Defaults: BACKUP_PERIOD=24h when unset/empty, BACKUP_RETENTION_DAYS=7,
# BACKUP_MAX_BYTES=107374182400 (100 GiB). No cron/calendar expressions accepted.
# Safe upper bounds: period seconds <= 31536000, retention days <= 36500,
# max bytes <= 9007199254740991 (2^53-1).

backup_config_fail() {
    printf 'backup configuration: %s\n' "$*" >&2
    return 1
}

# Compare two non-negative decimal integers without shell overflow.
backup_int_le() {
    local value="$1" limit="$2"
    if (( ${#value} < ${#limit} )); then
        return 0
    fi
    if (( ${#value} > ${#limit} )); then
        return 1
    fi
    [[ "$value" < "$limit" || "$value" == "$limit" ]]
}

backup_config_env_validate() {
    local file="${1:?backup_config_env_validate: env file required}"
    [[ -f "$file" ]] || return 0
    local line
    local n=0
    while IFS= read -r line || [[ -n "$line" ]]; do
        n=$((n + 1))
        line="${line%$'\r'}"
        # Full-line comments and blank lines are allowed.
        if [[ "$line" =~ ^[[:space:]]*# || "$line" =~ ^[[:space:]]*$ ]]; then
            continue
        fi
        if [[ "$line" == BACKUP_* || "$line" =~ ^[[:space:]]+(export[[:space:]]+)?BACKUP_ || "$line" == "export "*BACKUP_* ]]; then
            if [[ ! "$line" =~ ^BACKUP_[A-Z0-9_]*=[A-Za-z0-9]*$ ]]; then
                backup_config_fail "line ${n} in ${file} uses a non-intersection BACKUP_* form; use a plain KEY=value line (value [A-Za-z0-9]+ or empty) with no leading whitespace, export, quotes, escapes, spaces, or inline comment"
                return 1
            fi
        fi
    done <"$file"
    return 0
}

normalize_backup_period() {
    local raw="${BACKUP_PERIOD:-}"
    if [[ -z "$raw" ]]; then
        raw="24h"
    fi
    if [[ "$raw" == "off" ]]; then
        printf 'off'
        return 0
    fi
    if [[ ! "$raw" =~ ^([1-9][0-9]*)([hd])$ ]]; then
        backup_config_fail "BACKUP_PERIOD must be a positive Nh/Nd duration or 'off' (got '${raw}')"
        return 1
    fi
    local number="${BASH_REMATCH[1]}" unit="${BASH_REMATCH[2]}"
    local seconds
    if [[ "$unit" == "h" ]]; then
        if ! backup_int_le "$number" 8760; then
            backup_config_fail "BACKUP_PERIOD exceeds the supported bound of 8760h (got '${raw}')"
            return 1
        fi
        seconds=$((10#$number * 3600))
    else
        if ! backup_int_le "$number" 365; then
            backup_config_fail "BACKUP_PERIOD exceeds the supported bound of 365d (got '${raw}')"
            return 1
        fi
        seconds=$((10#$number * 86400))
    fi
    if (( seconds > 31536000 )); then
        backup_config_fail "BACKUP_PERIOD exceeds the supported bound of 31536000 seconds (got '${raw}')"
        return 1
    fi
    printf '%s' "$raw"
}

backup_period_seconds() {
    local period number unit
    period="$(normalize_backup_period)" || return 1
    if [[ "$period" == "off" ]]; then
        printf 'off'
        return 0
    fi
    number="${period%[hd]}"
    unit="${period: -1}"
    if [[ "$unit" == "h" ]]; then
        printf '%s' "$((10#$number * 3600))"
    else
        printf '%s' "$((10#$number * 86400))"
    fi
}

backup_retention_days() {
    local raw="${BACKUP_RETENTION_DAYS:-7}"
    if [[ ! "$raw" =~ ^[1-9][0-9]*$ ]]; then
        backup_config_fail "BACKUP_RETENTION_DAYS must be a positive integer (got '${raw}')"
        return 1
    fi
    if ! backup_int_le "$raw" 36500; then
        backup_config_fail "BACKUP_RETENTION_DAYS exceeds the supported bound of 36500 (got '${raw}')"
        return 1
    fi
    printf '%s' "$raw"
}

backup_max_bytes() {
    local raw="${BACKUP_MAX_BYTES:-107374182400}"
    if [[ ! "$raw" =~ ^[1-9][0-9]*$ ]]; then
        backup_config_fail "BACKUP_MAX_BYTES must be a positive integer byte count (got '${raw}')"
        return 1
    fi
    if ! backup_int_le "$raw" 9007199254740991; then
        backup_config_fail "BACKUP_MAX_BYTES exceeds the supported bound of 9007199254740991 (got '${raw}')"
        return 1
    fi
    printf '%s' "$raw"
}

backup_config_init() {
    BACKUP_PERIOD="$(normalize_backup_period)" || return 1
    BACKUP_RETENTION_DAYS="$(backup_retention_days)" || return 1
    BACKUP_MAX_BYTES="$(backup_max_bytes)" || return 1
    export BACKUP_PERIOD BACKUP_RETENTION_DAYS BACKUP_MAX_BYTES
}
