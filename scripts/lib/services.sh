#!/usr/bin/env bash
#
# scripts/lib/services.sh
#
# Compose service-set projection helpers. Source this file; it defines
# functions only and has no side effects.
#
#   compose_services <compose-command> [args...]
#       Print all services from the caller's pinned Compose command array.
#   service_in_list <service> <service-list>
#       Succeed when <service> appears as an exact line in <service-list>.
#   present_data_services <service-list>
#       Print the current host-data-owning services in canonical order.
#   data_service_env_var <service>
#       Print the HOST_* variable name for a data-owning service.
#   data_service_default_dir <service>
#       Print the default host path for a data-owning service.

compose_services() {
    [[ $# -gt 0 ]] || {
        printf 'compose_services: compose command required\n' >&2
        return 2
    }
    "$@" --profile seed --profile auth-keys config --services
}

service_in_list() {
    local service="${1:?service_in_list: service required}"
    local list="${2:-}"
    grep -Fxq -- "$service" <<<"$list"
}

_services_catalog() {
    if [[ -n "${CATALOG:-}" && -f "${CATALOG}" ]]; then
        printf '%s' "$CATALOG"
        return 0
    fi
    if [[ -n "${SUBMODULE_DIR:-}" && -f "${SUBMODULE_DIR}/deploy/service-catalog.json" ]]; then
        printf '%s' "${SUBMODULE_DIR}/deploy/service-catalog.json"
        return 0
    fi
    return 1
}

present_data_services() {
    local list="${1:-}" service catalog
    catalog="$(_services_catalog)" || {
        printf 'services: service catalog is required to derive active data services\n' >&2
        return 1
    }
    while IFS= read -r service; do
        [[ -n "$service" ]] || continue
        if service_in_list "$service" "$list"; then
            printf '%s\n' "$service"
        fi
    done < <(python3 -c 'import json,sys; d=json.load(open(sys.argv[1])); print("\n".join(sorted((d.get("storage") or {}).get("services", {}).keys())))' "$catalog")
    return 0
}

data_service_env_var() {
    local service="${1:-}" catalog value
    catalog="$(_services_catalog)" || return 1
    value="$(python3 -c 'import json,sys; d=json.load(open(sys.argv[1])); print(((d.get("storage") or {}).get("services", {}).get(sys.argv[2]) or {}).get("hostEnv",""))' "$catalog" "$service")"
    if [[ -z "$value" ]]; then
        printf 'services: unknown data service %q\n' "$service" >&2
        return 1
    fi
    printf '%s' "$value"
}

data_service_default_dir() {
    local service="${1:-}" catalog value
    catalog="$(_services_catalog)" || return 1
    value="$(python3 -c 'import json,sys; d=json.load(open(sys.argv[1])); print(((d.get("storage") or {}).get("services", {}).get(sys.argv[2]) or {}).get("default",""))' "$catalog" "$service")"
    if [[ -z "$value" ]]; then
        printf 'services: unknown data service %q\n' "$service" >&2
        return 1
    fi
    printf '%s' "$value"
}
