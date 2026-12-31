#!/usr/bin/env bash
#
# scripts/lib/k3s-runtime.sh
#
# Shared runtime setup for K3s lifecycle scripts. Source this file; defines
# functions only. Callers set SCRIPT_DIR and source logging/env/config libs.
# shellcheck disable=SC2034
#
#   k3s_runtime_init [values-file]
#       Resolve PROJECT_DIR/SUBMODULE_DIR, load .env, set VALUES_FILE,
#       NAMESPACE, state dir, and KUBECTL_BIN; validate required commands.

k3s_runtime_init() {
    local values_arg="${1:-}"
    PROJECT_DIR="$(project_root "${BASH_SOURCE[0]}")"
    if [[ "$PROJECT_DIR" == "$SUBMODULE_DIR" || "$PROJECT_DIR" == "$SUBMODULE_DIR"/* ]]; then
        PROJECT_DIR="$(dirname -- "$SUBMODULE_DIR")"
    fi
    pushd "$PROJECT_DIR" >/dev/null || return 1
    trap 'popd >/dev/null 2>&1 || true' EXIT
    load_env .env
    ENV_FILE="${PROJECT_DIR}/.env"
    STATE_DIR="${SUBMODULE_DIR}/.state"
    mkdir -p "$STATE_DIR"
    chmod 700 "$STATE_DIR"
    NAMESPACE="${K3S_NAMESPACE:-web-deploy}"
    VALUES_FILE="${values_arg:-${K3S_VALUES_FILE:-${SUBMODULE_DIR}/deploy/k3s/values/starter-values.yaml}}"
    if [[ "$VALUES_FILE" != /* ]]; then
        VALUES_FILE="${PROJECT_DIR}/${VALUES_FILE}"
    fi
    [[ -f "$VALUES_FILE" ]] || fail "K3s values file not found: ${VALUES_FILE}"
    KUBECTL_BIN="${KUBECTL_BIN:-kubectl}"
    HELM_BIN="${HELM_BIN:-helm}"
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
    MEDIA_HOST="$(k3s_export_host "$VALUES_FILE" media)"
    if [[ -z "$MEDIA_HOST" ]]; then
        MEDIA_HOST="$(k3s_host_with_role "$VALUES_FILE" nfs-media-export || true)"
    fi
    HOST_AUTH_KEY_DIR="$(k3s_host_path "$VALUES_FILE" authKeys)"
    BACKUP_EXPORT_DIR="$(k3s_host_path "$VALUES_FILE" backupExport)"
    MEDIA_EXPORT_DIR="$(k3s_host_path "$VALUES_FILE" mediaExport)"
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
    LOCAL_HOSTNAME="${K3S_HOSTNAME:-$(hostname -s 2>/dev/null || hostname)}"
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
    local content tmp key value pair
    content="$(cat "$template")" || return 1
    while [[ $# -gt 0 ]]; do
        pair="$1"
        key="${pair%%=*}"
        value="${pair#*=}"
        if [[ ! "$key" =~ ^[A-Z][A-Z0-9_]*$ ]]; then
            printf 'Invalid template placeholder key: %s\n' "$key" >&2
            return 1
        fi
        # Literal bash replacement: values may contain &, quotes, or newlines.
        content="${content//__${key}__/$value}"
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

k3s_secret_env_path() {
    printf '%s/k3s-secrets.env' "$STATE_DIR"
}

k3s_ensure_secret_env() {
    local secret_env
    secret_env="$(k3s_secret_env_path)"
    if [[ ! -f "$secret_env" ]]; then
        umask 077
        {
            printf 'POSTGRES_USER=%s\n' "${POSTGRES_USER:-postgres}"
            printf 'POSTGRES_PASSWORD=%s\n' "${POSTGRES_PASSWORD:-$(random_hex)}"
            printf 'AUTH_DB_PASSWORD=%s\n' "${AUTH_DB_PASSWORD:-$(random_hex)}"
            printf 'MEDIA_DB_PASSWORD=%s\n' "${MEDIA_DB_PASSWORD:-$(random_hex)}"
            printf 'MESSAGE_DB_PASSWORD=%s\n' "${MESSAGE_DB_PASSWORD:-$(random_hex)}"
            printf 'SPEECH_DB_PASSWORD=%s\n' "${SPEECH_DB_PASSWORD:-$(random_hex)}"
            printf 'APP_DB_PASSWORD=%s\n' "${APP_DB_PASSWORD:-$(random_hex)}"
            printf 'AUTH_API_TOKEN=%s\n' "${AUTH_API_TOKEN:-$(random_hex)}"
            printf 'MEDIA_API_TOKEN=%s\n' "${MEDIA_API_TOKEN:-$(random_hex)}"
            printf 'MESSAGE_API_TOKEN=%s\n' "${MESSAGE_API_TOKEN:-$(random_hex)}"
            printf 'SPEECH_API_TOKEN=%s\n' "${SPEECH_API_TOKEN:-$(random_hex)}"
            printf 'MESSAGE_CURSOR_KEY=%s\n' "${MESSAGE_CURSOR_KEY:-$(random_hex)}"
            printf 'MESSAGE_CONTENT_KEY=%s\n' "${MESSAGE_CONTENT_KEY:-$(random_hex)}"
            printf 'TUNNEL_TOKEN=%s\n' "${TUNNEL_TOKEN:-$(random_hex)}"
        } >"$secret_env"
        chmod 600 "$secret_env"
    fi
    load_env "$secret_env"
}

k3s_secret_env_value() {
    env_value "$(k3s_secret_env_path)" "$1"
}

k3s_kubectl() {
    "$KUBECTL_BIN" -n "$NAMESPACE" "$@"
}
