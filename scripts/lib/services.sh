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
#       Print the current data-owning services in canonical order.
#   data_service_env_var <service>
#       Print the HOST_*_DATA_DIR variable name for a data-owning service.
#   data_service_default_dir <service>
#       Print the default ./data/<service> path.

compose_services() {
    [[ $# -gt 0 ]] || {
        printf 'compose_services: compose command required\n' >&2
        return 2
    }
    "$@" --profile seed config --services
}

service_in_list() {
    local service="${1:?service_in_list: service required}"
    local list="${2:-}"
    grep -Fxq -- "$service" <<<"$list"
}

present_data_services() {
    local list="${1:-}" service
    for service in app media auth speech message; do
        if service_in_list "$service" "$list"; then
            printf '%s\n' "$service"
        fi
    done
    return 0
}

data_service_env_var() {
    case "${1:-}" in
        app) printf 'HOST_APP_DATA_DIR' ;;
        media) printf 'HOST_MEDIA_DATA_DIR' ;;
        auth) printf 'HOST_AUTH_DATA_DIR' ;;
        speech) printf 'HOST_SPEECH_DATA_DIR' ;;
        message) printf 'HOST_MESSAGE_DATA_DIR' ;;
        *)
            printf 'services: unknown data service %q\n' "${1:-}" >&2
            return 1
            ;;
    esac
}

data_service_default_dir() {
    case "${1:-}" in
        app|media|auth|speech|message) printf './data/%s' "$1" ;;
        *)
            printf 'services: unknown data service %q\n' "${1:-}" >&2
            return 1
            ;;
    esac
}
