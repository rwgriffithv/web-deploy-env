#!/usr/bin/env bash
#
# scripts/check-deploy-parity.sh
#
# Single Compose/K3s/Helm/Caddy/init-SQL/config parity check. Renders Compose
# (docker compose config --format json) and the platform/app Helm releases
# (helm template + yq), normalizes them, then verifies selected-service,
# port/DNS/mount/env/probe/grace/PDB/connection-budget parity, Caddy and init
# SQL single ownership, backup/restore invariants, no-SQLite/old-path tokens,
# and the deployment-agnostic service boundary. Every assertion exits nonzero
# naming the failing key/path.
set -euo pipefail

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
SUBMODULE_DIR="$(cd -- "${SCRIPT_DIR}/.." && pwd)"
ROOT="${PARITY_ROOT:-$SUBMODULE_DIR}"
PROJECT_DIR="${PARITY_PROJECT_DIR:-$(dirname -- "$ROOT")}"

usage() {
    cat <<'USAGE'
Usage: check-deploy-parity.sh [options]

Renders the Compose model and K3s platform/app Helm releases and verifies
service-selection, network, volume, environment, probe, PDB, backup/restore,
Caddy, init-SQL, and deployment-agnostic boundary parity.

Environment:
  PARITY_ROOT             web-deploy-env root (default script parent)
  PARITY_PROJECT_DIR      Parent project root (default parent of PARITY_ROOT)
  PARITY_VALUES_FILE      K3s values file override
  PARITY_CADDYFILE_APP    Parent Caddyfile.app override
  PARITY_FIXTURE_DIR      Unused by the checker; set by tests for stubs

Requires docker, helm, yq, and python3. Takes no positional arguments.

Options:
  -h, --help              Show this help and exit
USAGE
}

while [[ $# -gt 0 ]]; do
    case "$1" in
        -h|--help)
            usage
            exit 0
            ;;
        *)
            printf 'Unknown option: %s\n' "$1" >&2
            exit 2
            ;;
    esac
done

# shellcheck source=lib/k3s-config.sh
# shellcheck disable=SC1091
source "${ROOT}/scripts/lib/k3s-config.sh"

