#!/usr/bin/env bash
#
# scripts/lib/catalog.sh
#
# Read-only helpers for deploy/service-catalog.json, the single machine owner
# for service IDs/classes, dependency closure, ports, budgets, DB/role map,
# env-key contracts, protection classification, external image refs, and Caddy
# edge-policy declarations. Source this file; it defines functions only and has
# no side effects. Requires python3 (stdlib only) for structured JSON access.
#
# Functions:
#   catalog_require <catalog>
#       Fail (return 1) when the catalog is missing or unreadable JSON.
#   catalog_get <catalog> <dot.path>
#       Print a scalar, each list item on its own line, or compact JSON for an
#       object. Missing/null values print nothing; invalid paths return 1.
#   catalog_service_field <catalog> <service> <field>
#       Print one field from services.<service>.
#   catalog_service_ids <catalog>
#   catalog_services_by_class <catalog> <core|optional|one_shot>
#   catalog_selectable_services <catalog>
#   catalog_starter_services <catalog>
#   catalog_external_image <catalog> <postgres|cloudflared|caddy>
#   catalog_validate_selection <catalog> [service...]
#       Fail closed on empty, unknown, duplicate, or dependency-closure-invalid
#       selections. Does not hardcode speech or any service ID.
#   catalog_expected_compose_services <catalog> [service...]
#       Print the Compose service IDs implied by the selection and catalog
#       classes/composition requirements.

catalog_require() {
    local catalog="${1:?catalog_require: catalog path required}"
    [[ -f "$catalog" ]] || {
        printf 'catalog: file not found: %s\n' "$catalog" >&2
        return 1
    }
    python3 - "$catalog" <<'PY'
import json
import sys
from pathlib import Path

try:
    data = json.loads(Path(sys.argv[1]).read_text())
except (OSError, json.JSONDecodeError) as exc:
    print(f"catalog: invalid JSON in {sys.argv[1]}: {exc}", file=sys.stderr)
    sys.exit(1)
if not isinstance(data, dict) or not isinstance(data.get("services"), dict):
    print(f"catalog: missing services map in {sys.argv[1]}", file=sys.stderr)
    sys.exit(1)
PY
}

catalog_get() {
    local catalog="${1:?catalog_get: catalog path required}"
    local path="${2:?catalog_get: path required}"
    python3 - "$catalog" "$path" <<'PY'
import json
import sys
from pathlib import Path

try:
    value = json.loads(Path(sys.argv[1]).read_text())
except (OSError, json.JSONDecodeError) as exc:
    print(f"catalog: invalid JSON in {sys.argv[1]}: {exc}", file=sys.stderr)
    sys.exit(1)
for part in sys.argv[2].split("."):
    if part == "":
        continue
    if not isinstance(value, dict) or part not in value:
        print(f"catalog: missing key in path {sys.argv[2]}: {part}", file=sys.stderr)
        sys.exit(1)
    value = value[part]
if value is None:
    sys.exit(0)
if isinstance(value, list):
    for item in value:
        if isinstance(item, (dict, list)):
            print(json.dumps(item, sort_keys=True))
        else:
            print(item)
elif isinstance(value, dict):
    print(json.dumps(value, sort_keys=True))
else:
    print(value)
PY
}

catalog_service_field() {
    local catalog="${1:?catalog_service_field: catalog path required}"
    local service="${2:?catalog_service_field: service required}"
    local field="${3:?catalog_service_field: field required}"
    catalog_get "$catalog" "services.${service}.${field}"
}

catalog_service_ids() {
    local catalog="${1:?catalog_service_ids: catalog path required}"
    python3 - "$catalog" <<'PY'
import json
import sys
from pathlib import Path

data = json.loads(Path(sys.argv[1]).read_text())
for name in sorted((data.get("services") or {}).keys()):
    print(name)
PY
}

catalog_services_by_class() {
    local catalog="${1:?catalog_services_by_class: catalog path required}"
    local cls="${2:?catalog_services_by_class: class required}"
    python3 - "$catalog" "$cls" <<'PY'
import json
import sys
from pathlib import Path

data = json.loads(Path(sys.argv[1]).read_text())
want = sys.argv[2]
for name, info in sorted((data.get("services") or {}).items()):
    if info.get("class") == want:
        print(name)
PY
}

catalog_selectable_services() {
    local catalog="${1:?catalog_selectable_services: catalog path required}"
    python3 - "$catalog" <<'PY'
import json
import sys
from pathlib import Path

data = json.loads(Path(sys.argv[1]).read_text())
classes = set((data.get("selection") or {}).get("selectableClasses") or [])
for name, info in sorted((data.get("services") or {}).items()):
    if info.get("selectable") is True and info.get("class") in classes:
        print(name)
PY
}

