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

present_data_services() {
    local list="${1:-}" service
    # Durable host state is only the media root (data/ + tmp/) and the
    # provisioned auth key directory. Databases live in PostgreSQL.
    for service in media auth; do
        if service_in_list "$service" "$list"; then
            printf '%s\n' "$service"
        fi
    done
    return 0
}

data_service_env_var() {
    case "${1:-}" in
        media) printf 'HOST_MEDIA_DATA_DIR' ;;
        auth) printf 'HOST_AUTH_KEY_DIR' ;;
        *)
            printf 'services: unknown data service %q\n' "${1:-}" >&2
            return 1
            ;;
    esac
}

data_service_default_dir() {
    case "${1:-}" in
        media) printf './data/media' ;;
        auth) printf './data/auth-keys' ;;
        *)
            printf 'services: unknown data service %q\n' "${1:-}" >&2
            return 1
            ;;
    esac
}
