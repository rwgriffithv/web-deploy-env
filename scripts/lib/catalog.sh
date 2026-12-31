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