catalog_starter_services() {
    local catalog="${1:?catalog_starter_services: catalog path required}"
    catalog_get "$catalog" "selection.starter"
}

catalog_external_image() {
    local catalog="${1:?catalog_external_image: catalog path required}"
    local name="${2:?catalog_external_image: image name required}"
    catalog_get "$catalog" "externalImages.${name}.ref"
}

catalog_validate_selection() {
    local catalog="${1:?catalog_validate_selection: catalog path required}"
    shift
    python3 - "$catalog" "$@" <<'PY'
import json
import sys
from pathlib import Path

data = json.loads(Path(sys.argv[1]).read_text())
services = data.get("services") or {}
selection = data.get("selection") or {}
selected = list(sys.argv[2:])
errors = []

classes = set(selection.get("selectableClasses") or ["optional"])
selectable = {
    name
    for name, info in services.items()
    if info.get("selectable") is True and info.get("class") in classes
}
if selection.get("requireNonEmpty", True) and not selected:
    errors.append("selection is empty")
if selection.get("rejectDuplicates", True):
    seen = set()
    for item in selected:
        if item in seen:
            errors.append(f"duplicate selected service: {item}")
        seen.add(item)
if selection.get("rejectUnknown", True):
    for item in selected:
        if item not in selectable:
            errors.append(f"unknown or non-selectable service: {item}")

core = {
    name
    for name, info in services.items()
    if info.get("class") == "core"
}
active = core | set(selected)
if selection.get("enforceDependencyClosure", True):
    for name in sorted(active):
        info = services.get(name)
        if not info:
            continue
        for dep in info.get("dependsOn") or []:
            if dep not in active:
                errors.append(f"dependency closure violation: {name} requires {dep}")
            elif dep in services and services[dep].get("class") == "one_shot":
                errors.append(f"dependency closure violation: {name} depends on one-shot {dep}")

if errors:
    for msg in errors:
        print(f"catalog: invalid selection: {msg}", file=sys.stderr)
    sys.exit(1)
PY
}

catalog_expected_compose_services() {
    local catalog="${1:?catalog_expected_compose_services: catalog path required}"
    shift
    python3 - "$catalog" "$@" <<'PY'
import json
import sys
from pathlib import Path

data = json.loads(Path(sys.argv[1]).read_text())
services = data.get("services") or {}
selection = data.get("selection") or {}
selected = set(sys.argv[2:])
classes = set(selection.get("selectableClasses") or ["optional"])
active = {
    name
    for name, info in services.items()
    if info.get("class") == "core"
}
active |= {
    name
    for name in selected
    if name in services
    and services[name].get("selectable") is True
    and services[name].get("class") in classes
}
out = set()
for name, info in services.items():
    if not info.get("composeFile"):
        continue
    cls = info.get("class")
    if cls in {"core", "optional"}:
        if name in active and info.get("composeRequired", True):
            out.add(name)
    elif cls == "one_shot":
        if not info.get("composeRequired", False):
            continue
        deps = set(info.get("dependsOn") or [])
        if deps <= active:
            out.add(name)
for name in sorted(out):
    print(name)
PY
}

# --- Active-selection metadata queries -------------------------------------
# All queries validate the optional service selection (core is implicit and
# always active) and derive facts from deploy/service-catalog.json. No query
# hardcodes service IDs beyond the catalog itself.

