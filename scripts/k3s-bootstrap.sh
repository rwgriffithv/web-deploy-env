#!/usr/bin/env bash
#
# scripts/k3s-bootstrap.sh
#
# Initial K3s fleet configuration/assets and the required preflight checks.
# There is no separate preflight script: storage/export, UID, fsync, NTP,
# registry reachability, key-host permissions, and role metadata are verified
# here before a rollout. Checks run from every declared node through short-lived
# probe Pods and fail closed with a named action.
#
set -euo pipefail

SCRIPT_DIR="$(cd -- "$(dirname -- "$(readlink -f "${BASH_SOURCE[0]}")")" && pwd)"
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
# shellcheck source=lib/env-init.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/env-init.sh"
# shellcheck source=lib/k3s-config.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/k3s-config.sh"
# shellcheck source=lib/k3s-runtime.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/k3s-runtime.sh"
# shellcheck source=lib/k3s-idempotency.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/k3s-idempotency.sh"
# shellcheck source=lib/k3s-ops.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/k3s-ops.sh"
# shellcheck source=lib/k3s-readiness.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/k3s-readiness.sh"
# shellcheck source=lib/backup-config.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/backup-config.sh"
# shellcheck source=lib/host-timer.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/host-timer.sh"
# shellcheck source=lib/docker.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/docker.sh"
# shellcheck source=lib/base-images.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/base-images.sh"

usage() {
    cat <<'EOF'
Usage: k3s-bootstrap.sh [--values FILE] [--force]

Prepares the K3s fleet namespace, non-secret configuration, runtime Secrets,
role->host metadata, builds the toolkit base images in dependency order, and
verifies storage/registry/NTP/key-host prerequisites. --force rebuilds
existing toolkit base images.
EOF
}

VALUES_ARG=""
FORCE_OVERWRITE=false
while [[ $# -gt 0 ]]; do
    case "$1" in
        --values)
            [[ $# -ge 2 ]] || fail "--values requires a file path."
            VALUES_ARG="$2"
            shift
            ;;
        --force)
            # Consumed by build_image_if_needed in lib/docker.sh.
            # shellcheck disable=SC2034
            FORCE_OVERWRITE=true
            ;;
        -h|--help) usage; exit 0 ;;
        *) fail "Unknown argument: $1" ;;
    esac
    shift
done

k3s_runtime_init "$VALUES_ARG"
k3s_ops_require_values
k3s_ops_require_cluster_tools
require_host "K3s bootstrap"
require_docker

# Provision the same deployment env-file contract as Compose bootstrap. The
# operator must provision identical .env* values on hosts that run lifecycle
# commands; bootstrap creates missing files/secrets on the operator host.
init_deployment_env_files "${SUBMODULE_DIR}" "${PROJECT_DIR}"
load_env "${PROJECT_DIR}/.env"

K3S_IMAGE_REGISTRY="$(k3s_image_registry "$VALUES_FILE")"
[[ -n "$K3S_IMAGE_REGISTRY" ]] || K3S_IMAGE_REGISTRY="${REGISTRY_HOST}:5000/web-deploy"
K3S_IMAGE_REGISTRY="${K3S_IMAGE_REGISTRY%/}"
info "Building toolkit base images in dependency order (registry: ${K3S_IMAGE_REGISTRY})..."
build_toolkit_base_images "${SUBMODULE_DIR}" "${K3S_IMAGE_REGISTRY}"

KUBECTL=("$KUBECTL_BIN")
"${KUBECTL[@]}" version --client >/dev/null 2>&1 || fail "kubectl is not usable (${KUBECTL_BIN})."

k3s_backup_config_init "$VALUES_FILE" || fail "Invalid fleet backup configuration in ${VALUES_FILE}."
if [[ -n "$MEDIA_HOST" && -n "$BACKUP_HOST" && "$MEDIA_HOST" == "$BACKUP_HOST" ]]; then
    fail "nfs-media-export and nfs-backup-export must resolve to distinct hosts (both resolved to '${MEDIA_HOST}')."
fi
if [[ -z "$REGISTRY_HOST" || -z "$AUTH_KEY_HOST" || -z "$BACKUP_TIMER_HOST" ]]; then
    fail "exportHosts/hostRoles must resolve registry, authKeys, and backupTimer hosts."
fi

