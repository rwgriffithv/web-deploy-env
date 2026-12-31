#!/usr/bin/env bash
#
# scripts/lib/logging.sh
#
# Shared logging helpers. Source this file; it defines functions only and has
# no side effects. Callers keep their own `set -euo pipefail`.
#
# Color is used only when the target stream is a terminal, NO_COLOR is unset,
# and TERM is not "dumb". `warn` and `fail` write to stderr; `fail` exits 1.

_log_color_enabled() {
    local fd="$1"
    [[ -t "$fd" ]] || return 1
    [[ -z "${NO_COLOR:-}" ]] || return 1
    [[ "${TERM:-}" != "dumb" ]] || return 1
}

_log_color() {
    case "$1" in
        info) printf '\033[0;34m' ;;
        success) printf '\033[0;32m' ;;
        warn) printf '\033[1;33m' ;;
        fail) printf '\033[0;31m' ;;
        section) printf '\033[0;36m' ;;
    esac
}

_log_reset() {
    printf '\033[0m'
}

info() {
    if _log_color_enabled 1; then
        printf '%s==>%s %s\n' "$(_log_color info)" "$(_log_reset)" "$*"
    else
        printf '==> %s\n' "$*"
    fi
}

log() {
    info "$@"
}

success() {
    if _log_color_enabled 1; then
        printf '%s✓%s %s\n' "$(_log_color success)" "$(_log_reset)" "$*"
    else
        printf '✓ %s\n' "$*"
    fi
}

warn() {
    if _log_color_enabled 2; then
        printf '%s⚠%s %s\n' "$(_log_color warn)" "$(_log_reset)" "$*" >&2
    else
        printf '⚠ %s\n' "$*" >&2
    fi
}

fail() {
    if _log_color_enabled 2; then
        printf '%s✗%s %s\n' "$(_log_color fail)" "$(_log_reset)" "$*" >&2
    else
        printf '✗ %s\n' "$*" >&2
    fi
    exit 1
}

section() {
    if _log_color_enabled 1; then
        printf '\n%s━━━ %s ━━━%s\n' "$(_log_color section)" "$*" "$(_log_reset)"
    else
        printf '\n━━━ %s ━━━\n' "$*"
    fi
}
