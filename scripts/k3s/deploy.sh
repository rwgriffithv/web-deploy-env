#!/usr/bin/env bash
#
# scripts/k3s/deploy.sh
#
# K3s runtime deployment owner: verifies bootstrap-provisioned state read-only,
# builds/pushes active catalog images and resolves digests, applies PGO
# PostgresCluster and active-role initdb Job, renders per-invocation runtime
# Helm override values, rolls out platform/app charts directly from the parent
# canonical values, and reconciles the per-deployment host backup timer last.
# It never runs env-init or mutates stable Secrets/ConfigMaps/namespace/PVs/
# deployment dirs.
#
# Hook functions below are invoked indirectly by scripts/lib/schema-reset.sh.
# shellcheck disable=SC2317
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
# shellcheck source=lib/backup-config.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/backup-config.sh"
# shellcheck source=lib/host-timer.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/host-timer.sh"
# shellcheck source=lib/docker.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/docker.sh"
# shellcheck source=lib/base-images.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/base-images.sh"
# shellcheck source=lib/state.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/state.sh"
# shellcheck source=lib/lifecycle-lock.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/lifecycle-lock.sh"
# shellcheck source=lib/backup-state.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/backup-state.sh"
# shellcheck source=lib/schema-reset.sh
# shellcheck disable=SC1091
source "${SUBMODULE_DIR}/scripts/lib/schema-reset.sh"

# Capture the shell-only confirmation before k3s_runtime_init loads .env;
# env-file values for RESET_SCHEMAS_CONFIRM are ignored.
SHELL_RESET_SCHEMAS_CONFIRM="${RESET_SCHEMAS_CONFIRM:-}"

