#!/usr/bin/env bash
#
# scripts/check-deploy-parity.sh
#
# Single Compose/K3s/Helm/Caddy/init-SQL/config parity check. Renders the real
# parent-root Compose model (docker compose config --format json) and the K3s
# platform/app Helm releases (helm template + yq), then verifies catalog-owned
# selection/closure, ports/DNS/env/issuer/probe/grace/PDB/connection-budget,
# Caddy route/policy ownership, pins, init SQL, backup/restore invariants,
# no-SQLite/old-path tokens, and the deployment-agnostic service boundary. No
# fixture fallback exists: missing tools or failed renders fail closed.
set -euo pipefail

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
SUBMODULE_DIR="$(cd -- "${SCRIPT_DIR}/.." && pwd)"
ROOT="${PARITY_ROOT:-$SUBMODULE_DIR}"
PROJECT_DIR="${PARITY_PROJECT_DIR:-$(dirname -- "$ROOT")}"

usage() {
    cat <<'USAGE'
Usage: check-deploy-parity.sh [options]

Renders the real Compose model and K3s platform/app Helm releases and verifies
catalog/service-selection, network, volume, environment, issuer, probe, grace,
PDB, connection-budget, Caddy, init-SQL, pin, backup/restore, and
deployment-agnostic boundary parity.

Environment:
  PARITY_ROOT             web-deploy-env root (default script parent)
  PARITY_PROJECT_DIR      Parent-like deployment root containing web-deploy-env,
                          docker-compose.yml, Caddyfile, Caddyfile.app, and
                          mode-600 .env* stand-ins
  PARITY_CATALOG          Service catalog override (default <root>/deploy/service-catalog.json)
  PARITY_VALUES_FILE      K3s values file override (default starter-values.yaml)
  PARITY_COMPOSE_FILE     Root Compose file override (default <project>/docker-compose.yml)
  PARITY_ENV_FILE         Compose --env-file override (default <project>/.env)
  PARITY_CADDYFILE        Root Caddyfile override (default <project>/Caddyfile)
  PARITY_CADDYFILE_APP    Parent Caddyfile.app override (default <project>/Caddyfile.app)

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

# shellcheck source=lib/catalog.sh
# shellcheck disable=SC1091
source "${ROOT}/scripts/lib/catalog.sh"

CATALOG="${PARITY_CATALOG:-${ROOT}/deploy/service-catalog.json}"
VALUES_FILE="${PARITY_VALUES_FILE:-${ROOT}/deploy/k3s/values/starter-values.yaml}"
COMPOSE_FILE="${PARITY_COMPOSE_FILE:-${PROJECT_DIR}/docker-compose.yml}"
ENV_FILE="${PARITY_ENV_FILE:-${PROJECT_DIR}/.env}"
CADDYFILE="${PARITY_CADDYFILE:-${PROJECT_DIR}/Caddyfile}"
CADDYFILE_APP="${PARITY_CADDYFILE_APP:-${PROJECT_DIR}/Caddyfile.app}"

parity_fail() {
    printf 'parity: FAIL: %s\n' "$*" >&2
    exit 1
}

for path in "$CATALOG" "$VALUES_FILE" "$COMPOSE_FILE" "$ENV_FILE" "$CADDYFILE" "$CADDYFILE_APP"; do
    [[ -f "$path" ]] || parity_fail "missing required input ${path} (prepare a real deployment project root and env stand-ins; no fixture fallback exists)"
done
[[ -e "${PROJECT_DIR}/web-deploy-env" ]] ||
    parity_fail "missing ${PROJECT_DIR}/web-deploy-env (render project must expose the toolkit at web-deploy-env/)"
for tool in docker helm yq python3; do
    command -v "$tool" >/dev/null 2>&1 ||
        parity_fail "required real-render tool not found: ${tool} (fixture stubs are not supported)"
done

catalog_require "$CATALOG" || parity_fail "invalid service catalog ${CATALOG}"

# Shared edge-policy ownership and header invariants are checked from the same
# catalog by the dedicated policy owner; parity fails closed if it fails.
bash "${ROOT}/scripts/check-caddy-policy.sh" --root "$ROOT" --catalog "$CATALOG" ||
    parity_fail "Caddy edge-policy check failed"

work="$(mktemp -d "${TMPDIR:-/tmp}/deploy-parity.XXXXXX")"
trap 'rm -rf "$work"' EXIT

if ! yq -e '.composition.services | type == "!!seq"' "$VALUES_FILE" >/dev/null 2>&1; then
    parity_fail "values file must define composition.services as a sequence: ${VALUES_FILE}"
fi
yq -r '.composition.services[]' "$VALUES_FILE" >"${work}/selected.txt" ||
    parity_fail "unable to parse composition.services in ${VALUES_FILE}"
mapfile -t SELECTED_SERVICES <"${work}/selected.txt"
(( ${#SELECTED_SERVICES[@]} > 0 )) || parity_fail "composition.services is empty in ${VALUES_FILE}"
catalog_validate_selection "$CATALOG" "${SELECTED_SERVICES[@]}" ||
    parity_fail "invalid composition selection in ${VALUES_FILE}"

# The starter values file and toolkit root composition must select exactly the
# catalog's starter set; framework subsets are validated from their own values.
mapfile -t STARTER_SERVICES < <(catalog_starter_services "$CATALOG")
yq -r '.composition.services[]' "${ROOT}/deploy/k3s/values/starter-values.yaml" >"${work}/starter-values-services.txt" ||
    parity_fail "unable to parse starter-values composition.services"
printf '%s\n' "${STARTER_SERVICES[@]}" | LC_ALL=C sort >"${work}/catalog-starter.txt"
LC_ALL=C sort "${work}/starter-values-services.txt" >"${work}/starter-values-sorted.txt"
cmp -s "${work}/catalog-starter.txt" "${work}/starter-values-sorted.txt" ||
    parity_fail "starter-values.yaml composition.services differs from catalog.selection.starter"

compose_cmd=(
    docker compose
    -p parity
    -f "$COMPOSE_FILE"
    --project-directory "$PROJECT_DIR"
    --env-file "$ENV_FILE"
    --profile seed
    --profile auth-keys
)
"${compose_cmd[@]}" config --format json >"${work}/compose.json" ||
    parity_fail "docker compose config render failed"

cat >"${work}/platform-override.yaml" <<'YAML'
media:
  nfsServer: parity-media-host
  nfsPath: /srv/parity/media
YAML

helm lint "${ROOT}/deploy/k3s/charts/platform" \
    -f "$VALUES_FILE" -f "${work}/platform-override.yaml" >/dev/null ||
    parity_fail "helm lint failed for platform chart"
helm template platform "${ROOT}/deploy/k3s/charts/platform" \
    -f "$VALUES_FILE" -f "${work}/platform-override.yaml" >"${work}/platform.yaml" ||
    parity_fail "helm template failed for platform chart"
yq -o=json ea '.' "${work}/platform.yaml" >"${work}/platform.json" ||
    parity_fail "unable to convert platform Helm render to JSON"

app_args=(
    template app "${ROOT}/deploy/k3s/charts/app"
    -f "$VALUES_FILE"
    --set-file "caddy.caddyfile=${CADDYFILE}"
    --set-file "caddy.appConfig=${CADDYFILE_APP}"
)
lint_args=(
    "${ROOT}/deploy/k3s/charts/app"
    -f "$VALUES_FILE"
    --set-file "caddy.caddyfile=${CADDYFILE}"
    --set-file "caddy.appConfig=${CADDYFILE_APP}"
)
for svc in "${SELECTED_SERVICES[@]}"; do
    snippet="${ROOT}/deploy/compose/caddy/services/${svc}.caddy"
    [[ -s "$snippet" ]] ||
        parity_fail "missing or empty Caddy route snippet ${snippet} for selected service ${svc}"
    app_args+=(--set-file "caddy.snippets.${svc}=${snippet}")
    lint_args+=(--set-file "caddy.snippets.${svc}=${snippet}")
done
helm "${app_args[@]}" >"${work}/app.yaml" ||
    parity_fail "helm template failed for app chart"
helm lint "${lint_args[@]}" >/dev/null ||
    parity_fail "helm lint failed for app chart"
yq -o=json ea '.' "${work}/app.yaml" >"${work}/app.json" ||
    parity_fail "unable to convert app Helm render to JSON"

python3 - "$ROOT" "$PROJECT_DIR" "$CATALOG" "$VALUES_FILE" "${work}/selected.txt" \
    "$CADDYFILE" "$CADDYFILE_APP" "${work}/compose.json" \
    "${work}/platform.json" "${work}/app.json" <<'PY'
import json
import re
import sys
from pathlib import Path
from urllib.parse import urlsplit

(
    root_arg,
    project_arg,
    catalog_arg,
    values_arg,
    selected_arg,
    caddyfile_arg,
    caddyfile_app_arg,
    compose_arg,
    platform_arg,
    app_arg,
) = sys.argv[1:]

root = Path(root_arg)
project_dir = Path(project_arg)
catalog_path = Path(catalog_arg)
values_file = Path(values_arg)
selected_file = Path(selected_arg)
caddyfile = Path(caddyfile_arg)
caddyfile_app = Path(caddyfile_app_arg)
compose_path = Path(compose_arg)
platform_path = Path(platform_arg)
app_path = Path(app_arg)

failures = []


def fail(msg):
    failures.append(msg)


def read(path):
    return Path(path).read_text()


def read_bytes(path):
    return Path(path).read_bytes()


def load_json(path, label):
    try:
        return json.loads(Path(path).read_text())
    except (OSError, json.JSONDecodeError) as exc:
        fail(f"cannot parse {label} JSON {path}: {exc}")
        return {}


def exact_keys(obj, expected, label):
    if not isinstance(obj, dict):
        fail(f"{label} must be an object")
        return False
    keys = set(obj.keys())
    expected = set(expected)
    missing = sorted(expected - keys)
    extra = sorted(keys - expected)
    if missing:
        fail(f"{label} missing required key(s): {', '.join(missing)}")
    if extra:
        fail(f"{label} has unknown key(s): {', '.join(extra)}")
    return not missing and not extra


def duration_seconds(value):
    if value is None:
        return None
    if isinstance(value, (int, float)):
        return float(value) / 1e9 if value > 10000 else float(value)
    text = str(value).strip()
    m = re.fullmatch(r"([0-9]+(?:\.[0-9]+)?)(ns|us|ms|s|m|h)", text)
    if not m:
        m = re.fullmatch(r"([0-9]+)", text)
        return float(m.group(1)) if m else None
    number = float(m.group(1))
    factor = {"ns": 1e-9, "us": 1e-6, "ms": 1e-3, "s": 1.0, "m": 60.0, "h": 3600.0}
    return number * factor[m.group(2)]


def duration_ok(value):
    return isinstance(value, str) and re.fullmatch(r"[0-9]+(?:\.[0-9]+)?(s|m|h)", value) is not None


def compose_env(service):
    env = service.get("environment") or {}
    if isinstance(env, list):
        out = {}
        for item in env:
            if "=" in item:
                key, value = item.split("=", 1)
                out[key] = value
            else:
                out[item] = ""
        return out
    return {str(k): ("" if v is None else str(v)) for k, v in env.items()}


def container_env(container):
    out = {}
    for item in container.get("env", []) or []:
        name = item.get("name")
        if not name:
            continue
        if name in out:
            fail(f"duplicate Helm container env key: {name}")
        out[name] = item
    return out


def helm_env_plain(container):
    out = {}
    for name, item in container_env(container).items():
        if item.get("value") is not None:
            out[name] = str(item.get("value"))
    return out


def service_container(dep):
    containers = dep.get("spec", {}).get("template", {}).get("spec", {}).get("containers") or []
    return containers[0] if containers else {}


def load_rendered(path, label):
    data = load_json(path, label)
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


def find_doc(docs, kind, name, label):
    for d in docs:
        if d.get("kind") == kind and d.get("metadata", {}).get("name") == name:
            return d
    fail(f"{label} rendered manifest missing {kind}/{name}")
    return {}


def normalize_origin(raw, label):
    if not isinstance(raw, str) or not raw:
        fail(f"{label} is missing/empty")
        return None
    if raw.endswith("/"):
        fail(f"{label} must not have a trailing slash: {raw!r}")
        return None
    parsed = urlsplit(raw)
    if parsed.scheme not in {"http", "https"} or not parsed.hostname:
        fail(f"{label} must be an http(s) origin with a host: {raw!r}")
        return None
    if parsed.username or parsed.password or parsed.query or parsed.fragment or parsed.path not in {"", "/"}:
        fail(f"{label} must be a bare origin with no path/query/fragment/credentials: {raw!r}")
        return None
    host = parsed.hostname.lower()
    if ":" in host:
        host = f"[{host}]"
    netloc = host + (f":{parsed.port}" if parsed.port else "")
    normalized = f"{parsed.scheme}://{netloc}"
    if raw != normalized:
        fail(f"{label} is not normalized (got {raw!r}, expected {normalized!r})")
        return None
    return normalized


catalog = load_json(catalog_path, "service catalog")
selected = [line for line in selected_file.read_text().splitlines() if line != ""]

# --- Catalog schema and selection validity --------------------------------
TOP_KEYS = {
    "schemaVersion",
    "owner",
    "selection",
    "externalImages",
    "database",
    "edgePolicy",
    "services",
}
SELECTION_KEYS = {
    "starter",
    "selectableClasses",
    "requireNonEmpty",
    "rejectUnknown",
    "rejectDuplicates",
    "enforceDependencyClosure",
    "invalidCases",
}
SERVICE_KEYS = {
    "class",
    "workload",
    "chart",
    "helmName",
    "composeFile",
    "composeProfiles",
    "composeRequired",
    "dependsOn",
    "selectable",
    "port",
    "portEnv",
    "composeHealth",
    "helmProbes",
    "startupBudgetSeconds",
    "stopGraceSeconds",
    "databaseService",
    "routeSnippet",
    "env",
    "protection",
}
ENV_KEYS = {"composeFiles", "composeKeys", "helmKeys"}
HEALTH_KEYS = {"test", "interval", "timeout", "retries", "startPeriod"}
PROBE_KEYS = {
    "healthPath",
    "startupPeriodSeconds",
    "startupFailureThreshold",
    "startupBudgetSeconds",
    "readinessPeriodSeconds",
    "readinessFailureThreshold",
    "livenessPeriodSeconds",
    "livenessFailureThreshold",
    "livenessType",
}
PROTECTION_KEYS = {"shared", "podLocal"}
GATE_KEYS = {"name", "envKeys", "defaults", "multipliesByReplicas"}
ROLE_KEYS = {"database", "role", "passwordEnv", "urlEnv"}
EDGE_KEYS = {
    "ownerFile",
    "caddyfile",
    "routeDir",
    "routeSnippetSuffix",
    "requiredImports",
    "requiredSnippets",
    "preserveClientIpHeader",
    "stripHeaders",
    "requiredSecurityHeaders",
    "localOnlySecurityHeaders",
    "forbiddenDirectives",
    "caddyAppImport",
    "helmConfigMap",
    "derivedCopies",
    "routeImportOrder",
}

exact_keys(catalog, TOP_KEYS, "catalog")
if catalog.get("schemaVersion") != 1:
    fail("catalog.schemaVersion must be 1")
if catalog.get("owner") != "web-deploy-env/deploy/service-catalog.json":
    fail("catalog.owner must be web-deploy-env/deploy/service-catalog.json")

selection_cfg = catalog.get("selection")
if exact_keys(selection_cfg, SELECTION_KEYS, "catalog.selection"):
    for bool_key in ("requireNonEmpty", "rejectUnknown", "rejectDuplicates", "enforceDependencyClosure"):
        if not isinstance(selection_cfg.get(bool_key), bool):
            fail(f"catalog.selection.{bool_key} must be boolean")
    if not isinstance(selection_cfg.get("starter"), list) or not selection_cfg.get("starter"):
        fail("catalog.selection.starter must be a non-empty list")
    if not isinstance(selection_cfg.get("selectableClasses"), list) or not selection_cfg.get("selectableClasses"):
        fail("catalog.selection.selectableClasses must be a non-empty list")
    if not isinstance(selection_cfg.get("invalidCases"), list) or not selection_cfg.get("invalidCases"):
        fail("catalog.selection.invalidCases must be a non-empty list")

services = catalog.get("services")
if not isinstance(services, dict) or not services:
    fail("catalog.services must be a non-empty object")
    services = {}

ALLOWED_CLASSES = {"core", "optional", "one_shot"}
ALLOWED_WORKLOADS = {"long-running", "database", "one-shot", "job"}
ALLOWED_CHARTS = {"external", "platform", "app", "app-job", "compose-job", "k3s-job"}

seen_ports = {}
seen_env_ports = {}
role_map = {}
for name, info in sorted(services.items()):
    label = f"catalog.services.{name}"
    if not exact_keys(info, SERVICE_KEYS, label):
        continue
    if info["class"] not in ALLOWED_CLASSES:
        fail(f"{label}.class invalid: {info['class']!r}")
    if info["workload"] not in ALLOWED_WORKLOADS:
        fail(f"{label}.workload invalid: {info['workload']!r}")
    if info["chart"] not in ALLOWED_CHARTS:
        fail(f"{label}.chart invalid: {info['chart']!r}")
    if not isinstance(info["dependsOn"], list):
        fail(f"{label}.dependsOn must be a list")
        info["dependsOn"] = []
    for dep in info["dependsOn"]:
        if dep not in services:
            fail(f"{label} depends on unknown service {dep!r}")
        if dep == name:
            fail(f"{label} cannot depend on itself")
    if not isinstance(info["composeProfiles"], list):
        fail(f"{label}.composeProfiles must be a list")
        info["composeProfiles"] = []
    if not isinstance(info["composeRequired"], bool):
        fail(f"{label}.composeRequired must be boolean")
    if not isinstance(info["selectable"], bool):
        fail(f"{label}.selectable must be boolean")
    if info["selectable"] and info["class"] != "optional":
        fail(f"{label}: only optional services may be selectable")
    if info["class"] == "optional" and not info["selectable"]:
        fail(f"{label}: optional services must be selectable")
    if info["class"] == "one_shot":
        if info["chart"] not in {"app-job", "compose-job", "k3s-job"}:
            fail(f"{label}: one-shot must use a job chart")
        if info["workload"] not in {"one-shot", "job"}:
            fail(f"{label}: one-shot workload mismatch")
    else:
        if info["chart"] in {"app-job", "compose-job", "k3s-job"}:
            fail(f"{label}: profile/Job mismatch for non-one-shot service")
        if info["workload"] in {"one-shot", "job"}:
            fail(f"{label}: profile/Job mismatch for long-running service")
    if info["composeProfiles"] and info["class"] != "one_shot":
        fail(f"{label}: long-running services must not declare compose profiles")
    if info["composeFile"] is not None:
        if not isinstance(info["composeFile"], str) or not (root / info["composeFile"]).is_file():
            fail(f"{label}.composeFile missing: {info['composeFile']!r}")
        else:
            text = read(root / info["composeFile"])
            for profile in info["composeProfiles"]:
                if f'"{profile}"' not in text and f"'{profile}'" not in text:
                    fail(f"{label}: compose profile {profile!r} not found in {info['composeFile']}")
    if info["port"] is not None:
        if not isinstance(info["port"], int) or info["port"] <= 0:
            fail(f"{label}.port must be a positive integer")
        elif info["port"] in seen_ports:
            fail(f"catalog port collision: {info['port']} on {seen_ports[info['port']]} and {name}")
        else:
            seen_ports[info["port"]] = name
    if info["portEnv"] is not None:
        if info["port"] is None:
            fail(f"{label}.portEnv requires port")
        if info["portEnv"] in seen_env_ports:
            fail(f"catalog port env collision: {info['portEnv']} on {seen_env_ports[info['portEnv']]} and {name}")
        seen_env_ports[info["portEnv"]] = name
    if info["routeSnippet"] is not None:
        if info["class"] != "optional":
            fail(f"{label}.routeSnippet only applies to selectable optional services")
        elif info["routeSnippet"] != f"{name}.caddy":
            fail(f"{label}.routeSnippet must be {name}.caddy")
    if info["class"] == "optional" and info["routeSnippet"] is None:
        fail(f"{label}: selected backends require a Caddy route snippet")
    if info["workload"] == "long-running":
        if info["composeFile"] is None:
            fail(f"{label}: long-running service missing composeFile")
        if not info["composeProfiles"] == []:
            fail(f"{label}: long-running service profiles must be empty")
        if not info["composeRequired"]:
            fail(f"{label}: long-running service must be composeRequired")
        if not isinstance(info["stopGraceSeconds"], int) or info["stopGraceSeconds"] <= 0:
            fail(f"{label}: long-running service requires positive stopGraceSeconds")
        if info["env"] is None:
            fail(f"{label}: long-running service requires env contract")
        if (root / "deploy/k3s/charts/platform/templates/resources.yaml").is_file():
            pass
        if info["chart"] in {"app", "platform"} and info["port"] is not None:
            if info["helmProbes"] is None:
                fail(f"{label}: chart workload with port requires helmProbes")
            if info["composeHealth"] is None:
                fail(f"{label}: long-running service with catalog port requires composeHealth")
    if info["composeHealth"] is not None:
        if exact_keys(info["composeHealth"], HEALTH_KEYS, f"{label}.composeHealth"):
            health = info["composeHealth"]
            if not isinstance(health["test"], list) or not health["test"] or not all(isinstance(v, str) for v in health["test"]):
                fail(f"{label}.composeHealth.test must be a non-empty string list")
            for key in ("interval", "timeout", "startPeriod"):
                if not duration_ok(health[key]):
                    fail(f"{label}.composeHealth.{key} invalid duration {health[key]!r}")
            if not isinstance(health["retries"], int) or health["retries"] <= 0:
                fail(f"{label}.composeHealth.retries must be a positive integer")
    if info["helmProbes"] is not None:
        if exact_keys(info["helmProbes"], PROBE_KEYS, f"{label}.helmProbes"):
            probes = info["helmProbes"]
            for key in (
                "startupPeriodSeconds",
                "startupFailureThreshold",
                "startupBudgetSeconds",
                "readinessPeriodSeconds",
                "readinessFailureThreshold",
                "livenessPeriodSeconds",
                "livenessFailureThreshold",
            ):
                if not isinstance(probes[key], int) or probes[key] <= 0:
                    fail(f"{label}.helmProbes.{key} must be a positive integer")
            if probes["livenessType"] != "tcpSocket":
                fail(f"{label}.helmProbes.livenessType must be tcpSocket")
            if probes["startupBudgetSeconds"] != probes["startupPeriodSeconds"] * probes["startupFailureThreshold"]:
                fail(f"{label}.helmProbes.startupBudgetSeconds does not equal period * failureThreshold")
            if probes["startupBudgetSeconds"] != info["startupBudgetSeconds"]:
                fail(f"{label}.startupBudgetSeconds disagrees with helmProbes.startupBudgetSeconds")
    if info["startupBudgetSeconds"] is not None and (not isinstance(info["startupBudgetSeconds"], int) or info["startupBudgetSeconds"] <= 0):
        fail(f"{label}.startupBudgetSeconds must be a positive integer")
    if info["env"] is not None and exact_keys(info["env"], ENV_KEYS, f"{label}.env"):
        env_spec = info["env"]
        for key in ("composeFiles", "composeKeys"):
            if not isinstance(env_spec[key], list) or not all(isinstance(v, str) for v in env_spec[key]):
                fail(f"{label}.env.{key} must be a string list")
                env_spec[key] = []
        if len(set(env_spec["composeKeys"])) != len(env_spec["composeKeys"]):
            fail(f"{label}.env.composeKeys contains duplicates")
        if env_spec["helmKeys"] is not None:
            if not isinstance(env_spec["helmKeys"], list) or not all(isinstance(v, str) for v in env_spec["helmKeys"]):
                fail(f"{label}.env.helmKeys must be a string list or null")
                env_spec["helmKeys"] = []
            elif len(set(env_spec["helmKeys"])) != len(env_spec["helmKeys"]):
                fail(f"{label}.env.helmKeys contains duplicates")
        for env_file in env_spec["composeFiles"]:
            if not (root / "deploy/compose" / env_file).is_file():
                fail(f"{label}.env compose file missing: {env_file}")
    if info["protection"] is not None and exact_keys(info["protection"], PROTECTION_KEYS, f"{label}.protection"):
        prot = info["protection"]
        if not isinstance(prot["shared"], list) or not all(isinstance(v, str) for v in prot["shared"]):
            fail(f"{label}.protection.shared must be a string list")
        if not isinstance(prot["podLocal"], list):
            fail(f"{label}.protection.podLocal must be a list")
            prot["podLocal"] = []
        for gate in prot["podLocal"]:
            if not exact_keys(gate, GATE_KEYS, f"{label}.protection.podLocal"):
                continue
            if not isinstance(gate["name"], str) or not gate["name"]:
                fail(f"{label}.protection gate name required")
            if not isinstance(gate["envKeys"], list) or not all(isinstance(v, str) for v in gate["envKeys"]):
                fail(f"{label}.protection gate {gate.get('name')} envKeys must be a string list")
                continue
            if len(set(gate["envKeys"])) != len(gate["envKeys"]):
                fail(f"{label}.protection gate {gate.get('name')} envKeys contains duplicates")
            if not isinstance(gate["defaults"], dict):
                fail(f"{label}.protection gate {gate.get('name')} defaults must be an object")
                continue
            if set(gate["defaults"].keys()) != set(gate["envKeys"]):
                fail(f"{label}.protection gate {gate.get('name')} defaults keys must match envKeys")
            for key, value in gate["defaults"].items():
                if not isinstance(value, int) or value <= 0:
                    fail(f"{label}.protection gate {gate.get('name')} default {key} must be a positive integer")
            if gate["multipliesByReplicas"] is not True:
                fail(f"{label}.protection gate {gate.get('name')} must multiply by rendered replicas")
            if info["env"] is not None:
                for env_file in info["env"].get("composeFiles", []):
                    example = root / "deploy/compose" / f"{env_file}.example"
                    if not example.is_file():
                        continue
                    example_text = read(example)
                    for key, value in gate["defaults"].items():
                        pattern = re.compile(r"^\s*#\s*" + re.escape(key) + r"=\s*" + str(value) + r"(?:\s|#|$)", re.M)
                        if not pattern.search(example_text):
                            fail(f"{label}.protection gate {gate['name']}: {example.name} does not document default {key}={value}")
    if info["class"] == "optional":
        if info["protection"] is None or not info["protection"].get("shared"):
            fail(f"{label}: selectable backend requires shared/podLocal protection classification")
    if info["databaseService"] is not None:
        if info["databaseService"] not in services:
            fail(f"{label}.databaseService references unknown service {info['databaseService']!r}")

# Request-reserve invariant: pod-local stream slots plus finish lease slots
# must fit the fixed request class of the dedicated lock reserve.
media_info = services.get("media") or {}
media_prot = media_info.get("protection") or {}
gate_defaults = {g.get("name"): g.get("defaults", {}) for g in media_prot.get("podLocal", []) if isinstance(g, dict)}
stream_gate = gate_defaults.get("upload_stream_slots_read_pacing", {}).get("MEDIA_UPLOAD_STREAM_CONCURRENCY")
finish_gate = gate_defaults.get("upload_finish_leases", {}).get("MEDIA_UPLOAD_FINISH_CONCURRENCY")
lock_default_for_reserve = (((catalog.get("database") or {}).get("defaults") or {}).get("lockMaxConns", 0))
request_reserve = max(0, int(lock_default_for_reserve) - 2)
if not isinstance(stream_gate, int) or not isinstance(finish_gate, int):
    fail("media protection gates must classify upload_stream_slots_read_pacing and upload_finish_leases")
elif stream_gate + finish_gate > request_reserve:
    fail(f"media stream+finish slots ({stream_gate}+{finish_gate}) exceed request lock reserve {request_reserve} (lockMaxConns={lock_default_for_reserve})")

# Database role map and connection-budget declarations.
database = catalog.get("database")
if exact_keys(database, {"defaults", "connectionBudget", "roles"}, "catalog.database"):
    defaults = database.get("defaults")
    if exact_keys(defaults, {"maxOpenConns", "maxIdleConns", "lockMaxConns"}, "catalog.database.defaults"):
        for key, value in defaults.items():
            if not isinstance(value, int) or value < 0:
                fail(f"catalog.database.defaults.{key} must be a non-negative integer")
    budget = database.get("connectionBudget")
    if exact_keys(
        budget,
        {
            "reserveConnections",
            "healthConnectionPerReplica",
            "listenerConnectionPerReplica",
            "listenerServices",
            "maxConnections",
        },
        "catalog.database.connectionBudget",
    ):
        for key in ("reserveConnections", "healthConnectionPerReplica", "listenerConnectionPerReplica"):
            if not isinstance(budget.get(key), int) or budget.get(key) < 0:
                fail(f"catalog.database.connectionBudget.{key} must be a non-negative integer")
        if exact_keys(budget.get("maxConnections"), {"composeDefault", "k3sDefault"}, "catalog.database.connectionBudget.maxConnections"):
            for key, value in budget["maxConnections"].items():
                if not isinstance(value, int) or value <= 0:
                    fail(f"catalog.database.connectionBudget.maxConnections.{key} must be positive")
        listener_services = budget.get("listenerServices")
        if not isinstance(listener_services, list) or not listener_services:
            fail("catalog.database.connectionBudget.listenerServices must be a non-empty list")
        else:
            if len(set(listener_services)) != len(listener_services):
                fail("catalog.database.connectionBudget.listenerServices contains duplicates")
            platform_services = sorted(name for name, info in services.items() if info.get("chart") == "platform")
            if sorted(listener_services) != platform_services:
                fail(
                    "catalog.database.connectionBudget.listenerServices must equal the platform backend set: "
                    f"declared={sorted(listener_services)} platform={platform_services}"
                )
    roles = database.get("roles")
    if not isinstance(roles, dict) or not roles:
        fail("catalog.database.roles must be a non-empty object")
    else:
        seen_dbs = {}
        seen_roles = {}
        for svc_name, role in sorted(roles.items()):
            label = f"catalog.database.roles.{svc_name}"
            if svc_name not in services:
                fail(f"{label} references unknown service")
            if not exact_keys(role, ROLE_KEYS, label):
                continue
            for key in ROLE_KEYS:
                if not isinstance(role[key], str) or not role[key]:
                    fail(f"{label}.{key} must be a non-empty string")
            if role["database"] in seen_dbs:
                fail(f"duplicate database name {role['database']} for {seen_dbs[role['database']]} and {svc_name}")
            seen_dbs[role["database"]] = svc_name
            if role["role"] in seen_roles:
                fail(f"duplicate role name {role['role']} for {seen_roles[role['role']]} and {svc_name}")
            seen_roles[role["role"]] = svc_name
        for name, info in services.items():
            if info.get("workload") == "long-running" and info.get("databaseService") is not None:
                if info["databaseService"] not in roles:
                    fail(f"service {name} databaseService {info['databaseService']} has no role map entry")

# External image pins and derived literal consumers.
external = catalog.get("externalImages")
if exact_keys(external, {"postgres", "cloudflared", "caddy"}, "catalog.externalImages"):
    for image_name, entry in sorted(external.items()):
        label = f"catalog.externalImages.{image_name}"
        if not exact_keys(entry, {"ref", "consumers"}, label):
            continue
        ref = entry.get("ref")
        if not isinstance(ref, str) or not ref or ref.endswith(":latest") or ("@" not in ref and ":" not in ref.split("/")[-1]):
            fail(f"{label}.ref must be an explicit pinned image reference: {ref!r}")
            continue
        consumers = entry.get("consumers")
        if not isinstance(consumers, list) or not consumers:
            fail(f"{label}.consumers must be a non-empty list")
        else:
            for rel in consumers:
                consumer = root / rel
                if not consumer.is_file():
                    fail(f"{label}.consumers missing file: {rel}")
                elif ref not in read(consumer):
                    fail(f"{label}: derived literal {ref!r} missing from consumer {rel}")

# Caddy edge catalog declaration.
edge = catalog.get("edgePolicy")
if exact_keys(edge, EDGE_KEYS, "catalog.edgePolicy"):
    owner_path = root / str(edge.get("ownerFile") or "")
    if not owner_path.is_file():
        fail(f"catalog.edgePolicy.ownerFile missing: {edge.get('ownerFile')}")
    primary_caddy = root / str(edge.get("caddyfile") or "")
    if not primary_caddy.is_file():
        fail(f"catalog.edgePolicy.caddyfile missing: {edge.get('caddyfile')}")
    route_dir = root / str(edge.get("routeDir") or "")
    if not route_dir.is_dir():
        fail(f"catalog.edgePolicy.routeDir missing: {edge.get('routeDir')}")
    for key in ("requiredImports", "requiredSnippets", "stripHeaders", "requiredSecurityHeaders", "localOnlySecurityHeaders", "forbiddenDirectives", "derivedCopies", "routeImportOrder"):
        if not isinstance(edge.get(key), list):
            fail(f"catalog.edgePolicy.{key} must be a list")
    for rel in edge.get("derivedCopies") or []:
        if not (root / rel).is_file():
            fail(f"catalog.edgePolicy derived copy missing: {rel}")
        elif (root / rel).read_bytes() != owner_path.read_bytes():
            fail(f"catalog.edgePolicy derived copy differs from owner: {rel}")

# Selection closure and starter validation.
selectable = sorted(name for name, info in services.items() if info.get("selectable") is True)
core_services = {name for name, info in services.items() if info.get("class") == "core"}
active_services = core_services | set(selected)

if len(set(selected)) != len(selected):
    fail(f"duplicate selected service IDs: {selected}")
for svc in selected:
    if svc not in selectable:
        fail(f"unknown or non-selectable selected service: {svc}")
for svc in sorted(active_services):
    info = services.get(svc)
    if not isinstance(info, dict):
        continue
    for dep in info.get("dependsOn") or []:
        if dep not in active_services:
            fail(f"dependency closure violation: selected set {selected} lacks {dep} required by {svc}")
        elif dep in services and services[dep].get("class") == "one_shot":
            fail(f"dependency closure violation: {svc} depends on one-shot {dep}")

starter = (selection_cfg or {}).get("starter") or []
if len(set(starter)) != len(starter):
    fail(f"catalog.selection.starter contains duplicates: {starter}")
for svc in starter:
    if svc not in selectable:
        fail(f"catalog.selection.starter includes unknown/non-selectable service: {svc}")
starter_active = core_services | set(starter)
for svc in sorted(starter_active):
    info = services.get(svc)
    if not isinstance(info, dict):
        continue
    for dep in info.get("dependsOn") or []:
        if dep not in starter_active:
            fail(f"catalog.selection.starter closure violation: {svc} requires {dep}")

# The toolkit root composition includes the starter-selected optional fragments
# and one-shots plus the shared base; unselected optional fragments stay out.
if services:
    root_compose_path = root / "deploy/compose/docker-compose.yml"
    if not root_compose_path.is_file():
        fail("missing deploy/compose/docker-compose.yml root composition")
    else:
        root_compose_text = read(root_compose_path)
        base_compose_files = {
            info.get("composeFile")
            for info in services.values()
            if isinstance(info, dict) and info.get("class") == "core" and info.get("composeFile")
        }
        for rel in sorted(path for path in base_compose_files if path):
            if rel not in root_compose_text:
                fail(f"deploy/compose/docker-compose.yml does not include core composition {rel}")
        for name, info in sorted(services.items()):
            if not isinstance(info, dict) or info.get("class") != "optional" or not info.get("composeFile"):
                continue
            rel = info["composeFile"]
            included = rel in root_compose_text
            if name in starter and not included:
                fail(f"deploy/compose/docker-compose.yml does not include starter service {name} ({rel})")
            if name not in starter and included:
                fail(f"deploy/compose/docker-compose.yml includes non-starter service {name} ({rel})")
        for name, info in sorted(services.items()):
            if not isinstance(info, dict) or info.get("class") != "one_shot" or not info.get("composeFile"):
                continue
            # Both one-shot fragments are valid toolkit root entries; their
            # profiles decide when they run.
            if info["composeFile"] not in root_compose_text:
                fail(f"deploy/compose/docker-compose.yml does not include one-shot {name} ({info['composeFile']})")

# k3s-deploy/budget formula derived literals must match the catalog owner.
deploy_script = read(root / "scripts/k3s-deploy.sh")
k3s_config = read(root / "scripts/lib/k3s-config.sh")
if "k3s_postgres_connection_budget" not in deploy_script:
    fail("scripts/k3s-deploy.sh must derive the connection budget via k3s_postgres_connection_budget")
if "k3s_required_images" not in deploy_script:
    fail("scripts/k3s-deploy.sh must derive rollout images via k3s_required_images")
if isinstance(budget, dict):
    reserve = budget.get("reserveConnections")
    health = budget.get("healthConnectionPerReplica")
    listener = budget.get("listenerConnectionPerReplica")
    max_conn = (budget.get("maxConnections") or {}).get("k3sDefault")
    if isinstance(reserve, int) and isinstance(health, int) and isinstance(listener, int):
        expected_reserve_line = f"local budget={reserve} replicas svc"
        if expected_reserve_line not in k3s_config:
            fail(f"scripts/lib/k3s-config.sh connection-budget reserve differs from catalog: expected {expected_reserve_line!r}")
        expected_app_line = f"budget=$(( budget + replicas * (open_conns + lock_conns + {health}) ))"
        if expected_app_line not in k3s_config:
            fail(f"scripts/lib/k3s-config.sh connection-budget base formula differs from catalog: expected {expected_app_line!r}")
        expected_platform_line = f"budget=$(( budget + replicas * (open_conns + lock_conns + {health} + {listener}) ))"
        if expected_platform_line not in k3s_config:
            fail(f"scripts/lib/k3s-config.sh connection-budget listener formula differs from catalog: expected {expected_platform_line!r}")
        if f"listeners={listener}" in deploy_script or "platform_replicas=2" in deploy_script:
            fail("scripts/k3s-deploy.sh must not keep hardcoded replica/budget literals")
    if isinstance(max_conn, int):
        if f'K3S_PG_MAX_CONNECTIONS:-{max_conn}' not in deploy_script:
            fail(f"scripts/k3s-deploy.sh K3S_PG_MAX_CONNECTIONS default differs from catalog k3sDefault={max_conn}")
if isinstance(database, dict) and isinstance(database.get("defaults"), dict):
    pass
base_compose_text = read(root / "deploy/compose/base.yml")
compose_max = ((database or {}).get("connectionBudget") or {}).get("maxConnections", {}).get("composeDefault")
if isinstance(compose_max, int):
    if f"max_connections=${{POSTGRES_MAX_CONNECTIONS:-{compose_max}}}" not in base_compose_text:
        fail(f"deploy/compose/base.yml postgres max_connections default differs from catalog composeDefault={compose_max}")

if failures:
    for failure in failures:
        print(f"parity: FAIL: {failure}", file=sys.stderr)
    sys.exit(1)

# --- Load real renders ------------------------------------------------------
compose = load_json(compose_path, "Compose render")
compose_services = compose.get("services") or {}
platform_docs = load_rendered(platform_path, "platform render")
app_docs = load_rendered(app_path, "app render")

# --- Selected service set parity -------------------------------------------
platform_deployments = {d["metadata"]["name"]: d for d in docs_by_kind(platform_docs, "Deployment")}
expected_platform = sorted(name for name in selected if services.get(name, {}).get("chart") == "platform")
if sorted(platform_deployments) != expected_platform:
    fail(f"composition selected-set mismatch: values={selected}, platform workloads={sorted(platform_deployments)}")

app_deployments = {d["metadata"]["name"]: d for d in docs_by_kind(app_docs, "Deployment")}
expected_app = sorted(name for name, info in services.items() if info.get("chart") == "app")
if sorted(app_deployments) != expected_app:
    fail(f"app chart workload mismatch: expected {expected_app}, got {sorted(app_deployments)}")

app_jobs = {d["metadata"]["name"]: d for d in docs_by_kind(app_docs, "Job")}
for name, info in sorted(services.items()):
    if info.get("chart") == "app-job":
        expected_job_name = info.get("helmName")
        if expected_job_name not in app_jobs:
            fail(f"app chart missing Job/{expected_job_name} for one-shot {name}")

required_compose = set()
optional_compose = set()
for name, info in services.items():
    if not info.get("composeFile"):
        continue
    deps = set(info.get("dependsOn") or [])
    if info.get("class") in {"core", "optional"}:
        if name in active_services and info.get("composeRequired"):
            required_compose.add(name)
    elif info.get("class") == "one_shot" and deps <= active_services:
        if info.get("composeRequired"):
            required_compose.add(name)
        else:
            optional_compose.add(name)
actual_compose = set(compose_services)
missing_compose = sorted(required_compose - actual_compose)
extra_compose = sorted(actual_compose - (required_compose | optional_compose))
if missing_compose:
    fail(f"Compose missing required service(s): {', '.join(missing_compose)}")
if extra_compose:
    fail(f"Compose contains unselected/unknown service(s): {', '.join(extra_compose)}")
for name in sorted(actual_compose):
    if name not in services:
        fail(f"Compose service {name} has no catalog entry")
        continue
    expected_profiles = sorted(services[name].get("composeProfiles") or [])
    actual_profiles = sorted(compose_services[name].get("profiles") or [])
    if expected_profiles != actual_profiles:
        fail(f"Compose service {name} profiles mismatch: catalog={expected_profiles}, rendered={actual_profiles}")

expected_route_services = {
    name for name in selected
    if services.get(name, {}).get("routeSnippet") is not None
}
route_dir = root / str((edge or {}).get("routeDir") or "deploy/compose/caddy/services")
if route_dir.is_dir():
    snippet_stems = {p.stem for p in route_dir.glob("*.caddy")}
    catalog_snippet_stems = {
        name for name, info in services.items() if info.get("routeSnippet") is not None
    }
    extra_snippets = sorted(snippet_stems - catalog_snippet_stems)
    if extra_snippets:
        fail(f"unknown/extra Caddy route snippet file(s): {', '.join(extra_snippets)}")
    for svc in sorted(expected_route_services):
        snippet = route_dir / f"{svc}.caddy"
        if not snippet.is_file() or not read(snippet).strip():
            fail(f"missing or empty Caddy route snippet {snippet.relative_to(root)} for selected service {svc}")
            continue
        info = services.get(svc, {})
        snippet_text = read(snippet)
        if "reverse_proxy" in snippet_text and info.get("port") is not None and info.get("portEnv"):
            placeholder = "{$" + str(info["portEnv"]) + ":" + str(info["port"]) + "}"
            if placeholder not in snippet_text:
                fail(
                    f"Caddy route snippet {svc}.caddy must proxy to catalog port "
                    f"placeholder {placeholder}"
                )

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

# --- Compose environment, ports, health, grace ------------------------------
compose_envs = {}
for name in sorted(actual_compose):
    info = services.get(name, {})
    c_svc = compose_services[name]
    c_env = compose_env(c_svc)
    compose_envs[name] = c_env
    env_spec = info.get("env")
    if env_spec is not None:
        expected_keys = set(env_spec.get("composeKeys") or [])
        actual_keys = set(c_env.keys())
        if actual_keys != expected_keys:
            missing = sorted(expected_keys - actual_keys)
            extra = sorted(actual_keys - expected_keys)
            if missing:
                fail(f"{name} Compose env keys missing from catalog contract: {missing}")
            if extra:
                fail(f"{name} Compose uncontractlisted env keys: {extra}")
    port = info.get("port")
    port_env = info.get("portEnv")
    if port_env and str(c_env.get(port_env, "")) != str(port):
        fail(f"{name} Compose {port_env}={c_env.get(port_env)!r} expected {port}")
    health = info.get("composeHealth")
    rendered_health = c_svc.get("healthcheck")
    if health is not None:
        if not isinstance(rendered_health, dict):
            fail(f"{name} Compose missing healthcheck matching catalog")
        else:
            test = rendered_health.get("test")
            if isinstance(test, str):
                test = [test]
            if test != health["test"]:
                fail(f"{name} Compose healthcheck.test mismatch: rendered={test}, catalog={health['test']}")
            for key, rendered_key in (("interval", "interval"), ("timeout", "timeout")):
                if duration_seconds(rendered_health.get(rendered_key)) != duration_seconds(health[key]):
                    fail(f"{name} Compose healthcheck.{key} mismatch: rendered={rendered_health.get(rendered_key)!r}, catalog={health[key]!r}")
            if int(rendered_health.get("retries", -1)) != health["retries"]:
                fail(f"{name} Compose healthcheck.retries mismatch: rendered={rendered_health.get('retries')}, catalog={health['retries']}")
            start_period = rendered_health.get("start_period", rendered_health.get("startPeriod"))
            if duration_seconds(start_period) != duration_seconds(health["startPeriod"]):
                fail(f"{name} Compose healthcheck.start_period mismatch: rendered={start_period!r}, catalog={health['startPeriod']!r}")
    elif rendered_health:
        fail(f"{name} Compose has an uncontracted healthcheck")
    grace = info.get("stopGraceSeconds")
    rendered_grace = c_svc.get("stop_grace_period", c_svc.get("stopGracePeriod"))
    if grace is not None:
        if duration_seconds(rendered_grace) != float(grace):
            fail(f"{name} Compose stop_grace_period mismatch: rendered={rendered_grace!r}, catalog={grace}s")
    elif rendered_grace is not None:
        fail(f"{name} Compose has an uncontracted stop_grace_period: {rendered_grace!r}")

# --- Helm workloads: ports, env, probes, grace, PDB -------------------------
all_deployments = {**platform_deployments, **app_deployments}
expected_service_names = set()
for name in expected_platform:
    if services[name].get("port") is not None:
        expected_service_names.add(name)
for name in expected_app:
    if services[name].get("port") is not None:
        expected_service_names.add(name)
rendered_services = {}
for docs, label in ((platform_docs, "platform"), (app_docs, "app")):
    for svc in docs_by_kind(docs, "Service"):
        svc_name = svc.get("metadata", {}).get("name")
        rendered_services[svc_name] = svc
        port = services.get(svc_name, {}).get("port")
        ports = svc.get("spec", {}).get("ports") or []
        if port is None:
            fail(f"{label} Service/{svc_name} has no catalog port contract")
        elif not ports or int(ports[0].get("port", 0)) != int(port):
            fail(f"{svc_name} Kubernetes Service port mismatch: rendered={ports}, catalog={port}")
if set(rendered_services) != expected_service_names:
    fail(f"Kubernetes Service set mismatch: expected {sorted(expected_service_names)}, got {sorted(rendered_services)}")

for name, dep in sorted(all_deployments.items()):
    info = services.get(name, {})
    c = service_container(dep)
    port = info.get("port")
    container_ports = c.get("ports") or []
    if port is not None:
        if not container_ports or int(container_ports[0].get("containerPort", 0)) != int(port):
            fail(f"{name} Helm containerPort mismatch: rendered={container_ports}, catalog={port}")
    elif container_ports:
        fail(f"{name} Helm container declares uncontracted ports: {container_ports}")

    h_env_items = container_env(c)
    h_env = helm_env_plain(c)
    env_spec = info.get("env")
    if env_spec is not None and env_spec.get("helmKeys") is not None:
        expected_keys = set(env_spec["helmKeys"])
        actual_keys = set(h_env_items.keys())
        if actual_keys != expected_keys:
            missing = sorted(expected_keys - actual_keys)
            extra = sorted(actual_keys - expected_keys)
            if missing:
                fail(f"{name} Helm env keys missing from catalog contract: {missing}")
            if extra:
                fail(f"{name} Helm uncontractlisted env keys: {extra}")
    if info.get("portEnv") and str(h_env.get(info["portEnv"], "")) != str(port):
        fail(f"{name} Helm {info['portEnv']}={h_env.get(info['portEnv'])!r} expected {port}")

    db_service = info.get("databaseService")
    if db_service and "DATABASE_URL" in h_env_items:
        key_ref = (((h_env_items["DATABASE_URL"].get("valueFrom") or {}).get("secretKeyRef")) or {}).get("key")
        expected_url_key = (role_map.get(db_service) or (database or {}).get("roles", {}).get(db_service, {})).get("urlEnv")
        if expected_url_key and key_ref != expected_url_key:
            fail(f"{name} Helm DATABASE_URL secret key {key_ref!r} expected {expected_url_key!r}")

    probes = info.get("helmProbes")
    pod = dep.get("spec", {}).get("template", {}).get("spec", {})
    grace = pod.get("terminationGracePeriodSeconds")
    stop_grace = info.get("stopGraceSeconds")
    if stop_grace is not None:
        if grace != stop_grace:
            fail(f"{name} Helm terminationGracePeriodSeconds {grace!r} expected catalog {stop_grace}")
    if probes is not None:
        for probe_name, path_key, period_key, failure_key in (
            ("startupProbe", "healthPath", "startupPeriodSeconds", "startupFailureThreshold"),
            ("readinessProbe", "healthPath", "readinessPeriodSeconds", "readinessFailureThreshold"),
        ):
            probe = c.get(probe_name) or {}
            path = (probe.get("httpGet") or {}).get("path")
            if path != probes["healthPath"]:
                fail(f"{name} Helm {probe_name} path {path!r} expected {probes['healthPath']!r}")
            if int(probe.get("periodSeconds", -1)) != probes[period_key]:
                fail(f"{name} Helm {probe_name} periodSeconds {probe.get('periodSeconds')!r} expected {probes[period_key]}")
            if int(probe.get("failureThreshold", -1)) != probes[failure_key]:
                fail(f"{name} Helm {probe_name} failureThreshold {probe.get('failureThreshold')!r} expected {probes[failure_key]}")
        startup = c.get("startupProbe") or {}
        budget_s = int(startup.get("failureThreshold", 0)) * int(startup.get("periodSeconds", 0))
        if budget_s != info.get("startupBudgetSeconds"):
            fail(f"{name} Helm startup probe budget {budget_s}s expected catalog {info.get('startupBudgetSeconds')}s")
        liveness = c.get("livenessProbe") or {}
        if "httpGet" in liveness or "tcpSocket" not in liveness:
            fail(f"{name} liveness probe must be TCP (not DB-checking /healthz)")
        if int(liveness.get("periodSeconds", -1)) != probes["livenessPeriodSeconds"]:
            fail(f"{name} Helm liveness periodSeconds {liveness.get('periodSeconds')!r} expected {probes['livenessPeriodSeconds']}")
        if int(liveness.get("failureThreshold", -1)) != probes["livenessFailureThreshold"]:
            fail(f"{name} Helm liveness failureThreshold {liveness.get('failureThreshold')!r} expected {probes['livenessFailureThreshold']}")
    elif info.get("workload") == "long-running":
        if c.get("startupProbe") or c.get("readinessProbe") or c.get("livenessProbe"):
            fail(f"{name} Helm declares uncontracted probes")

# Seed Job env contract and image digest enforcement across Deployments/Jobs.
for name, info in sorted(services.items()):
    if info.get("chart") != "app-job":
        continue
    job_name = info.get("helmName")
    job = app_jobs.get(job_name)
    if not job:
        continue
    pod = job.get("spec", {}).get("template", {}).get("spec", {})
    containers = pod.get("containers") or []
    if not containers:
        fail(f"Job/{job_name} has no container")
        continue
    c = containers[0]
    env_items = container_env(c)
    env_spec = info.get("env")
    if env_spec is not None and env_spec.get("helmKeys") is not None:
        expected_keys = set(env_spec["helmKeys"])
        actual_keys = set(env_items.keys())
        if actual_keys != expected_keys:
            missing = sorted(expected_keys - actual_keys)
            extra = sorted(actual_keys - expected_keys)
            if missing:
                fail(f"Job/{job_name} Helm env keys missing from catalog contract: {missing}")
            if extra:
                fail(f"Job/{job_name} Helm uncontractlisted env keys: {extra}")

for dep in docs_by_kind(platform_docs, "Deployment") + docs_by_kind(app_docs, "Deployment"):
    name = dep["metadata"]["name"]
    replicas = int(dep.get("spec", {}).get("replicas", 1))
    if replicas < 1:
        fail(f"Deployment/{name} replicas must be >= 1 (got {replicas})")
    pdb = next((p for p in docs_by_kind(platform_docs + app_docs, "PodDisruptionBudget") if p["metadata"]["name"] == name), None)
    if not pdb:
        fail(f"missing PodDisruptionBudget for {name}")
        continue
    min_avail = pdb.get("spec", {}).get("minAvailable")
    if isinstance(min_avail, str) and min_avail.endswith("%"):
        fail(f"{name} PDB uses percentage minAvailable; must derive max(0, replicas-1) and permit drain")
    elif min_avail is None or int(min_avail) != max(0, replicas - 1):
        fail(f"{name} PDB minAvailable={min_avail!r} expected {max(0, replicas - 1)} at replicas={replicas}")

# --- Cross-form values: issuer/origin, URLs, DB map, pools -----------------
compose_origins = {}
helm_origins = {}
compose_urls = []
helm_urls = []

def collect_compose_origin(service_name, key):
    value = compose_envs.get(service_name, {}).get(key)
    if value is None:
        return
    normalized = normalize_origin(value, f"Compose {service_name}.{key}")
    if normalized:
        compose_origins[f"{service_name}.{key}"] = normalized

def collect_helm_origin(service_name, deployment, key):
    value = helm_env_plain(service_container(deployment)).get(key)
    if value is None:
        return
    normalized = normalize_origin(value, f"Helm {service_name}.{key}")
    if normalized:
        helm_origins[f"{service_name}.{key}"] = normalized

collect_compose_origin("auth", "AUTH_ISSUER")
for svc in ("app", "message", "speech"):
    collect_compose_origin(svc, "PUBLIC_ORIGIN")
if "auth" in platform_deployments:
    collect_helm_origin("auth", platform_deployments["auth"], "AUTH_ISSUER")
for svc in ("app", "message", "speech"):
    if svc in app_deployments:
        collect_helm_origin(svc, app_deployments[svc], "PUBLIC_ORIGIN")
    if svc in platform_deployments:
        collect_helm_origin(svc, platform_deployments[svc], "PUBLIC_ORIGIN")
if "seed" in {i.get("helmName") for i in services.values() if i.get("chart") == "app-job"}:
    pass

all_origins = list(compose_origins.items()) + list(helm_origins.items())
if not all_origins:
    fail("no AUTH_ISSUER/PUBLIC_ORIGIN values found in rendered Compose/Helm")
else:
    distinct = sorted({value for _, value in all_origins})
    if len(distinct) != 1:
        fail(f"issuer/public-origin mismatch across forms: {dict(all_origins)}")
    else:
        origin = distinct[0]
        compose_domain = compose_envs.get("caddy", {}).get("DOMAIN")
        helm_domain = helm_env_plain(service_container(app_deployments.get("caddy", {}))).get("DOMAIN")
        expected_domain = origin.removeprefix("https://")
        if compose_domain != expected_domain:
            fail(f"Compose caddy DOMAIN={compose_domain!r} expected origin host/port {expected_domain!r}")
        if helm_domain != expected_domain:
            fail(f"Helm caddy DOMAIN={helm_domain!r} expected origin host/port {expected_domain!r}")
        if not origin.startswith("https://"):
            fail(f"deployed origin must be https: {origin!r}")

URL_TARGETS = {
    "AUTH_SERVICE_URL": "auth",
    "MEDIA_SERVICE_URL": "media",
    "MESSAGE_SERVICE_URL": "message",
    "SPEECH_SERVICE_URL": "speech",
    "SPEECH_AUTH_SERVICE_URL": "auth",
}
for name, env in compose_envs.items():
    for key, value in env.items():
        if key in URL_TARGETS:
            target = URL_TARGETS[key]
            expected = f"http://{target}:{services[target]['port']}"
            if value != expected:
                fail(f"Compose {name}.{key}={value!r} expected {expected!r}")
for name in sorted(all_deployments):
    env = helm_env_plain(service_container(all_deployments[name]))
    for key, value in env.items():
        if key in URL_TARGETS:
            target = URL_TARGETS[key]
            expected = f"http://{target}:{services[target]['port']}"
            if value != expected:
                fail(f"Helm {name}.{key}={value!r} expected {expected!r}")

pool_keys = {
    "DATABASE_MAX_OPEN_CONNS": (database or {}).get("defaults", {}).get("maxOpenConns"),
    "DATABASE_MAX_IDLE_CONNS": (database or {}).get("defaults", {}).get("maxIdleConns"),
    "DATABASE_LOCK_MAX_CONNS": (database or {}).get("defaults", {}).get("lockMaxConns"),
}
for key, expected in pool_keys.items():
    if expected is None:
        continue
    for name, env in compose_envs.items():
        if key in env and env[key] != str(expected):
            fail(f"Compose {name}.{key}={env[key]!r} expected catalog default {expected}")
    for name in sorted(all_deployments):
        env = helm_env_plain(service_container(all_deployments[name]))
        if key in env and env[key] != str(expected):
            fail(f"Helm {name}.{key}={env[key]!r} expected catalog default {expected}")

# Validate Compose DB DSN role/database map entries against the catalog.
if isinstance(database, dict) and isinstance(database.get("roles"), dict):
    postgres_port = services.get("postgres", {}).get("port")
    for name, env in compose_envs.items():
        value = env.get("DATABASE_URL")
        if not value:
            continue
        info = services.get(name, {})
        db_service = info.get("databaseService")
        if not db_service:
            continue
        role = (database.get("roles") or {}).get(db_service)
        if not role:
            fail(f"{name} Compose DATABASE_URL has no catalog role for {db_service}")
            continue
        parsed = urlsplit(value)
        if parsed.scheme != "postgres" or parsed.hostname != "postgres" or parsed.port != postgres_port:
            fail(f"{name} Compose DATABASE_URL host/port mismatch: {value!r}")
        if parsed.username != role["role"] or parsed.path.lstrip("/") != role["database"]:
            fail(f"{name} Compose DATABASE_URL role/database mismatch: {value!r}, expected role={role['role']} database={role['database']}")

# --- Compose external image pins -------------------------------------------
if isinstance(external, dict):
    pg_ref = (external.get("postgres") or {}).get("ref")
    cf_ref = (external.get("cloudflared") or {}).get("ref")
    caddy_ref = (external.get("caddy") or {}).get("ref")
    if pg_ref and str(compose_services.get("postgres", {}).get("image", "")) != pg_ref:
        fail(f"Compose postgres image mismatch: {compose_services.get('postgres', {}).get('image')!r} expected {pg_ref!r}")
    if cf_ref and str(compose_services.get("tunnel", {}).get("image", "")) != cf_ref:
        fail(f"Compose tunnel image mismatch: {compose_services.get('tunnel', {}).get('image')!r} expected {cf_ref!r}")
    caddy_build = compose_services.get("caddy", {}).get("build") or {}
    caddy_args = caddy_build.get("args") or {}
    if isinstance(caddy_args, list):
        converted = {}
        for item in caddy_args:
            if isinstance(item, str) and "=" in item:
                k, v = item.split("=", 1)
                converted[k] = v
        caddy_args = converted
    if caddy_ref and str((caddy_args or {}).get("CADDY_IMAGE", "")) != caddy_ref:
        fail(f"Compose caddy CADDY_IMAGE build arg mismatch: {(caddy_args or {}).get('CADDY_IMAGE')!r} expected {caddy_ref!r}")

# --- Connection budget derived from rendered replicas/envs -----------------
def int_env(env, key, default):
    value = env.get(key, default)
    try:
        return int(str(value))
    except (TypeError, ValueError):
        return default


def connection_budget(replica_map, env_map, present_services, app_replicas):
    budget_cfg = (database or {}).get("connectionBudget") or {}
    total = int(budget_cfg.get("reserveConnections", 0))
    health = int(budget_cfg.get("healthConnectionPerReplica", 0))
    listener = int(budget_cfg.get("listenerConnectionPerReplica", 0))
    defaults = ((database or {}).get("defaults") or {})
    open_default = int(defaults.get("maxOpenConns", 0))
    lock_default = int(defaults.get("lockMaxConns", 0))
    listener_services = budget_cfg.get("listenerServices") or []
    for svc in listener_services:
        if svc not in present_services:
            continue
        replicas = replica_map.get(svc, 1)
        env = env_map.get(svc, {})
        total += replicas * (
            int_env(env, "DATABASE_MAX_OPEN_CONNS", open_default)
            + int_env(env, "DATABASE_LOCK_MAX_CONNS", lock_default)
            + health
            + listener
        )
    app_env = env_map.get("app", {})
    total += app_replicas * (
        int_env(app_env, "DATABASE_MAX_OPEN_CONNS", open_default)
        + int_env(app_env, "DATABASE_LOCK_MAX_CONNS", lock_default)
        + health
    )
    return total


compose_replica_map = {}
for name, svc in compose_services.items():
    deploy = svc.get("deploy") or {}
    replicas = deploy.get("replicas", 1)
    try:
        compose_replica_map[name] = int(replicas or 1)
    except (TypeError, ValueError):
        compose_replica_map[name] = 1
compose_budget = connection_budget(
    compose_replica_map,
    compose_envs,
    set(compose_services),
    compose_replica_map.get("app", 1),
)
postgres_svc = compose_services.get("postgres", {})
postgres_command = postgres_svc.get("command") or []
if isinstance(postgres_command, str):
    postgres_command = postgres_command.split()
postgres_max = 0
for idx, arg in enumerate(postgres_command):
    text = str(arg)
    match = re.search(r"max_connections=([0-9]+)", text)
    if match:
        postgres_max = int(match.group(1))
    if text == "max_connections" and idx + 1 < len(postgres_command):
        match = re.search(r"([0-9]+)", str(postgres_command[idx + 1]))
        if match:
            postgres_max = int(match.group(1))
compose_max_default = ((((database or {}).get("connectionBudget") or {}).get("maxConnections") or {}).get("composeDefault"))
if compose_max_default and postgres_max != compose_max_default:
    fail(f"Compose postgres max_connections={postgres_max} expected catalog composeDefault={compose_max_default}")
if postgres_max <= compose_budget:
    fail(f"connection budget overflow: Compose postgres max_connections={postgres_max} <= worst-case budget={compose_budget}")

helm_replica_map = {name: int(dep.get("spec", {}).get("replicas", 1)) for name, dep in platform_deployments.items()}
helm_envs = {name: helm_env_plain(service_container(dep)) for name, dep in platform_deployments.items()}
app_dep = app_deployments.get("app")
app_replicas = int(app_dep.get("spec", {}).get("replicas", 1)) if app_dep else 1
if app_dep:
    helm_replica_map["app"] = app_replicas
    helm_envs["app"] = helm_env_plain(service_container(app_dep))
helm_budget = connection_budget(
    helm_replica_map,
    helm_envs,
    set(platform_deployments) | ({"app"} if app_dep else set()),
    app_replicas,
)
k3s_max = (((database or {}).get("connectionBudget") or {}).get("maxConnections") or {}).get("k3sDefault") or 0
if k3s_max <= helm_budget:
    fail(f"connection budget overflow: K3s max_connections={k3s_max} <= worst-case budget={helm_budget}")

# --- Caddy single owner bytes, ConfigMaps/mounts/imports --------------------
caddyfile_bytes = read_bytes(caddyfile)
caddyfile_text = read(caddyfile)
caddyfile_app_text = read(caddyfile_app)
edge_owner_bytes = read_bytes(root / str((edge or {}).get("ownerFile") or ""))
caddy_config = find_doc(app_docs, "ConfigMap", "caddy-config", "app")
app_config = find_doc(app_docs, "ConfigMap", "caddy-app-config", "app")
caddy_services_cm = find_doc(app_docs, "ConfigMap", "caddy-services", "app")
edge_cm_name = (edge or {}).get("helmConfigMap") or "caddy-edge-policy"
edge_cm = find_doc(app_docs, "ConfigMap", edge_cm_name, "app")
if (caddy_config.get("data") or {}).get("Caddyfile") != caddyfile_text:
    fail("rendered caddy-config Caddyfile bytes differ from selected Caddyfile source")
if (app_config.get("data") or {}).get("Caddyfile.app") != caddyfile_app_text:
    fail("rendered caddy-app-config Caddyfile.app bytes differ from parent Caddyfile.app")
if (edge_cm.get("data") or {}).get("edge-policy.caddy") != edge_owner_bytes:
    fail("rendered caddy edge-policy ConfigMap bytes differ from catalog edgePolicy.ownerFile")
caddy_service_keys = sorted((caddy_services_cm.get("data") or {}).keys())
expected_caddy_keys = sorted(f"{svc}.caddy" for svc in selected if services.get(svc, {}).get("routeSnippet") is not None)
if caddy_service_keys != expected_caddy_keys:
    fail(f"Caddy route snippet set mismatch: expected {expected_caddy_keys}, got {caddy_service_keys}")
for svc in sorted(expected_route_services):
    expected_snippet = read(root / f"deploy/compose/caddy/services/{svc}.caddy")
    actual_snippet = (caddy_services_cm.get("data") or {}).get(f"{svc}.caddy")
    if actual_snippet != expected_snippet:
        fail(f"rendered caddy-services {svc}.caddy bytes differ from source snippet")

caddy_dep = app_deployments.get("caddy")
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
        "/etc/caddy/snippets": ("caddy-edge-policy", None),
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
        mode = cm.get("defaultMode")
        try:
            mode_int = int(mode)
        except (TypeError, ValueError):
            mode_int = -1
        if mode_int != 0o444:
            fail(f"caddy volume {vol_name} defaultMode {mode} expected 0444")
        if sub_path:
            items = cm.get("items") or []
            if len(items) != 1 or items[0].get("key") != sub_path or items[0].get("path") != sub_path:
                fail(f"caddy volume {vol_name} items must map {sub_path}->{sub_path}: {items}")
        if vol_name == "caddy-services" and cm.get("name") != "caddy-services":
            fail(f"caddy services volume must reference configMap caddy-services (got {cm.get('name')})")
        if vol_name == "caddy-edge-policy" and cm.get("name") != edge_cm_name:
            fail(f"caddy edge-policy volume must reference configMap {edge_cm_name} (got {cm.get('name')})")

caddy_service_imports = []
for line in caddyfile_text.splitlines():
    match = re.match(r"\s*import\s+/etc/caddy/services/([a-z0-9_-]+)\.caddy\s*$", line)
    if match:
        caddy_service_imports.append(match.group(1))
route_order = (edge or {}).get("routeImportOrder") or []
expected_import_order = [svc for svc in route_order if svc in expected_route_services]
if caddy_service_imports != expected_import_order:
    fail(f"Caddy route import order {caddy_service_imports} does not match catalog-selected order {expected_import_order}")
parent_line = None
last_service_line = max(
    (i for i, line in enumerate(caddyfile_text.splitlines()) if re.match(r"\s*import\s+/etc/caddy/services/", line)),
    default=-1,
)
for i, line in enumerate(caddyfile_text.splitlines()):
    if re.match(r"\s*import\s+/etc/caddy/Caddyfile\.app\s*$", line):
        parent_line = i
if parent_line is None:
    fail("Caddyfile missing import /etc/caddy/Caddyfile.app")
elif parent_line < last_service_line:
    fail("Caddyfile must import /etc/caddy/Caddyfile.app after service route snippets")
for import_path in (edge or {}).get("requiredImports") or []:
    if not re.search(r"^\s*import\s+" + re.escape(import_path) + r"\s*$", caddyfile_text, re.M):
        fail(f"Caddyfile missing required edge-policy import {import_path}")
if "Caddyfile.app" not in read(root / "scripts/k3s-deploy.sh"):
    fail("k3s-deploy.sh must require the parent Caddyfile.app path")

# Compose caddy mounts use the same selected Caddyfile/Caddyfile.app/snippet dirs.
caddy_volumes = compose_services.get("caddy", {}).get("volumes") or []
caddy_targets = {}
for vol in caddy_volumes:
    if isinstance(vol, dict):
        caddy_targets[str(vol.get("target", ""))] = vol
for target in ("/etc/caddy/Caddyfile", "/etc/caddy/Caddyfile.app", "/etc/caddy/services", "/etc/caddy/snippets"):
    if target not in caddy_targets:
        fail(f"Compose caddy must mount {target}")

for tmpl in (root / "deploy/k3s/charts").rglob("*"):
    if tmpl.is_file():
        text = read(tmpl)
        if re.search(r"\breverse_proxy\b|\bheader_up\b|\btry_files\b", text):
            fail(f"route rule leaked into Helm template: {tmpl.relative_to(root)}")
traefik_hits = [
    str(p.relative_to(root))
    for p in (root / "deploy/k3s").rglob("*")
    if p.is_file() and re.search(r"traefik", read(p), re.I)
]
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
if "docker/initdb" not in base_compose_text:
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
    for kind in ("Deployment", "Job"):
        for doc in docs_by_kind(docs, kind):
            pod = doc.get("spec", {}).get("template", {}).get("spec", {})
            for c in pod.get("containers", []) or []:
                image = str(c.get("image", ""))
                match = re.fullmatch(r".+@(sha256:[0-9a-f]{64})", image)
                if not match or match.group(1) == "sha256:" + "0" * 64:
                    fail(f"{label} {kind}/{doc['metadata']['name']} image is not a real digest reference: {image!r}")

# --- Backup/restore invariants ---------------------------------------------
backup = read(root / "scripts/k3s-backup.sh")
restore = read(root / "scripts/k3s-restore.sh")
registry_lib = read(root / "scripts/lib/k3s-registry.sh")
backup_config = read(root / "scripts/lib/backup-config.sh")
pgo_template = read(root / "deploy/k3s/postgres/postgrescluster.yaml.tmpl")
if re.search(r"scale\s+deployment[^\n]*--replicas=0|--replicas\s+0|replicas=0", backup):
    fail("k3s-backup.sh must not scale writers to zero / quiesce services")
if "backup-hold acquire" not in backup_config and "media_hold_cmd acquire" not in backup:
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
    if job.name in {
        "backup-helper-job.yaml.tmpl",
        "registry-archive-job.yaml.tmpl",
        "key-backup-job.yaml.tmpl",
        "key-restore-job.yaml.tmpl",
        "metadata-job.yaml.tmpl",
        "restore-helper-job.yaml.tmpl",
        "auth-keys-job.yaml.tmpl",
    }:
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
print(f"parity: OK ({len(selected)} selected services: {', '.join(selected)}; compose+platform+app rendered)")
PY