VALUES_FILE="${PARITY_VALUES_FILE:-${ROOT}/deploy/k3s/values/starter-values.yaml}"
[[ -f "$VALUES_FILE" ]] || { printf 'parity: missing values file %s\n' "$VALUES_FILE" >&2; exit 1; }
mapfile -t SELECTED_SERVICES < <(k3s_composition_services "$VALUES_FILE")
(( ${#SELECTED_SERVICES[@]} > 0 )) || { printf 'parity: composition.services is empty in %s\n' "$VALUES_FILE" >&2; exit 1; }
selected_csv="$(IFS=,; printf '%s' "${SELECTED_SERVICES[*]}")"

CADDYFILE_APP="${PARITY_CADDYFILE_APP:-${PROJECT_DIR}/Caddyfile.app}"
if [[ ! -f "$CADDYFILE_APP" ]]; then
    printf 'parity: parent Caddyfile.app not found at %s (set PARITY_CADDYFILE_APP for standalone checks).\n' "$CADDYFILE_APP" >&2
    exit 1
fi

for tool in docker helm yq python3; do
    command -v "$tool" >/dev/null 2>&1 || {
        printf 'parity: required tool not found: %s\n' "$tool" >&2
        exit 1
    }
done

work="$(mktemp -d "${TMPDIR:-/tmp}/deploy-parity.XXXXXX")"
trap 'rm -rf "$work"' EXIT

env_file="${work}/compose.env"
cp "${ROOT}/deploy/compose/.env.example" "$env_file"
cat >>"$env_file" <<'ENV'
DEPLOYMENT_NAME=parity
DOMAIN=parity.example.test
TUNNEL_TOKEN=parity-token
POSTGRES_PASSWORD=parity-postgres
AUTH_DB_PASSWORD=parity-auth
MEDIA_DB_PASSWORD=parity-media
MESSAGE_DB_PASSWORD=parity-message
SPEECH_DB_PASSWORD=parity-speech
APP_DB_PASSWORD=parity-app
AUTH_DATABASE_URL=postgres://auth_app:parity-auth@postgres:5432/auth
MEDIA_DATABASE_URL=postgres://media_app:parity-media@postgres:5432/media
MESSAGE_DATABASE_URL=postgres://message_app:parity-message@postgres:5432/message
SPEECH_DATABASE_URL=postgres://speech_app:parity-speech@postgres:5432/speech
APP_DATABASE_URL=postgres://app_app:parity-app@postgres:5432/app
AUTH_API_TOKEN=parity-auth-token
MEDIA_API_TOKEN=parity-media-token
MESSAGE_API_TOKEN=parity-message-token
SPEECH_API_TOKEN=parity-speech-token
MESSAGE_CURSOR_KEY=parity-cursor-key
MESSAGE_CONTENT_KEY=parity-content-key
ENV

docker compose --env-file "$env_file" -f "${ROOT}/deploy/compose/docker-compose.yml" config --format json >"${work}/compose.json"

cat >"${work}/platform-override.yaml" <<'YAML'
media:
  nfsServer: parity-media-host
  nfsPath: /srv/parity/media
YAML

helm template platform "${ROOT}/deploy/k3s/charts/platform" \
    -f "$VALUES_FILE" -f "${work}/platform-override.yaml" >"${work}/platform.yaml"
helm lint "${ROOT}/deploy/k3s/charts/platform" -f "$VALUES_FILE" -f "${work}/platform-override.yaml" >/dev/null
yq -o=json ea '.' "${work}/platform.yaml" >"${work}/platform.json"

app_args=(
    template app "${ROOT}/deploy/k3s/charts/app"
    -f "$VALUES_FILE"
    --set-file "caddy.caddyfile=${ROOT}/deploy/compose/Caddyfile"
    --set-file "caddy.appConfig=${CADDYFILE_APP}"
)
lint_args=(
    "${ROOT}/deploy/k3s/charts/app"
    -f "$VALUES_FILE"
    --set-file "caddy.caddyfile=${ROOT}/deploy/compose/Caddyfile"
    --set-file "caddy.appConfig=${CADDYFILE_APP}"
)
for svc in "${SELECTED_SERVICES[@]}"; do
    snippet="${ROOT}/deploy/compose/caddy/services/${svc}.caddy"
    [[ -f "$snippet" ]] || { printf 'parity: missing Caddy snippet %s\n' "$snippet" >&2; exit 1; }
    app_args+=(--set-file "caddy.snippets.${svc}=${snippet}")
    lint_args+=(--set-file "caddy.snippets.${svc}=${snippet}")
done
helm "${app_args[@]}" >"${work}/app.yaml"
helm lint "${lint_args[@]}" >/dev/null
yq -o=json ea '.' "${work}/app.yaml" >"${work}/app.json"

python3 - "$ROOT" "$VALUES_FILE" "$CADDYFILE_APP" "$selected_csv" \
    "${work}/compose.json" "${work}/platform.json" "${work}/app.json" <<'PY'
import json
import os
import re
import sys
from pathlib import Path

root = Path(sys.argv[1])
values_file = Path(sys.argv[2])
caddyfile_app = Path(sys.argv[3])
selected = [s for s in sys.argv[4].split(",") if s]
compose_path, platform_path, app_path = Path(sys.argv[5]), Path(sys.argv[6]), Path(sys.argv[7])

failures = []

def fail(msg):
    failures.append(msg)

def read(path):
    return path.read_text()

def load_rendered(path):
    data = json.loads(read(path))
    docs = []
    def add(item):
        if isinstance(item, list):
            for element in item:
                add(element)
        elif isinstance(item, dict):
            if "kind" in item:
                docs.append(item)
            elif "items" in item and isinstance(item["items"], list):
                for element in item["items"]:
                    add(element)
    add(data)
    return docs

def docs_by_kind(docs, kind):
    return [d for d in docs if d.get("kind") == kind]

def find_doc(docs, kind, name):
    for d in docs:
        if d.get("kind") == kind and d.get("metadata", {}).get("name") == name:
            return d
    fail(f"rendered manifest missing {kind}/{name}")
    return {}

def container_env(container):
    env = {}
    for item in container.get("env", []) or []:
        name = item.get("name")
        if name:
            env[name] = item
    return env

def env_plain(container):
    return container_env(container)

def compose_env(service):
    env = service.get("environment") or {}
    if isinstance(env, list):
        out = {}
        for item in env:
            if "=" in item:
                k, v = item.split("=", 1)
                out[k] = v
            else:
                out[item] = ""
        return out
    return {str(k): ("" if v is None else str(v)) for k, v in env.items()}

def seconds(value):
    if value is None:
        return None
    if isinstance(value, (int, float)):
        # compose JSON can express durations in nanoseconds
        return float(value) / 1e9 if value > 10000 else float(value)
    text = str(value).strip()
    m = re.fullmatch(r"([0-9]+(?:\.[0-9]+)?)(ns|us|ms|s|m|h)", text)
    if not m:
        m2 = re.fullmatch(r"([0-9]+)", text)
        return float(m2.group(1)) if m2 else None
    number = float(m.group(1))
    unit = m.group(2)
    factor = {"ns": 1e-9, "us": 1e-6, "ms": 1e-3, "s": 1, "m": 60, "h": 3600}[unit]
    return number * factor

def service_container(dep):
    containers = (dep.get("spec", {}).get("template", {}).get("spec", {}).get("containers") or [])
    return containers[0] if containers else {}

compose = json.loads(read(compose_path))
compose_services = compose.get("services") or {}
platform_docs = load_rendered(platform_path)
app_docs = load_rendered(app_path)

# --- Selected service set parity -------------------------------------------
platform_deployments = {d["metadata"]["name"]: d for d in docs_by_kind(platform_docs, "Deployment")}
if sorted(platform_deployments) != sorted(selected):
    fail(f"composition selected-set mismatch: values={selected}, platform workloads={sorted(platform_deployments)}")
for svc in selected:
    if svc not in compose_services:
        fail(f"Compose missing selected service {svc}")
    if svc not in platform_deployments:
        fail(f"platform render missing selected Deployment {svc}")
if "speech" not in selected:
    fail("starter composition must include speech; no starter speech-disabled path is allowed")
caddy_services = find_doc(app_docs, "ConfigMap", "caddy-services")
caddy_keys = sorted((caddy_services.get("data") or {}).keys())
expected_caddy_keys = sorted(f"{svc}.caddy" for svc in selected)
if caddy_keys != expected_caddy_keys:
    fail(f"Caddy route snippet set mismatch: expected {expected_caddy_keys}, got {caddy_keys}")

# --- No host/NodePort/LoadBalancer exposure for all services ---------------
for name, svc in compose_services.items():
    ports = svc.get("ports") or []
    if ports:
        fail(f"Compose service {name} publishes host ports: {ports}")
    if svc.get("network_mode") == "host":
        fail(f"Compose service {name} uses host network mode")
for docs, label in ((platform_docs, "platform"), (app_docs, "app")):
    for svc in docs_by_kind(docs, "Service"):
        if svc.get("spec", {}).get("type", "ClusterIP") != "ClusterIP":
            fail(f"{label} Service/{svc.get('metadata', {}).get('name')} exposes type {svc.get('spec', {}).get('type')}")
    for dep in docs_by_kind(docs, "Deployment"):
        pod = dep.get("spec", {}).get("template", {}).get("spec", {})
        if pod.get("hostNetwork"):
            fail(f"{label} Deployment/{dep['metadata']['name']} uses hostNetwork")
        for c in pod.get("containers", []):
            for port in c.get("ports", []) or []:
                if port.get("hostPort"):
                    fail(f"{label} Deployment/{dep['metadata']['name']} publishes hostPort {port['hostPort']}")

# --- Internal port/DNS/env parity ------------------------------------------
PORT_KEYS = {"auth": "AUTH_PORT", "media": "MEDIA_PORT", "message": "MESSAGE_PORT", "speech": "SPEECH_PORT"}
EXPECTED_PORTS = {"auth": "8082", "media": "8081", "message": "8084", "speech": "8083"}
ALLOWED_HELM_EXTRA = {"PGSSLROOTCERT"}
ALLOWED_COMPOSE_EXTRA = {"LOG_LEVEL"}

for svc in selected:
    c_svc = compose_services.get(svc, {})
    c_env = compose_env(c_svc)
    dep = platform_deployments.get(svc)
    if not dep:
        continue
    h_container = service_container(dep)
    h_env = env_plain(h_container)
    c_keys, h_keys = set(c_env), set(h_env)
    extra_h = h_keys - c_keys - ALLOWED_HELM_EXTRA
    extra_c = c_keys - h_keys - ALLOWED_COMPOSE_EXTRA
    if extra_h:
        fail(f"{svc} unallowlisted Helm env-key exception: {sorted(extra_h)}")
    if extra_c:
        fail(f"{svc} Compose env keys missing from Helm: {sorted(extra_c)}")
    for key in ("DATABASE_MAX_OPEN_CONNS", "DATABASE_MAX_IDLE_CONNS", "DATABASE_LOCK_MAX_CONNS"):
        if key in c_env and key in h_env:
            c_val = c_env[key]
            h_val = str(h_env[key].get("value", ""))
            if c_val and h_val and c_val != h_val:
                fail(f"{svc} {key} mismatch: Compose={c_val} Helm={h_val}")
    port_key = PORT_KEYS[svc]
    if c_env.get(port_key) != EXPECTED_PORTS[svc]:
        fail(f"{svc} Compose {port_key}={c_env.get(port_key)} expected {EXPECTED_PORTS[svc]}")
    if str(h_env.get(port_key, {}).get("value", "")) != EXPECTED_PORTS[svc]:
        fail(f"{svc} Helm {port_key}={h_env.get(port_key)} expected {EXPECTED_PORTS[svc]}")
    svc_port = next(iter(docs_by_kind(platform_docs, "Service")), {})
    for sdoc in docs_by_kind(platform_docs, "Service"):
        if sdoc["metadata"]["name"] == svc:
            ports = sdoc.get("spec", {}).get("ports", [])
            if not ports or int(ports[0].get("port")) != int(EXPECTED_PORTS[svc]):
                fail(f"{svc} Kubernetes Service port mismatch: {ports}")
    c_urls = {k: v for k, v in c_env.items() if k.endswith("_SERVICE_URL")}
    h_urls = {k: str(v.get("value", "")) for k, v in h_env.items() if k.endswith("_SERVICE_URL")}
    if c_urls.keys() != h_urls.keys():
        fail(f"{svc} service URL env keys mismatch: Compose={sorted(c_urls)} Helm={sorted(h_urls)}")
    else:
        for k in c_urls:
            if c_urls[k] != h_urls[k]:
                fail(f"{svc} {k} mismatch: Compose={c_urls[k]} Helm={h_urls[k]}")

# App parity subset (app shares DB pool keys and service DNS URLs).
if "app" in compose_services:
    c_app_env = compose_env(compose_services["app"])
    h_app_dep = next(iter([d for d in docs_by_kind(app_docs, "Deployment") if d["metadata"]["name"] == "app"]), {})
    if not h_app_dep:
        fail("app render missing Deployment/app")
    else:
        h_app_env = env_plain(service_container(h_app_dep))
        for key in sorted(set(c_app_env)):
            if key in {"DATABASE_URL", "MESSAGE_CONTENT_KEY"}:
                continue
            if key not in h_app_env and key not in ALLOWED_COMPOSE_EXTRA:
                fail(f"app Compose env key missing from Helm: {key}")
        for key in sorted(set(h_app_env)):
            if key not in c_app_env and key not in ALLOWED_HELM_EXTRA:
                fail(f"app Helm env key missing from Compose: {key}")
        for key in sorted(k for k in c_app_env if k.endswith("_SERVICE_URL")):
            if str(h_app_env.get(key, {}).get("value", "")) != c_app_env[key]:
                fail(f"app {key} mismatch: Compose={c_app_env[key]} Helm={h_app_env.get(key)}")
        if str(h_app_env.get("APP_SERVER_PORT", {}).get("value", "")) != "3000":
            fail("app Helm APP_SERVER_PORT must be 3000")
        app_service = next((s for s in docs_by_kind(app_docs, "Service") if s["metadata"]["name"] == "app"), {})
        if not app_service or int(app_service.get("spec", {}).get("ports", [{}])[0].get("port", 0)) != 3000:
            fail("Kubernetes Service/app port must be 3000")

# --- Durable data/ vs scratch tmp/ mount parity ----------------------------
media_env_h = env_plain(service_container(platform_deployments.get("media", {})))
media_mount_h = None
for vm in service_container(platform_deployments.get("media", {})).get("volumeMounts", []) or []:
    if vm.get("name") == "media-shared":
        media_mount_h = vm.get("mountPath")
if not media_mount_h:
    fail("media Helm Deployment missing media-shared mount")
else:
    if media_mount_h != "/var/lib/media":
        fail(f"media Helm mount path {media_mount_h} must be /var/lib/media")
    for key, expected in (
        ("MEDIA_DATA_DIR", f"{media_mount_h}/data"),
        ("MEDIA_TMP_DIR", f"{media_mount_h}/tmp"),
        ("MEDIA_TUS_DIR", f"{media_mount_h}/tmp/tus"),
    ):
        if str(media_env_h.get(key, {}).get("value", "")) != expected:
            fail(f"media Helm {key} must be {expected}")
c_media = compose_services.get("media", {})
c_media_env = compose_env(c_media)
c_mounts = c_media.get("volumes") or []
if not any(str(v.get("target", "")) == "/app/data/media" for v in c_mounts):
    fail("Compose media must mount /app/data/media")
if c_media_env.get("MEDIA_DATA_DIR") != "/app/data/media/data" or c_media_env.get("MEDIA_TMP_DIR") != "/app/data/media/tmp" or c_media_env.get("MEDIA_TUS_DIR") != "/app/data/media/tmp/tus":
    fail("Compose media data/tmp/tus env paths must be /app/data/media/{data,tmp,tmp/tus}")

for svc in ("auth",):
    c_mounts = compose_services.get(svc, {}).get("volumes") or []
    if not any(str(v.get("target", "")) == "/app/data/auth/keys" for v in c_mounts):
        fail("Compose auth must mount /app/data/auth/keys")
    h_mount = None
    for vm in service_container(platform_deployments.get(svc, {})).get("volumeMounts", []) or []:
        if vm.get("mountPath") == "/app/data/auth/keys":
            h_mount = vm
    if not h_mount or not h_mount.get("readOnly"):
        fail("auth Helm runtime keys mount must be read-only at /app/data/auth/keys")

# --- Probe/grace/PDB/startup budgets ---------------------------------------
EXPECTED_HEALTH = {"auth": "/healthz", "media": "/healthz", "message": "/healthz", "speech": "/speech/healthz"}
STARTUP_MIN = {"auth": 300, "media": 300, "message": 300, "speech": 600, "app": 300, "caddy": 300}
for svc in selected:
    dep = platform_deployments.get(svc)
    c_svc = compose_services.get(svc, {})
    if not dep or not c_svc:
        continue
    pod = dep["spec"]["template"]["spec"]
    c = service_container(dep)
    grace = pod.get("terminationGracePeriodSeconds")
    c_grace = seconds(c_svc.get("stop_grace_period"))
    if grace is None or c_grace is None:
        fail(f"{svc} missing grace period (Compose={c_svc.get('stop_grace_period')} Helm={grace})")
    elif float(grace) < c_grace:
        fail(f"{svc} Helm terminationGracePeriodSeconds {grace} below Compose stop_grace_period {c_grace}")
    liveness = c.get("livenessProbe", {})
    if "httpGet" in liveness or "tcpSocket" not in liveness:
        fail(f"{svc} liveness probe must be TCP (not DB-checking /healthz)")
    for probe_name in ("startupProbe", "readinessProbe"):
        probe = c.get(probe_name, {})
        path = (probe.get("httpGet") or {}).get("path")
        if path != EXPECTED_HEALTH[svc]:
            fail(f"{svc} {probe_name} path {path} expected {EXPECTED_HEALTH[svc]}")
    startup = c.get("startupProbe", {})
    budget = int(startup.get("failureThreshold", 0)) * int(startup.get("periodSeconds", 0))
    if budget < STARTUP_MIN[svc]:
        fail(f"{svc} startup probe failure budget {budget}s below required {STARTUP_MIN[svc]}s")

for dep in docs_by_kind(platform_docs, "Deployment") + docs_by_kind(app_docs, "Deployment"):
    name = dep["metadata"]["name"]
    replicas = int(dep.get("spec", {}).get("replicas", 1))
    pdb_name = name
    pdb = next((p for p in docs_by_kind(platform_docs + app_docs, "PodDisruptionBudget") if p["metadata"]["name"] == pdb_name), None)
    if not pdb:
        fail(f"missing PodDisruptionBudget for {name}")
    else:
        min_avail = pdb.get("spec", {}).get("minAvailable")
        if isinstance(min_avail, str) and min_avail.endswith("%"):
            allowed = replicas - 1
            fail(f"{name} PDB uses percentage minAvailable; must derive max(0, replicas-1) and permit drain")
        elif int(min_avail) > max(0, replicas - 1):
            fail(f"{name} PDB minAvailable={min_avail} blocks drain at replicas={replicas}; must be <= {max(0, replicas - 1)}")

# --- Connection budget ------------------------------------------------------
def int_env(env, key, default=None):
    val = env.get(key)
    if val is None:
        return default
    if isinstance(val, dict):
        val = val.get("value", default)
    try:
        return int(str(val))
    except (TypeError, ValueError):
        return default

def budget_for(replica_map, env_map, listener_services, app_replicas):
    total = 32  # seed/provisioning/pg_dump/PGO monitoring reserve
    for svc in listener_services:
        r = replica_map.get(svc, 1)
        env = env_map.get(svc, {})
        total += r * (
            int_env(env, "DATABASE_MAX_OPEN_CONNS", 8)
            + int_env(env, "DATABASE_LOCK_MAX_CONNS", 8)
            + 1  # health connection
            + 1  # dedicated LISTEN/NOTIFY settings listener
        )
    return total + app_replicas * (
        int_env(env_map.get("app", {}), "DATABASE_MAX_OPEN_CONNS", 8)
        + int_env(env_map.get("app", {}), "DATABASE_LOCK_MAX_CONNS", 8)
        + 1
    )

helm_rep = {svc: int(platform_deployments[svc]["spec"].get("replicas", 1)) for svc in selected if svc in platform_deployments}
helm_envs = {svc: {item.get("name"): item.get("value") for item in service_container(platform_deployments[svc]).get("env", []) if item and item.get("value") is not None} for svc in helm_rep}
app_dep = next((d for d in docs_by_kind(app_docs, "Deployment") if d["metadata"]["name"] == "app"), None)
app_rep = int(app_dep["spec"].get("replicas", 1)) if app_dep else 1
if app_dep:
    helm_envs["app"] = {item.get("name"): item.get("value") for item in service_container(app_dep).get("env", []) if item and item.get("value") is not None}
listener_services = [s for s in selected if s in {"auth", "media", "message", "speech"}]
helm_budget = budget_for(helm_rep, helm_envs, listener_services, app_rep)
deploy_script = read(root / "scripts/k3s-deploy.sh")
m = re.search(r"K3S_PG_MAX_CONNECTIONS:-([0-9]+)", deploy_script)
helm_max = int(m.group(1)) if m else 0
if helm_max <= helm_budget:
    fail(f"connection budget overflow: K3s max_connections={helm_max} <= worst-case budget={helm_budget}")

compose_rep = {}
compose_envs = {}
for svc in selected + ["app"]:
    if svc in compose_services:
        deploy = compose_services[svc].get("deploy") or {}
        compose_rep[svc] = int(deploy.get("replicas", 1) or 1)
        compose_envs[svc] = compose_env(compose_services[svc])
compose_budget = budget_for(compose_rep, compose_envs, listener_services, compose_rep.get("app", 1))
postgres_svc = compose_services.get("postgres", {})
postgres_command = postgres_svc.get("command") or []
if isinstance(postgres_command, str):
    postgres_command = postgres_command.split()
postgres_max = 0
for i, arg in enumerate(postgres_command):
    text = str(arg)
    m = re.search(r"max_connections=([0-9]+)", text)
    if m:
        postgres_max = int(m.group(1))
    if text == "max_connections" and i + 1 < len(postgres_command):
        m2 = re.search(r"([0-9]+)", str(postgres_command[i + 1]))
        if m2:
            postgres_max = int(m2.group(1))
if postgres_max <= compose_budget:
    fail(f"Compose connection budget overflow: postgres max_connections={postgres_max} <= worst-case budget={compose_budget}")

# --- Caddy single owner bytes, ConfigMap modes/mounts/import order ---------
caddyfile_src = root / "deploy/compose/Caddyfile"
caddy_config = find_doc(app_docs, "ConfigMap", "caddy-config")
app_config = find_doc(app_docs, "ConfigMap", "caddy-app-config")
if (caddy_config.get("data") or {}).get("Caddyfile") != read(caddyfile_src):
    fail("rendered caddy-config Caddyfile bytes differ from deploy/compose/Caddyfile")
if (app_config.get("data") or {}).get("Caddyfile.app") != read(caddyfile_app):
    fail("rendered caddy-app-config Caddyfile.app bytes differ from parent Caddyfile.app")
for svc in selected:
    expected = read(root / f"deploy/compose/caddy/services/{svc}.caddy")
    actual = (caddy_services.get("data") or {}).get(f"{svc}.caddy")
    if actual != expected:
        fail(f"rendered caddy-services {svc}.caddy bytes differ from source snippet")

caddy_dep = next((d for d in docs_by_kind(app_docs, "Deployment") if d["metadata"]["name"] == "caddy"), None)
if not caddy_dep:
    fail("app render missing Deployment/caddy")
else:
    pod = caddy_dep["spec"]["template"]["spec"]
    c_container = service_container(caddy_dep)
    mounts = {m.get("mountPath"): m for m in c_container.get("volumeMounts", []) or []}
    volumes = {v.get("name"): v for v in pod.get("volumes", []) or []}
    expected_mounts = {
        "/etc/caddy/Caddyfile": ("caddyfile", "Caddyfile"),
        "/etc/caddy/Caddyfile.app": ("caddy-app-config", "Caddyfile.app"),
        "/etc/caddy/services": ("caddy-services", None),
    }
    for path, (vol_name, sub_path) in expected_mounts.items():
        mount = mounts.get(path)
        if not mount:
            fail(f"caddy Deployment missing mount {path}")
            continue
        if mount.get("name") != vol_name:
            fail(f"caddy mount {path} volume {mount.get('name')} expected {vol_name}")
        if sub_path and mount.get("subPath") != sub_path:
            fail(f"caddy mount {path} subPath {mount.get('subPath')} expected {sub_path}")
        if not mount.get("readOnly"):
            fail(f"caddy mount {path} must be read-only")
        vol = volumes.get(vol_name, {})
        cm = vol.get("configMap") or {}
        if not cm:
            fail(f"caddy volume {vol_name} must be a configMap")
            continue
        if int(cm.get("defaultMode", 0)) != 0o444:
            fail(f"caddy volume {vol_name} defaultMode {cm.get('defaultMode')} expected 0444")
        if sub_path:
            items = cm.get("items") or []
            if len(items) != 1 or items[0].get("key") != sub_path or items[0].get("path") != sub_path:
                fail(f"caddy volume {vol_name} items must map {sub_path}->{sub_path}: {items}")
        if vol_name == "caddy-services":
            cm_name = cm.get("name")
            if cm_name != "caddy-services":
                fail(f"caddy services volume must reference configMap caddy-services (got {cm_name})")

caddy_lines = read(caddyfile_src).splitlines()
service_import_order = []
for line in caddy_lines:
    m = re.match(r"\s*import\s+/etc/caddy/services/([a-z]+)\.caddy\s*$", line)
    if m:
        service_import_order.append(m.group(1))
if sorted(service_import_order) != sorted(selected):
    fail(f"Caddy route import set {service_import_order} does not match selected composition {selected}")
parent_line = None
last_service_line = max((i for i, l in enumerate(caddy_lines) if re.match(r"\s*import\s+/etc/caddy/services/", l)), default=-1)
for i, line in enumerate(caddy_lines):
    if re.match(r"\s*import\s+/etc/caddy/Caddyfile\.app\s*$", line):
        parent_line = i
if parent_line is None:
    fail("Caddyfile missing import /etc/caddy/Caddyfile.app")
elif parent_line < last_service_line:
    fail("Caddyfile must import /etc/caddy/Caddyfile.app after service route snippets")
if "Caddyfile.app" not in read(root / "scripts/k3s-deploy.sh"):
    fail("k3s-deploy.sh must require the parent Caddyfile.app path")

for tmpl in (root / "deploy/k3s/charts").rglob("*"):
    if tmpl.is_file():
        text = read(tmpl)
        if re.search(r"\breverse_proxy\b|\bheader_up\b|\btry_files\b", text):
            fail(f"route rule leaked into Helm template: {tmpl.relative_to(root)}")
traefik_hits = [str(p.relative_to(root)) for p in (root / "deploy/k3s").rglob("*") if p.is_file() and re.search(r"traefik", read(p), re.I)]
for hit in traefik_hits:
    fail(f"Traefik resource/content must not be rendered: {hit}")

# --- Init SQL single owner --------------------------------------------------
initdb_files = sorted(str(p.relative_to(root)) for p in (root / "docker/initdb").glob("*.sh"))
if initdb_files != ["docker/initdb/01-provision.sh"]:
    fail(f"init SQL must have one owner docker/initdb/01-provision.sh; found {initdb_files}")
provisioner_copies = []
for p in root.rglob("01-provision.sh"):
    if ".git" in p.parts:
        continue
    rel = str(p.relative_to(root))
    if rel != "docker/initdb/01-provision.sh":
        provisioner_copies.append(rel)
for rel in provisioner_copies:
    fail(f"duplicate init SQL copy: {rel}")
if "docker/initdb" not in read(root / "deploy/compose/docker-compose.yml"):
    fail("Compose postgres must mount the single docker/initdb owner")
if "docker/initdb/01-provision.sh" not in read(root / "scripts/k3s-bootstrap.sh"):
    fail("k3s-bootstrap.sh must source the single docker/initdb/01-provision.sh owner")

# --- Helm required helper / digest references ------------------------------
for chart in ("platform", "app"):
    helpers = read(root / f"deploy/k3s/charts/{chart}/templates/_helpers.tpl")
    if "webdeploy.required" not in helpers or "required" not in helpers:
        fail(f"chart {chart} must call shared webdeploy.required helper for digests/required values")
    templates = "\n".join(read(p) for p in (root / f"deploy/k3s/charts/{chart}/templates").glob("*.yaml"))
    if "webdeploy.required" not in templates and "include \"platform.image\"" not in templates and "include \"app.image\"" not in templates:
        fail(f"chart {chart} templates must use required helper")
for docs, label in ((platform_docs, "platform"), (app_docs, "app")):
    for dep in docs_by_kind(docs, "Deployment"):
        for c in dep["spec"]["template"]["spec"].get("containers", []):
            image = str(c.get("image", ""))
            m = re.fullmatch(r".+@(sha256:[0-9a-f]{64})", image)
            if not m or m.group(1) == "sha256:" + "0" * 64:
                fail(f"{label} Deployment/{dep['metadata']['name']} image is not a real digest reference: {image!r}")

# --- Backup/restore invariants ---------------------------------------------
backup = read(root / "scripts/k3s-backup.sh")
restore = read(root / "scripts/k3s-restore.sh")
registry_lib = read(root / "scripts/lib/k3s-registry.sh")
backup_config = read(root / "scripts/lib/backup-config.sh")
pgo_template = read(root / "deploy/k3s/postgres/postgrescluster.yaml.tmpl")
if re.search(r"scale\s+deployment[^\n]*--replicas=0|--replicas\s+0|replicas=0", backup):
    fail("k3s-backup.sh must not scale writers to zero / quiesce services")
if "backup-hold acquire" not in read(root / "scripts/lib/backup-config.sh") and "media_hold_cmd acquire" not in backup:
    fail("k3s-backup.sh missing media hold acquire")
for token in ("media_hold_cmd acquire", "media_hold_cmd renew", "media_hold_cmd release", "start_media_hold"):
    if token not in backup:
        fail(f"k3s-backup.sh missing online media-hold step: {token}")
for token in ("k3s_registry_readonly_enter", "k3s_registry_readonly_leave"):
    if token not in backup:
        fail(f"k3s-backup.sh missing registry read-only maintenance step: {token}")
if "readonly:" not in registry_lib or "enabled: ${ro_value}" not in registry_lib:
    fail("registry helper must configure read-only maintenance mode during archive")
if "BACKUP_RETENTION_COUNT" in backup or "BACKUP_RETENTION_COUNT" in backup_config:
    fail("BACKUP_RETENTION_COUNT must not exist (retention is days + max bytes only)")
for needed in ("normalize_backup_period", "BACKUP_RETENTION_DAYS", "BACKUP_MAX_BYTES", "^([1-9][0-9]*)([hd])$"):
    if needed not in backup_config:
        fail(f"backup-config validation missing: {needed}")
if "archive_timeout: \"600\"" not in pgo_template:
    fail("PostgresCluster template must fix archive_timeout=600")
if "archive_mode: \"__ARCHIVE_MODE__\"" not in pgo_template:
    fail("PostgresCluster template must render archive_mode on/off from BACKUP_PERIOD")
pgo_effective = "\n".join(line.split("#", 1)[0] for line in pgo_template.splitlines())
if re.search(r"^\s*schedule\s*:", pgo_effective, re.M) or "retention" in pgo_effective.lower():
    fail("PGO auto-scheduled backup/retention must stay disabled; k3s-backup.sh is the single retention owner")
for job in (root / "deploy/k3s/jobs").glob("*.yaml.tmpl"):
    text = read(job)
    if "automountServiceAccountToken: false" not in text:
        fail(f"helper Job template lacks automountServiceAccountToken: false: {job.name}")
    if job.name in {"backup-helper-job.yaml.tmpl", "registry-archive-job.yaml.tmpl", "key-backup-job.yaml.tmpl", "key-restore-job.yaml.tmpl", "metadata-job.yaml.tmpl", "restore-helper-job.yaml.tmpl", "auth-keys-job.yaml.tmpl"}:
        if "kubernetes.io/hostname" not in text:
            fail(f"helper Job template lacks pinned nodeSelector: {job.name}")
for needed in ("marker", "REGISTRY_QUIESCED", "k3s_registry_restore_quiesce", "k3s_registry_verify_release_lines", "k3s_ops_verify_helper_job_manifest"):
    if needed not in restore:
        fail(f"k3s-restore.sh missing required safety invariant: {needed}")

# --- No SQLite / old flat layout / forbidden tokens -------------------------
scan_roots = ["scripts", "deploy", "docker", "services", "templates"]
exclude_prefixes = ("scripts/tests/", "scripts/check-deploy-parity.sh")
forbidden = [
    ("SQLite driver", re.compile(r"modernc\.org/sqlite")),
    ("SQLite CLI/token", re.compile(r"\bsqlite3\b")),
    ("DB path env", re.compile(r"\b[A-Z0-9_]*_DB_PATH\b")),
    ("SQLite-only SQL", re.compile(r"\bsqlite_master\b|\bPRAGMA\s+\w+|\bAUTOINCREMENT\b", re.I)),
    ("old flat service path", re.compile(r"web-deploy-env/(?:go-authkit|(?:auth|media|message|speech)-server)/")),
    ("old flat template path", re.compile(r"templates/(?:docker-compose\.yml|Caddyfile|\.env|Dockerfile\.go-service)")),
]
for base in scan_roots:
    base_path = root / base
    if not base_path.exists():
        continue
    for path in base_path.rglob("*"):
        if not path.is_file() or ".git" in path.parts:
            continue
        rel = str(path.relative_to(root))
        if any(rel.startswith(prefix) for prefix in exclude_prefixes):
            continue
        try:
            text = read(path)
        except UnicodeDecodeError:
            continue
        for label, pattern in forbidden:
            if pattern.search(text):
                fail(f"{label} token found in {rel}")

# --- Deployment-agnostic service/key-CLI boundary --------------------------
for path in (root / "services").rglob("*"):
    if not path.is_file() or path.suffix not in {".go", ".mod", ".sum"}:
        continue
    text = read(path)
    rel = str(path.relative_to(root))
    if re.search(r"k8s\.io/|kubectl|KUBERNETES_|\bCOMPOSE_|\bK3S_|DEPLOYMENT_MODE|deploymentMode|docker-compose", text):
        fail(f"deployment-specific token in service package {rel}")
for script in ("scripts/deploy.sh", "scripts/k3s-deploy.sh"):
    text = read(root / script)
    if "BACKUP_RETENTION_COUNT" in text:
        fail(f"{script} references removed BACKUP_RETENTION_COUNT")
for script in ("scripts/setup-host.sh", "scripts/bootstrap.sh", "scripts/deploy.sh", "scripts/down.sh", "scripts/backup.sh", "scripts/restore.sh"):
    if not (root / script).is_file():
        fail(f"missing standard lifecycle script {script}")
for script in ("scripts/k3s-setup-host.sh", "scripts/k3s-bootstrap.sh", "scripts/k3s-deploy.sh", "scripts/k3s-down.sh", "scripts/k3s-backup.sh", "scripts/k3s-restore.sh"):
    if not (root / script).is_file():
        fail(f"missing standard K3s lifecycle script {script}")
for cmd in ("provision", "rotate", "prune", "emergency-rotate", "finalize"):
    if cmd not in read(root / "services/auth-server/cmd/server/keys.go"):
        fail(f"auth keys CLI missing subcommand {cmd}")

if failures:
    for failure in failures:
        print(f"parity: FAIL: {failure}", file=sys.stderr)
    sys.exit(1)
print(f"parity: OK ({len(selected)} selected services, compose+platform+app rendered)")
PY