usage() {
    cat <<'EOF'
Usage: k3s/deploy.sh [--values FILE] [--skip-build] [--reset-schemas LIST]

Options:
  --values FILE         K3s values content override (canonical
                        <project>/k3s-values.yaml declaration still required)
  --skip-build          Reuse recorded image digests without building/pushing
  --reset-schemas LIST  Breaking-schema reset (comma-separated active DB
                        services) requiring a stopped deployment and explicit
                        confirmation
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
            [[ $# -ge 2 ]] || fail "--reset-schemas requires a comma-separated target list."
            RESET_SCHEMAS="$2"
            shift
            ;;
        -h|--help) usage; exit 0 ;;
        *) fail "Unknown argument: $1" ;;
    esac
    shift
done

k3s_runtime_init "$VALUES_ARG"
k3s_validate_lifecycle_declaration "$VALUES_FILE" "$PROJECT_DIR" "$SUBMODULE_DIR" "$CATALOG" ||
    fail "K3s declaration validation failed."
k3s_ops_require_values
k3s_ops_require_cluster_tools
require_host "K3s deploy"
k3s_require_backup_timer_host "K3s deploy"

[[ -f "${PROJECT_DIR}/Caddyfile.app" ]] ||
    fail "Parent-owned ${PROJECT_DIR}/Caddyfile.app is required for the app release."

# Validate timer path inputs early (before builds/PGO/Helm/timer).
host_timer_canonical_path "project directory" "$PROJECT_DIR" >/dev/null ||
    fail "Project directory path is invalid for the K3s host backup timer."
host_timer_canonical_path "values file" "$VALUES_FILE" >/dev/null ||
    fail "K3s values file path is invalid for the K3s host backup timer."
host_timer_canonical_path "backup script" "${SUBMODULE_DIR}/scripts/k3s/backup.sh" >/dev/null ||
    fail "K3s backup script path is invalid for the K3s host backup timer."
if [[ -n "${HOST_TIMER_KUBECONFIG:-}" ]]; then
    host_timer_canonical_path "kubeconfig" "$HOST_TIMER_KUBECONFIG" >/dev/null ||
        fail "KUBECONFIG path is invalid for the K3s host backup timer."
elif [[ -r /etc/web-deploy/k3s-admin.conf ]]; then
    host_timer_canonical_path "kubeconfig" /etc/web-deploy/k3s-admin.conf >/dev/null ||
        fail "Installed kubeconfig path is invalid for the K3s host backup timer."
fi

# Serialize deploy/reset/backup/restore for this namespace/deployment.
if ! lifecycle_lock_acquire "$STATE_DIR" "$NAMESPACE"; then
    fail "Another lifecycle operation is running for namespace '${NAMESPACE}' (lock: $(lifecycle_lock_path "$STATE_DIR" "$NAMESPACE"))."
fi
trap 'lifecycle_lock_release; popd >/dev/null 2>&1 || true' EXIT

# Verify-only preflight: fail closed before any build/push/PGO/Helm/timer
# mutation when bootstrap-owned state is missing, stale, or mismatched.
k3s_ops_verify_bootstrap_prereqs ||
    fail "Bootstrap state verification failed; run k3s/bootstrap.sh then k3s/deploy.sh."

auth_secret_pending="$("${KUBECTL_BIN}" -n "$NAMESPACE" get secret auth-signing-keys -o jsonpath='{.data.pending-operation\.json}' 2>/dev/null || true)"
if ! "${KUBECTL_BIN}" -n "$NAMESPACE" get secret auth-signing-keys >/dev/null 2>&1; then
    fail "auth-signing-keys Secret is missing. On ${AUTH_KEY_HOST} run ./web-deploy-env/scripts/k3s/auth-keys-provision.sh before deploying auth."
fi
[[ -z "$auth_secret_pending" ]] ||
    fail "auth-signing-keys Secret illegally contains pending-operation.json; repackage from the finalized host key directory."
if ! "${KUBECTL_BIN}" get crd postgresclusters.postgres-operator.crunchydata.com >/dev/null 2>&1; then
    fail "Crunchy Postgres Operator CRD is not installed. Install the approved PGO/pgBackRest platform, then rerun k3s/deploy.sh."
fi

mapfile -t SELECTED_SERVICES < <(k3s_composition_services "$VALUES_FILE")
mapfile -t REQUIRED_IMAGES < <(k3s_required_images "$VALUES_FILE")
(( ${#REQUIRED_IMAGES[@]} > 0 )) || fail "No active catalog images resolved for ${VALUES_FILE}."

# Per-invocation runtime scratch (never bootstrap state).
RUNTIME_ROOT="${STATE_DIR}/k3s/runtime"
mkdir -p "$RUNTIME_ROOT"
chmod 700 "$RUNTIME_ROOT"
find "$RUNTIME_ROOT" -mindepth 1 -maxdepth 1 -exec rm -rf -- {} +
RUNTIME_DIR="${RUNTIME_ROOT}/$(date -u +%Y%m%dT%H%M%SZ)-$$"
mkdir -p "$RUNTIME_DIR"
chmod 700 "$RUNTIME_DIR"

k3s_run_initdb_job() {
    local job manifest postgres_image
    job="postgres-initdb-$(date -u +%Y%m%d%H%M%S)-$$"
    manifest="${RUNTIME_DIR}/${job}.yaml"
    postgres_image="${POSTGRES_IMAGE:-$(k3s_ops_image_ref postgresInitdb)}"
    k3s_ops_render_initdb_job "$manifest" "$job" "$postgres_image" ||
        fail "Could not render active-role initdb Job from bootstrap initdb-owner ConfigMap."
    "${KUBECTL_BIN}" -n "$NAMESPACE" apply -f "$manifest" >/dev/null ||
        fail "Could not apply initdb Job ${job}."
    if ! k3s_ops_wait_job "$job" 320; then
        "${KUBECTL_BIN}" -n "$NAMESPACE" logs "job/${job}" --all-containers >&2 2>/dev/null || true
        k3s_ops_job_cleanup "$job"
        fail "initdb Job ${job} failed; inspect logs and rerun k3s/deploy.sh."
    fi
    k3s_ops_job_cleanup "$job"
}

########################################
# Guarded breaking-schema reset
########################################
if [[ -n "$RESET_SCHEMAS" ]]; then
    mapfile -t present_reset_db_services < <(catalog_active_db_services "$CATALOG" "${SELECTED_SERVICES[@]}") ||
        fail "Unable to derive reset targets from catalog."
    # shellcheck disable=SC2034 # consumed by sourced schema-reset.sh hooks
    RESET_SHELL_CONFIRM="$SHELL_RESET_SCHEMAS_CONFIRM"
    # shellcheck disable=SC2034 # consumed by sourced schema-reset.sh hooks
    RESET_DEPLOYMENT_NAME="$DEPLOYMENT_NAME"
    RESET_STATE_ROOT="$STATE_DIR"
    RESET_PRIMARY_POD=""
    schema_reset_parse_targets "$CATALOG" "$RESET_SCHEMAS" "${present_reset_db_services[@]}" ||
        fail "--reset-schemas target validation failed."

    info "Breaking-schema reset targets: ${RESET_TARGETS_ARR[*]} (logical DBs: ${RESET_DATABASES_ARR[*]})."
    info "This drops/recreates ONLY those logical databases via the single initdb owner; media, keys, backups, and other DBs are preserved."

    reset_assert_stopped() {
        local running
        running="$("${KUBECTL_BIN}" -n "$NAMESPACE" get pods --field-selector=status.phase=Running -o name 2>/dev/null |
            grep -Ev '^(pod/)?postgres-' || true)"
        if [[ -n "$running" ]]; then
            printf 'schema reset: cannot reset while workloads are running in namespace %s: %s. Tear down workloads first (k3s/down.sh) and keep PostgreSQL available.\n' \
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
        BACKUP_PRERESET=true BACKUP_OFFLINE=true "${SCRIPT_DIR}/backup.sh" --values "$VALUES_FILE"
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
IMAGE_REGISTRY_PREFIX="$(k3s_image_registry "$VALUES_FILE")"
# shellcheck disable=SC2153 # REGISTRY_HOST is exported by sourced k3s-runtime.sh
[[ -n "$IMAGE_REGISTRY_PREFIX" ]] || IMAGE_REGISTRY_PREFIX="${REGISTRY_HOST}:5000/web-deploy"
IMAGE_REGISTRY_PREFIX="${IMAGE_REGISTRY_PREFIX%/}"
export IMAGE_REGISTRY_PREFIX

resolve_registry_digest() {
    local name="$1" prefix="${2:-$(k3s_ops_repo_prefix)}" repo_path registry_host headers digest
    prefix="${prefix%/}"
    registry_host="${prefix%%/*}"
    repo_path="${prefix#*/}/${name}"
    headers="$(curl -fsSI \
        -H 'Accept: application/vnd.docker.distribution.manifest.v2+json' \
        -H 'Accept: application/vnd.oci.image.manifest.v1+json' \
        -H 'Accept: application/vnd.docker.distribution.manifest.list.v2+json' \
        -H 'Accept: application/vnd.oci.image.index.v1+json' \
        "http://${registry_host}/v2/${repo_path}/manifests/latest")" ||
        fail "Could not resolve pushed image digest for ${repo_path} from ${registry_host}."
    digest="$(printf '%s' "$headers" | tr -d '\r' |
        awk -F': ' 'tolower($1)=="docker-content-digest" { print $2 }' | tail -n1)"
    [[ "$digest" =~ ^sha256:[0-9a-f]{64}$ ]] || return 1
    printf '%s' "$digest"
}

build_push_image() {
    local name="$1" tag="$2"
    shift 2
    local prefix repo full digest
    prefix="$(k3s_ops_repo_prefix)"
    repo="$(k3s_ops_repo_name "$name")"
    full="${prefix%/}/${repo}:latest"
    info "Building and pushing ${repo} (${full})..."
    docker build -t "$full" "$@" >/dev/null
    docker push "$full" >/dev/null
    digest="$(resolve_registry_digest "$repo" "$prefix")"
    [[ "$digest" =~ ^sha256:[0-9a-f]{64}$ ]] ||
        fail "Registry returned invalid digest for ${name}: '${digest}'."
    IMAGE_DIGEST_OVERRIDES["$tag"]="$digest"
}

build_pinned_image() {
    local tag="$1" upstream="$2" repo
    repo="$(k3s_ops_repo_name "$tag")"
    local prefix full digest
    prefix="$(k3s_ops_repo_prefix)"
    full="${prefix%/}/${repo}:latest"
    docker pull "$upstream" >/dev/null
    docker tag "$upstream" "$full"
    docker push "$full" >/dev/null
    digest="$(resolve_registry_digest "$repo" "$prefix")"
    [[ "$digest" =~ ^sha256:[0-9a-f]{64}$ ]] ||
        fail "Registry returned invalid digest for ${tag}: '${digest}'."
    IMAGE_DIGEST_OVERRIDES["$tag"]="$digest"
}

if [[ "$SKIP_BUILD" == true ]]; then
    info "Skipping image build/push (--skip-build)."
    for svc in "${REQUIRED_IMAGES[@]}"; do
        k3s_ops_image_digest "$svc" >/dev/null ||
            fail "Recorded image digest for ${svc} is missing; run k3s/deploy.sh without --skip-build."
    done
else
    command -v docker >/dev/null 2>&1 || fail "Docker is required to build/push fleet images."
    require_docker
    command -v curl >/dev/null 2>&1 || fail "curl is required to resolve registry image digests."
    curl -fsS "http://${REGISTRY_HOST}:${K3S_REGISTRY_PORT:-5000}/v2/" >/dev/null ||
        fail "Pinned registry at ${REGISTRY_HOST}:${K3S_REGISTRY_PORT:-5000} is unreachable; run k3s/setup-host.sh on the registry host."
    # shellcheck disable=SC2034 # consumed by sourced base-images.sh/docker.sh
    FORCE_OVERWRITE=true
    build_production_base_images "${SUBMODULE_DIR}" "$(k3s_ops_repo_prefix)"
    declare -A IMAGE_DIGEST_OVERRIDES=()
    for svc in "${REQUIRED_IMAGES[@]}"; do
        case "$svc" in
            auth)
                build_push_image auth auth \
                    -f "${SUBMODULE_DIR}/docker/Dockerfile.go-service" \
                    --build-arg "IMAGE_REGISTRY=$(k3s_ops_repo_prefix)" \
                    --build-arg SERVICE_DIR=services/auth-server \
                    "${SUBMODULE_DIR}" ;;
            media)
                build_push_image media media \
                    -f "${SUBMODULE_DIR}/services/media-server/Dockerfile" \
                    --build-arg "IMAGE_REGISTRY=$(k3s_ops_repo_prefix)" \
                    "${SUBMODULE_DIR}" ;;
            message)
                build_push_image message message \
                    -f "${SUBMODULE_DIR}/docker/Dockerfile.go-service" \
                    --build-arg "IMAGE_REGISTRY=$(k3s_ops_repo_prefix)" \
                    --build-arg SERVICE_DIR=services/message-server \
                    "${SUBMODULE_DIR}" ;;
            speech)
                build_push_image speech speech \
                    -f "${SUBMODULE_DIR}/services/speech-server/Dockerfile" \
                    --build-arg "IMAGE_REGISTRY=$(k3s_ops_repo_prefix)" \
                    "${SUBMODULE_DIR}" ;;
            opsTools)
                build_push_image opsTools opsTools \
                    -f "${SUBMODULE_DIR}/docker/Dockerfile.ops-tools" \
                    --build-arg "IMAGE_REGISTRY=$(k3s_ops_repo_prefix)" \
                    "${SUBMODULE_DIR}" ;;
            app)
                build_push_image app app \
                    -f "${PROJECT_DIR}/Dockerfile" --target prod \
                    --build-arg "IMAGE_REGISTRY=$(k3s_ops_repo_prefix)" \
                    "${PROJECT_DIR}" ;;
            caddy)
                build_push_image caddy caddy \
                    -f "${PROJECT_DIR}/Dockerfile" --target caddy \
                    --build-arg "IMAGE_REGISTRY=$(k3s_ops_repo_prefix)" \
                    "${PROJECT_DIR}" ;;
            tunnel)
                build_pinned_image tunnel "${TUNNEL_UPSTREAM_IMAGE:-cloudflare/cloudflared:2026.12.2}" ;;
            postgresInitdb)
                build_pinned_image postgresInitdb "${POSTGRES_UPSTREAM_IMAGE:-postgres:17.6-trixie}" ;;
            *)
                fail "No build recipe for active catalog image key '${svc}'." ;;
        esac
    done

    digest_file="$(k3s_ops_image_digest_file)"
    mkdir -p "$(dirname -- "$digest_file")"
    chmod 700 "${STATE_DIR}/k3s" 2>/dev/null || true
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
# Render provenance inputs (PGO, caddy, runtime Helm overrides)
########################################
POSTGRES_IMAGE="${POSTGRES_IMAGE:-$(k3s_ops_image_ref postgresInitdb)}"

