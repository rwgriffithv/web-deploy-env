#!/usr/bin/env bash
#
# scripts/lib/backup-config.sh
#
# Single validation/normalization owner for deployment backup settings.
# Source this file; defines functions only.
#
#   backup_config_init                    validate/normalize env values
#   backup_period_seconds                 normalized period in seconds or "off"
#   backup_period_systemd                 normalized period (Nh/Nd) or "off"
#   backup_retention_days                 positive integer
#   backup_max_bytes                      positive integer bytes
#
# Defaults: BACKUP_PERIOD=24h when unset/empty, BACKUP_RETENTION_DAYS=7,
# BACKUP_MAX_BYTES=107374182400 (100 GiB). No cron/calendar expressions accepted.

backup_config_fail() {
    printf 'backup configuration: %s\n' "$*" >&2
    return 1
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
        printf '%s' "$((number * 3600))"
    else
        printf '%s' "$((number * 86400))"
    fi
}

backup_retention_days() {
    local raw="${BACKUP_RETENTION_DAYS:-7}"
    if [[ ! "$raw" =~ ^[1-9][0-9]*$ ]]; then
        backup_config_fail "BACKUP_RETENTION_DAYS must be a positive integer (got '${raw}')"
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
    printf '%s' "$raw"
}

backup_config_init() {
    BACKUP_PERIOD="$(normalize_backup_period)" || return 1
    BACKUP_RETENTION_DAYS="$(backup_retention_days)" || return 1
    BACKUP_MAX_BYTES="$(backup_max_bytes)" || return 1
    export BACKUP_PERIOD BACKUP_RETENTION_DAYS BACKUP_MAX_BYTES
}
