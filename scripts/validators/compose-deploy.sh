#!/usr/bin/env bash
#
# scripts/validators/compose-deploy.sh
#
# Mandatory Compose deployment baseline check. Validates the current project
# Compose root selection/closure against deploy/service-catalog.json, renders
# the real Compose model with Docker Compose, and checks current structural
# deployment invariants (services, ports, env/URL/issuer contracts, volumes,
# health/grace, connection budget, initdb roles/state mounts, image pins, and
# Caddy policy/mounts). It is K3s-unaware and requires no Helm, yq, or K3s
# values file. Current-state-only: it never scans repository history or old
# identifiers.
#
# Requires: docker (Compose v2), python3. No fixture/stub fallback.
set -euo pipefail

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
ROOT="${COMPOSE_DEPLOY_ROOT:-$(cd -- "${SCRIPT_DIR}/../.." && pwd)}"
PROJECT_DIR="${COMPOSE_DEPLOY_PROJECT_DIR:-$(dirname -- "$ROOT")}"
COMPOSE_FILE=""
ENV_FILE=""

usage() {
    cat <<'USAGE'
Usage: compose-deploy.sh [options]

Options:
  --root DIR           web-deploy-env root (default COMPOSE_DEPLOY_ROOT or script parent)
  --project-dir DIR    deployment project root (default parent of --root)
  --compose-file FILE  Compose root (default <project-dir>/docker-compose.yml)
  --env-file FILE      Compose env file (default <project-dir>/.env)
  -h, --help           Show this help and exit
USAGE
}

