#!/usr/bin/env bash
#
# scripts/lib/data-dir.sh
#
# Data-directory validator. Source this file; it defines a function only and has
# no side effects.
#
#   validate_data_dir <path> <project-dir> [label]
#
# Prints the resolved path on success, or a reason on stderr and returns 1.
#
# The guard is deliberately small and scoped to the operator's own account.
# These scripts run as the host user, not root: a hostile `.env` is out of scope
# (the same user can run any command), and a root-owned system path fails at
# chmod/chown instead of being silently modified. The realistic failure is a
# typo that recursively re-modes the user's project or home. Reject those few
# shapes and allow dedicated data directories and mounted volumes:
#
#   1. `/` is never a data directory.
#   2. `$HOME` and its ancestors are refused; subdirectories are allowed.
#   3. The project root and its ancestors are refused.
#   4. A path inside the project must be a subdirectory of `<project>/data/`
#      (`<project>/data` itself is refused).
#   5. Everything else (for example an absolute mounted volume) is allowed.
#
# Do not grow this into a system-directory blocklist. That is both incomplete
# and unnecessary at this privilege level; see scripting-standards.md.

validate_data_dir() {
    local dir="$1" project="$2" label="${3:-data directory}" resolved home
    resolved="$(realpath -m -- "$dir")" || return 1
    project="$(realpath -m -- "$project")" || return 1

    if [[ "$resolved" == "/" ]]; then
        printf '%s: refusing %q (the filesystem root)\n' "$label" "$resolved" >&2
        return 1
    fi

    if [[ -n "${HOME:-}" ]]; then
        home="$(realpath -m -- "$HOME")" || return 1
        if [[ "$home" == "$resolved" || "$home" == "$resolved"/* ]]; then
            printf '%s: refusing %q (the home directory or one of its ancestors; use a subdirectory or a dedicated volume)\n' "$label" "$resolved" >&2
            return 1
        fi
    fi

    if [[ "$project" == "$resolved" || "$project" == "$resolved"/* ]]; then
        printf '%s: refusing %q (the project root or one of its ancestors)\n' "$label" "$resolved" >&2
        return 1
    fi

    if [[ "$resolved" == "$project"/* && "$resolved" != "$project/data/"* ]]; then
        printf '%s: refusing %q (project-local data must be a subdirectory of %s/data)\n' "$label" "$resolved" "$project" >&2
        return 1
    fi

    printf '%s' "$resolved"
}
