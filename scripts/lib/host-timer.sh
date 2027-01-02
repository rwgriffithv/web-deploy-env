#!/usr/bin/env bash
#
# scripts/lib/host-timer.sh
#
# Renders and controls the host systemd backup oneshot/timer units. Source
# this file; defines functions only.
#
# The caller sets PROJECT_DIR, DEPLOYMENT_NAME, BACKUP_PERIOD, BACKUP_SCRIPT,
# and optionally WEB_DEPLOY_SYSTEMD_DIR (default /etc/systemd/system) and
# SYSTEMCTL_BIN (default systemctl).
#
#   install_host_backup_timer <service-base> <backup-script>
#       Render/install units from deploy/host/systemd templates, daemon-reload,
#       enable+start timer, verify exactly one active timer. When
#       BACKUP_PERIOD=off, stop/disable/remove the timer instead.
#   host_backup_timer_active <service-base>
#       Print systemctl is-active state (or fail when not installed).

host_timer_unit_dir() {
    printf '%s' "${WEB_DEPLOY_SYSTEMD_DIR:-/etc/systemd/system}"
}

host_timer_systemctl() {
    local bin="${SYSTEMCTL_BIN:-systemctl}"
    if [[ -n "${SYSTEMCTL_BIN:-}" || -w "$(host_timer_unit_dir)" || "$(id -u)" -eq 0 ]]; then
        "$bin" "$@"
        return $?
    fi
    if command -v sudo >/dev/null 2>&1 && sudo -n true 2>/dev/null; then
        sudo -n "$bin" "$@"
        return $?
    fi
    printf 'Cannot run systemctl (run as root or configure sudo).\n' >&2
    return 1
}

host_timer_file_matches() {
    local target="$1" content_file="$2"
    if [[ -f "$target" && ! -L "$target" && "$(stat -c '%a' "$target" 2>/dev/null || true)" == "644" ]] &&
        cmp -s -- "$content_file" "$target"; then
        return 0
    fi
    if command -v sudo >/dev/null 2>&1 && sudo -n true 2>/dev/null; then
        if sudo -n test -f "$target" && ! sudo -n test -L "$target" &&
            [[ "$(sudo -n stat -c '%a' "$target" 2>/dev/null || true)" == "644" ]] &&
            sudo -n cmp -s -- "$content_file" "$target"; then
            return 0
        fi
    fi
    return 1
}

host_timer_file_exists() {
    local target="$1"
    [[ -e "$target" ]] && return 0
    if command -v sudo >/dev/null 2>&1 && sudo -n true 2>/dev/null; then
        sudo -n test -e "$target"
        return $?
    fi
    return 1
}

host_timer_write_file() {
    local target="$1" content_file="$2" dir tmp
    HOST_TIMER_FILE_CHANGED=false
    if host_timer_file_matches "$target" "$content_file"; then
        return 0
    fi
    dir="$(dirname -- "$target")"
    mkdir -p "$dir" || return 1
    if [[ -w "$dir" ]]; then
        tmp="$(mktemp "${target}.XXXXXX")" || return 1
        cat "$content_file" >"$tmp" || { rm -f "$tmp"; return 1; }
        chmod 644 "$tmp" || { rm -f "$tmp"; return 1; }
        mv -f "$tmp" "$target" || { rm -f "$tmp"; return 1; }
        HOST_TIMER_FILE_CHANGED=true
        return 0
    fi
    if command -v sudo >/dev/null 2>&1 && sudo -n true 2>/dev/null; then
        sudo -n install -m 644 "$content_file" "$target" || return 1
        HOST_TIMER_FILE_CHANGED=true
        return 0
    fi
    printf 'Cannot write systemd unit %s (run as root or configure sudo).\n' "$target" >&2
    return 1
}

