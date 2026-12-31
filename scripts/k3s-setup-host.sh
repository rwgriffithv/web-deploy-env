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

if has_role k3s-control-plane || has_role k3s-agent || has_role nfs-media-export || has_role nfs-backup-export; then
    if ! command -v mount.nfs >/dev/null 2>&1 && command -v apt-get >/dev/null 2>&1; then
        run_root apt-get update
        run_root apt-get install -y --no-install-recommends nfs-common
    fi
fi

configure_k3s_registry() {
    [[ -n "${REGISTRY_HOST:-}" ]] || fail "exportHosts.registry / oci-registry-host must be declared before configuring K3s registry access."
    local dir cfg tmp registry_port
    registry_port="${K3S_REGISTRY_PORT:-5000}"
    dir="/etc/rancher/k3s"
    cfg="${dir}/registries.yaml"
    run_root mkdir -p "$dir"
    tmp="$(mktemp)"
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
    local changed=false
    if ! cmp -s "$tmp" "$cfg" 2>/dev/null; then
        run_root install -m 0600 "$tmp" "$cfg"
        changed=true
    fi
    rm -f "$tmp"
    if [[ "$changed" == true ]] && command -v k3s >/dev/null 2>&1; then
        if has_role k3s-control-plane; then
            run_root systemctl restart k3s
        elif has_role k3s-agent; then
            run_root systemctl restart k3s-agent
        fi
    fi
    success "Configured K3s registry mirror for ${REGISTRY_HOST}:${registry_port}."
}

