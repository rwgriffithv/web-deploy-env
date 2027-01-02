#!/usr/bin/env bash
#
# scripts/k3s/bootstrap.sh
#
# Sole owner of stable K3s deployment state: env-file initialization (same
# contract as Compose), canonical declaration validation, identity persistence,
# namespace/PV/deployment-dir/key-lock guards, active-key runtime Secrets,
# initdb-owner ConfigMap, preflight probe checks, and the bootstrap-state stamp.
# Deploy owns runtime artifacts (images/digests/PGO/initdb Job/Helm/timer).
#
set -euo pipefail

SCRIPT_DIR="$(cd -- "$(dirname -- "$(readlink -f "${BASH_SOURCE[0]}")")" && pwd)"
SUBMODULE_DIR="$(cd -- "${SCRIPT_DIR}/../.." && pwd)"

# shellcheck source=lib/logging.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/logging.sh"
# shellcheck source=lib/project-root.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/project-root.sh"
# shellcheck source=lib/env.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/env.sh"
# shellcheck source=lib/env-init.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/env-init.sh"
# shellcheck source=lib/catalog.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/catalog.sh"
# shellcheck source=lib/deployment-name.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/deployment-name.sh"
# shellcheck source=lib/k3s-config.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/k3s-config.sh"
# shellcheck source=lib/k3s-runtime.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/k3s-runtime.sh"
# shellcheck source=lib/k3s-idempotency.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/k3s-idempotency.sh"
# shellcheck source=lib/k3s-ops.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/k3s-ops.sh"
# shellcheck source=lib/k3s-readiness.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/k3s-readiness.sh"
# shellcheck source=lib/backup-config.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/backup-config.sh"

usage() {
    cat <<'EOF'
Usage: k3s/bootstrap.sh [--values FILE]

Initializes the shared deployment env-file contract, validates the canonical
K3s declaration, derives and persists DEPLOYMENT_NAME, and converges stable
K3s state: namespace/identity markers, derived cluster-scoped backup/media PVs,
active deployment dirs/auth-key lock, active-key Secrets/ConfigMaps, and the
bootstrap-state stamp. Verifies storage/registry/NTP/key-host prerequisites.
Does not build images, deploy workloads, or install timers.
EOF
}

