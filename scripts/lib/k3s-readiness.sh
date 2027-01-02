#!/usr/bin/env bash
#
# scripts/lib/k3s-readiness.sh
#
# Single owner for the declared-node readiness barrier: every host declared in
# values hostRoles must be registered as a Kubernetes node with Ready=True.
# Source this file; defines functions only. Requires k3s-config.sh.
#
#   k3s_readiness_check_declared_nodes <values-file> [kubectl-bin]
#       Immediate check (used by k3s/bootstrap.sh). Writes named missing/NotReady
#       diagnostics to stderr and returns nonzero on failure.
#   k3s_readiness_wait <values-file> <kubectl-bin> <timeout-seconds> [poll-seconds]
#       Bounded wait used by the fleet commander. Validates timeout/poll and
#       fails with the last named missing/NotReady diagnostics.

k3s_readiness_check_declared_nodes() {
    local values_file="${1:?k3s_readiness_check_declared_nodes: values file required}"
    local kubectl_bin="${2:-${KUBECTL_BIN:-kubectl}}"
    local host node status failed=0 status_lines hosts
    local -A node_ready=()

    hosts="$(k3s_hosts "$values_file")" || return 1
    status_lines="$("$kubectl_bin" get nodes \
        -o jsonpath='{range .items[*]}{.metadata.name}{" "}{.status.conditions[?(@.type=="Ready")].status}{"\n"}{end}' \
        2>/dev/null || true)"
    if [[ -z "$status_lines" ]]; then
        printf 'No Kubernetes nodes found. Complete k3s/setup-host.sh and K3s cluster join before bootstrap.\n' >&2
        return 1
    fi
    while read -r node status; do
        [[ -n "${node:-}" ]] || continue
        node_ready["$node"]="$status"
    done <<<"$status_lines"
    while IFS= read -r host; do
        [[ -n "$host" ]] || continue
        if [[ -z "${node_ready[$host]:-}" ]]; then
            printf "Declared host '%s' is not a registered Kubernetes node. Register/join it with k3s/setup-host.sh first.\n" "$host" >&2
            failed=1
        elif [[ "${node_ready[$host]}" != "True" ]]; then
            printf "Declared host '%s' is NotReady. Repair the node before bootstrap.\n" "$host" >&2
            failed=1
        fi
    done <<<"$hosts"
    return "$failed"
}

k3s_readiness_wait() {
    local values_file="${1:?k3s_readiness_wait: values file required}"
    local kubectl_bin="${2:?k3s_readiness_wait: kubectl binary required}"
    local timeout="${3:-180}"
    local poll="${4:-2}"
    local deadline output=""

    [[ "$timeout" =~ ^[1-9][0-9]*$ ]] || {
        printf 'k3s readiness: timeout must be a positive integer (got %q).\n' "$timeout" >&2
        return 1
    }
    [[ "$poll" =~ ^[1-9][0-9]*$ ]] || {
        printf 'k3s readiness: poll interval must be a positive integer (got %q).\n' "$poll" >&2
        return 1
    }
    deadline=$(( $(date +%s) + timeout ))
    while true; do
        if output="$(k3s_readiness_check_declared_nodes "$values_file" "$kubectl_bin" 2>&1)"; then
            return 0
        fi
        if (( $(date +%s) >= deadline )); then
            [[ -z "$output" ]] || printf '%s\n' "$output" >&2
            printf 'Timed out after %ss waiting for all declared Kubernetes nodes to be Ready.\n' "$timeout" >&2
            return 1
        fi
        sleep "$poll"
    done
}
