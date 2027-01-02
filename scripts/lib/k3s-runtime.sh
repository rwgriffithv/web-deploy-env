#!/usr/bin/env bash
#
# scripts/lib/k3s-runtime.sh
#
# Shared runtime setup for K3s lifecycle scripts. Source this file; defines
# functions only. Callers set SCRIPT_DIR and source logging/env/config/catalog
# /deployment-name/backup-config libs before calling.
# shellcheck disable=SC2034
#
# Phase contract:
#   k3s_runtime_pre_env_init [explicit-values]
#       Resolve project/submodule paths and the canonical K3s values content
#       BEFORE .env load or env-init. Requires the canonical
#       <project>/k3s-values.yaml declaration (regular file or symlink).
#       K3S_VALUES_FILE is shell/fleet-only and never read from .env.
#   k3s_runtime_init [explicit-values]
#       Full lifecycle runtime: pre-env resolution, .env load, shape/selection
#       validation, shared backup policy validation, and identity/path export.
#   k3s_resolve_values_path <project-dir> [explicit]
#       Shared canonical values resolver used by lifecycle and parity checks.
#   k3s_hostname_normalize <name>
#       Lowercase and strip one trailing dot (no domain suffix stripping).

k3s_hostname_normalize() {
    local name="$1"
    name="${name,,}"
    name="${name%.}"
    printf '%s' "$name"
}

# Shared guard for scripts that must run on the declared backup-timer-host.
k3s_require_backup_timer_host() {
    local action="${1:-This script}"
    [[ -n "${BACKUP_TIMER_HOST:-}" ]] || {
        printf '%s: backup-timer-host is not resolved from %s.\n' "$action" "${VALUES_FILE:-values}" >&2
        return 1
    }
    if [[ "${LOCAL_HOSTNAME:-}" != "$BACKUP_TIMER_HOST" ]]; then
        printf "%s must run on the declared backup-timer-host '%s' (current host '%s').\n" \
            "$action" "$BACKUP_TIMER_HOST" "${LOCAL_HOSTNAME:-}" >&2
        return 1
    fi
}

