#!/usr/bin/env bash
#
# scripts/checks/k3s-parity.sh
#
# Mandatory full real-render K3s parity gate for projects that declare K3s
# support via the canonical <project-root>/k3s-values.yaml. Reuses the Compose
# baseline check, validates the strict K3s declaration/selection contract and
# seed parity, then renders the real direct service-ID Helm platform/app charts
# and verifies current template/wiring/env/URL/port/mount/probe/grace/PDB/
# connection-budget/initdb/backup/chart invariants. Requires Docker Compose,
# Helm, yq, and python3. Current-state-only.
set -euo pipefail

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
ROOT="${K3S_PARITY_ROOT:-$(cd -- "${SCRIPT_DIR}/../.." && pwd)}"
PROJECT_DIR="${K3S_PARITY_PROJECT_DIR:-$(dirname -- "$ROOT")}"
VALUES_ARG=""
COMPOSE_FILE=""
ENV_FILE=""

usage() {
    cat <<'USAGE'
Usage: k3s-parity.sh [options]

Options:
  --root DIR           web-deploy-env root (default K3S_PARITY_ROOT or script parent)
  --project-dir DIR    deployment project root (default parent of --root)
  --values FILE        K3s values content override (canonical declaration still required)
  --compose-file FILE  Compose root override
  --env-file FILE      Compose env file override
  -h, --help           Show this help and exit
USAGE
}

