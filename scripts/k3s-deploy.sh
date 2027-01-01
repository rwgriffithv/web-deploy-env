#!/usr/bin/env bash
#
# scripts/k3s-deploy.sh
#
# Ordered K3s rollout owner: resolves immutable image digests, verifies
# PostgreSQL/key/seed preconditions, applies the PGO PostgresCluster, rolls out
# the single `platform` release (selected composition.services; speech is
# included for web-starter-app), then the `app` release, and installs/removes
# the host backup timer on the declared backup-timer-host.
#
# Hook functions below are invoked indirectly by scripts/lib/schema-reset.sh.
# shellcheck disable=SC2317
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
# shellcheck source=lib/k3s-registry.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/k3s-registry.sh"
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
# shellcheck source=lib/catalog.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/catalog.sh"
# shellcheck source=lib/state.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/state.sh"
# shellcheck source=lib/lifecycle-lock.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/lifecycle-lock.sh"
# shellcheck source=lib/backup-state.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/backup-state.sh"
# shellcheck source=lib/schema-reset.sh
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/lib/schema-reset.sh"

# Capture the shell-only confirmation before k3s_runtime_init loads .env;
# env-file values for RESET_SCHEMAS_CONFIRM are ignored.
SHELL_RESET_SCHEMAS_CONFIRM="${RESET_SCHEMAS_CONFIRM:-}"

usage() {
    cat <<'EOF'
Usage: k3s-deploy.sh [--values FILE] [--skip-build] [--reset-schemas LIST]

Options:
  --values FILE         Fleet values file (default K3S_VALUES_FILE or
                        deploy/k3s/values/starter-values.yaml)
  --skip-build          Reuse recorded image digests without building/pushing
  --reset-schemas LIST  Breaking-schema reset (auth,media,message,speech,app)
                        requiring a stopped deployment and explicit confirmation
  -h, --help            Show this help
EOF
}