catalog_query() {
    local catalog="${1:?catalog_query: catalog path required}"
    local query="${2:?catalog_query: query required}"
    shift 2
    python3 - "$catalog" "$query" "$@" <<'PY'
import json
import sys
from pathlib import Path

data = json.loads(Path(sys.argv[1]).read_text())
query = sys.argv[2]
selected = list(sys.argv[3:])
services = data.get("services") or {}
selection = data.get("selection") or {}


def fail(msg):
    print(f"catalog: {msg}", file=sys.stderr)
    sys.exit(1)


classes = set(selection.get("selectableClasses") or ["optional"])
selectable = {
    name
    for name, info in services.items()
    if info.get("selectable") is True and info.get("class") in classes
}
errors = []
if selection.get("requireNonEmpty", True) and not selected:
    errors.append("selection is empty")
if selection.get("rejectDuplicates", True):
    seen = set()
    for item in selected:
        if item in seen:
            errors.append(f"duplicate selected service: {item}")
        seen.add(item)
if selection.get("rejectUnknown", True):
    for item in selected:
        if item not in selectable:
            errors.append(f"unknown or non-selectable service: {item}")
core = {name for name, info in services.items() if info.get("class") == "core"}
active = core | {item for item in selected if item in selectable}
if selection.get("enforceDependencyClosure", True):
    for name in sorted(active):
        info = services.get(name)
        if not info:
            continue
        for dep in info.get("dependsOn") or []:
            if dep not in active:
                errors.append(f"dependency closure violation: {name} requires {dep}")
            elif dep in services and services[dep].get("class") == "one_shot":
                errors.append(f"dependency closure violation: {name} depends on one-shot {dep}")
if errors:
    for msg in errors:
        print(f"catalog: invalid selection: {msg}", file=sys.stderr)
    sys.exit(1)

ordered_optional = [name for name in services if name in selected and name in selectable]
active_ordered = [name for name in services if name in active]

if query == "normalized-selection":
    for name in sorted(selected):
        print(name)
elif query == "active-services":
    for name in sorted(active):
        print(name)
elif query == "active-services-json":
    print(json.dumps(sorted(active), separators=(",", ":")))
elif query == "active-db-services":
    for name in sorted(active):
        info = services[name]
        if info.get("databaseService") and info.get("class") in ("core", "optional"):
            print(name)
elif query == "db-roles":
    roles = (data.get("database") or {}).get("roles") or {}
    for name in sorted(active):
        info = services[name]
        if not info.get("databaseService") or info.get("class") not in ("core", "optional"):
            continue
        db = info["databaseService"]
        role_info = roles.get(db) or {}
        role = role_info.get("role") or f"{db}_app"
        password_env = role_info.get("passwordEnv") or f"{db.upper()}_DB_PASSWORD"
        print(f"{role}:{db}:{password_env}")
elif query == "db-role-specs":
    roles = (data.get("database") or {}).get("roles") or {}
    for name in sorted(active):
        info = services[name]
        if not info.get("databaseService") or info.get("class") not in ("core", "optional"):
            continue
        db = info["databaseService"]
        role_info = roles.get(db) or {}
        role = role_info.get("role") or f"{db}_app"
        password_env = role_info.get("passwordEnv") or f"{db.upper()}_DB_PASSWORD"
        url_env = role_info.get("urlEnv") or f"{db.upper()}_DATABASE_URL"
        print(f"{role}:{db}:{password_env}:{url_env}")
elif query == "active-service-images":
    for name in sorted(active):
        info = services[name]
        if info.get("class") in ("core", "optional") and info.get("imageKey"):
            print(info["imageKey"])
elif query == "active-images":
    k3s_images = (data.get("k3s") or {}).get("images") or {}
    out = list(k3s_images.get("always") or [])
    optional_map = k3s_images.get("optional") or {}
    for name in selected:
        key = optional_map.get(name)
        if key and key not in out:
            out.append(key)
    for key in out:
        print(key)
elif query == "listener-services":
    for name in sorted(active):
        if services[name].get("listener") is True:
            print(name)
elif query == "route-order":
    edge = data.get("edgePolicy") or {}
    order = edge.get("routeImportOrder") or []
    suffix = edge.get("routeSnippetSuffix") or ".caddy"
    # Keep the declared route import order; active services with a route.
    seen = set()
    by_service = {}
    route_services = []
    for name in active_ordered:
        info = services[name]
        route = info.get("routeSnippet")
        if route:
            by_service[name] = route
            if name not in order:
                route_services.append(name)
    for name in list(order) + route_services:
        if name in seen or name not in by_service:
            continue
        seen.add(name)
        route = by_service[name]
        if not route.endswith(suffix):
            route = route + suffix
        print(route)
elif query == "compose-files":
    compose = data.get("compose") or {}
    out = list(compose.get("coreFiles") or [])
    for name in active_ordered:
        f = services[name].get("composeFile")
        if f and name in selected and f not in out:
            out.append(f)
    for path in out:
        print(path)
elif query == "optional-compose-files":
    for name in ordered_optional:
        f = services[name].get("composeFile")
        if f:
            print(f"{name}|{f}")
elif query == "env-files":
    for entry in ((data.get("env") or {}).get("files") or []):
        trigger = entry.get("trigger") or "always"
        if trigger == "always":
            print(json.dumps(entry, sort_keys=True))
        elif trigger.startswith("service:"):
            svc = trigger.split(":", 1)[1]
            if svc in active:
                print(json.dumps(entry, sort_keys=True))
elif query == "env-generations":
    for entry in ((data.get("env") or {}).get("generations") or []):
        trigger = entry.get("trigger") or "always"
        if trigger == "always":
            print(json.dumps(entry, sort_keys=True))
        elif trigger.startswith("service:"):
            svc = trigger.split(":", 1)[1]
            if svc in active:
                print(json.dumps(entry, sort_keys=True))
elif query == "storage-active":
    storage = (data.get("storage") or {}).get("services") or {}
    for name in active_ordered:
        entry = storage.get(name)
        if not entry:
            continue
        trigger = entry.get("trigger") or "always"
        if trigger == "always" or (trigger.startswith("service:") and trigger.split(":", 1)[1] in active):
            payload = dict(entry)
            payload["service"] = name
            print(json.dumps(payload, sort_keys=True))
elif query == "k3s-required-roles":
    k3s = data.get("k3s") or {}
    roles = set((k3s.get("roles") or {}).get("core") or [])
    optional_roles = (k3s.get("roles") or {}).get("optional") or {}
    for name in selected:
        for role in optional_roles.get(name) or []:
            roles.add(role)
    for role in sorted(roles):
        print(role)
elif query == "k3s-allowed-roles":
    k3s = data.get("k3s") or {}
    roles = set((k3s.get("roles") or {}).get("core") or [])
    for name, items in ((k3s.get("roles") or {}).get("optional") or {}).items():
        for role in items or []:
            roles.add(role)
    roles.add("k3s-control-plane")
    roles.add("k3s-agent")
    for role in sorted(roles):
        print(role)
elif query == "k3s-active-infra":
    k3s = data.get("k3s") or {}
    infra = k3s.get("infrastructure") or {}
    for key, entry in infra.items():
        trigger = entry.get("trigger") or "always"
        if trigger == "always" or (trigger.startswith("service:") and trigger.split(":", 1)[1] in active):
            payload = dict(entry)
            payload["key"] = key
            print(json.dumps(payload, sort_keys=True))
elif query == "backup-db-services":
    for name in sorted(active):
        if services[name].get("databaseService") and services[name].get("class") in ("core", "optional"):
            print(name)
elif query.startswith("helper-mode:"):
    op = query.split(":", 1)[1]
    ops = (data.get("k3s") or {}).get("helperOperations") or {}
    entry = ops.get(op) or {}
    mode = entry.get("mode") or "backup_only"
    requires = entry.get("requires") or ""
    if requires.startswith("service:"):
        svc = requires.split(":", 1)[1]
        if svc not in active:
            mode = "backup_only"
    print(mode)
else:
    fail(f"unknown query: {query}")
PY
}

