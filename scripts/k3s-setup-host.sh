#!/usr/bin/env bash
#
# scripts/k3s-setup-host.sh
#
# Applies only the roles declared for this hostname in the fleet values'
# hostRoles map. Roles are explicit; this script never auto-detects or infers
# node roles. Control-plane and agent roles are mutually exclusive and every
# singleton role must resolve to exactly one host.
#
set -euo pipefail

SCRIPT_DIR="$(cd -- "$(dirname -- "$(readlink -f "${BASH_SOURCE[0]}")")" && pwd)"
# shellcheck disable=SC2034
SUBMODULE_DIR="$(cd -- "${SCRIPT_DIR}/.." && pwd)"

# shellcheck source=lib/logging.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/logging.sh"
# shellcheck source=lib/project-root.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/project-root.sh"
# shellcheck source=lib/env.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/env.sh"
# shellcheck source=lib/k3s-config.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/k3s-config.sh"
# shellcheck source=lib/k3s-runtime.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/k3s-runtime.sh"
# shellcheck source=lib/k3s-ops.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/k3s-ops.sh"
# shellcheck source=lib/k3s-idempotency.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/k3s-idempotency.sh"

usage() {
    cat <<'EOF'
Usage: k3s-setup-host.sh [--values FILE] [--force]

Applies the declared fleet roles for the current hostname to this Linux host:
  k3s-control-plane, k3s-agent, nfs-media-export, nfs-backup-export,
  oci-registry-host, auth-key-host, backup-timer-host

The hostRoles map in the values file is authoritative. Running on an
undeclared hostname fails closed.
EOF
}

FORCE=false
VALUES_ARG=""
while [[ $# -gt 0 ]]; do
    case "$1" in
        --values)
            [[ $# -ge 2 ]] || fail "--values requires a file path."
            VALUES_ARG="$2"
            shift
            ;;
        --force)
            FORCE=true
            ;;
        -h|--help)
            usage
            exit 0
            ;;
        *)
            fail "Unknown argument: $1"
            ;;
    esac
    shift
done

k3s_runtime_init "$VALUES_ARG"
k3s_ops_require_values
if [[ "$FORCE" == true ]]; then
    info "Force mode enabled: reapplying host role setup."
fi

LOCAL_HOST="$LOCAL_HOSTNAME"
if ! k3s_host_in_roles_map "$VALUES_FILE" "$LOCAL_HOST"; then
    fail "Hostname '${LOCAL_HOST}' is not declared in hostRoles in ${VALUES_FILE}. Assignment is explicit; add this hostname and its roles before running setup."