while [[ $# -gt 0 ]]; do
    case "$1" in
        --root) [[ $# -ge 2 ]] || { printf 'compose-deploy: --root requires a path\n' >&2; exit 2; }; ROOT="$2"; shift ;;
        --project-dir) [[ $# -ge 2 ]] || { printf 'compose-deploy: --project-dir requires a path\n' >&2; exit 2; }; PROJECT_DIR="$2"; shift ;;
        --compose-file) [[ $# -ge 2 ]] || { printf 'compose-deploy: --compose-file requires a path\n' >&2; exit 2; }; COMPOSE_FILE="$2"; shift ;;
        --env-file) [[ $# -ge 2 ]] || { printf 'compose-deploy: --env-file requires a path\n' >&2; exit 2; }; ENV_FILE="$2"; shift ;;
        -h|--help) usage; exit 0 ;;
        *) printf 'compose-deploy: unknown option: %s\n' "$1" >&2; exit 2 ;;
    esac
    shift
done

ROOT="$(cd -- "$ROOT" && pwd)"
PROJECT_DIR="$(cd -- "$PROJECT_DIR" && pwd)"
COMPOSE_FILE="${COMPOSE_FILE:-${PROJECT_DIR}/docker-compose.yml}"
ENV_FILE="${ENV_FILE:-${PROJECT_DIR}/.env}"

die() { printf 'compose-deploy: FAIL: %s\n' "$*" >&2; exit 1; }

for tool in docker python3; do
    command -v "$tool" >/dev/null 2>&1 || die "required tool not found: $tool"
done
docker compose version >/dev/null 2>&1 || die "Docker Compose v2 is required"
[[ -f "${ROOT}/deploy/service-catalog.json" ]] || die "missing catalog ${ROOT}/deploy/service-catalog.json"
[[ -f "$COMPOSE_FILE" ]] || die "missing Compose root ${COMPOSE_FILE}"
[[ -f "$ENV_FILE" ]] || die "missing env file ${ENV_FILE}"
[[ -f "${PROJECT_DIR}/Caddyfile.app" ]] || die "missing parent-owned ${PROJECT_DIR}/Caddyfile.app"

# Shared edge-policy source check (no Docker/Helm required for this part).
bash "${ROOT}/scripts/validators/caddy-policy.sh" --root "$ROOT" >/dev/null || die "Caddy edge-policy check failed"

work="$(mktemp -d "${TMPDIR:-/tmp}/compose-deploy.XXXXXX")"
trap 'rm -rf "$work"' EXIT

python3 "${ROOT}/scripts/lib/compose_state.py" emit-selection "$PROJECT_DIR" "$ROOT" "${work}/selection.yml" || die "Compose selection validation failed"
python3 "${ROOT}/scripts/lib/compose_state.py" render-caddyfile "$PROJECT_DIR" "$ROOT" "${work}/Caddyfile" || die "Caddyfile render failed"
python3 "${ROOT}/scripts/lib/compose_state.py" emit-initdb "$PROJECT_DIR" "$ROOT" "${work}/initdb.roles" || die "initdb roles render failed"

if grep -Eq '\$\{[A-Za-z_][A-Za-z0-9_]*:\?' "${work}/selection.yml"; then
    die "selection.yml must not use Compose :? consumer guards"
fi

docker compose \
    -p compose-deploy-check \
    -f "$COMPOSE_FILE" \
    -f "${work}/selection.yml" \
    --project-directory "$PROJECT_DIR" \
    --env-file "$ENV_FILE" \
    --profile seed --profile auth-keys \
    config --format json >"${work}/compose.json" || die "docker compose config render failed"

python3 - "$ROOT" "$PROJECT_DIR" "${work}/compose.json" "${work}/selection.yml" "${work}/Caddyfile" "${work}/initdb.roles" <<'PY'
import json
import re
import sys
from pathlib import Path
from urllib.parse import urlsplit

root = Path(sys.argv[1])
project = Path(sys.argv[2])
compose = json.loads(Path(sys.argv[3]).read_text())
selection_text = Path(sys.argv[4]).read_text()
caddy_text = Path(sys.argv[5]).read_text()
roles_text = Path(sys.argv[6]).read_text()
catalog = json.loads((root / "deploy/service-catalog.json").read_text())
services = catalog.get("services") or {}
selection = catalog.get("selection") or {}
edge = catalog.get("edgePolicy") or {}
database = catalog.get("database") or {}
wiring = catalog.get("wiring") or {}
failures = []


def fail(msg):
    failures.append(msg)


def compose_env(svc):
    env = svc.get("environment") or {}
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


def duration_seconds(value):
    if value is None:
        return None
    if isinstance(value, (int, float)):
        return float(value) / 1e9 if value > 10000 else float(value)
    text = str(value).strip()
    if re.fullmatch(r"[0-9]+", text):
        return float(text)
    factor = {"ns": 1e-9, "us": 1e-6, "ms": 1e-3, "s": 1.0, "m": 60.0, "h": 3600.0}
    total = 0.0
    pos = 0
    for match in re.finditer(r"([0-9]+(?:\.[0-9]+)?)(ns|us|ms|s|m|h)", text):
        if match.start() != pos:
            return None
        total += float(match.group(1)) * factor[match.group(2)]
        pos = match.end()
    return total if pos == len(text) and pos > 0 else None


# --- Catalog/current-contract structural checks ----------------------------
required_top = {
    "schemaVersion", "owner", "selection", "externalImages", "database",
    "edgePolicy", "services", "compose", "wiring", "env", "storage", "backup", "k3s",
}
missing_top = sorted(required_top - set(catalog))
if missing_top:
    fail(f"catalog missing required top-level key(s): {', '.join(missing_top)}")
allowed_top = required_top
extra_top = sorted(set(catalog) - allowed_top)
if extra_top:
    fail(f"catalog has unknown top-level key(s): {', '.join(extra_top)}")

selectable = sorted(n for n, i in services.items() if i.get("selectable") is True)
core = {n for n, i in services.items() if i.get("class") == "core"}
selected = []
for raw in re.findall(r'^\s{2}([a-z][a-z0-9_-]*):\s*$', selection_text, re.M):
    pass
# Parse selected optional IDs from rendered selection.yml environment/depends lines
# via the catalog contract instead: root selection is already validated by
# compose_state; recover it from the selection file's selected service blocks.
selected = []
if selection.get("requireNonEmpty", True) is False and selection_text.strip().startswith("# Generated"):
    # explicit optional services appear as environment/depends blocks only
    pass
# Ask compose_state directly for normalized selection.
import subprocess
out = subprocess.check_output(
    ["python3", str(root / "scripts/lib/compose_state.py"), "selected-optional", str(project), str(root)],
    text=True,
)
selected = sorted(line for line in out.splitlines() if line)
active = core | set(selected)

if any(s not in selectable for s in selected):
    fail(f"catalog selection contains non-selectable service: {selected}")
if len(set(selected)) != len(selected):
    fail("catalog selection contains duplicates")
for name in sorted(active):
    info = services.get(name)
    if not info:
        fail(f"catalog selection references unknown service: {name}")
        continue
    for dep in info.get("dependsOn") or []:
        if dep not in active:
            fail(f"dependency closure violation: {name} requires {dep}")
        if services.get(dep, {}).get("class") == "one_shot":
            fail(f"dependency closure violation: {name} depends on one-shot {dep}")

env_file_examples = {
    item.get("file"): item.get("example")
    for item in ((catalog.get("env") or {}).get("files") or [])
    if isinstance(item, dict) and item.get("file")
}

# Catalog basic field validity and port/uniqueness.
ports = {}
for name, info in sorted(services.items()):
    cls = info.get("class")
    if cls not in {"core", "optional", "one_shot"}:
        fail(f"catalog.services.{name}.class invalid: {cls!r}")
    if info.get("selectable") and cls != "optional":
        fail(f"catalog.services.{name}: only optional services may be selectable")
    if cls == "optional" and not info.get("selectable"):
        fail(f"catalog.services.{name}: optional services must be selectable")
    port = info.get("port")
    if port is not None:
        if not isinstance(port, int) or port <= 0:
            fail(f"catalog.services.{name}.port must be a positive integer")
        elif port in ports:
            fail(f"catalog port collision: {port} on {ports[port]} and {name}")
        else:
            ports[port] = name
    if info.get("class") == "core":
        if name in selected:
            fail(f"core service must not appear in optional selection: {name}")
    env_spec = info.get("env")
    if env_spec is not None:
        for key in (env_spec.get("composeKeys") or []):
            if key not in wiring:
                fail(f"catalog.services.{name}.env.composeKeys references unwired key: {key}")
        for env_file in env_spec.get("composeFiles") or []:
            if env_file not in env_file_examples:
                fail(f"catalog.services.{name}: compose env file {env_file} is not declared in catalog.env.files")
                continue
            example = env_file_examples[env_file]
            if example and not (root / "deploy/compose" / example).is_file():
                fail(f"catalog.services.{name}: missing compose env template {example}")
    for dep in info.get("dependsOn") or []:
        if dep not in services:
            fail(f"catalog.services.{name} depends on unknown service {dep}")

# Catalog listener/backup/roles metadata remains derived from explicit service fields.
listeners = sorted(n for n, i in services.items() if i.get("listener") is True)
if not listeners:
    fail("catalog must declare at least one listener service")

# Wiring target/provider validity.
for key, entry in sorted(wiring.items()):
    provider = entry.get("provider")
    if provider not in services and provider not in {"domain", "operator", "postgres"}:
        fail(f"catalog.wiring.{key} has unknown provider {provider!r}")
    for target, value in (entry.get("selectionTargets") or {}).items():
        if target not in services:
            fail(f"catalog.wiring.{key}.selectionTargets references unknown target {target}")
        if ":?" in str(value) or re.search(r"\$\{[A-Za-z_][A-Za-z0-9_]*\?[^}]", str(value)):
            fail(f"catalog.wiring.{key} uses a forbidden consumer :? guard")

# --- Rendered Compose service set ------------------------------------------
rendered = compose.get("services") or {}
expected = set()
for name, info in services.items():
    if info.get("composeFile") is None or not info.get("composeRequired"):
        continue
    if info.get("class") in {"core", "optional"} and name not in active:
        continue
    if info.get("class") == "one_shot":
        # seed/auth-keys definitions are always included; profile controls execution
        pass
    expected.add(name)
if set(rendered) != expected:
    fail(f"Compose service set mismatch: expected {sorted(expected)}, got {sorted(rendered)}")
for name, svc in sorted(rendered.items()):
    info = services.get(name) or {}
    if sorted(svc.get("profiles") or []) != sorted(info.get("composeProfiles") or []):
        fail(f"Compose service {name} profiles mismatch")
    if svc.get("ports"):
        fail(f"Compose service {name} publishes host ports: {svc.get('ports')}")
    if svc.get("network_mode") == "host":
        fail(f"Compose service {name} uses host network mode")
    if name in {"seed", "auth-keys"}:
        if svc.get("restart") not in {"no", None}:
            fail(f"one-shot Compose service {name} must not restart")

# --- Env, port, health, grace contracts ------------------------------------
envs = {}
for name in sorted(rendered):
    info = services.get(name) or {}
    svc = rendered[name]
    env = compose_env(svc)
    envs[name] = env
    env_spec = info.get("env") or {}
    # One-shot service definitions still carry static env_file keys; config
    # renders resolved keys for active profile-included services.
    expected_keys = set(env_spec.get("composeKeys") or [])
    # Optional provider wiring keys are present only when that optional
    # service is active in this deployment selection.
    for key in list(expected_keys):
        provider = ((wiring.get(key) or {}).get("provider"))
        if provider in selectable and provider not in active:
            expected_keys.discard(key)
    if expected_keys:
        missing = sorted(expected_keys - set(env))
        if missing:
            fail(f"{name} Compose env missing catalog keys: {missing}")
    if info.get("portEnv") and str(env.get(info["portEnv"], "")) != str(info.get("port")):
        fail(f"{name} Compose {info['portEnv']}={env.get(info['portEnv'])!r} expected {info.get('port')}")
    health = info.get("composeHealth")
    rendered_health = svc.get("healthcheck")
    if health:
        if not isinstance(rendered_health, dict):
            fail(f"{name} Compose missing catalog healthcheck")
        else:
            test = rendered_health.get("test")
            if isinstance(test, str):
                test = [test]
            if test != health["test"]:
                fail(f"{name} Compose healthcheck.test mismatch")
            for key in ("interval", "timeout"):
                if duration_seconds(rendered_health.get(key)) != duration_seconds(health[key]):
                    fail(f"{name} Compose healthcheck.{key} mismatch")
            if int(rendered_health.get("retries", -1)) != health["retries"]:
                fail(f"{name} Compose healthcheck.retries mismatch")
            start = rendered_health.get("start_period", rendered_health.get("startPeriod"))
            if duration_seconds(start) != duration_seconds(health["startPeriod"]):
                fail(f"{name} Compose healthcheck.start_period mismatch")
    if info.get("stopGraceSeconds") is not None:
        rendered_grace = svc.get("stop_grace_period", svc.get("stopGracePeriod"))
        if duration_seconds(rendered_grace) != float(info["stopGraceSeconds"]):
            fail(f"{name} Compose stop_grace_period mismatch")

# --- Origin / URL / DB DSN / pool contracts --------------------------------
domain = envs.get("caddy", {}).get("DOMAIN", "")
if not domain:
    fail("Compose caddy DOMAIN is missing")
origin = f"https://{domain}"
for svc_name, key in (("auth", "AUTH_ISSUER"), ("app", "PUBLIC_ORIGIN"), ("message", "PUBLIC_ORIGIN"), ("speech", "PUBLIC_ORIGIN")):
    if svc_name not in envs:
        continue
    value = envs[svc_name].get(key)
    if value != origin:
        fail(f"Compose {svc_name}.{key}={value!r} expected {origin!r}")

url_targets = {
    "AUTH_SERVICE_URL": "auth",
    "MEDIA_SERVICE_URL": "media",
    "MESSAGE_SERVICE_URL": "message",
    "SPEECH_SERVICE_URL": "speech",
    "SPEECH_AUTH_SERVICE_URL": "auth",
}
for name, env in envs.items():
    for key, value in env.items():
        if key not in url_targets:
            continue
        target = url_targets[key]
        if target not in active:
            if value not in ("", None):
                fail(f"Compose {name}.{key} references unselected service {target}: {value!r}")
            continue
        expected_url = f"http://{target}:{services[target]['port']}"
        if value != expected_url:
            fail(f"Compose {name}.{key}={value!r} expected {expected_url!r}")

for name, env in envs.items():
    info = services.get(name) or {}
    db_service = info.get("databaseService")
    if not db_service or not env.get("DATABASE_URL"):
        continue
    role = (database.get("roles") or {}).get(db_service)
    if not role:
        fail(f"catalog database role missing for {db_service}")
        continue
    parsed = urlsplit(env["DATABASE_URL"])
    if parsed.scheme != "postgres" or parsed.hostname != "postgres" or parsed.port != services.get("postgres", {}).get("port"):
        fail(f"{name} Compose DATABASE_URL host/port mismatch")
    if parsed.username != role["role"] or parsed.path.lstrip("/") != role["database"]:
        fail(f"{name} Compose DATABASE_URL role/database mismatch")

for key, expected_default in (
    ("DATABASE_MAX_OPEN_CONNS", (database.get("defaults") or {}).get("maxOpenConns")),
    ("DATABASE_MAX_IDLE_CONNS", (database.get("defaults") or {}).get("maxIdleConns")),
    ("DATABASE_LOCK_MAX_CONNS", (database.get("defaults") or {}).get("lockMaxConns")),
):
    for name, env in envs.items():
        if key in env and expected_default is not None and env[key] != str(expected_default):
            fail(f"Compose {name}.{key}={env[key]!r} expected catalog default {expected_default}")

# --- External image pins and connection budget -----------------------------
external = catalog.get("externalImages") or {}
pg_ref = (external.get("postgres") or {}).get("ref")
cf_ref = (external.get("cloudflared") or {}).get("ref")
caddy_ref = (external.get("caddy") or {}).get("ref")
if pg_ref and rendered.get("postgres", {}).get("image") != pg_ref:
    fail(f"Compose postgres image mismatch: expected {pg_ref}")
if cf_ref and rendered.get("tunnel", {}).get("image") != cf_ref:
    fail(f"Compose tunnel image mismatch: expected {cf_ref}")
caddy_args = ((rendered.get("caddy", {}).get("build") or {}).get("args") or {})
if isinstance(caddy_args, list):
    caddy_args = dict(item.split("=", 1) for item in caddy_args if isinstance(item, str) and "=" in item)
if caddy_ref and (caddy_args or {}).get("CADDY_IMAGE") != caddy_ref:
    fail(f"Compose caddy CADDY_IMAGE mismatch: expected {caddy_ref}")

budget_cfg = database.get("connectionBudget") or {}
compose_max = (budget_cfg.get("maxConnections") or {}).get("composeDefault")
pg_cmd = rendered.get("postgres", {}).get("command") or []
if isinstance(pg_cmd, str):
    pg_cmd = pg_cmd.split()
pg_max = 0
for arg in pg_cmd:
    m = re.search(r"max_connections=([0-9]+)", str(arg))
    if m:
        pg_max = int(m.group(1))
if compose_max and pg_max != compose_max:
    fail(f"Compose postgres max_connections={pg_max} expected catalog composeDefault={compose_max}")
defaults = database.get("defaults") or {}
total = int(budget_cfg.get("reserveConnections", 0))
health = int(budget_cfg.get("healthConnectionPerReplica", 0))
listener = int(budget_cfg.get("listenerConnectionPerReplica", 0))
for svc_name, info in services.items():
    if not info.get("listener") and svc_name != "app":
        continue
    if svc_name not in rendered:
        continue
    replicas = int((rendered[svc_name].get("deploy") or {}).get("replicas", 1) or 1)
    env = envs.get(svc_name, {})
    try:
        open_c = int(env.get("DATABASE_MAX_OPEN_CONNS", defaults.get("maxOpenConns", 0)))
        lock_c = int(env.get("DATABASE_LOCK_MAX_CONNS", defaults.get("lockMaxConns", 0)))
    except ValueError:
        fail(f"Compose {svc_name} DB pool env is not an integer")
        continue
    total += replicas * (open_c + lock_c + health + (listener if svc_name != "app" else 0))
if pg_max <= total:
    fail(f"connection budget overflow: Compose postgres max_connections={pg_max} <= worst-case budget={total}")

# --- Caddy mounts, selected routes, state files ----------------------------
caddy_svc = rendered.get("caddy", {})
caddy_targets = {}
for vol in caddy_svc.get("volumes") or []:
    if isinstance(vol, dict):
        caddy_targets[str(vol.get("target", ""))] = vol
    elif isinstance(vol, str) and ":" in vol:
        parts = vol.split(":")
        if len(parts) >= 2:
            caddy_targets[parts[1]] = {"source": parts[0], "target": parts[1]}
for target in ("/etc/caddy/Caddyfile", "/etc/caddy/Caddyfile.app", "/etc/caddy/services", "/etc/caddy/snippets"):
    if target not in caddy_targets:
        fail(f"Compose caddy must mount {target}")
caddyfile_source = str((caddy_targets.get("/etc/caddy/Caddyfile") or {}).get("source", ""))
if not caddyfile_source.endswith("/.state/compose/Caddyfile"):
    fail("Compose caddy must mount bootstrap-generated .state/compose/Caddyfile")
app_target = str((caddy_targets.get("/etc/caddy/Caddyfile.app") or {}).get("source", ""))
if not app_target.endswith("/Caddyfile.app"):
    fail("Compose caddy must mount parent Caddyfile.app")

order = list(edge.get("routeImportOrder") or [])
route_services = []
for name in order + sorted(services):
    if name in route_services:
        continue
    if name in active and services.get(name, {}).get("routeSnippet"):
        route_services.append(name)
expected_imports = [f"import /etc/caddy/services/{services[n]['routeSnippet']}" for n in route_services]
actual_imports = [l.strip() for l in caddy_text.splitlines() if "/etc/caddy/services/" in l and l.strip().startswith("import ")]
if actual_imports != expected_imports:
    fail(f"selected Caddy route import order mismatch: expected {expected_imports}, got {actual_imports}")
if "import /etc/caddy/Caddyfile.app" not in caddy_text:
    fail("selected Caddyfile missing /etc/caddy/Caddyfile.app import")
route_dir = root / str(edge.get("routeDir") or "deploy/compose/caddy/services")
for name in sorted(active):
    info = services.get(name) or {}
    snippet_name = info.get("routeSnippet")
    if not snippet_name:
        continue
    snippet_path = root / "deploy/compose" / "caddy" / "services" / snippet_name
    if snippet_path.parent != route_dir:
        snippet_path = route_dir / snippet_name
    if not snippet_path.is_file():
        fail(f"active service {name} is missing Caddy route snippet {snippet_name}")
        continue
    snippet_text = snippet_path.read_text()
    if "reverse_proxy" in snippet_text:
        port_env = info.get("portEnv")
        port = info.get("port")
        expected_proxy = f"{name}:{{${port_env}:{port}}}" if port_env and port is not None else None
        if expected_proxy and expected_proxy not in snippet_text:
            fail(f"Caddy route snippet {snippet_name} must proxy {name} to {expected_proxy}")

# initdb roles file exactly active DB services in canonical sorted order.
roles = []
roles_db = (database.get("roles") or {})
for name in sorted(active):
    info = services.get(name) or {}
    db = info.get("databaseService")
    if not db:
        continue
    r = roles_db.get(db)
    if not r:
        fail(f"catalog database role missing for active service {name}")
        continue
    roles.append(f"{r['role']}:{r['database']}:{r['passwordEnv']}")
if roles_text.splitlines() != sorted(roles):
    fail(f"rendered initdb roles mismatch: expected {sorted(roles)}, got {roles_text.splitlines()}")
pg_mounts = [str(v.get("target", "")) if isinstance(v, dict) else str(v) for v in rendered.get("postgres", {}).get("volumes") or []]
if not any("/docker-entrypoint-initdb.d" in t for t in pg_mounts):
    fail("Compose postgres must mount docker/initdb directory")
if not any("/etc/web-deploy/initdb.roles" in t for t in pg_mounts):
    fail("Compose postgres must mount bootstrap-generated .state/compose/initdb.roles")

# Compose image pins/toolkit args are verified by image-lineage; ensure the
# catalog consumers exist and no build uses an unpinned external image.
for rel in ("deploy/compose/base.yml", "deploy/compose/docker-compose.yml"):
    if not (root / rel).is_file():
        fail(f"missing required Compose owner file {rel}")
if not (root / "deploy/compose/services/seed.yml").is_file():
    fail("standardized seed definition deploy/compose/services/seed.yml is required")
if "seed" not in rendered:
    fail("standardized seed service must always be included in the Compose model")
initdb_dir = root / "docker/initdb"
initdb_files = sorted(p.name for p in initdb_dir.glob("*") if p.is_file())
if initdb_files != ["01-provision.sh"]:
    fail(f"init SQL must have one owner docker/initdb/01-provision.sh (found {initdb_files})")

if failures:
    for msg in failures:
        print(f"compose-deploy: FAIL: {msg}", file=sys.stderr)
    sys.exit(1)
print(f"compose-deploy: OK ({len(active)} active services; selected optional: {', '.join(selected) or 'none'})")
PY
