#!/usr/bin/env bash
#
# scripts/lib/project-root.sh
#
# Shared project-root resolution for web-deploy-env scripts. Source this file;
# it defines functions only and has no side effects.
#
#   project_root [script-path]
#
# The utility scripts are linked into the parent project root as symlinks, but
# they may also be invoked through the real submodule path. Resolve the invoked
# path first (the symlink's directory, not its target), then walk up until the
# project's compose file is found. This keeps `.env`, `data/`, and `backups/`
# anchored to the project even when the script is run from another directory.

project_root() {
    local source="${1:-}" dir initial_dir
    if [[ -z "$source" ]]; then
        printf '%s' "$(pwd)"
        return 0
    fi
    if [[ "$source" != */* ]]; then
        source="$(command -v -- "$source" 2>/dev/null || printf '%s' "$source")"
    fi
    dir="$(cd -- "$(dirname -- "$source")" && pwd)"
    initial_dir="$dir"
    while [[ "$dir" != "/" ]]; do
        if [[ -f "$dir/docker-compose.yml" ]]; then
            printf '%s' "$dir"
            return 0
        fi
        dir="$(dirname -- "$dir")"
    done
    printf '%s' "$initial_dir"
}