k3s_runtime_paths() {
    if [[ -z "${K3S_LIB_DIR:-}" ]]; then
        K3S_LIB_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
    fi
    if [[ -z "${SUBMODULE_DIR:-}" ]]; then
        SUBMODULE_DIR="$(cd -- "${K3S_LIB_DIR}/../.." && pwd)"
    fi
    if [[ -z "${PROJECT_DIR:-}" ]]; then
        if declare -F project_root >/dev/null 2>&1 && [[ -n "${SCRIPT_DIR:-}" ]]; then
            PROJECT_DIR="$(project_root "${SCRIPT_DIR}/bootstrap.sh")" || return 1
        else
            PROJECT_DIR="$(cd -- "${SUBMODULE_DIR}/.." && pwd)"
        fi
        if [[ "$PROJECT_DIR" == "$SUBMODULE_DIR" || "$PROJECT_DIR" == "$SUBMODULE_DIR"/* ]]; then
            PROJECT_DIR="$(dirname -- "$SUBMODULE_DIR")"
        fi
    fi
    PROJECT_DIR="$(cd -- "$PROJECT_DIR" && pwd -P)" || return 1
    CATALOG="${CATALOG:-${SUBMODULE_DIR}/deploy/service-catalog.json}"
}

k3s_resolve_values_path() {
    local project_dir="${1:?k3s_resolve_values_path: project dir required}"
    local explicit="${2:-}"
    local canonical="${project_dir}/k3s-values.yaml"
    if [[ ! -e "$canonical" && ! -L "$canonical" ]]; then
        printf 'k3s-config: K3s support is not declared for %s: canonical %s is missing. Every project supports Compose; create <project>/k3s-values.yaml to declare K3s support.\n' \
            "$project_dir" "$canonical" >&2
        return 1
    fi
    if [[ ! -f "$canonical" ]]; then
        printf 'k3s-config: canonical K3s declaration %s must resolve to a regular file or symlink.\n' "$canonical" >&2
        return 1
    fi
    local chosen="$canonical"
    if [[ -n "$explicit" ]]; then
        chosen="$explicit"
    elif [[ -n "${K3S_VALUES_FILE:-}" ]]; then
        chosen="${K3S_VALUES_FILE}"
    fi
    if [[ "$chosen" != /* ]]; then
        chosen="${project_dir}/${chosen}"
    fi
    if [[ ! -f "$chosen" ]]; then
        printf 'k3s-config: K3s values file not found: %s\n' "$chosen" >&2
        return 1
    fi
    (cd -- "$(dirname -- "$chosen")" && printf '%s/%s\n' "$(pwd -P)" "$(basename -- "$chosen")")
}

k3s_runtime_pre_env_init() {
    local values_arg="${1:-}"
    k3s_runtime_paths || return 1
    if [[ -z "${PROJECT_DIR:-}" || -z "${SUBMODULE_DIR:-}" ]]; then
        printf 'k3s-runtime: unable to resolve project/submodule directories.\n' >&2
        return 1
    fi
    VALUES_FILE="$(k3s_resolve_values_path "$PROJECT_DIR" "$values_arg")" || return 1
    ENV_FILE="${PROJECT_DIR}/.env"
    cd -- "$PROJECT_DIR" || return 1
    return 0
}

k3s_runtime_init() {
    local values_arg="${1:-}"
    if [[ "${K3S_RUNTIME_PREINIT:-false}" != true ]]; then
        k3s_runtime_pre_env_init "$values_arg" || return 1
    fi
    load_env "${ENV_FILE:-.env}"
    STATE_DIR="${SUBMODULE_DIR}/.state"

    if declare -F k3s_validate_values_shape >/dev/null 2>&1; then
        k3s_validate_values_shape "$VALUES_FILE" "$CATALOG" || return 1
    fi
    local -a selected=()
    mapfile -t selected < <(k3s_composition_services "$VALUES_FILE")
    if declare -F catalog_validate_selection >/dev/null 2>&1; then
        catalog_validate_selection "$CATALOG" "${selected[@]}" || return 1
    fi
    SELECTED_SERVICES=("${selected[@]}")
    if declare -F catalog_active_services >/dev/null 2>&1; then
        mapfile -t ACTIVE_SERVICES < <(catalog_active_services "$CATALOG" "${selected[@]}") || return 1
    else
        ACTIVE_SERVICES=(auth "${selected[@]}")
    fi
    if declare -F backup_config_env_validate >/dev/null 2>&1; then
        backup_config_env_validate "${ENV_FILE}" || return 1
    fi
    if declare -F backup_config_init >/dev/null 2>&1; then
        backup_config_init || return 1
    fi

    if ! declare -F deployment_domain_require >/dev/null 2>&1; then
        # shellcheck disable=SC1091
        source "${K3S_LIB_DIR}/deployment-name.sh" || return 1
    fi
    if declare -F deployment_domain_require >/dev/null 2>&1; then
        deployment_domain_require "${DOMAIN:-}" || return 1
    elif [[ -z "${DOMAIN:-}" ]]; then
        printf 'deployment-name: effective DOMAIN must be non-empty; set DOMAIN in .env.\n' >&2
        return 1
    fi
    local basename_physical
    basename_physical="$(deployment_project_basename "$PROJECT_DIR")" || return 1
    PROJECT_BASENAME="$basename_physical"
    DEPLOYMENT_NAME="$(deployment_name "$PROJECT_BASENAME" "$DOMAIN")" || return 1
    DEPLOYMENT_IDENTITY_DIGEST="$(deployment_identity_digest "$PROJECT_BASENAME" "$DOMAIN")" || return 1
    K3S_RESOURCE_NAME="$(deployment_k8s_resource_name "$DEPLOYMENT_NAME")" || return 1
    NAMESPACE="$K3S_RESOURCE_NAME"
    PUBLIC_ORIGIN="$(deployment_public_origin "$DOMAIN")" || return 1
    export DEPLOYMENT_NAME PROJECT_BASENAME DEPLOYMENT_IDENTITY_DIGEST K3S_RESOURCE_NAME NAMESPACE PUBLIC_ORIGIN DOMAIN
    export PATH

    KUBECTL_BIN="${KUBECTL_BIN:-kubectl}"
    HELM_BIN="${HELM_BIN:-helm}"
    local svc media_selected=false
    for svc in "${SELECTED_SERVICES[@]}"; do
        [[ "$svc" == "media" ]] && media_selected=true
    done
    MEDIA_SELECTED="$media_selected"
    export MEDIA_SELECTED

    REGISTRY_HOST="$(k3s_export_host "$VALUES_FILE" registry)"
    if [[ -z "$REGISTRY_HOST" ]]; then
        REGISTRY_HOST="$(k3s_host_with_role "$VALUES_FILE" oci-registry-host || true)"
    fi
    REGISTRY_DATA_DIR="${K3S_REGISTRY_DATA_DIR:-$(k3s_host_path "$VALUES_FILE" registryData)}"
    AUTH_KEY_HOST="$(k3s_export_host "$VALUES_FILE" authKeys)"
    if [[ -z "$AUTH_KEY_HOST" ]]; then
        AUTH_KEY_HOST="$(k3s_host_with_role "$VALUES_FILE" auth-key-host || true)"
    fi
    BACKUP_TIMER_HOST="$(k3s_export_host "$VALUES_FILE" backupTimer)"
    if [[ -z "$BACKUP_TIMER_HOST" ]]; then
        BACKUP_TIMER_HOST="$(k3s_host_with_role "$VALUES_FILE" backup-timer-host || true)"
    fi
    BACKUP_HOST="$(k3s_export_host "$VALUES_FILE" backup)"
    if [[ -z "$BACKUP_HOST" ]]; then
        BACKUP_HOST="$(k3s_host_with_role "$VALUES_FILE" nfs-backup-export || true)"
    fi
    REGISTRY_HOST="$(k3s_hostname_normalize "${REGISTRY_HOST:-}")"
    AUTH_KEY_HOST="$(k3s_hostname_normalize "${AUTH_KEY_HOST:-}")"
    BACKUP_HOST="$(k3s_hostname_normalize "${BACKUP_HOST:-}")"
    BACKUP_TIMER_HOST="$(k3s_hostname_normalize "${BACKUP_TIMER_HOST:-}")"
    BACKUP_EXPORT_ROOT="$(k3s_host_path "$VALUES_FILE" backupExport)"
    HOST_AUTH_KEY_ROOT="$(k3s_host_path "$VALUES_FILE" authKeys)"
    [[ -n "$REGISTRY_HOST" ]] || { printf 'oci-registry-host / exportHosts.registry is missing in %s.\n' "$VALUES_FILE" >&2; return 1; }
    [[ -n "$AUTH_KEY_HOST" ]] || { printf 'auth-key-host / exportHosts.authKeys is missing in %s.\n' "$VALUES_FILE" >&2; return 1; }
    [[ -n "$BACKUP_TIMER_HOST" ]] || { printf 'backup-timer-host / exportHosts.backupTimer is missing in %s.\n' "$VALUES_FILE" >&2; return 1; }
    [[ -n "$BACKUP_HOST" ]] || { printf 'nfs-backup-export / exportHosts.backup is missing in %s.\n' "$VALUES_FILE" >&2; return 1; }
    [[ -n "$REGISTRY_DATA_DIR" && "$REGISTRY_DATA_DIR" == /* ]] || { printf 'hostPaths.registryData must be an absolute path in %s.\n' "$VALUES_FILE" >&2; return 1; }
    [[ -n "$BACKUP_EXPORT_ROOT" && "$BACKUP_EXPORT_ROOT" == /* ]] || { printf 'hostPaths.backupExport must be an absolute path in %s.\n' "$VALUES_FILE" >&2; return 1; }
    [[ -n "$HOST_AUTH_KEY_ROOT" && "$HOST_AUTH_KEY_ROOT" == /* ]] || { printf 'hostPaths.authKeys must be an absolute path in %s.\n' "$VALUES_FILE" >&2; return 1; }
    BACKUP_EXPORT_DIR="${BACKUP_EXPORT_ROOT%/}/${K3S_RESOURCE_NAME}"
    HOST_AUTH_KEY_DIR="${HOST_AUTH_KEY_ROOT%/}/${K3S_RESOURCE_NAME}"
    if [[ "$MEDIA_SELECTED" == true ]]; then
        MEDIA_HOST="$(k3s_export_host "$VALUES_FILE" media)"
        if [[ -z "$MEDIA_HOST" ]]; then
            MEDIA_HOST="$(k3s_host_with_role "$VALUES_FILE" nfs-media-export || true)"
        fi
        MEDIA_HOST="$(k3s_hostname_normalize "${MEDIA_HOST:-}")"
        MEDIA_EXPORT_ROOT="$(k3s_host_path "$VALUES_FILE" mediaExport)"
        [[ -n "$MEDIA_HOST" ]] || { printf 'nfs-media-export / exportHosts.media is required when media is selected in %s.\n' "$VALUES_FILE" >&2; return 1; }
        [[ -n "$MEDIA_EXPORT_ROOT" && "$MEDIA_EXPORT_ROOT" == /* ]] || { printf 'hostPaths.mediaExport must be an absolute path when media is selected in %s.\n' "$VALUES_FILE" >&2; return 1; }
        MEDIA_EXPORT_DIR="${MEDIA_EXPORT_ROOT%/}/${K3S_RESOURCE_NAME}"
    else
        MEDIA_HOST=""
        MEDIA_EXPORT_ROOT=""
        MEDIA_EXPORT_DIR=""
    fi
    export BACKUP_EXPORT_ROOT HOST_AUTH_KEY_ROOT MEDIA_EXPORT_ROOT
    export BACKUP_EXPORT_DIR MEDIA_EXPORT_DIR HOST_AUTH_KEY_DIR
    export REGISTRY_HOST REGISTRY_DATA_DIR AUTH_KEY_HOST BACKUP_TIMER_HOST BACKUP_HOST MEDIA_HOST

    KEY_UID_GID="$(k3s_uid_gid "$VALUES_FILE" authKeys 2>/dev/null || true)"
    [[ -n "$KEY_UID_GID" ]] || KEY_UID_GID="${K3S_KEY_UID_GID:-1000:1000}"
    KEY_UID="${KEY_UID_GID%%:*}"
    KEY_GID="${KEY_UID_GID##*:}"
    MEDIA_UID_GID="$(k3s_uid_gid "$VALUES_FILE" media 2>/dev/null || true)"
    [[ -n "$MEDIA_UID_GID" ]] || MEDIA_UID_GID="1000:1000"
    MEDIA_UID="${MEDIA_UID_GID%%:*}"
    MEDIA_GID="${MEDIA_UID_GID##*:}"
    BACKUP_UID_GID="$(k3s_uid_gid "$VALUES_FILE" backup 2>/dev/null || true)"
    [[ -n "$BACKUP_UID_GID" ]] || BACKUP_UID_GID="1000:1000"
    BACKUP_UID="${BACKUP_UID_GID%%:*}"
    BACKUP_GID="${BACKUP_UID_GID##*:}"
    REGISTRY_UID_GID="$(k3s_uid_gid "$VALUES_FILE" registry 2>/dev/null || true)"
    [[ -n "$REGISTRY_UID_GID" ]] || REGISTRY_UID_GID="1000:1000"
    REGISTRY_UID="${REGISTRY_UID_GID%%:*}"
    REGISTRY_GID="${REGISTRY_UID_GID##*:}"
    REGISTRY_POD_SELECTOR="${REGISTRY_POD_SELECTOR:-app.kubernetes.io/name=registry}"
    export KEY_UID_GID KEY_UID KEY_GID MEDIA_UID_GID MEDIA_UID MEDIA_GID
    export BACKUP_UID_GID BACKUP_UID BACKUP_GID REGISTRY_UID_GID REGISTRY_UID REGISTRY_GID
    local raw_hostname
    raw_hostname="${K3S_HOSTNAME:-$(hostname -s 2>/dev/null || hostname)}"
    LOCAL_HOSTNAME="$(k3s_hostname_normalize "$raw_hostname")"
    if [[ "$(id -u)" -eq 0 ]]; then
        SUDO=()
    else
        SUDO=(sudo -n)
    fi
}

k3s_render_template() {
    local template="$1" output="$2"
    shift 2
    [[ -f "$template" ]] || {
        printf 'Template not found: %s\n' "$template" >&2
        return 1
    }
    local content tmp key value pair marker out rest
    content="$(cat "$template")" || return 1
    while [[ $# -gt 0 ]]; do
        pair="$1"
        key="${pair%%=*}"
        value="${pair#*=}"
        if [[ ! "$key" =~ ^[A-Z][A-Z0-9_]*$ ]]; then
            printf 'Invalid template placeholder key: %s\n' "$key" >&2
            return 1
        fi
        marker="__${key}__"
        out=""
        rest="$content"
        while [[ "$rest" == *"$marker"* ]]; do
            out+="${rest%%"$marker"*}"
            out+="$value"
            rest="${rest#*"$marker"}"
        done
        content="${out}${rest}"
        shift
    done
    if printf '%s' "$content" | grep -Eq '__[A-Z][A-Z0-9_]*__'; then
        printf 'Unresolved placeholder(s) in template %s: %s\n' "$template" \
            "$(printf '%s' "$content" | grep -oE '__[A-Z][A-Z0-9_]*__' | LC_ALL=C sort -u | paste -sd, -)" >&2
        return 1
    fi
    tmp="$(mktemp "${output}.XXXXXX")" || return 1
    printf '%s\n' "$content" >"$tmp" || { rm -f "$tmp"; return 1; }
    chmod 600 "$tmp" 2>/dev/null || true
    mv -f "$tmp" "$output" || { rm -f "$tmp"; return 1; }
}

k3s_kubectl() {
    "$KUBECTL_BIN" -n "$NAMESPACE" "$@"
}
