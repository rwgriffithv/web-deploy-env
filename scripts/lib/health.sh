#!/usr/bin/env bash
#
# scripts/lib/health.sh
#
# Compose health-wait helper. Source this file; it defines functions only and
# has no side effects.
#
#   wait_for_services <timeout-seconds> <compose-command> [args...]
#                        Wait until every service known to Compose is running
#                        and, when it defines a healthcheck, healthy. Prints
#                        pending services to stderr on timeout; the caller
#                        decides whether that is fatal.
#
# This is for long-running services. Run one-shot jobs with `--rm` before
# calling it: a completed job left in the project is a stopped container and
# correctly fails the wait.
#
# The compose command is passed explicitly so callers can keep their own
# project flags (`-p`, `-f`, `--project-directory`, `--env-file`) in one array.

wait_for_services() {
    local timeout="${1:?wait_for_services: timeout required}"
    shift
    [[ $# -gt 0 ]] || {
        printf 'wait_for_services: compose command required\n' >&2
        return 2
    }

    local elapsed=0 count name state health entry
    local -a pending=()
    while ((elapsed < timeout)); do
        pending=()
        count=0
        # Services with a healthcheck must reach `healthy`; services without one
        # (for example the third-party cloudflared tunnel) only need to be
        # running. `--all` is required: without it Compose hides stopped
        # containers, so a service that crashes immediately would be omitted
        # and the wait could report success with a dead service. With `--all`,
        # exited/created containers surface as non-running and fail the wait.
        while IFS='|' read -r name state health; do
            [[ -z "$name" ]] && continue
            count=$((count + 1))
            [[ "$health" == "<no value>" ]] && health=""
            if [[ "$state" != "running" ]]; then
                pending+=("${name} (${state:-unknown})")
            elif [[ -n "$health" && "$health" != "healthy" ]]; then
                pending+=("${name} (health: ${health})")
            fi
        done < <("$@" ps --all --format '{{.Name}}|{{.State}}|{{.Health}}')
        if ((count > 0)) && ((${#pending[@]} == 0)); then
            return 0
        fi
        sleep 3
        elapsed=$((elapsed + 3))
    done
    for entry in "${pending[@]}"; do
        printf 'Not ready: %s\n' "$entry" >&2
    done
    return 1
}