########################################
# PGO PostgresCluster + initdb
########################################
archive_mode="on"
if [[ "$BACKUP_PERIOD" == "off" ]]; then
    archive_mode="off"
fi
backup_repo_path="${K3S_PGBACKREST_REPO_PATH:-/pgbackrest}"
backup_pv="$(k3s_ops_backup_pv_name)"
max_connections="${K3S_PG_MAX_CONNECTIONS:-400}"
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
    fail "PostgreSQL max_connections (${max_connections}) is not above the worst-case connection budget (${budget}) for the active services; raise K3S_PG_MAX_CONNECTIONS or lower pools/replicas."
info "PostgreSQL connection budget: ${budget}; max_connections=${max_connections}."
k3s_render_template "${SUBMODULE_DIR}/deploy/k3s/postgres/postgrescluster.yaml.tmpl" \
    "${RUNTIME_DIR}/postgrescluster.yaml" \
    "ARCHIVE_MODE=${archive_mode}" \
    "BACKUP_REPO_PATH=${backup_repo_path}" \
    "BACKUP_PV=${backup_pv}" \
    "MAX_CONNECTIONS=${max_connections}"
"${KUBECTL_BIN}" -n "$NAMESPACE" apply -f "${RUNTIME_DIR}/postgrescluster.yaml" >/dev/null