catalog_active_services() {
    local catalog="${1:?}"; shift
    catalog_query "$catalog" active-services "$@"
}

catalog_active_db_services() {
    local catalog="${1:?}"; shift
    catalog_query "$catalog" active-db-services "$@"
}

catalog_db_roles() {
    local catalog="${1:?}"; shift
    catalog_query "$catalog" db-roles "$@"
}

catalog_db_role_specs() {
    local catalog="${1:?}"; shift
    catalog_query "$catalog" db-role-specs "$@"
}

catalog_active_images() {
    local catalog="${1:?}"; shift
    catalog_query "$catalog" active-images "$@"
}

catalog_active_service_images() {
    local catalog="${1:?}"; shift
    catalog_query "$catalog" active-service-images "$@"
}

catalog_compose_files() {
    local catalog="${1:?}"; shift
    catalog_query "$catalog" compose-files "$@"
}

catalog_route_order() {
    local catalog="${1:?}"; shift
    catalog_query "$catalog" route-order "$@"
}

catalog_listener_services() {
    local catalog="${1:?}"; shift
    catalog_query "$catalog" listener-services "$@"
}

catalog_env_files() {
    local catalog="${1:?}"; shift
    catalog_query "$catalog" env-files "$@"
}

catalog_env_generations() {
    local catalog="${1:?}"; shift
    catalog_query "$catalog" env-generations "$@"
}

catalog_storage_active() {
    local catalog="${1:?}"; shift
    catalog_query "$catalog" storage-active "$@"
}

catalog_k3s_required_roles() {
    local catalog="${1:?}"; shift
    catalog_query "$catalog" k3s-required-roles "$@"
}

catalog_k3s_allowed_roles() {
    local catalog="${1:?}"; shift
    catalog_query "$catalog" k3s-allowed-roles "$@"
}

catalog_k3s_active_infra() {
    local catalog="${1:?}"; shift
    catalog_query "$catalog" k3s-active-infra "$@"
}

catalog_helper_mode() {
    local catalog="${1:?}" op="${2:?}"; shift 2
    catalog_query "$catalog" "helper-mode:${op}" "$@"
}