fi
mapfile -t LOCAL_ROLES < <(k3s_host_roles "$VALUES_FILE" "$LOCAL_HOST")
(( ${#LOCAL_ROLES[@]} > 0 )) || fail "Hostname '${LOCAL_HOST}' has no roles in ${VALUES_FILE}."

if [[ "$(id -u)" -ne 0 ]]; then
    command -v sudo >/dev/null 2>&1 || fail "Host setup requires root or sudo."
    SUDO=(sudo)
else
    SUDO=()
fi

run_root() {
    if (( ${#SUDO[@]} > 0 )); then
        sudo "$@"
    else
        "$@"
    fi
}

has_role() {
    local want="$1" r
    for r in "${LOCAL_ROLES[@]}"; do
        [[ "$r" == "$want" ]] && return 0
    done
    return 1
}

WORK_TMP="$(mktemp -d "${TMPDIR:-/tmp}/k3s-setup.XXXXXX")"
chmod 700 "$WORK_TMP"
trap 'rm -rf "$WORK_TMP"' EXIT

root_file_exists() {
    run_root test -f "$1" 2>/dev/null && run_root test ! -L "$1" 2>/dev/null
}

root_file_mode() {
    run_root stat -c '%a' "$1" 2>/dev/null || true
}

root_file_owner() {
    run_root stat -c '%u:%g' "$1" 2>/dev/null || true
}

root_file_sha256() {
    run_root sha256sum "$1" 2>/dev/null | cut -d' ' -f1
}

root_read_file() {
    local src="$1" dst="$2"
    run_root cat "$src" >"$dst" 2>/dev/null || return 1
    chmod 600 "$dst"
}

root_install_atomic() {
    local rendered="$1" target="$2" mode="$3" owner="${4:-}" group="${5:-}"
    local tmp="${target}.tmp.$$" args
    args=(-m "$mode")
    [[ -z "$owner" ]] || args+=(-o "$owner")
    [[ -z "$group" ]] || args+=(-g "$group")
    run_root install "${args[@]}" "$rendered" "$tmp" || return 1
    run_root mv -f "$tmp" "$target"
}

root_install_if_changed() {
    local rendered="$1" target="$2" mode="$3" owner="${4:-}" group="${5:-}"
    local want_mode
    ROOT_FILE_CHANGED=false
    want_mode="$(idempotency_normalize_mode "$mode")" || return 1
    if root_file_exists "$target" &&
        [[ "$(root_file_mode "$target")" == "$want_mode" ]] &&
        { [[ -z "$owner" ]] || [[ "$(root_file_owner "$target")" == "${owner}:${group}" ]]; } &&
        run_root cmp -s -- "$rendered" "$target" 2>/dev/null; then
        return 0
    fi
    root_install_atomic "$rendered" "$target" "$mode" "$owner" "$group" || return 1
    ROOT_FILE_CHANGED=true
    return 0
}

log "Declared roles for ${LOCAL_HOST}: ${LOCAL_ROLES[*]}"

if has_role k3s-control-plane && has_role k3s-agent; then
    fail "Host '${LOCAL_HOST}' cannot have both k3s-control-plane and k3s-agent."
fi

# Admin kubeconfig prerequisites for roles that operate the cluster.
require_kubectl_for_role() {
    local role="$1"
    command -v kubectl >/dev/null 2>&1 ||
        fail "Role ${role} requires admin kubectl on this host."
    find_admin_kubeconfig
}

find_admin_kubeconfig() {
    if [[ -n "${KUBECONFIG:-}" && -r "${KUBECONFIG}" ]]; then
        return 0
    fi
    if [[ -r /etc/rancher/k3s/k3s.yaml ]]; then
        if [[ -z "${KUBECONFIG:-}" ]]; then
            export KUBECONFIG=/etc/rancher/k3s/k3s.yaml
        fi
        return 0
    fi
    if [[ -r "${HOME}/.kube/config" ]]; then
        export KUBECONFIG="${HOME}/.kube/config"
        return 0
    fi
    fail "No readable admin kubeconfig found (expected KUBECONFIG, ~/.kube/config, or /etc/rancher/k3s/k3s.yaml)."
}

k3s_node_token_read() {
    [[ -r /var/lib/rancher/k3s/server/node-token ]] && cat /var/lib/rancher/k3s/server/node-token
}

ensure_ntp() {
    if command -v timedatectl >/dev/null 2>&1; then
        if [[ "$(timedatectl show -p NTPSynchronized --value 2>/dev/null || true)" != "yes" ]]; then
            warn "NTP is not synchronized on ${LOCAL_HOST}; k3s-bootstrap.sh will fail required clock checks until it is."
        fi
    fi
}

INSTALL_MARKER="/etc/web-deploy/k3s-install-state.json"
REGISTRY_CHANGED=false

configure_k3s_registry() {
    [[ -n "${REGISTRY_HOST:-}" ]] || fail "exportHosts.registry / oci-registry-host must be declared before configuring K3s registry access."
    local dir cfg tmp registry_port
    registry_port="${K3S_REGISTRY_PORT:-5000}"
    dir="/etc/rancher/k3s"
    cfg="${dir}/registries.yaml"
    tmp="$(mktemp "${WORK_TMP}/registries.XXXXXX")"
    cat >"$tmp" <<YAML
mirrors:
  "${REGISTRY_HOST}:${registry_port}":
    endpoint:
      - "http://${REGISTRY_HOST}:${registry_port}"
configs:
  "${REGISTRY_HOST}:${registry_port}":
    tls:
      insecure_skip_verify: true
YAML
    run_root mkdir -p "$dir"
    root_install_if_changed "$tmp" "$cfg" 0600 ||
        { rm -f "$tmp"; fail "Could not install ${cfg}."; }
    rm -f "$tmp"
    if [[ "$ROOT_FILE_CHANGED" == true ]]; then
        REGISTRY_CHANGED=true
        success "Configured K3s registry mirror for ${REGISTRY_HOST}:${registry_port}."
    else
        log "K3s registry mirror for ${REGISTRY_HOST}:${registry_port} already converged."
    fi
}

write_install_marker() {
    local role="$1" desired_hash="$2" service_sha="$3" env_sha="$4"
    local rendered
    rendered="${WORK_TMP}/k3s-install-state.json"
    cat >"$rendered" <<JSON
{
  "role": "${role}",
  "nodeName": "${LOCAL_HOST}",
  "desiredConfigHash": "${desired_hash}",
  "serviceFileSha256": "${service_sha}",
  "envFileSha256": "${env_sha}"
}
JSON
    chmod 600 "$rendered"
    run_root mkdir -p /etc/web-deploy
    run_root chmod 700 /etc/web-deploy
    run_root install -m 0600 -o 0 -g 0 "$rendered" "${INSTALL_MARKER}.tmp.$$" ||
        fail "Could not write ${INSTALL_MARKER}.tmp."
    run_root mv -f "${INSTALL_MARKER}.tmp.$$" "$INSTALL_MARKER" ||
        fail "Could not atomically replace ${INSTALL_MARKER}."
    success "K3s install-state marker written: ${INSTALL_MARKER}"
}

if has_role k3s-control-plane || has_role k3s-agent; then
    first_control_plane="$(k3s_host_with_role "$VALUES_FILE" k3s-control-plane | head -n1 || true)"
    [[ -n "$first_control_plane" ]] || fail "No k3s-control-plane host declared."

    if has_role k3s-control-plane; then
        k3s_role="server"
        k3s_unit="k3s.service"
        k3s_service_file="/etc/systemd/system/k3s.service"
        k3s_exec_base="server --secrets-encryption --write-kubeconfig-mode 0600 --node-name ${LOCAL_HOST}"
        k3s_args="${K3S_SERVER_ARGS:-}"
        if [[ "$LOCAL_HOST" == "$first_control_plane" ]]; then
            k3s_server_url=""
            k3s_joiner=false
        else
            k3s_server_url="${K3S_SERVER_URL:-https://${first_control_plane}:6443}"
            k3s_joiner=true
        fi
    else
        k3s_role="agent"
        k3s_unit="k3s-agent.service"
        k3s_service_file="/etc/systemd/system/k3s-agent.service"
        k3s_exec_base="agent --node-name ${LOCAL_HOST}"
        k3s_args="${K3S_AGENT_ARGS:-}"
        k3s_server_url="${K3S_SERVER_URL:-https://${first_control_plane}:6443}"
        k3s_joiner=true
    fi
    k3s_env_file="${k3s_service_file}.env"
    if [[ -n "$k3s_args" ]]; then
        k3s_install_exec="${k3s_exec_base} ${k3s_args}"
    else
        k3s_install_exec="${k3s_exec_base}"
    fi
    desired_config_hash="$(k3s_setup_desired_config_hash "$k3s_role" "$LOCAL_HOST" "$k3s_server_url" "$k3s_args")"

    binary_ok=false
    if command -v k3s >/dev/null 2>&1 && k3s --version >/dev/null 2>&1; then
        binary_ok=true
    fi
    unit_enabled=false
    if run_root systemctl is-enabled --quiet "$k3s_unit" 2>/dev/null; then
        unit_enabled=true
    fi
    unit_active=false
    if run_root systemctl is-active --quiet "$k3s_unit" 2>/dev/null; then
        unit_active=true
    fi
    unit_was_active="$unit_active"

    observed_matches_desired=false
    if root_file_exists "$k3s_service_file" && root_file_exists "$k3s_env_file" &&
        [[ "$(root_file_mode "$k3s_env_file")" == "600" ]]; then
        if root_read_file "$k3s_service_file" "${WORK_TMP}/current.service" &&
            root_read_file "$k3s_env_file" "${WORK_TMP}/current.env"; then
            if k3s_setup_observed_matches_desired "$k3s_role" "$LOCAL_HOST" "$k3s_server_url" "$k3s_args"                 "${WORK_TMP}/current.service" "${WORK_TMP}/current.env"; then
                observed_matches_desired=true
            fi
        fi
    fi

    observed_service_sha=""
    observed_env_sha=""
    root_file_exists "$k3s_service_file" && observed_service_sha="$(root_file_sha256 "$k3s_service_file")"
    root_file_exists "$k3s_env_file" && observed_env_sha="$(root_file_sha256 "$k3s_env_file")"

    marker_present=false
    marker_desired_match=false
    marker_files_match=false
    if root_file_exists "$INSTALL_MARKER" &&
        [[ "$(root_file_mode "$INSTALL_MARKER")" == "600" ]] &&
        [[ "$(root_file_owner "$INSTALL_MARKER")" == "0:0" ]] &&
        root_read_file "$INSTALL_MARKER" "${WORK_TMP}/current-marker.json"; then
        m_role="$(k3s_setup_marker_field "${WORK_TMP}/current-marker.json" role || true)"
        m_node="$(k3s_setup_marker_field "${WORK_TMP}/current-marker.json" nodeName || true)"
        m_desired="$(k3s_setup_marker_field "${WORK_TMP}/current-marker.json" desiredConfigHash || true)"
        m_service="$(k3s_setup_marker_field "${WORK_TMP}/current-marker.json" serviceFileSha256 || true)"
        m_env="$(k3s_setup_marker_field "${WORK_TMP}/current-marker.json" envFileSha256 || true)"
        if [[ -n "$m_role" && -n "$m_node" && -n "$m_desired" ]]; then
            marker_present=true
            if [[ "$m_role" == "$k3s_role" && "$m_node" == "$LOCAL_HOST" && "$m_desired" == "$desired_config_hash" ]]; then
                marker_desired_match=true
            fi
            if [[ -n "$m_service" && "$m_service" == "$observed_service_sha" &&
                -n "$m_env" && "$m_env" == "$observed_env_sha" ]]; then
                marker_files_match=true
            fi
        fi
    fi

    decision="$(k3s_setup_install_decision "$marker_present" "$marker_desired_match" "$marker_files_match"         "$binary_ok" "$unit_enabled" "$unit_active" "$observed_matches_desired" "$FORCE")"
    installer_restarted=false
    token="${K3S_TOKEN:-}"
    if [[ "$decision" == "install" && "$k3s_joiner" == true ]]; then
        [[ -n "$token" && "$token" != *$'\n'* && "$token" != *$'\r'* ]] ||
            fail "Joining K3s ${k3s_role} host ${LOCAL_HOST} requires non-empty single-line K3S_TOKEN (cluster token). Refusing before mutation."
    fi

    # Only mutate host state (registry mirror, packages) after the convergence
    # decision and token requirement are known.
    configure_k3s_registry
    ensure_ntp

    case "$decision" in
        noop)
            log "K3s ${k3s_role} install on ${LOCAL_HOST} already converged; no installer or restart."
            ;;
        adopt)
            root_file_exists "$k3s_service_file" && observed_service_sha="$(root_file_sha256 "$k3s_service_file")"
            root_file_exists "$k3s_env_file" && observed_env_sha="$(root_file_sha256 "$k3s_env_file")"
            write_install_marker "$k3s_role" "$desired_config_hash" "$observed_service_sha" "$observed_env_sha"
            log "Adopted existing healthy K3s ${k3s_role} install on ${LOCAL_HOST} without installer or restart."
            ;;
        start)
            log "K3s ${k3s_unit} is stopped/disabled on ${LOCAL_HOST}; enabling and starting existing configured unit."
            run_root systemctl enable --now "$k3s_unit" >/dev/null ||
                fail "Failed to enable/start ${k3s_unit} on ${LOCAL_HOST}; inspect host state or rerun with --force/recovery."
            if ! run_root systemctl is-active --quiet "$k3s_unit" 2>/dev/null; then
                fail "K3s unit ${k3s_unit} is not active after enable/start on ${LOCAL_HOST}; inspect journal or rerun with --force/recovery."
            fi
            if [[ "$marker_present" != true ]]; then
                root_file_exists "$k3s_service_file" && observed_service_sha="$(root_file_sha256 "$k3s_service_file")"
                root_file_exists "$k3s_env_file" && observed_env_sha="$(root_file_sha256 "$k3s_env_file")"
                write_install_marker "$k3s_role" "$desired_config_hash" "$observed_service_sha" "$observed_env_sha"
            fi
            ;;
        install)
            pre_service_sha=""
            pre_env_sha=""
            root_file_exists "$k3s_service_file" && pre_service_sha="$(root_file_sha256 "$k3s_service_file")"
            root_file_exists "$k3s_env_file" && pre_env_sha="$(root_file_sha256 "$k3s_env_file")"
            log "Running K3s installer for ${k3s_role} on ${LOCAL_HOST}..."
            (
                unset K3S_TOKEN K3S_URL INSTALL_K3S_FORCE_RESTART
                export INSTALL_K3S_EXEC="$k3s_install_exec"
                if [[ "$binary_ok" == true ]]; then
                    export INSTALL_K3S_SKIP_DOWNLOAD=true
                fi
                if [[ "$FORCE" == true ]]; then
                    export INSTALL_K3S_FORCE_RESTART=true
                fi
                if [[ "$k3s_joiner" == true ]]; then
                    export K3S_URL="$k3s_server_url"
                    export K3S_TOKEN="$token"
                fi
                curl -sfL https://get.k3s.io | sh -
            ) || fail "K3s installer failed on ${LOCAL_HOST}."
            run_root systemctl enable --now "$k3s_unit" >/dev/null ||
                fail "Could not enable/start ${k3s_unit} after installer on ${LOCAL_HOST}."
            if ! run_root systemctl is-active --quiet "$k3s_unit" 2>/dev/null; then
                fail "K3s unit ${k3s_unit} is not active after installer on ${LOCAL_HOST}."
            fi
            post_service_sha=""
            post_env_sha=""
            root_file_exists "$k3s_service_file" && post_service_sha="$(root_file_sha256 "$k3s_service_file")"
            root_file_exists "$k3s_env_file" && post_env_sha="$(root_file_sha256 "$k3s_env_file")"
            if [[ "$FORCE" == true || "$unit_was_active" != true ||
                "$pre_service_sha" != "$post_service_sha" || "$pre_env_sha" != "$post_env_sha" ]]; then
                installer_restarted=true
            fi
            write_install_marker "$k3s_role" "$desired_config_hash" "$post_service_sha" "$post_env_sha"
            success "K3s ${k3s_role} install/repair completed on ${LOCAL_HOST}."
            ;;
        *)
            fail "Internal error: unknown K3s install decision '${decision}'."
            ;;
    esac

    if [[ "$REGISTRY_CHANGED" == true && "$installer_restarted" != true && "$unit_was_active" == true ]]; then
        run_root systemctl restart "$k3s_unit" ||
            fail "Failed to restart ${k3s_unit} to apply changed registry mirror configuration."
        if ! run_root systemctl is-active --quiet "$k3s_unit" 2>/dev/null; then
            fail "K3s unit ${k3s_unit} is not active after registry mirror restart on ${LOCAL_HOST}."
        fi
        log "Restarted ${k3s_unit} once to apply changed registry mirror configuration."
    fi
fi

if has_role k3s-control-plane || has_role k3s-agent || has_role nfs-media-export || has_role nfs-backup-export; then
    if ! command -v mount.nfs >/dev/null 2>&1 && command -v apt-get >/dev/null 2>&1; then
        run_root apt-get update
        run_root apt-get install -y --no-install-recommends nfs-common
    fi
fi

# One-time upstream image acquisition for pinned cluster images. Every entry
# must be digest-pinned; after setup, runtime pulls use only the local registry
# (the registry image itself is preloaded into node containerd above). Deploy
# also verifies the exact digest-pinned image set is available.
if has_role k3s-control-plane || has_role k3s-agent; then
    if [[ -n "${K3S_PINNED_IMAGES:-}" ]]; then
        while IFS= read -r pinned_image; do
            [[ -n "$pinned_image" ]] || continue
            [[ "$pinned_image" =~ @sha256:[0-9a-f]{64}$ ]] ||
                fail "K3S_PINNED_IMAGES entries must be digest-pinned (name@sha256:...); rejected '${pinned_image}'."
            if [[ "$FORCE" != true ]] && run_root k3s ctr images ls -q 2>/dev/null | grep -Fq "$pinned_image"; then
                log "Pinned upstream image already present on ${LOCAL_HOST}: ${pinned_image}"
                continue
            fi
            run_root k3s ctr images pull "$pinned_image" >/dev/null ||
                fail "Failed to acquire pinned image ${pinned_image} on ${LOCAL_HOST}."
            run_root k3s ctr images ls -q | grep -Fq "$pinned_image" ||
                fail "Pinned image acquisition verification failed for ${pinned_image} on ${LOCAL_HOST}."
        done < <(printf '%s\n' "$K3S_PINNED_IMAGES" | tr ', ' '\n')
        success "Verified pinned upstream images on ${LOCAL_HOST}."
    fi
fi

setup_nfs_export() {
    local role="$1" export_path="$2" uid_gid="$3" fsid="$4"
    command -v exportfs >/dev/null 2>&1 || {
        if command -v apt-get >/dev/null 2>&1; then
            run_root apt-get update
            run_root apt-get install -y --no-install-recommends nfs-kernel-server
        else
            fail "Role ${role} requires an NFS kernel server (exportfs not found)."
        fi
    }
    [[ -n "$export_path" && "$export_path" == /* ]] ||
        fail "Role ${role} requires an absolute configured host path (got '${export_path}')."
    local uid="${uid_gid%%:*}" gid="${uid_gid##*:}"
    if ! run_root test -d "$export_path"; then
        run_root mkdir -p "$export_path"
    fi
    if [[ "$role" == "nfs-media-export" ]]; then
        run_root test -d "${export_path}/data" || run_root mkdir -p "${export_path}/data"
        run_root test -d "${export_path}/tmp" || run_root mkdir -p "${export_path}/tmp"
    fi
    if [[ -n "$(run_root find "$export_path" \( ! -uid "$uid" -o ! -gid "$gid" \) -print -quit 2>/dev/null)" ]]; then
        run_root chown -R "${uid}:${gid}" "$export_path"
    fi
    if [[ -n "$(run_root find "$export_path" -type d ! -perm 0770 -print -quit 2>/dev/null)" ]]; then
        run_root find "$export_path" -type d -exec chmod 770 {} +
    fi
    local clients="${K3S_NFS_CLIENT_CIDR:-10.0.0.0/8}"
    # NFSv4.1 only. root_squash + all_squash maps every client identity onto
    # the declared consumer UID/GID; the export is restricted to the declared
    # cluster-node CIDR. Only the marked managed block is edited.
    local export_opts="rw,sync,no_subtree_check,root_squash,all_squash,anonuid=${uid},anongid=${gid},vers=4.1,sec=sys,fsid=${fsid}"
    local line="${export_path} ${clients}(${export_opts})"
    local begin="# BEGIN web-deploy-env ${role}" end="# END web-deploy-env ${role}"
    local tmp_exports exports_changed=false
    tmp_exports="$(mktemp "${WORK_TMP}/exports.XXXXXX")"
    {
        if run_root test -f /etc/exports; then
            run_root cat /etc/exports |
                awk -v begin="$begin" -v end="$end" '
                    $0 == begin { skip = 1; next }
                    $0 == end { skip = 0; next }
                    !skip { print }
                '
        fi
        printf '%s\n%s\n%s\n' "$begin" "$line" "$end"
    } >"$tmp_exports"
    if ! run_root test -f /etc/exports || ! run_root cmp -s -- "$tmp_exports" /etc/exports; then
        root_install_atomic "$tmp_exports" /etc/exports 0644 0 0 ||
            { rm -f "$tmp_exports"; fail "Could not update /etc/exports for ${role}."; }
        exports_changed=true
    fi
    rm -f "$tmp_exports"
    local export_active=false
    if run_root exportfs -v 2>/dev/null | grep -Fq -- "$export_path"; then
        export_active=true
    fi
    if [[ "$exports_changed" == true || "$export_active" != true ]]; then
        run_root exportfs -ra || fail "Role ${role}: exportfs -ra failed."
    fi
    # Restrict NFSv4 traffic to the declared client CIDR when a host firewall
    # is active. Hosts without a firewall rely on the private network boundary.
    if command -v ufw >/dev/null 2>&1 && run_root ufw status 2>/dev/null | grep -q '^Status: active'; then
        if ! run_root ufw status 2>/dev/null | grep -F -- "$clients" | grep -Fq '2049'; then
            run_root ufw allow from "$clients" to any port 2049 proto tcp >/dev/null
        fi
    elif command -v firewall-cmd >/dev/null 2>&1 && run_root firewall-cmd --state >/dev/null 2>&1; then
        local fw_rule="rule family=\"ipv4\" source address=\"${clients}\" port port=\"2049\" protocol=\"tcp\" accept"
        if ! run_root firewall-cmd --permanent --query-rich-rule="$fw_rule" >/dev/null 2>&1; then
            run_root firewall-cmd --permanent --add-rich-rule="$fw_rule" >/dev/null
            run_root firewall-cmd --reload >/dev/null
        fi
    fi
    if command -v systemctl >/dev/null 2>&1; then
        if ! run_root systemctl is-active --quiet nfs-server 2>/dev/null ||
            ! run_root systemctl is-enabled --quiet nfs-server 2>/dev/null; then
            run_root systemctl enable --now nfs-server >/dev/null 2>&1 || \
                run_root systemctl enable --now nfs-kernel-server >/dev/null 2>&1 || true
        fi
    fi
    run_root exportfs -v | grep -Fq -- "$export_path" ||
        fail "Role ${role}: export ${export_path} is not active after exportfs -ra."
    success "Role ${role}: exported ${export_path} to ${clients} (NFSv4.1, root_squash)."
}

if has_role nfs-media-export; then
    media_uid_gid="$(k3s_uid_gid "$VALUES_FILE" media)"
    [[ -n "$media_uid_gid" ]] || media_uid_gid="1000:1000"
    setup_nfs_export nfs-media-export "$MEDIA_EXPORT_DIR" "$media_uid_gid" 1
fi

if has_role nfs-backup-export; then
    backup_uid_gid="$(k3s_uid_gid "$VALUES_FILE" backup)"
    [[ -n "$backup_uid_gid" ]] || backup_uid_gid="1000:1000"
    setup_nfs_export nfs-backup-export "$BACKUP_EXPORT_DIR" "$backup_uid_gid" 2
    # Backup export owns the pgBackRest repository and backup artifacts. It
    # stays operator-private; operator-copied off-cluster archives are
    # encrypted outside these paths.
    if [[ "$(root_file_mode "$BACKUP_EXPORT_DIR")" != "700" ]]; then
        run_root chmod 700 "$BACKUP_EXPORT_DIR"
    fi
fi

if has_role oci-registry-host; then
    [[ -n "$REGISTRY_DATA_DIR" && "$REGISTRY_DATA_DIR" == /* ]] ||
        fail "Role oci-registry-host requires an absolute hostPaths.registryData (got '${REGISTRY_DATA_DIR}')."
    registry_image="${K3S_REGISTRY_IMAGE:-}"
    [[ "$registry_image" =~ @sha256:[0-9a-f]{64}$ ]] ||
        fail "Role oci-registry-host requires K3S_REGISTRY_IMAGE to be a digest-pinned image reference (name@sha256:...); tag-only upstream images are not allowed in the runtime registry."
    if ! run_root test -d "${REGISTRY_DATA_DIR}/config" || ! run_root test -d "${REGISTRY_DATA_DIR}/registry"; then
        run_root mkdir -p "${REGISTRY_DATA_DIR}/config" "${REGISTRY_DATA_DIR}/registry"
    fi
    if [[ -n "$(run_root find "$REGISTRY_DATA_DIR" \( ! -uid 1000 -o ! -gid 1000 \) -print -quit 2>/dev/null)" ]]; then
        run_root chown -R 1000:1000 "$REGISTRY_DATA_DIR"
    fi
    if [[ "$(root_file_mode "$REGISTRY_DATA_DIR")" != "700" ]]; then
        run_root chmod 700 "$REGISTRY_DATA_DIR"
    fi
    registry_config="${WORK_TMP}/registry-config.yml"
    cat >"$registry_config" <<'YAML'
version: 0.1
log:
  level: info
storage:
  filesystem:
    rootdirectory: /var/lib/registry
    maxthreads: 5
  delete:
    enabled: true
  maintenance:
    uploadpurging:
      enabled: true
      age: 168h
      interval: 24h
      dryrun: false
  cache:
    blobdescriptor: inmemory
http:
  addr: :5000
YAML
    root_install_if_changed "$registry_config" "${REGISTRY_DATA_DIR}/config/config.yml" 0644 ||
        fail "Could not write registry config for oci-registry-host."
    # A static pod pinned to the registry host keeps the local registry
    # available without RWO volume rescheduling to an empty directory.
    if command -v k3s >/dev/null 2>&1; then
        if [[ "$FORCE" != true ]] && run_root k3s ctr images ls -q 2>/dev/null | grep -Fq "$registry_image"; then
            log "Pinned registry image already present on ${LOCAL_HOST}: ${registry_image}"
        else
            run_root k3s ctr images pull "$registry_image" >/dev/null
            run_root k3s ctr images ls -q | grep -Fq "$registry_image" ||
                fail "Pinned registry image ${registry_image} was not acquired in node containerd."
        fi
    else
        fail "k3s is required on oci-registry-host to preload the pinned registry image."
    fi
    manifests_dir="${K3S_POD_MANIFESTS_DIR:-/var/lib/rancher/k3s/agent/pod-manifests}"
    manifest_name="${K3S_REGISTRY_MANIFEST_NAME:-web-deploy-registry.yaml}"
    pod_name="${K3S_REGISTRY_POD_NAME:-web-deploy-registry}"
    pod_labels="${K3S_REGISTRY_POD_LABELS:-app.kubernetes.io/name: registry}"
    registry_port="${K3S_REGISTRY_PORT:-5000}"
    if ! run_root test -d "$manifests_dir"; then
        run_root mkdir -p "$manifests_dir"
    fi
    registry_manifest="${WORK_TMP}/registry-manifest.yaml"
    cat >"$registry_manifest" <<YAML
apiVersion: v1
kind: Pod
metadata:
  name: ${pod_name}
  namespace: ${K3S_REGISTRY_NAMESPACE:-kube-system}
  labels:
    ${pod_labels}
spec:
  hostNetwork: true
  dnsPolicy: ClusterFirstWithHostNet
  nodeName: ${LOCAL_HOST}
  tolerations:
    - operator: Exists
  containers:
    - name: registry
      image: ${registry_image}
      imagePullPolicy: Never
      ports:
        - containerPort: ${registry_port}
      securityContext:
        runAsUser: ${REGISTRY_UID}
        runAsGroup: ${REGISTRY_GID}
        readOnlyRootFilesystem: true
        allowPrivilegeEscalation: false
        capabilities:
          drop: ["ALL"]
      volumeMounts:
        - name: config
          mountPath: /etc/distribution/config.yml
          readOnly: true
        - name: data
          mountPath: /var/lib/registry
        - name: tmp
          mountPath: /tmp
  volumes:
    - name: config
      hostPath:
        path: ${REGISTRY_DATA_DIR}/config/config.yml
        type: File
    - name: data
      hostPath:
        path: ${REGISTRY_DATA_DIR}/registry
        type: Directory
    - name: tmp
      emptyDir: {}
YAML
    root_install_if_changed "$registry_manifest" "${manifests_dir}/${manifest_name}" 0644 "$REGISTRY_UID" "$REGISTRY_GID" ||
        fail "Could not write registry static pod manifest for oci-registry-host."
    # One-shot helper Jobs pinned to this host run as the configured non-root
    # registry UID/GID and must be able to move the static pod manifest during
    # restore/quiesce.
    if [[ "$(root_file_owner "$manifests_dir" | cut -d: -f2)" != "$REGISTRY_GID" ||
        "$(root_file_mode "$manifests_dir")" != "775" ]]; then
        run_root chgrp "$REGISTRY_GID" "$manifests_dir"
        run_root chmod 775 "$manifests_dir"
    fi
    success "Role oci-registry-host: configured pinned host registry under ${REGISTRY_DATA_DIR}."
fi

if has_role auth-key-host; then
    [[ -n "$HOST_AUTH_KEY_DIR" && "$HOST_AUTH_KEY_DIR" == /* ]] ||
        fail "Role auth-key-host requires an absolute hostPaths.authKeys (got '${HOST_AUTH_KEY_DIR}')."
    if ! run_root test -d "$HOST_AUTH_KEY_DIR"; then
        run_root mkdir -p "$HOST_AUTH_KEY_DIR"
    fi
    if [[ "$(root_file_owner "$HOST_AUTH_KEY_DIR")" != "${KEY_UID}:${KEY_GID}" ]]; then
        run_root chown "${KEY_UID}:${KEY_GID}" "$HOST_AUTH_KEY_DIR"
    fi
    if [[ "$(root_file_mode "$HOST_AUTH_KEY_DIR")" != "700" ]]; then
        run_root chmod 700 "$HOST_AUTH_KEY_DIR"
    fi
    key_lock="${HOST_AUTH_KEY_DIR}/.key-ops.lock"
    if ! run_root test -e "$key_lock"; then
        run_root touch "$key_lock"
    fi
    if [[ "$(root_file_owner "$key_lock")" != "${KEY_UID}:${KEY_GID}" ]]; then
        run_root chown "${KEY_UID}:${KEY_GID}" "$key_lock"
    fi
    if [[ "$(root_file_mode "$key_lock")" != "600" ]]; then
        run_root chmod 600 "$key_lock"
    fi
    # Key files are always 0600 and never symlinks.
    if find "$HOST_AUTH_KEY_DIR" -maxdepth 1 -mindepth 1 -type l -print -quit 2>/dev/null | grep -q .; then
        fail "Auth key directory ${HOST_AUTH_KEY_DIR} must not contain symlinks."
    fi
    while IFS= read -r key_file; do
        [[ -n "$key_file" ]] || continue
        if [[ "$(root_file_mode "$key_file")" != "600" ]]; then
            run_root chmod 600 "$key_file"
        fi
    done < <(find "$HOST_AUTH_KEY_DIR" -maxdepth 1 -type f -print 2>/dev/null || true)
    require_kubectl_for_role auth-key-host
    success "Role auth-key-host: secured ${HOST_AUTH_KEY_DIR} (0700/0600, owner ${KEY_UID}:${KEY_GID})."
fi

if has_role backup-timer-host; then
    require_kubectl_for_role backup-timer-host
    [[ -n "${KUBECONFIG:-}" && -r "${KUBECONFIG}" ]] ||
        fail "Role backup-timer-host requires a readable admin kubeconfig."
    if ! run_root test -d /etc/web-deploy; then
        run_root mkdir -p /etc/web-deploy
    fi
    if [[ "$(root_file_mode /etc/web-deploy)" != "700" ]]; then
        run_root chmod 700 /etc/web-deploy
    fi
    admin_conf="/etc/web-deploy/k3s-admin.conf"
    if ! root_file_exists "$admin_conf" ||
        [[ "$(root_file_mode "$admin_conf")" != "600" ]] ||
        [[ "$(root_file_owner "$admin_conf")" != "0:0" ]] ||
        ! run_root cmp -s -- "$KUBECONFIG" "$admin_conf" 2>/dev/null; then
        root_install_atomic "$KUBECONFIG" "$admin_conf" 0600 0 0 ||
            fail "Could not install ${admin_conf}."
        log "Installed/updated ${admin_conf} atomically."
    else
        log "${admin_conf} already matches the configured admin kubeconfig."
    fi
    command -v systemctl >/dev/null 2>&1 ||
        fail "Role backup-timer-host requires systemd/systemctl."
    command -v flock >/dev/null 2>&1 ||
        fail "Role backup-timer-host requires flock (util-linux)."
    success "Role backup-timer-host: systemd, flock, and admin kubectl verified."
fi

if has_role oci-registry-host; then
    require_kubectl_for_role oci-registry-host
fi

success "Host setup complete for ${LOCAL_HOST}: roles ${LOCAL_ROLES[*]}."