info "Waiting for PostgreSQL primary readiness..."
"${KUBECTL_BIN}" -n "$NAMESPACE" wait --for=condition=Ready pod \
    -l postgres-operator.crunchydata.com/cluster=postgres,postgres-operator.crunchydata.com/role=master \
    --timeout=300s >/dev/null ||
    fail "PostgreSQL primary did not become Ready; inspect the PostgresCluster status."

k3s_run_initdb_job

# Shared filtered Caddyfile from the single renderer owner.
python3 "${SUBMODULE_DIR}/scripts/lib/compose_state.py" render-caddyfile \
    "$PROJECT_DIR" "$SUBMODULE_DIR" "${RUNTIME_DIR}/Caddyfile.composed" ||
    fail "Shared filtered Caddyfile render failed."

# Runtime Helm overrides: derived non-parent values only, serialized through
# yq (mandatory YAML serializer). Parent -f VALUES_FILE is applied first.
digest_args=()
for svc in "${REQUIRED_IMAGES[@]}"; do
    digest_args+=("${svc}=${DIGESTS[$svc]}")
done
media_pv=""
if printf '%s\n' "${SELECTED_SERVICES[@]:-}" | grep -Fxq media; then
    media_pv="$(k3s_ops_media_pv_name)"
fi
PUBLIC_ORIGIN="$PUBLIC_ORIGIN" \
IMAGE_REGISTRY="$IMAGE_REGISTRY_PREFIX" \
MEDIA_PV="$media_pv" \
DB_OPEN="$open_conns" DB_IDLE="$idle_conns" DB_LOCK="$lock_conns" \
python3 - "${RUNTIME_DIR}/platform.json" "${digest_args[@]}" <<'PY'
import json
import os
import sys