if has_role k3s-control-plane || has_role k3s-agent; then
    configure_k3s_registry
    ensure_ntp
    if command -v k3s >/dev/null 2>&1; then
        log "K3s already installed on ${LOCAL_HOST}."
    else
        first_control_plane=""
        while IFS= read -r candidate; do
            [[ -n "$candidate" ]] || continue
            if k3s_host_roles "$VALUES_FILE" "$candidate" | grep -Fxq k3s-control-plane; then
                first_control_plane="$candidate"
                break
            fi
        done < <(awk '
            /^hostRoles:/ { in_sec=1; next }
            in_sec && /^[^[:space:]]/ { in_sec=0 }
            in_sec && /^  [A-Za-z0-9._-]+:/ { h=$0; sub(/^  /, "", h); sub(/:.*/, "", h); print h }
        ' "$VALUES_FILE")
        [[ -n "$first_control_plane" ]] || fail "No k3s-control-plane host declared."

        if has_role k3s-control-plane && [[ "$LOCAL_HOST" == "$first_control_plane" ]]; then
            log "Installing first K3s control-plane server with secrets encryption..."
            curl -sfL https://get.k3s.io | \
                INSTALL_K3S_EXEC="server --secrets-encryption --write-kubeconfig-mode 0600 --node-name ${LOCAL_HOST} ${K3S_SERVER_ARGS:-}" \
                sh -
            run_root systemctl enable --now k3s >/dev/null
        elif has_role k3s-control-plane; then
            server_ip="${K3S_SERVER_URL:-https://${first_control_plane}:6443}"
            token="${K3S_TOKEN:-}"
            [[ -n "$token" ]] || fail "Joining control-plane host requires K3S_TOKEN (cluster token)."
            log "Joining K3s control-plane ${LOCAL_HOST} to ${server_ip}..."
            curl -sfL https://get.k3s.io | \
                K3S_URL="$server_ip" K3S_TOKEN="$token" \
                INSTALL_K3S_EXEC="server --secrets-encryption --write-kubeconfig-mode 0600 --node-name ${LOCAL_HOST} ${K3S_SERVER_ARGS:-}" \
                sh -
            run_root systemctl enable --now k3s >/dev/null
        else
            server_url="${K3S_SERVER_URL:-https://${first_control_plane}:6443}"
            token="${K3S_TOKEN:-}"
            [[ -n "$token" ]] || fail "Joining agent host requires K3S_TOKEN (cluster token)."
            log "Installing K3s agent ${LOCAL_HOST} joining ${server_url}..."
            curl -sfL https://get.k3s.io | \
                K3S_URL="$server_url" K3S_TOKEN="$token" \
                INSTALL_K3S_EXEC="agent --node-name ${LOCAL_HOST} ${K3S_AGENT_ARGS:-}" \
                sh -
            run_root systemctl enable --now k3s-agent >/dev/null
        fi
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
            run_root k3s ctr images pull "$pinned_image" >/dev/null ||
                fail "Failed to acquire pinned image ${pinned_image} on ${LOCAL_HOST}."
            run_root k3s ctr images ls -q | grep -Fq "$pinned_image" ||
                fail "Pinned image acquisition verification failed for ${pinned_image} on ${LOCAL_HOST}."
        done < <(printf '%s\n' "$K3S_PINNED_IMAGES" | tr ', ' '\n')
        success "Acquired and verified pinned upstream images on ${LOCAL_HOST}."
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
    run_root mkdir -p "$export_path"
    if [[ "$role" == "nfs-media-export" ]]; then
        run_root mkdir -p "${export_path}/data" "${export_path}/tmp/tus"
    fi
    run_root chown -R "${uid}:${gid}" "$export_path"
    run_root find "$export_path" -type d -exec chmod 770 {} +
    local clients="${K3S_NFS_CLIENT_CIDR:-10.0.0.0/8}"
    # NFSv4.1 only. root_squash + all_squash maps every client identity onto
    # the declared consumer UID/GID; the export is restricted to the declared
    # cluster-node CIDR. Only the marked managed block is edited.
    local export_opts="rw,sync,no_subtree_check,root_squash,all_squash,anonuid=${uid},anongid=${gid},vers=4.1,sec=sys,fsid=${fsid}"
    local line="${export_path} ${clients}(${export_opts})"
    local begin="# BEGIN web-deploy-env ${role}" end="# END web-deploy-env ${role}"
    local tmp_exports
    tmp_exports="$(mktemp)"
    {
        if [[ -f /etc/exports ]]; then
            awk -v begin="$begin" -v end="$end" '
                $0 == begin { skip = 1; next }
                $0 == end { skip = 0; next }
                !skip { print }
            ' /etc/exports
        fi
        printf '%s\n%s\n%s\n' "$begin" "$line" "$end"
    } >"$tmp_exports"
    run_root tee /etc/exports <"$tmp_exports" >/dev/null
    rm -f "$tmp_exports"
    # Restrict NFSv4 traffic to the declared client CIDR when a host firewall
    # is active. Hosts without a firewall rely on the private network boundary.
    if command -v ufw >/dev/null 2>&1 && run_root ufw status 2>/dev/null | grep -q '^Status: active'; then
        run_root ufw allow from "$clients" to any port 2049 proto tcp >/dev/null
    elif command -v firewall-cmd >/dev/null 2>&1 && run_root firewall-cmd --state >/dev/null 2>&1; then
        run_root firewall-cmd --permanent --add-rich-rule="rule family=\"ipv4\" source address=\"${clients}\" port port=\"2049\" protocol=\"tcp\" accept" >/dev/null
        run_root firewall-cmd --reload >/dev/null
    fi
    run_root exportfs -ra
    if command -v systemctl >/dev/null 2>&1; then
        run_root systemctl enable --now nfs-server >/dev/null 2>&1 || \
            run_root systemctl enable --now nfs-kernel-server >/dev/null 2>&1 || true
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
    run_root chmod 700 "$BACKUP_EXPORT_DIR"
fi

if has_role oci-registry-host; then
    [[ -n "$REGISTRY_DATA_DIR" && "$REGISTRY_DATA_DIR" == /* ]] ||
        fail "Role oci-registry-host requires an absolute hostPaths.registryData (got '${REGISTRY_DATA_DIR}')."
    registry_image="${K3S_REGISTRY_IMAGE:-}"
    [[ "$registry_image" =~ @sha256:[0-9a-f]{64}$ ]] ||
        fail "Role oci-registry-host requires K3S_REGISTRY_IMAGE to be a digest-pinned image reference (name@sha256:...); tag-only upstream images are not allowed in the runtime registry."
    run_root mkdir -p "${REGISTRY_DATA_DIR}/config" "${REGISTRY_DATA_DIR}/registry"
    run_root chown -R 1000:1000 "$REGISTRY_DATA_DIR"
    run_root chmod 700 "$REGISTRY_DATA_DIR"
    run_root tee "${REGISTRY_DATA_DIR}/config/config.yml" >/dev/null <<'YAML'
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
    # A static pod pinned to the registry host keeps the local registry
    # available without RWO volume rescheduling to an empty directory.
    if command -v k3s >/dev/null 2>&1; then
        run_root k3s ctr images pull "$registry_image" >/dev/null
        run_root k3s ctr images ls -q | grep -Fq "$registry_image" ||
            fail "Pinned registry image ${registry_image} was not acquired in node containerd."
    else
        fail "k3s is required on oci-registry-host to preload the pinned registry image."
    fi
    manifests_dir="${K3S_POD_MANIFESTS_DIR:-/var/lib/rancher/k3s/agent/pod-manifests}"
    manifest_name="${K3S_REGISTRY_MANIFEST_NAME:-web-deploy-registry.yaml}"
    pod_name="${K3S_REGISTRY_POD_NAME:-web-deploy-registry}"
    pod_labels="${K3S_REGISTRY_POD_LABELS:-app.kubernetes.io/name: registry}"
    registry_port="${K3S_REGISTRY_PORT:-5000}"
    run_root mkdir -p "$manifests_dir"
    cat <<YAML | run_root tee "${manifests_dir}/${manifest_name}" >/dev/null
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
    # One-shot helper Jobs pinned to this host run as the configured non-root
    # registry UID/GID and must be able to move the static pod manifest during
    # restore/quiesce.
    run_root chown "${REGISTRY_UID}:${REGISTRY_GID}" "${manifests_dir}/${manifest_name}"
    run_root chgrp "${REGISTRY_GID}" "$manifests_dir"
    run_root chmod 775 "$manifests_dir"
    success "Role oci-registry-host: configured pinned host registry under ${REGISTRY_DATA_DIR}."
fi

if has_role auth-key-host; then
    [[ -n "$HOST_AUTH_KEY_DIR" && "$HOST_AUTH_KEY_DIR" == /* ]] ||
        fail "Role auth-key-host requires an absolute hostPaths.authKeys (got '${HOST_AUTH_KEY_DIR}')."
    run_root mkdir -p "$HOST_AUTH_KEY_DIR"
    run_root chown "${KEY_UID}:${KEY_GID}" "$HOST_AUTH_KEY_DIR"
    run_root chmod 700 "$HOST_AUTH_KEY_DIR"
    run_root touch "${HOST_AUTH_KEY_DIR}/.key-ops.lock"
    run_root chown "${KEY_UID}:${KEY_GID}" "${HOST_AUTH_KEY_DIR}/.key-ops.lock"
    run_root chmod 600 "${HOST_AUTH_KEY_DIR}/.key-ops.lock"
    # Key files are always 0600 and never symlinks.
    if find "$HOST_AUTH_KEY_DIR" -maxdepth 1 -mindepth 1 -type l -print -quit 2>/dev/null | grep -q .; then
        fail "Auth key directory ${HOST_AUTH_KEY_DIR} must not contain symlinks."
    fi
    while IFS= read -r key_file; do
        [[ -n "$key_file" ]] || continue
        run_root chmod 600 "$key_file"
    done < <(find "$HOST_AUTH_KEY_DIR" -maxdepth 1 -type f -print 2>/dev/null || true)
    require_kubectl_for_role auth-key-host
    success "Role auth-key-host: secured ${HOST_AUTH_KEY_DIR} (0700/0600, owner ${KEY_UID}:${KEY_GID})."
fi

if has_role backup-timer-host; then
    require_kubectl_for_role backup-timer-host
    [[ -n "${KUBECONFIG:-}" && -r "${KUBECONFIG}" ]] ||
        fail "Role backup-timer-host requires a readable admin kubeconfig."
    run_root mkdir -p /etc/web-deploy
    run_root chmod 700 /etc/web-deploy
    if [[ "$(realpath -- "$KUBECONFIG")" != "$(realpath -- /etc/web-deploy/k3s-admin.conf 2>/dev/null || true)" ]]; then
        run_root install -m 0600 "$KUBECONFIG" /etc/web-deploy/k3s-admin.conf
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
