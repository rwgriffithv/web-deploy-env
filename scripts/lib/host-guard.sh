#!/usr/bin/env bash
#
# scripts/lib/host-guard.sh
#
# Best-effort guard for the documented devcontainer and Codespaces
# environments. Source this file; it defines a function only and has no side
# effects.
#
# Requires logging.sh for `fail`.
#
#   require_host [action]
#
# `action` defaults to "This script"; it is used in the failure message.

require_host() {
    local action="${1:-This script}"
    if [[ -n "${REMOTE_CONTAINERS:-}" ]] || [[ -n "${CODESPACES:-}" ]]; then
        fail "${action} must run on the Docker host, not inside a devcontainer."
    fi
}