host_timer_remove_file() {
    local target="$1" dir
    [[ -e "$target" ]] || return 0
    dir="$(dirname -- "$target")"
    if [[ -w "$dir" ]]; then
        rm -f "$target"
        return 0
    fi
    if command -v sudo >/dev/null 2>&1 && sudo -n true 2>/dev/null; then
        sudo -n rm -f "$target"
        return $?
    fi
    printf 'Cannot remove systemd unit %s (run as root or configure sudo).\n' "$target" >&2
    return 1
}

render_host_backup_timer() {
    local service_base="$1" backup_script="$2"
    local templates="${SUBMODULE_DIR:-${PROJECT_DIR}/web-deploy-env}/deploy/host/systemd"
    local unit_dir service_file timer_file tmp_service tmp_timer period boot_delay timeout kubeconfig_env kubeconfig
    period="$(normalize_backup_period)" || return 1
    [[ "$period" != "off" ]] || return 1
    unit_dir="$(host_timer_unit_dir)"
    [[ -f "${templates}/web-deploy-backup.service.tmpl" ]] || {
        printf 'Missing systemd service template: %s\n' "${templates}/web-deploy-backup.service.tmpl" >&2
        return 1
    }
    [[ -f "${templates}/web-deploy-backup.timer.tmpl" ]] || {
        printf 'Missing systemd timer template: %s\n' "${templates}/web-deploy-backup.timer.tmpl" >&2
        return 1
    }
    service_file="${unit_dir}/${service_base}.service"
    timer_file="${unit_dir}/${service_base}.timer"
    # Boot catch-up delay: 5 minutes, bounded by the period.
    boot_delay="300s"
    if [[ "$(backup_period_seconds)" -lt 300 ]]; then
        boot_delay="60s"
    fi
    timeout=21600
    kubeconfig="${HOST_TIMER_KUBECONFIG:-}"
    if [[ -z "$kubeconfig" && -r /etc/web-deploy/k3s-admin.conf ]]; then
        kubeconfig=/etc/web-deploy/k3s-admin.conf
    fi
    if [[ -n "$kubeconfig" ]]; then
        kubeconfig_env="Environment=KUBECONFIG=${kubeconfig}"
    else
        kubeconfig_env="# no KUBECONFIG override"
    fi
    tmp_service="$(mktemp)" || return 1
    tmp_timer="$(mktemp)" || { rm -f "$tmp_service"; return 1; }
    sed -e "s|@DEPLOYMENT_NAME@|${DEPLOYMENT_NAME}|g" \
        -e "s|@PROJECT_DIR@|${PROJECT_DIR}|g" \
        -e "s|@ENV_FILE@|${PROJECT_DIR}/.env|g" \
        -e "s|@BACKUP_SCRIPT@|${backup_script}|g" \
        -e "s|@KUBECONFIG_ENV@|${kubeconfig_env//|/\\|}|g" \
        -e "s|@TIMEOUT_START_SEC@|${timeout}|g" \
        "${templates}/web-deploy-backup.service.tmpl" >"$tmp_service" || { rm -f "$tmp_service" "$tmp_timer"; return 1; }
    sed -e "s|@DEPLOYMENT_NAME@|${DEPLOYMENT_NAME}|g" \
        -e "s|@BACKUP_PERIOD@|${period}|g" \
        -e "s|@BOOT_DELAY@|${boot_delay}|g" \
        -e "s|@SERVICE_UNIT@|${service_base}.service|g" \
        "${templates}/web-deploy-backup.timer.tmpl" >"$tmp_timer" || { rm -f "$tmp_service" "$tmp_timer"; return 1; }
    HOST_TIMER_UNITS_CHANGED=false
    host_timer_write_file "$service_file" "$tmp_service" || { rm -f "$tmp_service" "$tmp_timer"; return 1; }
    [[ "$HOST_TIMER_FILE_CHANGED" == true ]] && HOST_TIMER_UNITS_CHANGED=true
    host_timer_write_file "$timer_file" "$tmp_timer" || { rm -f "$tmp_service" "$tmp_timer"; return 1; }
    [[ "$HOST_TIMER_FILE_CHANGED" == true ]] && HOST_TIMER_UNITS_CHANGED=true
    rm -f "$tmp_service" "$tmp_timer"
}