out = sys.argv[1]
digests = {}
for pair in sys.argv[2:]:
    key, _, value = pair.partition("=")
    if key:
        digests[key] = value
database = {
    "maxOpenConns": int(os.environ["DB_OPEN"]),
    "maxIdleConns": int(os.environ["DB_IDLE"]),
    "lockMaxConns": int(os.environ["DB_LOCK"]),
}
secrets = {
    "database": "postgres-app-secrets",
    "serviceTokens": "platform-service-tokens",
    "authSigningKeys": "auth-signing-keys",
}
doc = {
    "publicOrigin": os.environ["PUBLIC_ORIGIN"],
    "imageRegistry": os.environ["IMAGE_REGISTRY"],
    "imageDigests": digests,
    "database": database,
    "secrets": secrets,
}
if os.environ.get("MEDIA_PV"):
    doc["media"] = {"pvName": os.environ["MEDIA_PV"]}
with open(out, "w", encoding="utf-8") as handle:
    json.dump(doc, handle, sort_keys=True)
    handle.write("\n")
PY
yq -o=yaml . "${RUNTIME_DIR}/platform.json" >"${RUNTIME_DIR}/platform-values.yaml" ||
    fail "Failed to serialize platform runtime Helm values with yq."

PUBLIC_ORIGIN="$PUBLIC_ORIGIN" \
IMAGE_REGISTRY="$IMAGE_REGISTRY_PREFIX" \
DB_OPEN="$open_conns" DB_IDLE="$idle_conns" DB_LOCK="$lock_conns" \
python3 - "${RUNTIME_DIR}/app.json" "${digest_args[@]}" <<'PY'
import json
import os
import sys