# Values must provide required image/secret names and hosts.
for key in media backup registry authKeys backupTimer; do
    [[ -n "$(k3s_export_host "$VALUES_FILE" "$key")" ]] || {
        host="$(k3s_host_with_role "$VALUES_FILE" "$(case "$key" in
            media) echo nfs-media-export;;
            backup) echo nfs-backup-export;;
            registry) echo oci-registry-host;;
            authKeys) echo auth-key-host;;
            backupTimer) echo backup-timer-host;;
        esac)" || true)"
        [[ -n "$host" ]] || fail "exportHosts.${key} / hostRoles for ${key} is missing in ${VALUES_FILE}."
    }
done
[[ -n "$MEDIA_EXPORT_DIR" && "$MEDIA_EXPORT_DIR" == /* ]] || fail "hostPaths.mediaExport must be absolute."
[[ -n "$BACKUP_EXPORT_DIR" && "$BACKUP_EXPORT_DIR" == /* ]] || fail "hostPaths.backupExport must be absolute."
[[ -n "$REGISTRY_DATA_DIR" && "$REGISTRY_DATA_DIR" == /* ]] || fail "hostPaths.registryData must be absolute."
[[ -n "$HOST_AUTH_KEY_DIR" && "$HOST_AUTH_KEY_DIR" == /* ]] || fail "hostPaths.authKeys must be absolute."

# Nodes must be registered and Ready before any storage/registry probe runs.
k3s_readiness_check_declared_nodes "$VALUES_FILE" "$KUBECTL_BIN" ||
    fail "K3s node readiness barrier failed; register/repair all declared nodes before bootstrap."
declared_hosts="$(k3s_hosts "$VALUES_FILE")" || fail "Invalid hostRoles in ${VALUES_FILE}."

# Check local key-host directory permissions when running on the key host.
if [[ "$LOCAL_HOSTNAME" == "$AUTH_KEY_HOST" ]]; then
    [[ -d "$HOST_AUTH_KEY_DIR" ]] || fail "Host auth key directory is missing on ${AUTH_KEY_HOST}: ${HOST_AUTH_KEY_DIR}. Run k3s-setup-host.sh on that host."
    [[ "$(stat -c '%a' "$HOST_AUTH_KEY_DIR")" == "700" ]] ||
        fail "Host auth key directory ${HOST_AUTH_KEY_DIR} must be mode 0700."
    [[ "$(stat -c '%u:%g' "$HOST_AUTH_KEY_DIR")" == "${KEY_UID}:${KEY_GID}" ]] ||
        fail "Host auth key directory ${HOST_AUTH_KEY_DIR} must be owned by ${KEY_UID}:${KEY_GID}."
    while IFS= read -r key_file; do
        [[ -n "$key_file" ]] || continue
        [[ ! -L "$key_file" ]] || fail "Auth key file must not be a symlink: ${key_file}"
        [[ "$(stat -c '%a' "$key_file")" == "600" ]] ||
            fail "Auth key file ${key_file} must be mode 0600."
    done < <(find "$HOST_AUTH_KEY_DIR" -maxdepth 1 -type f -print 2>/dev/null || true)
fi

# Apply namespace and non-key runtime secrets.
"${KUBECTL[@]}" get namespace "$NAMESPACE" >/dev/null 2>&1 ||
    "${KUBECTL[@]}" create namespace "$NAMESPACE" >/dev/null
postgres_service="postgres-primary.${NAMESPACE}.svc.cluster.local"
dsn_for() { printf 'postgres://%s:%s@%s:5432/%s?sslmode=verify-full&sslrootcert=/etc/pgo-ca/ca.crt' "$1" "$2" "$postgres_service" "$3"; }

k3s_apply_secret_from_values() {
    local name="$1" file="$2"
    k3s_ops_apply_secret_if_changed "$name" "$file" ||
        fail "Could not apply Secret ${name}."
}

work="$(mktemp -d "${TMPDIR:-/tmp}/k3s-bootstrap.XXXXXX")"
umask 077
run_probe_pods=()
media_markers_pending=false
probe_image=""

cleanup_media_run_markers() {
    [[ "$media_markers_pending" == true ]] || return 0
    [[ -n "${probe_image:-}" && -n "${MEDIA_HOST:-}" && -n "${MEDIA_EXPORT_DIR:-}" ]] || return 0
    command -v "$KUBECTL_BIN" >/dev/null 2>&1 || return 0
    local pod yaml deadline phase media_uid media_gid
    media_uid="${MEDIA_UID:-1000}"
    media_gid="${MEDIA_GID:-1000}"
    pod="k3s-probe-cleanup-$(printf '%s' "${probe_run_id}" | tr '[:upper:]' '[:lower:]' | tr -c 'a-z0-9-' '-' | cut -c1-40)"
    yaml="${work}/${pod}.yaml"
    cat >"$yaml" <<YAML
apiVersion: v1
kind: Pod
metadata:
  name: ${pod}
  namespace: ${NAMESPACE}
  labels:
    app.kubernetes.io/name: k3s-probe
spec:
  restartPolicy: Never
  automountServiceAccountToken: false
  tolerations:
    - operator: Exists
  securityContext:
    runAsNonRoot: true
    runAsUser: ${media_uid}
    runAsGroup: ${media_gid}
    seccompProfile:
      type: RuntimeDefault
  containers:
    - name: cleanup
      image: "${probe_image}"
      imagePullPolicy: IfNotPresent
      command: ["/bin/sh", "-c"]
      args:
        - |
          find /probe/data -maxdepth 1 -type f -name '.media-bootstrap-probe-*' -delete 2>/dev/null || true
          sync /probe/data || true
          echo MEDIA_RUN_CLEANED=1
      securityContext:
        allowPrivilegeEscalation: false
        readOnlyRootFilesystem: true
        capabilities:
          drop: ["ALL"]
      volumeMounts:
        - name: probe
          mountPath: /probe/data
        - name: tmp
          mountPath: /tmp
  volumes:
    - name: probe
      nfs:
        server: ${MEDIA_HOST}
        path: ${MEDIA_EXPORT_DIR}/data
    - name: tmp
      emptyDir:
        medium: Memory
YAML
    "${KUBECTL[@]}" -n "$NAMESPACE" delete pod "$pod" --ignore-not-found --wait=false >/dev/null 2>&1 || true
    "${KUBECTL[@]}" -n "$NAMESPACE" apply -f "$yaml" >/dev/null 2>&1 || return 0
    deadline=$(( $(date +%s) + 30 ))
    while (( $(date +%s) < deadline )); do
        phase="$("${KUBECTL[@]}" -n "$NAMESPACE" get pod "$pod" -o jsonpath='{.status.phase}' 2>/dev/null || true)"
        case "$phase" in
            Succeeded|Failed) break ;;
        esac
        sleep 1
    done
    "${KUBECTL[@]}" -n "$NAMESPACE" delete pod "$pod" --ignore-not-found --wait=false >/dev/null 2>&1 || true
}

cleanup_bootstrap() {
    local status=$?
    trap - EXIT INT TERM
    set +e
    cleanup_media_run_markers || warn "Could not clean current-run media probe markers; stale cleanup runs on the next bootstrap."
    local pod
    for pod in "${run_probe_pods[@]}"; do
        "${KUBECTL[@]}" -n "$NAMESPACE" delete pod "$pod" --ignore-not-found --wait=false >/dev/null 2>&1 ||
            warn "Could not delete probe pod ${pod}; inspect namespace ${NAMESPACE}."
    done
    rm -rf "$work"
    exit "$status"
}
trap cleanup_bootstrap EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

{
    printf 'POSTGRES_USER=%s\n' "${POSTGRES_USER:-postgres}"
    printf 'POSTGRES_PASSWORD=%s\n' "${POSTGRES_PASSWORD:?POSTGRES_PASSWORD missing}"
    printf 'AUTH_DB_PASSWORD=%s\n' "${AUTH_DB_PASSWORD:?AUTH_DB_PASSWORD missing}"
    printf 'MEDIA_DB_PASSWORD=%s\n' "${MEDIA_DB_PASSWORD:?MEDIA_DB_PASSWORD missing}"
    printf 'MESSAGE_DB_PASSWORD=%s\n' "${MESSAGE_DB_PASSWORD:?MESSAGE_DB_PASSWORD missing}"
    printf 'SPEECH_DB_PASSWORD=%s\n' "${SPEECH_DB_PASSWORD:?SPEECH_DB_PASSWORD missing}"
    printf 'APP_DB_PASSWORD=%s\n' "${APP_DB_PASSWORD:?APP_DB_PASSWORD missing}"
    printf 'AUTH_DATABASE_URL=%s\n' "$(dsn_for auth_app "$AUTH_DB_PASSWORD" auth)"
    printf 'MEDIA_DATABASE_URL=%s\n' "$(dsn_for media_app "$MEDIA_DB_PASSWORD" media)"
    printf 'MESSAGE_DATABASE_URL=%s\n' "$(dsn_for message_app "$MESSAGE_DB_PASSWORD" message)"
    printf 'SPEECH_DATABASE_URL=%s\n' "$(dsn_for speech_app "$SPEECH_DB_PASSWORD" speech)"
    printf 'APP_DATABASE_URL=%s\n' "$(dsn_for app_app "$APP_DB_PASSWORD" app)"
} >"${work}/db-secret.env"
k3s_apply_secret_from_values app-db-credentials "${work}/db-secret.env"
# The chart default names reference postgres-app-secrets; keep both aliases in
# sync with the single generated source.
cp "${work}/db-secret.env" "${work}/postgres-app-secrets.env"
k3s_apply_secret_from_values postgres-app-secrets "${work}/postgres-app-secrets.env"

if [[ -n "${MESSAGE_CURSOR_KEY:-}" ]]; then
    message_cursor_key="$MESSAGE_CURSOR_KEY"
else
    message_cursor_key="$(env_value "${PROJECT_DIR}/.env.message" MESSAGE_CURSOR_KEY)" ||
        fail "MESSAGE_CURSOR_KEY is required in ${PROJECT_DIR}/.env.message."
fi
{
    printf 'AUTH_API_TOKEN=%s\n' "${AUTH_API_TOKEN:?AUTH_API_TOKEN missing in .env}"
    printf 'MEDIA_API_TOKEN=%s\n' "${MEDIA_API_TOKEN:?MEDIA_API_TOKEN missing in .env}"
    printf 'MESSAGE_API_TOKEN=%s\n' "${MESSAGE_API_TOKEN:?MESSAGE_API_TOKEN missing in .env}"
    printf 'SPEECH_API_TOKEN=%s\n' "${SPEECH_API_TOKEN:?SPEECH_API_TOKEN missing in .env}"
    printf 'MESSAGE_CURSOR_KEY=%s\n' "$message_cursor_key"
} >"${work}/tokens.env"
k3s_apply_secret_from_values platform-service-tokens "${work}/tokens.env"

{
    printf 'MESSAGE_CONTENT_KEY=%s\n' "${MESSAGE_CONTENT_KEY:?MESSAGE_CONTENT_KEY missing in .env}"
} >"${work}/runtime.env"
k3s_apply_secret_from_values app-runtime-secrets "${work}/runtime.env"

[[ -n "${TUNNEL_TOKEN:-}" ]] || fail "TUNNEL_TOKEN is required in .env for the tunnel release."
{
    printf 'TUNNEL_TOKEN=%s\n' "$TUNNEL_TOKEN"
    printf 'MESSAGE_CURSOR_KEY=%s\n' "$message_cursor_key"
} >"${work}/tunnel.env"
k3s_apply_secret_from_values tunnel-secrets "${work}/tunnel.env"

# Seed-only Secret (from parent .env.seed when present, otherwise empty).
if [[ -f "${PROJECT_DIR}/.env.seed" ]]; then
    k3s_apply_secret_from_values app-seed-secrets "${PROJECT_DIR}/.env.seed"
else
    : >"${work}/seed.env"
    k3s_apply_secret_from_values app-seed-secrets "${work}/seed.env"
fi

# initdb ConfigMap is owned by docker/initdb/01-provision.sh.
k3s_ops_apply_configmap_from_file initdb-owner 01-provision.sh \
    "${SUBMODULE_DIR}/docker/initdb/01-provision.sh" ||
    fail "Could not apply initdb-owner ConfigMap."

# Static NFS StorageClasses and pinned backup repository PV on the distinct
# backup export host. PGO creates/binds its own repo PVC using pinned names.
"${KUBECTL[@]}" apply -f "${SUBMODULE_DIR}/deploy/k3s/storageclasses.yaml" >/dev/null
backup_pv="${K3S_BACKUP_PV:-backup-nfs-pv}"
k3s_render_template "${SUBMODULE_DIR}/deploy/k3s/postgres/pgbackrest-repo.yaml" "${work}/pgbackrest-repo.yaml" \
    "BACKUP_NFS_SERVER=${BACKUP_HOST}" \
    "BACKUP_NFS_PATH=${BACKUP_EXPORT_DIR}" \
    "BACKUP_NFS_PV=${backup_pv}" \
    "BACKUP_PVC=postgres-repo1"
"${KUBECTL[@]}" -n "$NAMESPACE" apply -f "${work}/pgbackrest-repo.yaml" >/dev/null

# Storage/export/fsync/UID/NTP/registry checks run from every declared node
# through one-shot probe Pods that have no service-account token.
probe_image="${K3S_PROBE_IMAGE:-}"
if [[ ! "$probe_image" =~ @sha256:[0-9a-f]{64}$ ]]; then
    fail "K3S_PROBE_IMAGE must be a digest-pinned image reference (for example registry.example/probe@sha256:...); unpinned external images are not allowed in bootstrap probe Pods. The image must include sh, bash, timeout, stat, date, sync, touch, and rm."
fi
probe_run_id="$(printf '%s-%s-%s' "$(date +%s)" "$$" "${RANDOM:-0}")"
media_probe_hosts=()
while IFS= read -r host; do
    [[ -n "$host" ]] && media_probe_hosts+=("$host")
done <<<"$declared_hosts"

probe_node() {
    local node="$1" role="$2"
    local pod
    pod="k3s-probe-$(printf '%s' "$node-$role" | tr '[:upper:]' '[:lower:]' | tr -c 'a-z0-9-' '-' | cut -c1-50)"
    run_probe_pods+=("$pod")
    local uid_gid="1000:1000" probe_uid="1000" probe_gid="1000" mount_yaml="" mount_paths_yaml="            - name: probe
              mountPath: /probe
              readOnly: false
" check_script=""
    case "$role" in
        media)
            uid_gid="$(k3s_uid_gid "$VALUES_FILE" media)"
            [[ -n "$uid_gid" ]] || uid_gid="1000:1000"
            probe_uid="${uid_gid%%:*}"
            probe_gid="${uid_gid##*:}"
            local own_file=".media-bootstrap-probe-${probe_run_id}-${node}"
            local peer_checks=""
            local peer
            for peer in "${media_probe_hosts[@]}"; do
                peer_checks+="while [ ! -f '/probe/data/.media-bootstrap-probe-${probe_run_id}-${peer}' ]; do
  if [ \"\$(date +%s)\" -ge \"\$deadline\" ]; then echo 'missing cross-node media probe ${peer}'; exit 1; fi
  sleep 1
done
read -r peer_value < '/probe/data/.media-bootstrap-probe-${probe_run_id}-${peer}' || { echo 'unreadable cross-node media probe ${peer}'; exit 1; }
[ \"\$peer_value\" = '${probe_run_id}-${peer}' ] || { echo 'mismatched cross-node media probe ${peer}'; exit 1; }
"
            done
            check_script="set -eu
test -d /probe/data || { echo 'missing media data directory'; exit 1; }
test -d /probe/tmp || { echo 'missing media tmp directory'; exit 1; }
test \"\$(stat -c '%u:%g' /probe/data)\" = '${uid_gid}' || { echo \"media export owner mismatch: \$(stat -c '%u:%g' /probe/data)\"; exit 1; }
printf '%s\n' '${probe_run_id}-${node}' > '/probe/data/${own_file}'
sync '/probe/data/${own_file}'
touch /probe/tmp/.probe-\$\$ && sync /probe/tmp/.probe-\$\$ && rm -f /probe/tmp/.probe-\$\$
deadline=\$(( \$(date +%s) + 60 ))
${peer_checks}sync /probe/data
echo \"NODE_EPOCH=\$(date +%s)\""
            mount_yaml="    - name: probe
      nfs:
        server: ${MEDIA_HOST}
        path: ${MEDIA_EXPORT_DIR}
"
            ;;
        media-cleanup)
            uid_gid="$(k3s_uid_gid "$VALUES_FILE" media)"
            [[ -n "$uid_gid" ]] || uid_gid="1000:1000"
            probe_uid="${uid_gid%%:*}"
            probe_gid="${uid_gid##*:}"
            local own_file=".media-bootstrap-probe-${probe_run_id}-${node}"
            check_script="set -eu
if [ -f '/probe/data/${own_file}' ]; then
  rm -f '/probe/data/${own_file}'
fi
find /probe/data -maxdepth 1 -type f -name '.media-bootstrap-probe-*' ! -name '.media-bootstrap-probe-${probe_run_id}-*' -delete 2>/dev/null || true
sync /probe/data
echo 'cleaned ${own_file} (and stale probe markers)'"
            mount_paths_yaml="            - name: probe
              mountPath: /probe/data
              readOnly: false
"
            mount_yaml="    - name: probe
      nfs:
        server: ${MEDIA_HOST}
        path: ${MEDIA_EXPORT_DIR}/data
"
            ;;
        backup)
            uid_gid="$(k3s_uid_gid "$VALUES_FILE" backup)"
            [[ -n "$uid_gid" ]] || uid_gid="1000:1000"
            probe_uid="${uid_gid%%:*}"
            probe_gid="${uid_gid##*:}"
            check_script="set -eu
test -d /probe || { echo 'missing backup export'; exit 1; }
touch /probe/.probe-\$\$ && sync /probe/.probe-\$\$ && rm -f /probe/.probe-\$\$
test \"\$(stat -c '%u:%g' /probe)\" = '${uid_gid}' || { echo \"backup export owner mismatch: \$(stat -c '%u:%g' /probe)\"; exit 1; }
echo \"NODE_EPOCH=\$(date +%s)\""
            mount_yaml="    - name: probe
      nfs:
        server: ${BACKUP_HOST}
        path: ${BACKUP_EXPORT_DIR}
"
            ;;
        registry)
            check_script="set -eu
timeout 5 bash -c '</dev/tcp/${REGISTRY_HOST}/${K3S_REGISTRY_PORT:-5000}' || { echo 'registry port unreachable'; exit 1; }
echo NODE_EPOCH=\$(date +%s)"
            mount_paths_yaml=""
            ;;
        keydir)
            probe_uid="$KEY_UID"
            probe_gid="$KEY_GID"
            check_script="set -eu
test -d /probe || exit 1
mode=\$(stat -c '%a' /probe)
test \"\$mode\" = '700' || { echo \"key dir mode \$mode != 700\"; exit 1; }
owner=\$(stat -c '%u:%g' /probe)
test \"\$owner\" = '${KEY_UID}:${KEY_GID}' || { echo \"key dir owner \$owner mismatch\"; exit 1; }
echo NODE_EPOCH=\$(date +%s)"
            mount_yaml="    - name: probe
      hostPath:
        path: ${HOST_AUTH_KEY_DIR}
        type: Directory
"
            ;;
    esac
    cat >"${work}/${pod}.yaml" <<YAML
apiVersion: v1
kind: Pod
metadata:
  name: ${pod}
  namespace: ${NAMESPACE}
  labels:
    app.kubernetes.io/name: k3s-probe
spec:
  restartPolicy: Never
  automountServiceAccountToken: false
  nodeSelector:
    kubernetes.io/hostname: "${node}"
  tolerations:
    - operator: Exists
  securityContext:
    runAsNonRoot: true
    runAsUser: ${probe_uid}
    runAsGroup: ${probe_gid}
    seccompProfile:
      type: RuntimeDefault
  containers:
    - name: probe
      image: "${probe_image}"
      imagePullPolicy: IfNotPresent
      command: ["/bin/sh", "-c"]
      args:
        - |
$(printf '%s\n' "$check_script" | sed 's/^/          /')
      securityContext:
        allowPrivilegeEscalation: false
        readOnlyRootFilesystem: true
        capabilities:
          drop: ["ALL"]
      volumeMounts:
${mount_paths_yaml}        - name: tmp
          mountPath: /tmp
  volumes:
    - name: tmp
      emptyDir:
        medium: Memory
${mount_yaml}
YAML
    "${KUBECTL[@]}" -n "$NAMESPACE" delete pod "$pod" --ignore-not-found --wait=true >/dev/null 2>&1 || true
    "${KUBECTL[@]}" -n "$NAMESPACE" apply -f "${work}/${pod}.yaml" >/dev/null
    local deadline=$(( $(date +%s) + 180 )) phase=""
    while (( $(date +%s) < deadline )); do
        phase="$("${KUBECTL[@]}" -n "$NAMESPACE" get pod "$pod" -o jsonpath='{.status.phase}' 2>/dev/null || true)"
        case "$phase" in
            Succeeded|Failed) break ;;
        esac
        sleep 2
    done
    if [[ "$phase" != "Succeeded" ]]; then
        "${KUBECTL[@]}" -n "$NAMESPACE" logs "$pod" >&2 2>/dev/null || true
        "${KUBECTL[@]}" -n "$NAMESPACE" delete pod "$pod" --ignore-not-found >/dev/null 2>&1 || true
        fail "Node probe (${role}) failed on ${node}. Repair the export/registry/key-host prerequisite and rerun k3s-bootstrap.sh."
    fi
    node_epoch="$("${KUBECTL[@]}" -n "$NAMESPACE" logs "$pod" 2>/dev/null | sed -nE 's/^NODE_EPOCH=([0-9]+).*/\1/p' | head -n1)"
    "${KUBECTL[@]}" -n "$NAMESPACE" delete pod "$pod" --ignore-not-found --wait=false >/dev/null 2>&1 || true
    if [[ -n "$node_epoch" ]]; then
        local drift=$(( $(date +%s) - node_epoch ))
        (( drift < 0 )) && drift=$(( -drift ))
        (( drift <= 5 )) || fail "Node ${node} clock differs from operator host by ${drift}s (>5s). Fix NTP before deployment."
    fi
}

# Publish/cross-read media probe files on all declared nodes concurrently so
# each pod waits for every peer's token file; cleanup then runs on each
# owner node before backup/registry/key probes complete bootstrap.
media_probe_failed=0
media_probe_pids=()
media_markers_pending=true
for host in "${media_probe_hosts[@]}"; do
    probe_node "$host" media >"${work}/media-probe-${host}.log" 2>&1 &
    media_probe_pids+=("$!")
done
for index in "${!media_probe_pids[@]}"; do
    pid="${media_probe_pids[$index]}"
    host="${media_probe_hosts[$index]}"
    if ! wait "$pid"; then
        media_probe_failed=1
        cat "${work}/media-probe-${host}.log" >&2 || true
    fi
done
if (( media_probe_failed != 0 )); then
    for host in "${media_probe_hosts[@]}"; do
        probe_node "$host" media-cleanup >/dev/null 2>&1 ||
            warn "Could not clean media probe markers on ${host}; stale cleanup runs on the next bootstrap."
    done
    media_markers_pending=false
    fail "Multi-node media probe failed; repair the shared export/visibility prerequisite and rerun k3s-bootstrap.sh."
fi
for host in "${media_probe_hosts[@]}"; do
    probe_node "$host" media-cleanup
done
media_markers_pending=false
while IFS= read -r host; do
    [[ -n "$host" ]] || continue
    probe_node "$host" backup
    probe_node "$host" registry
done <<<"$declared_hosts"
probe_node "$AUTH_KEY_HOST" keydir

# Local operator clock sanity too.
if command -v timedatectl >/dev/null 2>&1; then
    [[ "$(timedatectl show -p NTPSynchronized --value 2>/dev/null || true)" == "yes" ]] ||
        fail "NTP is not synchronized on the operator host (timedatectl NTPSynchronized != yes)."
fi

if ! "${KUBECTL[@]}" get crd postgresclusters.postgres-operator.crunchydata.com >/dev/null 2>&1; then
    fail "Crunchy Postgres Operator (PGO) CRD is not installed. Install the approved pinned PGO/pgBackRest release before bootstrap/deploy."
fi

if [[ "$LOCAL_HOSTNAME" == "$BACKUP_TIMER_HOST" ]]; then
    deployment_name="${DEPLOYMENT_NAME:-$(basename "$PROJECT_DIR")}"
    DEPLOYMENT_NAME="$deployment_name" install_host_backup_timer "web-deploy-k3s-backup" "${SUBMODULE_DIR}/scripts/k3s-backup.sh" ||
        fail "Could not install/verify the K3s host backup timer on ${BACKUP_TIMER_HOST}."
else
    info "Host backup timer is installed/verified when k3s-deploy.sh runs on ${BACKUP_TIMER_HOST} (current host ${LOCAL_HOSTNAME})."
fi

# Write generated fleet role metadata (non-secret) only after node/key/probe,
# PGO, and timer checks have passed so failed checks leave no metadata mutation.
k3s_ops_write_role_metadata || fail "Could not write fleet role metadata."
success "Role metadata converged: $(k3s_ops_role_metadata_path)"

success "K3s bootstrap checks passed; namespace ${NAMESPACE} and fleet assets are ready."
info "Next: build/push images and run k3s-deploy.sh on ${BACKUP_TIMER_HOST}; provision keys on ${AUTH_KEY_HOST} via k3s-auth-keys-provision.sh before auth starts."