while [[ $# -gt 0 ]]; do
    case "$1" in
        --root) [[ $# -ge 2 ]] || { printf 'k3s-parity: --root requires a path\n' >&2; exit 2; }; ROOT="$2"; shift ;;
        --project-dir) [[ $# -ge 2 ]] || { printf 'k3s-parity: --project-dir requires a path\n' >&2; exit 2; }; PROJECT_DIR="$2"; shift ;;
        --values) [[ $# -ge 2 ]] || { printf 'k3s-parity: --values requires a path\n' >&2; exit 2; }; VALUES_ARG="$2"; shift ;;
        --compose-file) [[ $# -ge 2 ]] || { printf 'k3s-parity: --compose-file requires a path\n' >&2; exit 2; }; COMPOSE_FILE="$2"; shift ;;
        --env-file) [[ $# -ge 2 ]] || { printf 'k3s-parity: --env-file requires a path\n' >&2; exit 2; }; ENV_FILE="$2"; shift ;;
        -h|--help) usage; exit 0 ;;
        *) printf 'k3s-parity: unknown option: %s\n' "$1" >&2; exit 2 ;;
    esac
    shift
done

ROOT="$(cd -- "$ROOT" && pwd)"
PROJECT_DIR="$(cd -- "$PROJECT_DIR" && pwd)"
COMPOSE_FILE="${COMPOSE_FILE:-${PROJECT_DIR}/docker-compose.yml}"
ENV_FILE="${ENV_FILE:-${PROJECT_DIR}/.env}"
SUBMODULE_DIR="$ROOT"
export PROJECT_DIR SUBMODULE_DIR COMPOSE_FILE ENV_FILE

die() { printf 'k3s-parity: FAIL: %s\n' "$*" >&2; exit 1; }

# shellcheck source=../lib/logging.sh
# shellcheck disable=SC1091
source "${ROOT}/scripts/lib/logging.sh"
# shellcheck source=../lib/env.sh
# shellcheck disable=SC1091
source "${ROOT}/scripts/lib/env.sh"
# shellcheck source=../lib/deployment-name.sh
# shellcheck disable=SC1091
source "${ROOT}/scripts/lib/deployment-name.sh"
# shellcheck source=../lib/catalog.sh
# shellcheck disable=SC1091
source "${ROOT}/scripts/lib/catalog.sh"
# shellcheck source=../lib/k3s-config.sh
# shellcheck disable=SC1091
source "${ROOT}/scripts/lib/k3s-config.sh"

if [[ ! -e "${PROJECT_DIR}/k3s-values.yaml" && ! -L "${PROJECT_DIR}/k3s-values.yaml" ]]; then
    die "canonical K3s declaration ${PROJECT_DIR}/k3s-values.yaml is missing; K3s parity applies only to K3s-declared projects"
fi
VALUES_FILE="$(k3s_resolve_values_path "$PROJECT_DIR" "$VALUES_ARG")" || die "unable to resolve K3s values file"
CATALOG="${ROOT}/deploy/service-catalog.json"
[[ -f "$CATALOG" ]] || die "missing service catalog ${CATALOG}"
[[ -f "$ENV_FILE" ]] || die "missing project env file ${ENV_FILE}"

for tool in docker helm yq python3; do
    command -v "$tool" >/dev/null 2>&1 || die "required tool not found: $tool"
done
docker compose version >/dev/null 2>&1 || die "Docker Compose v2 is required"

# Reuse the Compose baseline real render/validation gate.
bash "${ROOT}/scripts/checks/compose-deploy.sh" --root "$ROOT" --project-dir "$PROJECT_DIR" \
    --compose-file "$COMPOSE_FILE" --env-file "$ENV_FILE" || die "Compose baseline check failed"

# Shared lightweight declaration validator: shape/strict subset/selection/seed parity.
k3s_validate_lifecycle_declaration "$VALUES_FILE" "$PROJECT_DIR" "$ROOT" "$CATALOG" ||
    die "K3s declaration validation failed"

load_env "$ENV_FILE"
deployment_domain_require "${DOMAIN:-}" || die "DOMAIN is required in ${ENV_FILE}"
PUBLIC_ORIGIN="$(deployment_public_origin "$DOMAIN")" || die "unable to derive public origin"
expected_origin="https://${DOMAIN}"
if [[ "$PUBLIC_ORIGIN" != "$expected_origin" ]]; then
    die "public-origin derivation mismatch: deployment_public_origin gave '${PUBLIC_ORIGIN}', Compose interpolation derives '${expected_origin}'"
fi
basename_physical="$(deployment_project_basename "$PROJECT_DIR")" || die "unable to resolve project basename"
DEPLOYMENT_NAME="$(deployment_name "$basename_physical" "$DOMAIN")" || die "unable to derive deployment name"
K3S_RESOURCE_NAME="$(deployment_k8s_resource_name "$DEPLOYMENT_NAME")" || die "unable to derive K3s resource name"

mapfile -t SELECTED < <(k3s_composition_services "$VALUES_FILE")
# shellcheck disable=SC2034 # validates selection closure before rendering
mapfile -t ACTIVE < <(catalog_active_services "$CATALOG" "${SELECTED[@]}") || die "invalid selection"
[[ -e "${PROJECT_DIR}/Caddyfile.app" ]] || die "missing parent-owned ${PROJECT_DIR}/Caddyfile.app"

work="$(mktemp -d "${TMPDIR:-/tmp}/k3s-parity.XXXXXX")"
trap 'rm -rf "$work"' EXIT

# Shared filtered Caddyfile renderer (same owner as Compose bootstrap/K3s deploy).
python3 "${ROOT}/scripts/lib/compose_state.py" render-caddyfile "$PROJECT_DIR" "$ROOT" "${work}/Caddyfile" ||
    die "shared filtered Caddyfile render failed"

# Runtime Helm override values are serialized with yq (mandatory serializer).
PUBLIC_ORIGIN="$PUBLIC_ORIGIN" MEDIA_PV="media-pv-${K3S_RESOURCE_NAME}" \
yq -n '.publicOrigin = strenv(PUBLIC_ORIGIN) | .media.pvName = strenv(MEDIA_PV)' >"${work}/runtime-values.yaml" ||
    die "failed to serialize runtime Helm override values with yq"

platform_args=(template platform "${ROOT}/deploy/k3s/charts/platform" -f "$VALUES_FILE" -f "${work}/runtime-values.yaml")
platform_lint=("${ROOT}/deploy/k3s/charts/platform" -f "$VALUES_FILE" -f "${work}/runtime-values.yaml")
app_args=(template app "${ROOT}/deploy/k3s/charts/app" -f "$VALUES_FILE" -f "${work}/runtime-values.yaml"
    --set-file "caddy.caddyfile=${work}/Caddyfile"
    --set-file "caddy.appConfig=${PROJECT_DIR}/Caddyfile.app")
app_lint=("${ROOT}/deploy/k3s/charts/app" -f "$VALUES_FILE" -f "${work}/runtime-values.yaml"
    --set-file "caddy.caddyfile=${work}/Caddyfile"
    --set-file "caddy.appConfig=${PROJECT_DIR}/Caddyfile.app")

for svc in auth "${SELECTED[@]}"; do
    info_route="$(catalog_service_field "$CATALOG" "$svc" routeSnippet || true)"
    [[ -n "$info_route" ]] || continue
    snippet="${ROOT}/deploy/compose/caddy/services/${info_route}"
    [[ -s "$snippet" ]] || die "missing or empty Caddy route snippet ${snippet} for active service ${svc}"
    app_args+=(--set-file "caddy.snippets.${svc}=${snippet}")
    app_lint+=(--set-file "caddy.snippets.${svc}=${snippet}")
done

helm lint "${platform_lint[@]}" >/dev/null || die "helm lint failed for platform chart"
helm "${platform_args[@]}" >"${work}/platform.yaml" || die "helm template failed for platform chart"
helm lint "${app_lint[@]}" >/dev/null || die "helm lint failed for app chart"
helm "${app_args[@]}" >"${work}/app.yaml" || die "helm template failed for app chart"
yq -o=json ea '.' "${work}/platform.yaml" >"${work}/platform.json" || die "failed to convert platform render to JSON"
yq -o=json ea '.' "${work}/app.yaml" >"${work}/app.json" || die "failed to convert app render to JSON"

python3 - "$ROOT" "$PROJECT_DIR" "$CATALOG" "$VALUES_FILE" "${work}/platform.json" "${work}/app.json" "${work}/Caddyfile" "${work}/runtime-values.yaml" "$PUBLIC_ORIGIN" "$K3S_RESOURCE_NAME" "${SELECTED[@]}" <<'PY'
import json
import re
import sys
from pathlib import Path
from urllib.parse import urlsplit

root = Path(sys.argv[1])
project = Path(sys.argv[2])
catalog = json.loads(Path(sys.argv[3]).read_text())
values_file = Path(sys.argv[4])
platform_raw = json.loads(Path(sys.argv[5]).read_text())
app_raw = json.loads(Path(sys.argv[6]).read_text())
caddyfile = Path(sys.argv[7]).read_text()
public_origin = sys.argv[8]
resource_name = sys.argv[9]
selected = sorted(sys.argv[10:])
services = catalog.get("services") or {}
edge = catalog.get("edgePolicy") or {}
database = catalog.get("database") or {}
active = {n for n, i in services.items() if i.get("class") == "core"} | set(selected)
failures = []


def fail(msg):
    failures.append(msg)


def docs(value):
    out = []
    if isinstance(value, list):
        for item in value:
            out.extend(docs(item))
    elif isinstance(value, dict):
        if "kind" in value:
            out.append(value)
        elif isinstance(value.get("items"), list):
            for item in value["items"]:
                out.extend(docs(item))
    return out


def by_kind(items, kind):
    return [d for d in items if d.get("kind") == kind]


def by_name(items, kind):
    return {d.get("metadata", {}).get("name"): d for d in items if d.get("kind") == kind}


def container(dep):
    return ((dep.get("spec", {}).get("template", {}).get("spec", {}).get("containers")) or [{}])[0]


def env_map(container_doc):
    out = {}
    for item in container_doc.get("env") or []:
        name = item.get("name")
        if not name:
            continue
        if name in out:
            fail(f"duplicate Helm container env key: {name}")
        out[name] = item
    return out


def duration_seconds(value):
    if value is None:
        return None
    if isinstance(value, (int, float)):
        return float(value)
    m = re.fullmatch(r"([0-9]+(?:\.[0-9]+)?)(s|m|h)", str(value).strip())
    if not m:
        return None
    return float(m.group(1)) * {"s": 1.0, "m": 60.0, "h": 3600.0}[m.group(2)]


# Selection parity and topology.
platform_docs = docs(platform_raw)
app_docs = docs(app_raw)
platform_deployments = by_name(platform_docs, "Deployment")
expected_platform = sorted(n for n in active if services[n].get("chart") == "platform")
if sorted(platform_deployments) != expected_platform:
    fail(f"platform workload set mismatch: expected {expected_platform}, got {sorted(platform_deployments)}")

app_deployments = by_name(app_docs, "Deployment")
expected_app = sorted(n for n, i in services.items() if i.get("chart") == "app")
if sorted(app_deployments) != expected_app:
    fail(f"app workload set mismatch: expected {expected_app}, got {sorted(app_deployments)}")

app_jobs = by_name(app_docs, "Job")
if "app-seed" not in app_jobs:
    fail("standardized app chart missing Job/app-seed")
for name, info in services.items():
    if info.get("chart") == "app-job" and info.get("helmName") not in app_jobs:
        fail(f"missing Job/{info.get('helmName')} for {name}")

# No host exposure, hostNetwork, hostPort, or Traefik content.
for label, manifest_docs in (("platform", platform_docs), ("app", app_docs)):
    for svc in by_kind(manifest_docs, "Service"):
        if svc.get("spec", {}).get("type", "ClusterIP") != "ClusterIP":
            fail(f"{label} Service/{svc.get('metadata', {}).get('name')} is not ClusterIP")
    for dep in by_kind(manifest_docs, "Deployment"):
        pod = dep.get("spec", {}).get("template", {}).get("spec", {})
        if pod.get("hostNetwork"):
            fail(f"{label} Deployment/{dep['metadata']['name']} uses hostNetwork")
        if pod.get("automountServiceAccountToken") is not False:
            fail(f"{label} Deployment/{dep['metadata']['name']} must disable service account token automount")
        for c in pod.get("containers") or []:
            for port in c.get("ports") or []:
                if port.get("hostPort"):
                    fail(f"{label} Deployment/{dep['metadata']['name']} publishes hostPort")

# Seed Job env is the standardized app runtime contract; ensure selected optional keys only.
def expected_runtime_keys(service_name):
    info = services.get(service_name) or {}
    keys = set((info.get("env") or {}).get("helmKeys") or [])
    # Condition optional provider keys on active selection.
    for key, entry in (catalog.get("wiring") or {}).items():
        provider = entry.get("provider")
        if provider in services and services[provider].get("class") == "optional":
            if provider not in active:
                keys.discard(key)
    return keys


for name, dep in sorted({**platform_deployments, **app_deployments}.items()):
    info = services.get(name) or {}
    c = container(dep)
    env_items = env_map(c)
    expected = expected_runtime_keys(name) if info.get("chart") in {"platform", "app"} else set()
    if info.get("env") is not None and expected:
        actual = set(env_items)
        missing = sorted(expected - actual)
        extra = sorted(actual - expected)
        if missing:
            fail(f"{name} Helm env missing catalog keys: {missing}")
        if extra:
            fail(f"{name} Helm env has non-contract keys: {extra}")
    port = info.get("port")
    if port is not None:
        cports = c.get("ports") or []
        if not cports or int(cports[0].get("containerPort", 0)) != int(port):
            fail(f"{name} Helm containerPort mismatch: expected {port}")

    # Probes and grace.
    probes = info.get("helmProbes")
    if probes:
        for pname, path_key, period_key, fail_key in (
            ("startupProbe", "healthPath", "startupPeriodSeconds", "startupFailureThreshold"),
            ("readinessProbe", "healthPath", "readinessPeriodSeconds", "readinessFailureThreshold"),
        ):
            probe = c.get(pname) or {}
            path = (probe.get("httpGet") or {}).get("path")
            if path != probes[path_key]:
                fail(f"{name} Helm {pname} path {path!r} expected {probes[path_key]!r}")
            if int(probe.get("periodSeconds", -1)) != probes[period_key]:
                fail(f"{name} Helm {pname} periodSeconds mismatch")
            if int(probe.get("failureThreshold", -1)) != probes[fail_key]:
                fail(f"{name} Helm {pname} failureThreshold mismatch")
        live = c.get("livenessProbe") or {}
        if "tcpSocket" not in live or "httpGet" in live:
            fail(f"{name} Helm livenessProbe must be TCP")
        if int(live.get("periodSeconds", -1)) != probes["livenessPeriodSeconds"]:
            fail(f"{name} Helm liveness periodSeconds mismatch")
        if int(live.get("failureThreshold", -1)) != probes["livenessFailureThreshold"]:
            fail(f"{name} Helm liveness failureThreshold mismatch")
    pod = dep.get("spec", {}).get("template", {}).get("spec", {})
    if info.get("stopGraceSeconds") is not None and pod.get("terminationGracePeriodSeconds") != info["stopGraceSeconds"]:
        fail(f"{name} Helm terminationGracePeriodSeconds mismatch")
    replicas = int(dep.get("spec", {}).get("replicas", 1))
    if replicas < 1:
        fail(f"{name} replicas must be >= 1")
    pdb = next((d for d in by_kind(platform_docs, "PodDisruptionBudget") if d["metadata"]["name"] == name), None) or \
        next((d for d in by_kind(app_docs, "PodDisruptionBudget") if d["metadata"]["name"] == name), None)
    if not pdb:
        fail(f"missing PodDisruptionBudget for {name}")
    elif int(pdb.get("spec", {}).get("minAvailable", -1)) != max(0, replicas - 1):
        fail(f"{name} PDB minAvailable must be max(0, replicas-1)")

# Origin / URLs / DB roles.
all_deps = {**platform_deployments, **app_deployments}
origins = {}
for name, dep in all_deps.items():
    env = {k: v.get("value") for k, v in env_map(container(dep)).items() if v.get("value") is not None}
    if name == "auth" and "AUTH_ISSUER" in env:
        origins[f"{name}.AUTH_ISSUER"] = env["AUTH_ISSUER"]
    for svc in ("app", "message", "speech"):
        if name == svc and "PUBLIC_ORIGIN" in env:
            origins[f"{name}.PUBLIC_ORIGIN"] = env["PUBLIC_ORIGIN"]
    if name == "caddy":
        host = public_origin.split("://", 1)[-1]
        if env.get("DOMAIN") != host:
            fail(f"Helm caddy DOMAIN={env.get('DOMAIN')!r} expected {host!r}")
if not origins:
    fail("no AUTH_ISSUER/PUBLIC_ORIGIN values found in Helm render")
for key, value in origins.items():
    if value != public_origin:
        fail(f"Helm {key}={value!r} expected {public_origin!r}")

url_targets = {
    "AUTH_SERVICE_URL": "auth",
    "MEDIA_SERVICE_URL": "media",
    "MESSAGE_SERVICE_URL": "message",
    "SPEECH_SERVICE_URL": "speech",
    "SPEECH_AUTH_SERVICE_URL": "auth",
}
for name, dep in all_deps.items():
    env = {k: v.get("value") for k, v in env_map(container(dep)).items() if v.get("value") is not None}
    for key, target in url_targets.items():
        if key not in env:
            continue
        if target not in active:
            fail(f"Helm {name}.{key} references inactive service {target}")
        expected_url = f"http://{target}:{services[target]['port']}"
        if env[key] != expected_url:
            fail(f"Helm {name}.{key}={env[key]!r} expected {expected_url!r}")

# Caddy ConfigMap and mounts: bytes must equal shared filtered renderer output.
app_configmaps = by_name(app_docs, "ConfigMap")
if (app_configmaps.get("caddy-config", {}).get("data") or {}).get("Caddyfile") != caddyfile:
    fail("rendered caddy-config Caddyfile differs from shared filtered Caddyfile renderer output")
edge_owner = (root / str(edge.get("ownerFile") or "")).read_bytes().decode()
edge_cm_name = edge.get("helmConfigMap") or "caddy-edge-policy"
if (app_configmaps.get(edge_cm_name, {}).get("data") or {}).get("edge-policy.caddy") != edge_owner:
    fail("rendered edge-policy ConfigMap differs from the shared owner snippet")
expected_routes = sorted(f"{n}.caddy" for n in active if services[n].get("routeSnippet"))
actual_routes = sorted((app_configmaps.get("caddy-services", {}).get("data") or {}).keys())
if actual_routes != expected_routes:
    fail(f"rendered caddy-services keys mismatch: expected {expected_routes}, got {actual_routes}")

# Media storage ownership: bootstrap owns PV; chart renders only the fixed PVC.
platform_storage_classes = [d for d in platform_docs if d.get("kind") == "PersistentVolume"]
if platform_storage_classes:
    fail("platform chart must not render cluster-scoped PersistentVolumes (bootstrap owns them)")
pvcs = by_name(platform_docs, "PersistentVolumeClaim")
if "media" in active:
    media_pvc = pvcs.get("media-shared")
    if not media_pvc:
        fail("media selection requires rendered PersistentVolumeClaim/media-shared")
    elif media_pvc.get("spec", {}).get("volumeName") != f"media-pv-{resource_name}":
        fail("media-shared PVC must reference derived bootstrap-owned media PV")
elif pvcs:
    fail("media-less selection must not render media PVC")

# Connection budget derived from rendered replicas/env.
budget_cfg = database.get("connectionBudget") or {}
defaults = database.get("defaults") or {}
total = int(budget_cfg.get("reserveConnections", 0))
health = int(budget_cfg.get("healthConnectionPerReplica", 0))
listener = int(budget_cfg.get("listenerConnectionPerReplica", 0))


def int_env(dep, key, default):
    env = {k: v.get("value") for k, v in env_map(container(dep)).items() if v.get("value") is not None}
    try:
        return int(env.get(key, default))
    except (TypeError, ValueError):
        return int(default)


for name, dep in all_deps.items():
    if name != "app" and not services.get(name, {}).get("listener"):
        continue
    replicas = int(dep.get("spec", {}).get("replicas", 1))
    total += replicas * (
        int_env(dep, "DATABASE_MAX_OPEN_CONNS", defaults.get("maxOpenConns", 0))
        + int_env(dep, "DATABASE_LOCK_MAX_CONNS", defaults.get("lockMaxConns", 0))
        + health
        + (listener if name != "app" else 0)
    )
k3s_max = (budget_cfg.get("maxConnections") or {}).get("k3sDefault", 0)
deploy_script = (root / "scripts/k3s/deploy.sh").read_text()
max_conn_match = re.search(r"K3S_PG_MAX_CONNECTIONS:-([0-9]+)", deploy_script)
if max_conn_match is None:
    fail("k3s/deploy.sh must declare the K3S_PG_MAX_CONNECTIONS default")
elif int(max_conn_match.group(1)) != int(k3s_max):
    fail("k3s/deploy.sh K3S_PG_MAX_CONNECTIONS default differs from catalog connection budget k3sDefault")
if int(k3s_max) <= total:
    fail(f"K3s connection budget overflow: max_connections={k3s_max} <= worst-case budget={total}")

# Digest references must be real, non-placeholder.
for label, manifest_docs in (("platform", platform_docs), ("app", app_docs)):
    for kind in ("Deployment", "Job"):
        for doc in by_kind(manifest_docs, kind):
            for c in (doc.get("spec", {}).get("template", {}).get("spec", {}).get("containers") or []):
                image = str(c.get("image", ""))
                if not re.fullmatch(r".+@sha256:[0-9a-f]{64}", image) or image.endswith("0" * 64):
                    fail(f"{label} {kind}/{doc['metadata']['name']} image is not digest-pinned: {image!r}")

# Helper-job contract: current template set, fixed PVC claims, and explicit
# media mount modes.
jobs_dir = root / "deploy/k3s/jobs"
expected_jobs = {
    "auth-keys-job.yaml.tmpl",
    "backup-helper-job.yaml.tmpl",
    "key-backup-job.yaml.tmpl",
    "key-restore-job.yaml.tmpl",
    "media-reconcile-job.yaml.tmpl",
    "metadata-job.yaml.tmpl",
    "restore-helper-job.yaml.tmpl",
}
actual_jobs = {p.name for p in jobs_dir.glob("*.yaml.tmpl")}
if actual_jobs != expected_jobs:
    fail(f"helper Job template set mismatch: expected {sorted(expected_jobs)}, got {sorted(actual_jobs)}")
for template in sorted(jobs_dir.glob("*.yaml.tmpl")):
    text = template.read_text()
    if "automountServiceAccountToken: false" not in text:
        fail(f"{template.name} must disable service-account token automount")
    if template.name in {
        "backup-helper-job.yaml.tmpl",
        "restore-helper-job.yaml.tmpl",
        "key-backup-job.yaml.tmpl",
        "key-restore-job.yaml.tmpl",
        "metadata-job.yaml.tmpl",
    } and "claimName: postgres-repo1" not in text:
        fail(f"{template.name} must reference fixed postgres-repo1 claim")
    if template.name in {
        "backup-helper-job.yaml.tmpl",
        "restore-helper-job.yaml.tmpl",
        "media-reconcile-job.yaml.tmpl",
    } and ("__MEDIA_VOLUME_MOUNT__" not in text or "__MEDIA_VOLUME__" not in text):
        fail(f"{template.name} must use explicit media mount placeholders")

# Initdb Job must not hardcode inactive database role passwords; roles are
# rendered from bootstrap ConfigMap and active secret keys only.
initdb_tmpl = (root / "deploy/k3s/postgres/initdb-job.yaml.tmpl").read_text()
for name, info in services.items():
    if info.get("class") != "optional":
        continue
    key = f"{name.upper()}_DB_PASSWORD"
    if name not in active and key in initdb_tmpl:
        fail(f"initdb template hardcodes inactive optional role password key {key}")

# K3s shell origin derivation has exactly one owner pair:
# deployment-name.sh supplies the helper and k3s-runtime.sh exports the value.
# No other K3s lifecycle/lib script may concatenate an origin from DOMAIN.
origin_owner_rel = {"scripts/lib/deployment-name.sh", "scripts/lib/k3s-runtime.sh"}
origin_scan_files = []
for pattern in ("scripts/k3s/*.sh", "scripts/lib/k3s-*.sh"):
    origin_scan_files.extend(sorted(root.glob(pattern)))
for path in origin_scan_files:
    rel = path.relative_to(root).as_posix()
    if rel in origin_owner_rel:
        continue
    for lineno, line in enumerate(path.read_text().splitlines(), 1):
        stripped = line.strip()
        if stripped.startswith("#"):
            continue
        if "https://" in line and re.search(r"\bDOMAIN\b", line):
            fail(f"{rel}:{lineno} concatenates a K3s origin from DOMAIN; consume exported PUBLIC_ORIGIN instead")

if failures:
    for msg in failures:
        print(f"k3s-parity: FAIL: {msg}", file=sys.stderr)
    sys.exit(1)
print(f"k3s-parity: OK ({len(active)} active services; optional: {', '.join(selected) or 'none'})")
PY