out = sys.argv[1]
digests = {}
for pair in sys.argv[2:]:
    key, _, value = pair.partition("=")
    if key:
        digests[key] = value
doc = {
    "publicOrigin": os.environ["PUBLIC_ORIGIN"],
    "imageRegistry": os.environ["IMAGE_REGISTRY"],
    "imageDigests": digests,
    "database": {
        "maxOpenConns": int(os.environ["DB_OPEN"]),
        "maxIdleConns": int(os.environ["DB_IDLE"]),
        "lockMaxConns": int(os.environ["DB_LOCK"]),
    },
    "secrets": {
        "database": "postgres-app-secrets",
        "serviceTokens": "platform-service-tokens",
        "appRuntime": "app-runtime-secrets",
        "seed": "app-seed-secrets",
        "tunnel": "tunnel-secrets",
    },
}
with open(out, "w", encoding="utf-8") as handle:
    json.dump(doc, handle, sort_keys=True)
    handle.write("\n")
PY
yq -o=yaml . "${RUNTIME_DIR}/app.json" >"${RUNTIME_DIR}/app-values.yaml" ||
    fail "Failed to serialize app runtime Helm values with yq."

# Active route snippet inputs (auth core + selected optional).
declare -a ROUTE_SERVICES=()
while IFS= read -r svc; do
    [[ -n "$svc" ]] || continue
    route="$(catalog_service_field "$CATALOG" "$svc" routeSnippet || true)"
    [[ -n "$route" ]] || continue
    snippet="${SUBMODULE_DIR}/deploy/compose/caddy/services/${route}"
    [[ -s "$snippet" ]] || fail "Missing or empty Caddy route snippet for ${svc}: ${snippet}"
    ROUTE_SERVICES+=("$svc")
done < <(catalog_active_services "$CATALOG" "${SELECTED_SERVICES[@]}")