VALUES_ARG=""
while [[ $# -gt 0 ]]; do
    case "$1" in
        --values)
            [[ $# -ge 2 ]] || fail "--values requires a file path."
            VALUES_ARG="$2"
            shift
            ;;
        -h|--help) usage; exit 0 ;;
        *) fail "Unknown argument: $1" ;;
    esac
    shift
done

# Phase 1: resolve project/values without identity, validate canonical
# declaration/selection/seed parity, then env-init active files/secrets.
k3s_runtime_pre_env_init "$VALUES_ARG"
k3s_validate_lifecycle_declaration "$VALUES_FILE" "$PROJECT_DIR" "$SUBMODULE_DIR" "$CATALOG" ||
    fail "K3s declaration validation failed."
mapfile -t SELECTED_OPTIONAL < <(k3s_composition_services "$VALUES_FILE")
init_deployment_env_files "${SUBMODULE_DIR}" "${PROJECT_DIR}" "${SELECTED_OPTIONAL[@]}" ||
    fail "Deployment env-file initialization failed."
load_env "$ENV_FILE"

# Phase 2: identity/runtime derivation from reloaded .env (requires non-empty
# DOMAIN before any cluster mutation or image build). Bootstrap persists the
# derived DEPLOYMENT_NAME cache; other scripts recompute read-only.
K3S_RUNTIME_PREINIT=true k3s_runtime_init "$VALUES_FILE"
persist_env_value "$ENV_FILE" DEPLOYMENT_NAME "$DEPLOYMENT_NAME"

k3s_ops_require_values
k3s_ops_require_cluster_tools
require_host "K3s bootstrap"

KUBECTL=("$KUBECTL_BIN")
"${KUBECTL[@]}" version --client >/dev/null 2>&1 || fail "kubectl is not usable (${KUBECTL_BIN})."

# Namespace ensure is the first cluster-touching/mutating step.
k3s_ops_ensure_namespace || fail "Namespace ${NAMESPACE} guard failed."

k3s_readiness_check_declared_nodes "$VALUES_FILE" "$KUBECTL_BIN" ||
    fail "K3s node readiness barrier failed; register/repair all declared nodes before bootstrap."
declared_hosts="$(k3s_hosts "$VALUES_FILE")" || fail "Invalid hostRoles in ${VALUES_FILE}."

probe_image="${K3S_PROBE_IMAGE:-}"
if [[ ! "$probe_image" =~ @sha256:[0-9a-f]{64}$ ]]; then
    fail "K3S_PROBE_IMAGE must be a digest-pinned image reference (for example registry.example/probe@sha256:...); unpinned external images are not allowed in bootstrap probe Pods. The image must include sh, bash, timeout, stat, date, sync, touch, and rm."
fi
export K3S_PROBE_IMAGE="$probe_image"

# Ensure active deployment directories/auth-key lock and cluster-scoped PVs.
k3s_ops_ensure_deployment_dirs || fail "Could not ensure active deployment directories/auth-key lock."
k3s_ops_ensure_pv backup || fail "Could not ensure backup PV."
if [[ "${MEDIA_SELECTED:-false}" == true ]]; then
    k3s_ops_ensure_pv media || fail "Could not ensure media PV."
fi

# Local key-host directory permissions when running on the key host.
if [[ "$LOCAL_HOSTNAME" == "$AUTH_KEY_HOST" ]]; then
    [[ -d "$HOST_AUTH_KEY_DIR" ]] || fail "Host auth key directory is missing on ${AUTH_KEY_HOST}: ${HOST_AUTH_KEY_DIR}. Run k3s/setup-host.sh then k3s/bootstrap.sh on that host."
    [[ "$(stat -c '%a' "$HOST_AUTH_KEY_DIR")" == "700" ]] ||
        fail "Host auth key directory ${HOST_AUTH_KEY_DIR} must be mode 0700."
    [[ "$(stat -c '%u:%g' "$HOST_AUTH_KEY_DIR")" == "${KEY_UID}:${KEY_GID}" ]] ||
        fail "Host auth key directory ${HOST_AUTH_KEY_DIR} must be owned by ${KEY_UID}:${KEY_GID}."
    [[ -f "${HOST_AUTH_KEY_DIR}/.key-ops.lock" && ! -L "${HOST_AUTH_KEY_DIR}/.key-ops.lock" ]] ||
        fail "Host auth key lock ${HOST_AUTH_KEY_DIR}/.key-ops.lock is missing."
    while IFS= read -r key_file; do
        [[ -n "$key_file" ]] || continue
        [[ ! -L "$key_file" ]] || fail "Auth key file must not be a symlink: ${key_file}"
        [[ "$(stat -c '%a' "$key_file")" == "600" ]] ||
            fail "Auth key file ${key_file} must be mode 0600."
    done < <(find "$HOST_AUTH_KEY_DIR" -maxdepth 1 -type f ! -name '.key-ops.lock' -print 2>/dev/null || true)
fi

work="$(mktemp -d "${TMPDIR:-/tmp}/k3s-bootstrap.XXXXXX")"
umask 077
run_probe_pods=()
media_markers_pending=false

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

########################################
# Active-key stable Secrets and ConfigMaps
########################################
postgres_service="postgres-primary.${NAMESPACE}.svc.cluster.local"
dsn_for() { printf 'postgres://%s:%s@%s:5432/%s?sslmode=verify-full&sslrootcert=/etc/pgo-ca/ca.crt' "$1" "$2" "$postgres_service" "$3"; }

k3s_apply_secret_from_values() {
    local name="$1" file="$2"
    k3s_ops_apply_secret_if_changed "$name" "$file" ||
        fail "Could not apply Secret ${name}."
}

{
    printf 'POSTGRES_USER=%s\n' "${POSTGRES_USER:-postgres}"
    printf 'POSTGRES_PASSWORD=%s\n' "${POSTGRES_PASSWORD:?POSTGRES_PASSWORD missing}"
    while IFS=: read -r role db password_env url_env; do
        [[ -n "$role" ]] || continue
        password="${!password_env:-}"
        [[ -n "$password" ]] || fail "${password_env} is required for active DB role ${role} (run k3s/bootstrap.sh env-init or set it in .env)."
        printf '%s=%s\n' "$password_env" "$password"
        printf '%s=%s\n' "$url_env" "$(dsn_for "$role" "$password" "$db")"
    done < <(catalog_db_role_specs "$CATALOG" "${SELECTED_OPTIONAL[@]}")
} >"${work}/db-secret.env"
k3s_apply_secret_from_values app-db-credentials "${work}/db-secret.env"
cp "${work}/db-secret.env" "${work}/postgres-app-secrets.env"
k3s_apply_secret_from_values postgres-app-secrets "${work}/postgres-app-secrets.env"

message_cursor_key=""
if printf '%s\n' "${SELECTED_OPTIONAL[@]:-}" | grep -Fxq message; then
    message_cursor_key="${MESSAGE_CURSOR_KEY:-}"
    if [[ -z "$message_cursor_key" ]]; then
        message_cursor_key="$(env_value "${PROJECT_DIR}/.env.message" MESSAGE_CURSOR_KEY)" ||
            fail "MESSAGE_CURSOR_KEY is required in ${PROJECT_DIR}/.env.message."
    fi
fi
{
    printf 'AUTH_API_TOKEN=%s\n' "${AUTH_API_TOKEN:?AUTH_API_TOKEN missing in .env}"
    for svc in "${SELECTED_OPTIONAL[@]}"; do
        [[ -n "$svc" ]] || continue
        token_key="${svc^^}_API_TOKEN"
        token_val="${!token_key:-}"
        [[ -n "$token_val" ]] || fail "${token_key} is required for selected service ${svc} in .env."
        printf '%s=%s\n' "$token_key" "$token_val"
    done
    if printf '%s\n' "${SELECTED_OPTIONAL[@]:-}" | grep -Fxq message; then
        printf 'MESSAGE_CURSOR_KEY=%s\n' "$message_cursor_key"
    fi
} >"${work}/tokens.env"
k3s_apply_secret_from_values platform-service-tokens "${work}/tokens.env"

message_selected=false
if printf '%s\n' "${SELECTED_OPTIONAL[@]:-}" | grep -Fxq message; then
    message_selected=true
fi
k3s_ops_render_app_runtime_env "${work}/runtime.env" "$message_selected" ||
    fail "Could not render app-runtime-secrets values."
k3s_apply_secret_from_values app-runtime-secrets "${work}/runtime.env"

[[ -n "${TUNNEL_TOKEN:-}" ]] || fail "TUNNEL_TOKEN is required in .env for the tunnel release."
printf 'TUNNEL_TOKEN=%s\n' "$TUNNEL_TOKEN" >"${work}/tunnel.env"
k3s_apply_secret_from_values tunnel-secrets "${work}/tunnel.env"

# Operator-owned seed secret: apply .env.seed values as-is (never pruned or
# sanitized by scripts); .env.seed is always created by env-init.
k3s_apply_secret_from_values app-seed-secrets "${PROJECT_DIR}/.env.seed"

# initdb-owner ConfigMap with the provisioning script and bootstrap-owned
# active roles file (strict role:database:passwordEnv lines).
python3 "${SUBMODULE_DIR}/scripts/lib/compose_state.py" emit-initdb "$PROJECT_DIR" "$SUBMODULE_DIR" "${work}/initdb.roles" ||
    fail "Could not render active initdb roles file."
k3s_ops_apply_configmap_files initdb-owner \
    "01-provision.sh=${SUBMODULE_DIR}/docker/initdb/01-provision.sh" \
    "initdb.roles=${work}/initdb.roles" ||
    fail "Could not apply initdb-owner ConfigMap."

# Storage/export/fsync/UID/NTP/registry checks run from every declared node
# through one-shot probe Pods that have no service-account token.
probe_run_id="$(printf '%s-%s-%s' "$(date +%s)" "$$" "${RANDOM:-0}")"
media_probe_hosts=()
if [[ "${MEDIA_SELECTED:-false}" == true ]]; then
    while IFS= read -r host; do
        [[ -n "$host" ]] && media_probe_hosts+=("$host")
    done <<<"$declared_hosts"
fi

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
root=/probe/${K3S_RESOURCE_NAME}
test -d \"\$root\" || { echo 'missing deployment key dir'; exit 1; }
test ! -L \"\$root\"
test \"\$(stat -c '%a' \"\$root\")\" = '700' || { echo 'key dir mode mismatch'; exit 1; }
test \"\$(stat -c '%u:%g' \"\$root\")\" = '${KEY_UID}:${KEY_GID}' || { echo 'key dir owner mismatch'; exit 1; }
test -f \"\$root/.key-ops.lock\" || { echo 'missing key-ops lock'; exit 1; }
test ! -L \"\$root/.key-ops.lock\"
test \"\$(stat -c '%a' \"\$root/.key-ops.lock\")\" = '600' || { echo 'key-ops lock mode mismatch'; exit 1; }
test \"\$(stat -c '%u:%g' \"\$root/.key-ops.lock\")\" = '${KEY_UID}:${KEY_GID}' || { echo 'key-ops lock owner mismatch'; exit 1; }
echo NODE_EPOCH=\$(date +%s)"
            mount_yaml="    - name: probe
      hostPath:
        path: ${HOST_AUTH_KEY_ROOT}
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
        fail "Node probe (${role}) failed on ${node}. Repair the export/registry/key-host prerequisite and rerun k3s/bootstrap.sh."
    fi
    node_epoch="$("${KUBECTL[@]}" -n "$NAMESPACE" logs "$pod" 2>/dev/null | sed -nE 's/^NODE_EPOCH=([0-9]+).*/\1/p' | head -n1)"
    "${KUBECTL[@]}" -n "$NAMESPACE" delete pod "$pod" --ignore-not-found --wait=false >/dev/null 2>&1 || true
    if [[ -n "$node_epoch" ]]; then
        local drift=$(( $(date +%s) - node_epoch ))
        (( drift < 0 )) && drift=$(( -drift ))
        (( drift <= 5 )) || fail "Node ${node} clock differs from operator host by ${drift}s (>5s). Fix NTP before deployment."
    fi
}

if [[ "${MEDIA_SELECTED:-false}" == true ]]; then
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
        fail "Multi-node media probe failed; repair the shared export/visibility prerequisite and rerun k3s/bootstrap.sh."
    fi
    for host in "${media_probe_hosts[@]}"; do
        probe_node "$host" media-cleanup
    done
    media_markers_pending=false
fi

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

# Write generated fleet role metadata (non-secret), then the bootstrap-state
# stamp last after every stable object/dir/PV succeeded.
k3s_ops_write_role_metadata || fail "Could not write fleet role metadata."
success "Role metadata converged: $(k3s_ops_role_metadata_path)"

k3s_ops_write_bootstrap_state || fail "Could not write bootstrap-state stamp."
success "Bootstrap state converged: web-deploy-bootstrap-state"

success "K3s bootstrap complete; namespace ${NAMESPACE} and stable deployment state are ready."
info "Next: build/push images and run k3s/deploy.sh on ${BACKUP_TIMER_HOST}; provision keys on ${AUTH_KEY_HOST} via k3s/auth-keys-provision.sh before auth starts."