install_host_backup_timer() {
    local service_base="$1" backup_script="$2"
    local period unit_dir service_file timer_file
    period="$(normalize_backup_period)" || return 1
    unit_dir="$(host_timer_unit_dir)"
    service_file="${unit_dir}/${service_base}.service"
    timer_file="${unit_dir}/${service_base}.timer"

    if [[ "$period" == "off" ]]; then
        local existed=false
        if host_timer_file_exists "$timer_file" || host_timer_file_exists "$service_file"; then
            existed=true
            host_timer_systemctl stop "${service_base}.timer" >/dev/null 2>&1 || true
            host_timer_systemctl disable "${service_base}.timer" >/dev/null 2>&1 || true
        fi
        if host_timer_file_exists "$timer_file"; then
            host_timer_remove_file "$timer_file" || return 1
            existed=true
        fi
        if host_timer_file_exists "$service_file"; then
            host_timer_remove_file "$service_file" || return 1
            existed=true
        fi
        if [[ "$existed" == true ]]; then
            host_timer_systemctl daemon-reload >/dev/null 2>&1 || true
        fi
        printf 'Backup timer disabled and removed (BACKUP_PERIOD=off).\n'
        return 0
    fi

    render_host_backup_timer "$service_base" "$backup_script" || return 1
    if [[ "${HOST_TIMER_UNITS_CHANGED:-false}" == true ]]; then
        host_timer_systemctl daemon-reload || return 1
        host_timer_systemctl enable "${service_base}.timer" || return 1
        # Reloading a changed timer definition does not reschedule an already
        # active timer; restart only when the rendered unit actually changed.
        host_timer_systemctl restart "${service_base}.timer" || return 1
    else
        if ! host_timer_systemctl is-enabled --quiet "${service_base}.timer" 2>/dev/null; then
            host_timer_systemctl enable "${service_base}.timer" || return 1
        fi
        if ! host_timer_systemctl is-active --quiet "${service_base}.timer" 2>/dev/null; then
            host_timer_systemctl start "${service_base}.timer" || return 1
        fi
    fi
    # Exactly one active timer for this deployment (unit names contain no
    # spaces; match the UNIT column, not the pager/activation column).
    local active
    active="$(host_timer_systemctl list-timers --all --no-legend --no-pager 2>/dev/null |
        awk -v unit="${service_base}.timer" '{ for (i = 1; i <= NF; i++) if ($i == unit) { c++; break } } END { print c+0 }')"
    if [[ "$active" != "1" ]] || ! host_timer_systemctl is-active --quiet "${service_base}.timer"; then
        printf 'Expected exactly one active %s timer, found %s.\n' "$service_base" "$active" >&2
        return 1
    fi
    printf 'Backup timer active: %s.timer (every %s).\n' "$service_base" "$period"
}