########################################
# Helm releases (native merge: parent values first, runtime override second)
########################################
helm_common=(
    --namespace "$NAMESPACE"
    --wait
    --atomic
    --timeout 15m
)

info "Deploying platform release (active: auth ${SELECTED_SERVICES[*]:-none optional})..."
platform_args=(
    upgrade --install platform "${SUBMODULE_DIR}/deploy/k3s/charts/platform"
    "${helm_common[@]}"
    -f "$VALUES_FILE"
    -f "${RUNTIME_DIR}/platform-values.yaml"
)
"$HELM_BIN" "${platform_args[@]}" ||
    fail "Platform release rollout failed; Helm rolled back the workload objects. Inspect status and rerun k3s/deploy.sh."

while IFS= read -r svc; do
    [[ -n "$svc" ]] || continue
    chart="$(catalog_service_field "$CATALOG" "$svc" chart || true)"
    [[ "$chart" == "platform" ]] || continue
    "${KUBECTL_BIN}" -n "$NAMESPACE" rollout status "deployment/${svc}" --timeout=300s >/dev/null ||
        fail "Deployment ${svc} is not ready after platform rollout."
done < <(catalog_active_services "$CATALOG" "${SELECTED_SERVICES[@]}")

info "Deploying app release (app/caddy/tunnel + standardized seed)..."
app_args=(
    upgrade --install app "${SUBMODULE_DIR}/deploy/k3s/charts/app"
    "${helm_common[@]}"
    -f "$VALUES_FILE"
    -f "${RUNTIME_DIR}/app-values.yaml"
    --set-file "caddy.caddyfile=${RUNTIME_DIR}/Caddyfile.composed"
    --set-file "caddy.appConfig=${PROJECT_DIR}/Caddyfile.app"
)
for svc in "${ROUTE_SERVICES[@]}"; do
    route="$(catalog_service_field "$CATALOG" "$svc" routeSnippet)"
    app_args+=(--set-file "caddy.snippets.${svc}=${SUBMODULE_DIR}/deploy/compose/caddy/services/${route}")
done
"$HELM_BIN" "${app_args[@]}" ||
    fail "App release rollout failed; Helm rolled back workload objects (seed/DDL/Secret effects are not rolled back)."

while IFS= read -r svc; do
    [[ -n "$svc" ]] || continue
    chart="$(catalog_service_field "$CATALOG" "$svc" chart || true)"
    [[ "$chart" == "app" ]] || continue
    "${KUBECTL_BIN}" -n "$NAMESPACE" rollout status "deployment/${svc}" --timeout=300s >/dev/null ||
        fail "Deployment ${svc} is not ready after app rollout."
done < <(catalog_active_services "$CATALOG" "${SELECTED_SERVICES[@]}")

########################################
# Host backup timer (backup-timer-host only; reconciled last)
########################################
TIMER_SERVICE_BASE="web-deploy-k3s-backup-${K3S_RESOURCE_NAME}"
if [[ "$BACKUP_PERIOD" == "off" ]]; then
    info "BACKUP_PERIOD=off: removing ${TIMER_SERVICE_BASE} timer and rendering PGO archive_mode=off (already applied)."
else
    info "Installing host backup timer ${TIMER_SERVICE_BASE} on ${BACKUP_TIMER_HOST}..."
fi
install_k3s_backup_timer "$TIMER_SERVICE_BASE" "${SUBMODULE_DIR}/scripts/k3s/backup.sh" "$VALUES_FILE" ||
    fail "Could not reconcile the K3s host backup timer ${TIMER_SERVICE_BASE}."

success "K3s deployment complete in namespace ${NAMESPACE}."
"$HELM_BIN" list --namespace "$NAMESPACE" 2>/dev/null || true
"$HELM_BIN" history platform --namespace "$NAMESPACE" 2>/dev/null | tail -n 3 || true
"$HELM_BIN" history app --namespace "$NAMESPACE" 2>/dev/null | tail -n 3 || true