VALUES_ARG=""
SKIP_BUILD=false
RESET_SCHEMAS=""
while [[ $# -gt 0 ]]; do
    case "$1" in
        --values)
            [[ $# -ge 2 ]] || fail "--values requires a file path."
            VALUES_ARG="$2"
            shift
            ;;
        --skip-build)
            SKIP_BUILD=true
            ;;
        --reset-schemas)
            [[ $# -ge 2 ]] || fail "--reset-schemas requires a comma-separated target list (auth,media,message,speech,app)."
            RESET_SCHEMAS="$2"
            shift
            ;;
        -h|--help) usage; exit 0 ;;
        *) fail "Unknown argument: $1" ;;
    esac
    shift
done

k3s_runtime_init "$VALUES_ARG"
k3s_ops_require_values
k3s_ops_require_cluster_tools
require_host "K3s deploy"

k3s_backup_config_init "$VALUES_FILE" || fail "Invalid fleet backup configuration in ${VALUES_FILE}."
deployment_name="$DEPLOYMENT_NAME"
if [[ -z "${deployment_name:-}" ]]; then
    if [[ -f "${PROJECT_DIR}/.env" ]]; then
        deployment_name="$(env_value "${PROJECT_DIR}/.env" DEPLOYMENT_NAME || true)"
    fi
fi
DEPLOYMENT_NAME="${deployment_name:-$(basename "$PROJECT_DIR")}"
export DEPLOYMENT_NAME

if [[ -z "$BACKUP_TIMER_HOST" || "$LOCAL_HOSTNAME" != "$BACKUP_TIMER_HOST" ]]; then
    fail "K3s deploy must run on the declared backup-timer-host '${BACKUP_TIMER_HOST}' (current host '${LOCAL_HOSTNAME}') so the host backup timer can be installed and verified locally."
fi
PUBLIC_ORIGIN="$(k3s_value "$VALUES_FILE" publicOrigin)"
[[ -n "$PUBLIC_ORIGIN" ]] || fail "values publicOrigin is required (for example https://starter.example.com)."
IMAGE_REGISTRY_PREFIX="$(k3s_image_registry "$VALUES_FILE")"
# shellcheck disable=SC2153
[[ -n "$IMAGE_REGISTRY_PREFIX" ]] || IMAGE_REGISTRY_PREFIX="${REGISTRY_HOST}:5000/web-deploy"
IMAGE_REGISTRY_PREFIX="${IMAGE_REGISTRY_PREFIX%/}"
export IMAGE_REGISTRY_PREFIX

mapfile -t SELECTED_SERVICES < <(k3s_composition_services "$VALUES_FILE")
(( ${#SELECTED_SERVICES[@]} > 0 )) || fail "composition.services is empty in ${VALUES_FILE}."
declare -A SERVICE_SELECTED=()
for svc in "${SELECTED_SERVICES[@]}"; do
    case "$svc" in
        auth|media|message|speech) SERVICE_SELECTED["$svc"]=1 ;;
        *) fail "Unsupported composition service '${svc}' in ${VALUES_FILE}." ;;
    esac
done
mapfile -t REQUIRED_IMAGES < <(k3s_required_images "$VALUES_FILE")

# Serialize deploy/reset/backup/restore for this namespace/deployment.
if ! lifecycle_lock_acquire "$STATE_DIR" "$NAMESPACE"; then
    fail "Another lifecycle operation is running for namespace '${NAMESPACE}' (lock: $(lifecycle_lock_path "$STATE_DIR" "$NAMESPACE"))."
fi
trap 'lifecycle_lock_release; popd >/dev/null 2>&1 || true' EXIT

WORK_DIR="${STATE_DIR}/k3s"
mkdir -p "$WORK_DIR"
chmod 700 "$WORK_DIR"
CATALOG="${SUBMODULE_DIR}/deploy/service-catalog.json"

k3s_run_initdb_job() {
    local job
    job="postgres-initdb-$(date -u +%Y%m%d%H%M%S)-$$"
    local postgres_image="${POSTGRES_IMAGE:-$(k3s_ops_image_ref postgresInitdb)}"
    k3s_render_template "${SUBMODULE_DIR}/deploy/k3s/postgres/initdb-job.yaml.tmpl" "${WORK_DIR}/${job}.yaml" \
        "JOB_NAME=${job}" \
        "NAMESPACE=${NAMESPACE}" \
        "POSTGRES_IMAGE=${postgres_image}" \
        "POSTGRES_HOST=postgres-primary.${NAMESPACE}.svc.cluster.local" \
        "INITDB_SECRET=postgres-app-secrets" \
        "PGO_SUPERUSER_SECRET=postgres-pguser-postgres" \
        "PGO_CA_SECRET=postgres-cluster-cert"
    "${KUBECTL_BIN}" -n "$NAMESPACE" apply -f "${WORK_DIR}/${job}.yaml" >/dev/null
    if ! k3s_ops_wait_job "$job" 320; then
        "${KUBECTL_BIN}" -n "$NAMESPACE" logs "job/${job}" --all-containers >&2 2>/dev/null || true
        k3s_ops_job_cleanup "$job"
        fail "initdb Job ${job} failed; inspect logs and rerun k3s-deploy.sh."
    fi
    k3s_ops_job_cleanup "$job"
}

########################################
# Guarded breaking-schema reset
########################################
if [[ -n "$RESET_SCHEMAS" ]]; then
    catalog_validate_selection "$CATALOG" "${SELECTED_SERVICES[@]}" ||
        fail "composition.services in ${VALUES_FILE} is invalid."
    present_reset_db_services="$(backup_db_services "$CATALOG" app "${SELECTED_SERVICES[@]}")" ||
        fail "Unable to derive reset targets from catalog."
    # shellcheck disable=SC2034 # consumed by sourced schema-reset.sh hooks
    RESET_SHELL_CONFIRM="$SHELL_RESET_SCHEMAS_CONFIRM"
    # shellcheck disable=SC2034 # consumed by sourced schema-reset.sh hooks
    RESET_DEPLOYMENT_NAME="$DEPLOYMENT_NAME"
    RESET_STATE_ROOT="$STATE_DIR"
    RESET_PRIMARY_POD=""
    schema_reset_parse_targets "$CATALOG" "$RESET_SCHEMAS" "$present_reset_db_services" ||
        fail "--reset-schemas target validation failed."

    info "Breaking-schema reset targets: ${RESET_TARGETS_ARR[*]} (logical DBs: ${RESET_DATABASES_ARR[*]})."
    info "This drops/recreates ONLY those logical databases via the single initdb owner; media, keys, backups, and other DBs are preserved."

    reset_assert_stopped() {
        local running
        running="$("${KUBECTL_BIN}" -n "$NAMESPACE" get pods --field-selector=status.phase=Running -o name 2>/dev/null |
            grep -Ev '^(pod/)?postgres-' || true)"
        if [[ -n "$running" ]]; then
            printf 'schema reset: cannot reset while workloads are running in namespace %s: %s. Tear down workloads first (k3s-down.sh) and keep PostgreSQL available.\n' \
                "$NAMESPACE" "${running//$'\n'/, }" >&2
            return 1
        fi
        return 0
    }
    reset_prepare_primary() {
        return 0
    }
    reset_primary_ready() {
        local lines line name phase ready count=0 chosen=""
        lines="$("${KUBECTL_BIN}" -n "$NAMESPACE" get pods \
            -l postgres-operator.crunchydata.com/cluster=postgres,postgres-operator.crunchydata.com/role=master \
            -o jsonpath='{range .items[*]}{.metadata.name}{" "}{.status.phase}{" "}{.status.conditions[?(@.type=="Ready")].status}{"\n"}{end}' 2>/dev/null || true)"
        while IFS= read -r line; do
            [[ -n "$line" ]] || continue
            # shellcheck disable=SC2086
            set -- $line
            name="${1:-}"
            phase="${2:-}"
            ready="${3:-}"
            [[ -n "$name" ]] || continue
            if [[ -n "$phase" && "$phase" != "Running" ]]; then
                continue
            fi
            if [[ -n "$ready" && "$ready" != "True" ]]; then
                continue
            fi
            count=$((count + 1))
            chosen="$name"
        done <<<"$lines"
        if (( count != 1 )); then
            printf 'schema reset: expected exactly one ready PGO PostgreSQL primary, found %s.\n' "$count" >&2
            return 1
        fi
        RESET_PRIMARY_POD="$chosen"
        return 0
    }
    reset_run_pre_backup() {
        BACKUP_PRERESET=true BACKUP_OFFLINE=true "${SCRIPT_DIR}/k3s-backup.sh" --values "$VALUES_FILE"
    }
    reset_drop_db() {
        local db="$1"
        info "Dropping logical database '${db}'..."
        "${KUBECTL_BIN}" -n "$NAMESPACE" exec "$RESET_PRIMARY_POD" -c database -- \
            psql -v ON_ERROR_STOP=1 -U "${POSTGRES_USER:-postgres}" -d postgres \
            -c "DROP DATABASE IF EXISTS \"${db}\" WITH (FORCE);" >/dev/null || {
            printf 'schema reset: failed to drop database %q.\n' "$db" >&2
            return 1
        }
    }
    reset_run_initdb() {
        k3s_run_initdb_job
    }
    reset_record_path() {
        schema_reset_default_record_path "$RESET_STATE_ROOT"
    }

    schema_reset_orchestrate || fail "--reset-schemas aborted; partial state is recorded in ${RESET_RECORD_PATH:-${RESET_STATE_ROOT}}."
    success "Schema reset complete; record: ${RESET_RECORD_PATH}"
    exit 0
fi

########################################
# Image build, push, digest resolution
########################################
resolve_registry_digest() {
    local name="$1" headers repo_prefix registry_host digest
    if [[ "$IMAGE_REGISTRY_PREFIX" == */* ]]; then
        registry_host="${IMAGE_REGISTRY_PREFIX%%/*}"
        repo_prefix="${IMAGE_REGISTRY_PREFIX#*/}"
    else
        registry_host="${IMAGE_REGISTRY_PREFIX}"
        repo_prefix=""
    fi
    local repo="${name}"
    [[ -z "$repo_prefix" ]] || repo="${repo_prefix}/${name}"
    headers="$(curl -fsSI \
        -H 'Accept: application/vnd.docker.distribution.manifest.v2+json' \
        -H 'Accept: application/vnd.oci.image.manifest.v1+json' \
        -H 'Accept: application/vnd.docker.distribution.manifest.list.v2+json' \
        -H 'Accept: application/vnd.oci.image.index.v1+json' \
        "http://${registry_host}/v2/${repo}/manifests/latest")" ||
        fail "Could not resolve pushed image digest for ${repo} from ${registry_host}."
    digest="$(printf '%s' "$headers" | tr -d '\r' |
        awk -F': ' 'tolower($1)=="docker-content-digest" { print $2 }' | tail -n1)"
    [[ "$digest" =~ ^sha256:[0-9a-f]{64}$ ]] || return 1
    printf '%s' "$digest"
}

build_push_image() {
    local name="$1" tag="$2"
    shift 2
    local repo full digest
    repo="$(k3s_ops_repo_name "$name")"
    full="${IMAGE_REGISTRY_PREFIX}/${repo}:latest"
    info "Building and pushing ${repo} (${full})..."
    docker build -t "$full" "$@" >/dev/null
    docker push "$full" >/dev/null
    digest="$(resolve_registry_digest "$repo")"
    [[ "$digest" =~ ^sha256:[0-9a-f]{64}$ ]] ||
        fail "Registry returned invalid digest for ${name}: '${digest}'."
    IMAGE_DIGEST_OVERRIDES["$tag"]="$digest"
}

if [[ "$SKIP_BUILD" == true ]]; then
    info "Skipping image build/push (--skip-build)."
    for svc in "${REQUIRED_IMAGES[@]}"; do
        k3s_ops_image_digest "$svc" >/dev/null || fail "Recorded image digest for ${svc} is missing; run k3s-deploy.sh without --skip-build."
    done
else
    command -v docker >/dev/null 2>&1 || fail "Docker is required to build/push fleet images."
    require_docker
    command -v curl >/dev/null 2>&1 || fail "curl is required to resolve registry image digests."
    curl -fsS "http://${REGISTRY_HOST}:5000/v2/" >/dev/null ||
        fail "Pinned registry at ${REGISTRY_HOST}:5000 is unreachable; run k3s-setup-host.sh on the registry host."
    # Rebuild toolkit bases in dependency order under the fleet image registry
    # so every rollout's service/template builds use the current owner
    # Dockerfiles (never a stale local :latest base).
    # Consumed by build_image_if_needed in lib/docker.sh.
    # shellcheck disable=SC2034
    FORCE_OVERWRITE=true
    build_toolkit_base_images "${SUBMODULE_DIR}" "${IMAGE_REGISTRY_PREFIX}"
    declare -A IMAGE_DIGEST_OVERRIDES=()
    if [[ -n "${SERVICE_SELECTED[auth]:-}" ]]; then
        build_push_image auth auth \
            -f "${SUBMODULE_DIR}/docker/Dockerfile.go-service" \
            --build-arg "IMAGE_REGISTRY=${IMAGE_REGISTRY_PREFIX}" \
            --build-arg SERVICE_DIR=services/auth-server \
            "${SUBMODULE_DIR}"
    fi
    if [[ -n "${SERVICE_SELECTED[media]:-}" ]]; then
        build_push_image media media \
            -f "${SUBMODULE_DIR}/services/media-server/Dockerfile" \
            --build-arg "IMAGE_REGISTRY=${IMAGE_REGISTRY_PREFIX}" \
            "${SUBMODULE_DIR}"
    fi
    if [[ -n "${SERVICE_SELECTED[message]:-}" ]]; then
        build_push_image message message \
            -f "${SUBMODULE_DIR}/docker/Dockerfile.go-service" \
            --build-arg "IMAGE_REGISTRY=${IMAGE_REGISTRY_PREFIX}" \
            --build-arg SERVICE_DIR=services/message-server \
            "${SUBMODULE_DIR}"
    fi
    if [[ -n "${SERVICE_SELECTED[speech]:-}" ]]; then
        build_push_image speech speech \
            -f "${SUBMODULE_DIR}/services/speech-server/Dockerfile" \
            --build-arg "IMAGE_REGISTRY=${IMAGE_REGISTRY_PREFIX}" \
            "${SUBMODULE_DIR}"
    fi
    build_push_image opsTools opsTools \
        -f "${SUBMODULE_DIR}/docker/Dockerfile.ops-tools" \
        --build-arg "IMAGE_REGISTRY=${IMAGE_REGISTRY_PREFIX}" \
        "${SUBMODULE_DIR}"
    build_push_image app app \
        -f "${PROJECT_DIR}/Dockerfile" --target prod \
        --build-arg "IMAGE_REGISTRY=${IMAGE_REGISTRY_PREFIX}" \
        "${PROJECT_DIR}"
    build_push_image caddy caddy \
        -f "${PROJECT_DIR}/Dockerfile" --target caddy \
        --build-arg "IMAGE_REGISTRY=${IMAGE_REGISTRY_PREFIX}" \
        "${PROJECT_DIR}"
    # Tunnel image is pinned upstream; push it into the pinned registry.
    tunnel_upstream="${TUNNEL_UPSTREAM_IMAGE:-cloudflare/cloudflared:2026.12.2}"
    docker pull "$tunnel_upstream" >/dev/null
    docker tag "$tunnel_upstream" "${IMAGE_REGISTRY_PREFIX}/tunnel:latest"
    docker push "${IMAGE_REGISTRY_PREFIX}/tunnel:latest" >/dev/null
    tunnel_digest="$(resolve_registry_digest tunnel)"
    [[ "$tunnel_digest" =~ ^sha256:[0-9a-f]{64}$ ]] ||
        fail "Registry returned invalid digest for tunnel: '${tunnel_digest}'."
    IMAGE_DIGEST_OVERRIDES[tunnel]="$tunnel_digest"
    # Local pinned PostgreSQL image for provisioning helper Jobs (never pull
    # directly from an external registry in cluster Jobs).
    postgres_upstream="${POSTGRES_UPSTREAM_IMAGE:-postgres:17.6-trixie}"
    docker pull "$postgres_upstream" >/dev/null
    docker tag "$postgres_upstream" "${IMAGE_REGISTRY_PREFIX}/postgres-initdb:latest"
    docker push "${IMAGE_REGISTRY_PREFIX}/postgres-initdb:latest" >/dev/null
    postgres_digest="$(resolve_registry_digest postgres-initdb)"
    [[ "$postgres_digest" =~ ^sha256:[0-9a-f]{64}$ ]] ||
        fail "Registry returned invalid digest for postgres-initdb: '${postgres_digest}'."
    IMAGE_DIGEST_OVERRIDES[postgresInitdb]="$postgres_digest"

    digest_file="$(k3s_ops_image_digest_file)"
    digest_file_tmp="$(mktemp "${digest_file}.XXXXXX")"
    {
        for svc in "${REQUIRED_IMAGES[@]}"; do
            printf '%s_DIGEST=%s\n' "$svc" "${IMAGE_DIGEST_OVERRIDES[$svc]}"
        done
    } >"$digest_file_tmp"
    chmod 600 "$digest_file_tmp"
    idempotency_write_if_changed "$digest_file" "$digest_file_tmp" 600 ||
        { rm -f "$digest_file_tmp"; fail "Could not write image digest file ${digest_file}."; }
    rm -f "$digest_file_tmp"
    if [[ "$IDEMPOTENCY_CHANGED" == true ]]; then
        info "Updated image digest file: ${digest_file}"
    else
        info "Image digest file unchanged: ${digest_file}"
    fi
fi

declare -A DIGESTS=()
for svc in "${REQUIRED_IMAGES[@]}"; do
    DIGESTS["$svc"]="$(k3s_ops_image_digest "$svc")"
done

########################################
# Namespace / key / config preconditions
########################################
"${KUBECTL_BIN}" -n "$NAMESPACE" get namespace "$NAMESPACE" >/dev/null 2>&1 ||
    fail "Namespace ${NAMESPACE} is missing. Run k3s-bootstrap.sh first."
if [[ -n "${SERVICE_SELECTED[auth]:-}" ]]; then
    if ! "${KUBECTL_BIN}" -n "$NAMESPACE" get secret auth-signing-keys >/dev/null 2>&1; then
        fail "auth-signing-keys Secret is missing. On ${AUTH_KEY_HOST} run ./web-deploy-env/scripts/k3s-auth-keys-provision.sh before deploying auth."
    fi
    marker="$("${KUBECTL_BIN}" -n "$NAMESPACE" get secret auth-signing-keys -o jsonpath='{.data.pending-operation\.json}' 2>/dev/null || true)"
    [[ -z "$marker" ]] || fail "auth-signing-keys Secret illegally contains pending-operation.json; repackage from the finalized host key directory."
fi

########################################
# PGO PostgresCluster + initdb
########################################
if ! "${KUBECTL_BIN}" get crd postgresclusters.postgres-operator.crunchydata.com >/dev/null 2>&1; then
    fail "Crunchy Postgres Operator CRD is not installed. Install the approved PGO/pgBackRest platform, then rerun k3s-deploy.sh."
fi
archive_mode="on"
if [[ "$BACKUP_PERIOD" == "off" ]]; then
    archive_mode="off"
fi
backup_repo_path="${K3S_PGBACKREST_REPO_PATH:-/pgbackrest}"
backup_pv="${K3S_BACKUP_PV:-backup-nfs-pv}"
max_connections="${K3S_PG_MAX_CONNECTIONS:-400}"
# Worst-case connection budget: every selected platform replica (plus app)
# uses its query pool, lock reserve, one health connection, and one settings
# listener for settings-bearing services; add a fixed 32-connection reserve for
# seed, provisioning, pg_dump, and PGO monitoring. Refuse to apply a cluster
# max_connections that cannot cover the rendered workload.
open_conns="${DATABASE_MAX_OPEN_CONNS:-8}"
idle_conns="${DATABASE_MAX_IDLE_CONNS:-2}"
lock_conns="${DATABASE_LOCK_MAX_CONNS:-8}"
[[ "$open_conns" =~ ^[1-9][0-9]*$ && "$lock_conns" =~ ^[1-9][0-9]*$ ]] ||
    fail "DATABASE_MAX_OPEN_CONNS and DATABASE_LOCK_MAX_CONNS must be positive integers."
[[ "$idle_conns" =~ ^[0-9]+$ ]] || fail "DATABASE_MAX_IDLE_CONNS must be a non-negative integer."
(( idle_conns <= open_conns )) ||
    fail "DATABASE_MAX_IDLE_CONNS (${idle_conns}) must not exceed DATABASE_MAX_OPEN_CONNS (${open_conns})."
[[ "$max_connections" =~ ^[1-9][0-9]*$ ]] || fail "K3S_PG_MAX_CONNECTIONS must be a positive integer."
budget="$(k3s_postgres_connection_budget "$VALUES_FILE" "$open_conns" "$lock_conns" "${SELECTED_SERVICES[@]}")" ||
    fail "Unable to compute the PostgreSQL connection budget from ${VALUES_FILE}."
(( max_connections > budget )) ||
    fail "PostgreSQL max_connections (${max_connections}) is not above the worst-case connection budget (${budget}) for ${#SELECTED_SERVICES[@]} selected services; raise K3S_PG_MAX_CONNECTIONS or lower pools/replicas."
info "PostgreSQL connection budget: ${budget}; max_connections=${max_connections}."
k3s_render_template "${SUBMODULE_DIR}/deploy/k3s/postgres/postgrescluster.yaml.tmpl" \
    "${WORK_DIR}/postgrescluster.yaml" \
    "ARCHIVE_MODE=${archive_mode}" \
    "BACKUP_REPO_PATH=${backup_repo_path}" \
    "BACKUP_PV=${backup_pv}" \
    "MAX_CONNECTIONS=${max_connections}"
"${KUBECTL_BIN}" -n "$NAMESPACE" apply -f "${WORK_DIR}/postgrescluster.yaml" >/dev/null

info "Waiting for PostgreSQL primary readiness..."
"${KUBECTL_BIN}" -n "$NAMESPACE" wait --for=condition=Ready pod \
    -l postgres-operator.crunchydata.com/cluster=postgres,postgres-operator.crunchydata.com/role=master \
    --timeout=300s >/dev/null ||
    fail "PostgreSQL primary did not become Ready; inspect the PostgresCluster status."

k3s_run_initdb_job

########################################
# Render Helm value overrides
########################################
services_yaml="[$(IFS=,; printf '%s' "${SELECTED_SERVICES[*]}" | sed 's/,/, /g')]"
{
    cat <<YAML
composition:
  services: ${services_yaml}
publicOrigin: "${PUBLIC_ORIGIN}"
imageRegistry: "${IMAGE_REGISTRY_PREFIX}"
imageDigests:
YAML
    for svc in "${SELECTED_SERVICES[@]}"; do
        printf '  %s: "%s"\n' "$svc" "${DIGESTS[$svc]}"
    done
    cat <<YAML
database:
  maxOpenConns: ${DATABASE_MAX_OPEN_CONNS:-8}
  maxIdleConns: ${DATABASE_MAX_IDLE_CONNS:-2}
  lockMaxConns: ${DATABASE_LOCK_MAX_CONNS:-8}
  listenerConnections: 1
media:
  storageClassName: web-deploy-media-nfs
  nfsServer: "${MEDIA_HOST}"
  nfsPath: "${MEDIA_EXPORT_DIR}"
uidGid:
  media: "${MEDIA_UID_GID}"
  auth: "1000:1000"
  message: "1000:1000"
  speech: "1000:1000"
secrets:
  database: postgres-app-secrets
  serviceTokens: platform-service-tokens
  authSigningKeys: auth-signing-keys
YAML
} >"${WORK_DIR}/platform-values.yaml"

cat >"${WORK_DIR}/app-values.yaml" <<YAML
composition:
  services: ${services_yaml}
publicOrigin: "${PUBLIC_ORIGIN}"
imageRegistry: "${IMAGE_REGISTRY_PREFIX}"
imageDigests:
  app: "${DIGESTS[app]}"
  caddy: "${DIGESTS[caddy]}"
  tunnel: "${DIGESTS[tunnel]}"
database:
  maxOpenConns: ${DATABASE_MAX_OPEN_CONNS:-8}
  maxIdleConns: ${DATABASE_MAX_IDLE_CONNS:-2}
  lockMaxConns: ${DATABASE_LOCK_MAX_CONNS:-8}
secrets:
  database: postgres-app-secrets
  serviceTokens: platform-service-tokens
  appRuntime: app-runtime-secrets
  seed: app-seed-secrets
  tunnel: tunnel-secrets
YAML

helm_common=(
    --namespace "$NAMESPACE"
    --wait
    --atomic
    --timeout 15m
)

info "Deploying platform release (${SELECTED_SERVICES[*]})..."
platform_args=(
    upgrade --install platform "${SUBMODULE_DIR}/deploy/k3s/charts/platform"
    "${helm_common[@]}"
    -f "$VALUES_FILE"
    -f "${WORK_DIR}/platform-values.yaml"
)
"$HELM_BIN" "${platform_args[@]}" ||
    fail "Platform release rollout failed; Helm rolled back the workload objects. Inspect status and rerun k3s-deploy.sh."

# Verify all selected platform Deployments are ready.
for svc in "${SELECTED_SERVICES[@]}"; do
    "${KUBECTL_BIN}" -n "$NAMESPACE" rollout status "deployment/${svc}" --timeout=300s >/dev/null ||
        fail "Deployment ${svc} is not ready after platform rollout."
done

[[ -f "${PROJECT_DIR}/Caddyfile.app" ]] ||
    fail "Parent-owned ${PROJECT_DIR}/Caddyfile.app is required for the app release."

# Render the composition's Caddyfile from the single shared owner by retaining
# only imports for selected services in canonical order. For the all-services
# starter composition this is byte-identical to deploy/compose/Caddyfile.
caddyfile_source="${SUBMODULE_DIR}/deploy/compose/Caddyfile"
caddyfile_rendered="${WORK_DIR}/Caddyfile.composed"
: >"$caddyfile_rendered"
while IFS= read -r line || [[ -n "$line" ]]; do
    keep=true
    if [[ "$line" =~ ^[[:space:]]*import[[:space:]]+/etc/caddy/services/([a-z]+)\.caddy[[:space:]]*$ ]]; then
        svc="${BASH_REMATCH[1]}"
        [[ -n "${SERVICE_SELECTED[$svc]:-}" ]] || keep=false
    fi
    [[ "$keep" == true ]] && printf '%s\n' "$line" >>"$caddyfile_rendered"
done <"$caddyfile_source"
grep -q 'import /etc/caddy/Caddyfile.app' "$caddyfile_rendered" ||
    fail "Rendered Caddyfile lost the parent Caddyfile.app import."
for svc in "${SELECTED_SERVICES[@]}"; do
    grep -Fq "import /etc/caddy/services/${svc}.caddy" "$caddyfile_rendered" ||
        fail "Rendered Caddyfile is missing selected service route import: ${svc}"
done

info "Deploying app release (app/caddy/tunnel)..."
app_args=(
    upgrade --install app "${SUBMODULE_DIR}/deploy/k3s/charts/app"
    "${helm_common[@]}"
    -f "$VALUES_FILE"
    -f "${WORK_DIR}/app-values.yaml"
    --set-file "caddy.caddyfile=${caddyfile_rendered}"
    --set-file "caddy.appConfig=${PROJECT_DIR}/Caddyfile.app"
)
for svc in "${SELECTED_SERVICES[@]}"; do
    snippet="${SUBMODULE_DIR}/deploy/compose/caddy/services/${svc}.caddy"
    [[ -f "$snippet" ]] || fail "Missing Caddy route fragment for ${svc}: ${snippet}"
    app_args+=(--set-file "caddy.snippets.${svc}=${snippet}")
done
"$HELM_BIN" "${app_args[@]}" ||
    fail "App release rollout failed; Helm rolled back workload objects (seed/DDL/Secret effects are not rolled back)."

for svc in app caddy tunnel; do
    "${KUBECTL_BIN}" -n "$NAMESPACE" rollout status "deployment/${svc}" --timeout=300s >/dev/null ||
        fail "Deployment ${svc} is not ready after app rollout."
done

########################################
# Host backup timer (backup-timer-host only)
########################################
if [[ "$BACKUP_PERIOD" == "off" ]]; then
    info "BACKUP_PERIOD=off: removing host backup timer and rendering PGO archive_mode=off (already applied)."
    install_host_backup_timer "web-deploy-k3s-backup" "${SUBMODULE_DIR}/scripts/k3s-backup.sh" ||
        fail "Could not remove the K3s host backup timer."
else
    info "Installing host backup timer on ${BACKUP_TIMER_HOST}..."
    install_host_backup_timer "web-deploy-k3s-backup" "${SUBMODULE_DIR}/scripts/k3s-backup.sh" ||
        fail "Could not install/verify the K3s host backup timer."
fi

success "K3s deployment complete in namespace ${NAMESPACE}."
"$HELM_BIN" list --namespace "$NAMESPACE" 2>/dev/null || true
"$HELM_BIN" history platform --namespace "$NAMESPACE" 2>/dev/null | tail -n 3 || true
"$HELM_BIN" history app --namespace "$NAMESPACE" 2>/dev/null | tail -n 3 || true