# Strict absolute-path grammar and literal template rendering for K3s timer
# units. Values are canonicalized with readlink -f and validated before render.
host_timer_validate_path() {
    local label="$1" path="$2"
    if [[ -z "$path" || "$path" != /* ]]; then
        printf 'K3s timer path %s must be an absolute path (got %q).\n' "$label" "$path" >&2
        return 1
    fi
    if [[ ! "$path" =~ ^/[A-Za-z0-9._/@:+,=-]+$ ]]; then
        printf 'K3s timer path %s contains unsupported characters (newline/control, whitespace, quotes, backslash, %%, $, |, &, ;, backtick, ~, or glob characters are rejected): %q\n' \
            "$label" "$path" >&2
        return 1
    fi
}

host_timer_canonical_path() {
    local label="$1" path="$2"
    host_timer_validate_path "$label" "$path" || return 1
    if [[ ! -e "$path" ]]; then
        printf 'K3s timer path %s does not exist: %s\n' "$label" "$path" >&2
        return 1
    fi
    local resolved
    resolved="$(realpath -- "$path")" || {
        printf 'K3s timer path %s cannot be canonicalized: %s\n' "$label" "$path" >&2
        return 1
    }
    host_timer_validate_path "$label" "$resolved" || return 1
    printf '%s' "$resolved"
}

host_timer_render_literal() {
    local template="$1" output="$2"
    shift 2
    local content tmp pair key value marker out rest
    content="$(cat "$template")" || return 1
    while [[ $# -gt 0 ]]; do
        pair="$1"
        key="${pair%%=*}"
        value="${pair#*=}"
        marker="@${key}@"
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
    if printf '%s' "$content" | grep -Eq '@[A-Z][A-Z0-9_]*@'; then
        printf 'Unresolved placeholder(s) in timer template %s\n' "$template" >&2
        return 1
    fi
    tmp="$(mktemp "${output}.XXXXXX")" || return 1
    printf '%s\n' "$content" >"$tmp" || { rm -f "$tmp"; return 1; }
    chmod 644 "$tmp" || { rm -f "$tmp"; return 1; }
    mv -f "$tmp" "$output" || { rm -f "$tmp"; return 1; }
}

render_k3s_backup_timer() {
    local service_base="$1" backup_script="$2" values_file="$3"
    local templates="${SUBMODULE_DIR:-${PROJECT_DIR}/web-deploy-env}/deploy/host/systemd"
    local unit_dir service_file timer_file tmp_service tmp_timer period boot_delay timeout
    local project_canon script_canon values_canon kubeconfig_env kubeconfig=""
    period="$(normalize_backup_period)" || return 1
    [[ "$period" != "off" ]] || return 1
    host_timer_validate_path "project directory" "$PROJECT_DIR" || return 1
    project_canon="$(host_timer_canonical_path "project directory" "$PROJECT_DIR")" || return 1
    script_canon="$(host_timer_canonical_path "backup script" "$backup_script")" || return 1
    values_canon="$(host_timer_canonical_path "values file" "$values_file")" || return 1
    if [[ -n "${HOST_TIMER_KUBECONFIG:-}" ]]; then
        kubeconfig="${HOST_TIMER_KUBECONFIG}"
    elif [[ -r /etc/web-deploy/k3s-admin.conf ]]; then
        kubeconfig=/etc/web-deploy/k3s-admin.conf
    fi
    if [[ -n "$kubeconfig" ]]; then
        kubeconfig="$(host_timer_canonical_path "kubeconfig" "$kubeconfig")" || return 1
        kubeconfig_env="Environment=KUBECONFIG=${kubeconfig}"
    else
        kubeconfig_env="# no KUBECONFIG override"
    fi
    [[ -f "${templates}/web-deploy-k3s-backup.service.tmpl" ]] || {
        printf 'Missing K3s systemd service template: %s\n' "${templates}/web-deploy-k3s-backup.service.tmpl" >&2
        return 1
    }
    [[ -f "${templates}/web-deploy-backup.timer.tmpl" ]] || {
        printf 'Missing systemd timer template: %s\n' "${templates}/web-deploy-backup.timer.tmpl" >&2
        return 1
    }
    unit_dir="$(host_timer_unit_dir)"
    service_file="${unit_dir}/${service_base}.service"
    timer_file="${unit_dir}/${service_base}.timer"
    boot_delay="300s"
    if [[ "$(backup_period_seconds)" -lt 300 ]]; then
        boot_delay="60s"
    fi
    timeout=21600
    tmp_service="$(mktemp)" || return 1
    tmp_timer="$(mktemp)" || { rm -f "$tmp_service"; return 1; }
    host_timer_render_literal "${templates}/web-deploy-k3s-backup.service.tmpl" "$tmp_service" \
        "DEPLOYMENT_NAME=${DEPLOYMENT_NAME}" \
        "PROJECT_DIR=${project_canon}" \
        "ENV_FILE=${project_canon}/.env" \
        "BACKUP_SCRIPT=${script_canon}" \
        "VALUES_FILE=${values_canon}" \
        "KUBECONFIG_ENV=${kubeconfig_env}" \
        "TIMEOUT_START_SEC=${timeout}" || { rm -f "$tmp_service" "$tmp_timer"; return 1; }
    host_timer_render_literal "${templates}/web-deploy-backup.timer.tmpl" "$tmp_timer" \
        "DEPLOYMENT_NAME=${DEPLOYMENT_NAME}" \
        "BACKUP_PERIOD=${period}" \
        "BOOT_DELAY=${boot_delay}" \
        "SERVICE_UNIT=${service_base}.service" || { rm -f "$tmp_service" "$tmp_timer"; return 1; }
    HOST_TIMER_UNITS_CHANGED=false
    host_timer_write_file "$service_file" "$tmp_service" || { rm -f "$tmp_service" "$tmp_timer"; return 1; }
    [[ "$HOST_TIMER_FILE_CHANGED" == true ]] && HOST_TIMER_UNITS_CHANGED=true
    host_timer_write_file "$timer_file" "$tmp_timer" || { rm -f "$tmp_service" "$tmp_timer"; return 1; }
    [[ "$HOST_TIMER_FILE_CHANGED" == true ]] && HOST_TIMER_UNITS_CHANGED=true
    rm -f "$tmp_service" "$tmp_timer"
}

install_k3s_backup_timer() {
    local service_base="$1" backup_script="$2" values_file="$3"
    local period unit_dir service_file timer_file
    period="$(normalize_backup_period)" || return 1
    unit_dir="$(host_timer_unit_dir)"
    service_file="${unit_dir}/${service_base}.service"
    timer_file="${unit_dir}/${service_base}.timer"

    if [[ "$period" == "off" ]]; then
        local existed=false
        if host_timer_file_exists "$timer_file" || host_timer_file_exists "$service_file"; then
            existed=true
            host_timer_systemctl stop "${service_base}.timer" >/dev/null 2>&1 || true
            host_timer_systemctl disable "${service_base}.timer" >/dev/null 2>&1 || true
        fi
        if host_timer_file_exists "$timer_file"; then
            host_timer_remove_file "$timer_file" || return 1
            existed=true
        fi
        if host_timer_file_exists "$service_file"; then
            host_timer_remove_file "$service_file" || return 1
            existed=true
        fi
        if [[ "$existed" == true ]]; then
            host_timer_systemctl daemon-reload >/dev/null 2>&1 || true
        fi
        printf 'K3s backup timer disabled and removed (BACKUP_PERIOD=off).\n'
        return 0
    fi

    render_k3s_backup_timer "$service_base" "$backup_script" "$values_file" || return 1
    if [[ "${HOST_TIMER_UNITS_CHANGED:-false}" == true ]]; then
        host_timer_systemctl daemon-reload || return 1
        host_timer_systemctl enable "${service_base}.timer" || return 1
        host_timer_systemctl restart "${service_base}.timer" || return 1
    else
        if ! host_timer_systemctl is-enabled --quiet "${service_base}.timer" 2>/dev/null; then
            host_timer_systemctl enable "${service_base}.timer" || return 1
        fi
        if ! host_timer_systemctl is-active --quiet "${service_base}.timer" 2>/dev/null; then
            host_timer_systemctl start "${service_base}.timer" || return 1
        fi
    fi
    local active
    active="$(host_timer_systemctl list-timers --all --no-legend --no-pager 2>/dev/null |
        awk -v unit="${service_base}.timer" '{ for (i = 1; i <= NF; i++) if ($i == unit) { c++; break } } END { print c+0 }')"
    if [[ "$active" != "1" ]] || ! host_timer_systemctl is-active --quiet "${service_base}.timer"; then
        printf 'Expected exactly one active %s timer, found %s.\n' "$service_base" "$active" >&2
        return 1
    fi
    printf 'K3s backup timer active: %s.timer (every %s).\n' "$service_base" "$period"
}
