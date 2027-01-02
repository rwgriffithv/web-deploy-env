#!/usr/bin/env python3
"""Bounded Compose selection-state renderer/validator and shared Caddyfile
renderer for web-deploy-env.

Owned outputs (non-secret stable bootstrap state under <project>/.state/compose):
  selection.yml   Compose override with selected optional wiring
  Caddyfile       shared Caddyfile filtered to active routes
  initdb.roles    role:database:passwordEnv lines for active DB services
  stamp.json      input/selection/file hashes written last

The same selected Caddyfile renderer is used by Compose bootstrap and K3s
deploy runtime scratch so both modes emit identical route content.

Usage:
  compose_state.py validate-root <project> <submodule>
  compose_state.py selected-optional <project> <submodule>
  compose_state.py render <project> <submodule>
  compose_state.py validate <project> <submodule> [--root-only]
  compose_state.py emit-selection <project> <submodule> <output>
  compose_state.py emit-initdb <project> <submodule> <output>
  compose_state.py render-caddyfile <project> <submodule> <output>
  compose_state.py toolkit-copy <template> <target>
"""

from __future__ import annotations

import hashlib
import json
import os
import re
import shutil
import sys
import tempfile
from pathlib import Path

RENDERER_VERSION = 1
IDENT_RE = re.compile(r"^[A-Za-z_][A-Za-z0-9_]*$")
SERVICE_IDENT_RE = re.compile(r"^[a-z][a-z0-9_-]*$")


class StateError(Exception):
    pass


def die(message: str) -> None:
    print(f"compose_state: {message}", file=sys.stderr)
    raise SystemExit(1)


def sha256_bytes(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def sha256_file(path: Path) -> str:
    return sha256_bytes(path.read_bytes())


def load_catalog(submodule: Path) -> dict:
    path = submodule / "deploy" / "service-catalog.json"
    try:
        return json.loads(path.read_text())
    except (OSError, json.JSONDecodeError) as exc:
        raise StateError(f"cannot read catalog {path}: {exc}") from exc


def rel_project_path(project: Path, submodule: Path, submodule_rel: str) -> str:
    target = (submodule / submodule_rel).resolve()
    rel = os.path.relpath(target, project.resolve())
    return Path(rel).as_posix()


def canonical_include(raw: str) -> str:
    path = os.path.normpath(raw)
    return Path(path).as_posix()


def validate_selection(catalog: dict, optional: list[str]) -> list[str]:
    services = catalog.get("services") or {}
    selection = catalog.get("selection") or {}
    classes = set(selection.get("selectableClasses") or ["optional"])
    selectable = {
        name
        for name, info in services.items()
        if info.get("selectable") is True and info.get("class") in classes
    }
    if selection.get("requireNonEmpty", True) and not optional:
        raise StateError("optional selection is empty but requireNonEmpty is true")
    if selection.get("rejectDuplicates", True):
        seen = set()
        for item in optional:
            if item in seen:
                raise StateError(f"duplicate selected service: {item}")
            seen.add(item)
    if selection.get("rejectUnknown", True):
        for item in optional:
            if item not in selectable:
                raise StateError(f"unknown or non-selectable service: {item}")
    core = {name for name, info in services.items() if info.get("class") == "core"}
    active = core | {item for item in optional if item in selectable}
    if selection.get("enforceDependencyClosure", True):
        for name in sorted(active):
            info = services.get(name)
            if not info:
                continue
            for dep in info.get("dependsOn") or []:
                if dep not in active:
                    raise StateError(f"dependency closure violation: {name} requires {dep}")
                if dep in services and services[dep].get("class") == "one_shot":
                    raise StateError(f"dependency closure violation: {name} depends on one-shot {dep}")
    return sorted(optional)


def parse_compose_root(project: Path, submodule: Path, catalog: dict) -> dict:
    root = project / "docker-compose.yml"
    if not root.exists():
        raise StateError(f"missing Compose root: {root}")
    text = root.read_text()
    services = catalog.get("services") or {}
    compose = catalog.get("compose") or {}
    core_files = list(compose.get("coreFiles") or [])
    optional_by_file: dict[str, str] = {}
    for name, info in services.items():
        if info.get("class") == "optional" and info.get("composeFile"):
            optional_by_file[rel_project_path(project, submodule, info["composeFile"])] = name
    expected_core = {rel_project_path(project, submodule, rel) for rel in core_files}

    # Minimal strict top-level parser: read include list entries only. Use JSON
    # via PyYAML-free indentation scanning of the documented mapping form.
    lines = text.splitlines()
    include_idx = None
    for i, line in enumerate(lines):
        if re.match(r"^include\s*:\s*$", line):
            include_idx = i
            break
        if re.match(r"^include\s*:\s*\[", line) or re.match(r"^include\s*:\s*\S", line):
            if re.match(r"^include\s*:\s*\[\s*\]\s*$", line):
                raise StateError("Compose root include must not be empty")
            raise StateError("Compose root include must use the documented block mapping form")
    if include_idx is None:
        raise StateError("Compose root must declare an include list (absence means inline-service root, unsupported)")

    entries: list[dict] = []
    current: dict | None = None
    for line in lines[include_idx + 1 :]:
        if re.match(r"^\s*#", line) or not line.strip():
            continue
        if re.match(r"^\S", line):
            break
        m_item = re.match(r"^(\s*)-\s*(.*)$", line)
        if m_item:
            if current is not None:
                entries.append(current)
            current = {}
            rest = m_item.group(2)
            if rest.startswith("{"):
                raise StateError("Compose root include entries must use the block mapping form")
            if rest == "" or rest.startswith("path:"):
                if rest.startswith("path:"):
                    val = rest.split(":", 1)[1].strip()
                    current["path"] = val.strip("\"'")
                continue
            raise StateError(f"Compose root include entry must be a mapping with path/project_directory: {line.strip()}")
        m_prop = re.match(r"^\s+([A-Za-z0-9_]+)\s*:\s*(.*)$", line)
        if m_prop and current is not None:
            key = m_prop.group(1)
            raw_val = m_prop.group(2).strip()
            if key not in ("path", "project_directory"):
                raise StateError(f"unsupported Compose root include option: {key}")
            current[key] = raw_val.strip("\"'")
            continue
        raise StateError(f"malformed Compose root include line: {line.strip()}")
    if current is not None:
        entries.append(current)
    if not entries:
        raise StateError("Compose root include list is empty")

    canon_paths: list[str] = []
    for entry in entries:
        if set(entry.keys()) != {"path", "project_directory"}:
            raise StateError(
                "Compose root include entry must contain exactly path and project_directory: "
                f"{entry}"
            )
        if not entry["path"]:
            raise StateError("Compose root include entry has an empty path")
        if entry["project_directory"] != ".":
            raise StateError(
                f"Compose root include project_directory must be '.': {entry['project_directory']!r}"
            )
        canon = canonical_include(entry["path"])
        if canon.startswith("/") or canon == ".." or canon.startswith("../"):
            raise StateError(f"Compose root include path must resolve inside the project: {entry['path']}")
        if canon in canon_paths:
            raise StateError(f"duplicate canonical Compose include path: {canon}")
        include_file = project / canon
        if not include_file.is_file():
            raise StateError(f"Compose root include path does not exist: {canon}")
        canon_paths.append(canon)

    path_set = set(canon_paths)
    for core in sorted(expected_core):
        if core not in path_set:
            raise StateError(f"Compose root is missing required core include: {core}")
    unknown = sorted(path_set - expected_core - set(optional_by_file))
    if unknown:
        raise StateError(f"Compose root includes non-catalog path(s): {', '.join(unknown)}")

    optional = []
    for path in canon_paths:
        if path in optional_by_file:
            optional.append(optional_by_file[path])
    optional = validate_selection(catalog, sorted(optional))
    return {
        "optional": optional,
        "includePaths": sorted(canon_paths),
        "rootIncludeDigest": sha256_bytes(("\n".join(sorted(canon_paths)) + "\n").encode()),
        "catalog": catalog,
    }


def active_services(catalog: dict, optional: list[str]) -> list[str]:
    services = catalog.get("services") or {}
    return sorted(
        name
        for name, info in services.items()
        if info.get("class") == "core" or (info.get("class") == "optional" and name in optional)
    )


def route_snippet_services(catalog: dict) -> dict[str, str]:
    result = {}
    for name, info in (catalog.get("services") or {}).items():
        route = info.get("routeSnippet")
        if route:
            result[name] = route
    return result


def render_caddyfile_text(catalog: dict, optional: list[str], source_text: str) -> str:
    active = set(active_services(catalog, optional))
    suffix = (catalog.get("edgePolicy") or {}).get("routeSnippetSuffix") or ".caddy"
    route_dir = (catalog.get("edgePolicy") or {}).get("routeDir") or "deploy/compose/caddy/services"
    route_services = route_snippet_services(catalog)
    snippet_to_service = {}
    for service, route in route_services.items():
        fname = route if route.endswith(suffix) else route + suffix
        snippet_to_service[f"/etc/caddy/services/{fname}"] = service
    order = list((catalog.get("edgePolicy") or {}).get("routeImportOrder") or [])
    for service in sorted(route_services):
        if service not in order:
            order.append(service)
    selected_routes: list[str] = []
    for service in order:
        if service in active and service in route_services:
            route = route_services[service]
            fname = route if route.endswith(suffix) else route + suffix
            selected_routes.append(f"\timport /etc/caddy/services/{fname}")

    out: list[str] = []
    inserted = False
    route_line_re = re.compile(r"^\s*import\s+/etc/caddy/services/[^\s]+(?:\s+#.*)?$")
    for line in source_text.splitlines():
        if route_line_re.match(line):
            if not inserted:
                out.extend(selected_routes)
                inserted = True
            continue
        out.append(line)
    if not inserted:
        raise StateError(
            f"shared Caddyfile has no /etc/caddy/services route import block (routeDir={route_dir})"
        )
    return "\n".join(out) + "\n"


def render_selection_yaml(catalog: dict, optional: list[str]) -> str:
    services = catalog.get("services") or {}
    wiring = catalog.get("wiring") or {}
    active = set(active_services(catalog, optional))
    header: list[str] = [
        "# Generated by web-deploy-env bootstrap from the parent Compose root and",
        "# deploy/service-catalog.json. Do not edit; rerun bootstrap then deploy.",
    ]
    service_lines: list[str] = []
    optional_active = sorted(optional)

    def selector_targets(var_name: str) -> dict:
        entry = wiring.get(var_name) or {}
        return entry.get("selectionTargets") or {}

    # app and seed optional wiring (core auth wiring stays static).
    for target_service in ("app", "seed"):
        entries: list[tuple[str, str]] = []
        depends: list[str] = []
        for var, entry in wiring.items():
            targets = entry.get("selectionTargets") or {}
            if target_service not in targets:
                continue
            provider = entry.get("provider")
            if provider in optional_active:
                entries.append((var, str(targets[target_service])))
        # Optional health dependencies follow selected optional services.
        for svc in optional_active:
            if svc in services and services[svc].get("workload") == "long-running":
                depends.append(svc)
        if not entries and not depends:
            continue
        service_lines.append(f"  {target_service}:")
        if entries:
            service_lines.append("    environment:")
            for var, value in entries:
                service_lines.append(f'      - "{var}={value}"')
        if depends:
            service_lines.append("    depends_on:")
            for svc in depends:
                service_lines.append(f"      {svc}:")
                service_lines.append("        condition: service_healthy")

    # caddy optional port/upload-cap wiring.
    caddy_entries: list[tuple[str, str]] = []
    for var, entry in wiring.items():
        targets = entry.get("selectionTargets") or {}
        if "caddy" not in targets:
            continue
        if entry.get("provider") in optional_active:
            caddy_entries.append((var, str(targets["caddy"])))
    if caddy_entries:
        service_lines.append("  caddy:")
        service_lines.append("    environment:")
        for var, value in caddy_entries:
            service_lines.append(f'      - "{var}={value}"')

    # postgres active optional DB role password env.
    role_rows = []
    roles = (catalog.get("database") or {}).get("roles") or {}
    for svc in optional_active:
        info = services.get(svc) or {}
        db = info.get("databaseService")
        if not db:
            continue
        role_info = roles.get(db) or {}
        password_env = role_info.get("passwordEnv")
        if password_env:
            role_rows.append((password_env, f"${{{password_env}:-}}"))
    if role_rows:
        service_lines.append("  postgres:")
        service_lines.append("    environment:")
        for key, value in role_rows:
            service_lines.append(f'      - "{key}={value}"')
    if service_lines:
        return "\n".join(header + ["services:"] + service_lines) + "\n"
    return "\n".join(header + ["services: {}"]) + "\n"


def render_initdb_roles(catalog: dict, optional: list[str]) -> str:
    services = catalog.get("services") or {}
    roles = (catalog.get("database") or {}).get("roles") or {}
    lines: list[str] = []
    for svc in sorted(optional):
        info = services.get(svc) or {}
        db = info.get("databaseService")
        if not db:
            continue
        role_info = roles.get(db) or {}
        role = str(role_info.get("role") or f"{db}_app")
        password_env = str(role_info.get("passwordEnv") or f"{db.upper()}_DB_PASSWORD")
        if not (IDENT_RE.match(role) and IDENT_RE.match(db) and IDENT_RE.match(password_env)):
            raise StateError(f"catalog database role identifiers are invalid for {svc}")
        lines.append(f"{role}:{db}:{password_env}")
    # Core DB services are always active; keep canonical sorted order by service.
    core_db = sorted(
        name
        for name, info in services.items()
        if info.get("class") == "core" and info.get("databaseService")
    )
    all_rows = []
    for svc in sorted(set(core_db) | set(optional)):
        info = services.get(svc) or {}
        db = info.get("databaseService")
        if not db:
            continue
        role_info = roles.get(db) or {}
        role = str(role_info.get("role") or f"{db}_app")
        password_env = str(role_info.get("passwordEnv") or f"{db.upper()}_DB_PASSWORD")
        if not (IDENT_RE.match(role) and IDENT_RE.match(db) and IDENT_RE.match(password_env)):
            raise StateError(f"catalog database role identifiers are invalid for {svc}")
        all_rows.append((db, f"{role}:{db}:{password_env}"))
    all_rows.sort()
    return "\n".join(row for _, row in all_rows) + "\n"


def render_inputs(project: Path, submodule: Path) -> dict:
    catalog = load_catalog(submodule)
    parsed = parse_compose_root(project, submodule, catalog)
    optional = parsed["optional"]
    compose = catalog.get("compose") or {}
    caddy_rel = compose.get("caddyfile") or "deploy/compose/Caddyfile"
    caddy_path = submodule / caddy_rel
    if not caddy_path.is_file():
        raise StateError(f"missing shared Caddyfile: {caddy_path}")
    caddy_text = caddy_path.read_text()
    filtered = render_caddyfile_text(catalog, optional, caddy_text)
    selection = render_selection_yaml(catalog, optional)
    roles = render_initdb_roles(catalog, optional)

    route_dir = (catalog.get("edgePolicy") or {}).get("routeDir") or "deploy/compose/caddy/services"
    suffix = (catalog.get("edgePolicy") or {}).get("routeSnippetSuffix") or ".caddy"
    active = set(active_services(catalog, optional))
    snippets: dict[str, str] = {}
    for name, info in (catalog.get("services") or {}).items():
        route = info.get("routeSnippet")
        if route and name in active:
            fname = route if route.endswith(suffix) else route + suffix
            route_path = submodule / route_dir / fname
            if not route_path.is_file():
                raise StateError(f"missing route snippet: {route_path}")
            snippets[fname] = sha256_file(route_path)

    renderer_source = Path(__file__).read_bytes()
    catalog_path = submodule / "deploy" / "service-catalog.json"
    stamp = {
        "formatVersion": RENDERER_VERSION,
        "catalogSha256": sha256_file(catalog_path),
        "selectedOptional": sorted(optional),
        "rootIncludeSetDigest": parsed["rootIncludeDigest"],
        "sharedCaddyfileSha256": sha256_bytes(caddy_text.encode()),
        "selectedSnippetHashes": snippets,
        "rendererVersion": RENDERER_VERSION,
        "rendererSourceSha256": sha256_bytes(renderer_source),
        "files": {
            "selection.yml": sha256_bytes(selection.encode()),
            "Caddyfile": sha256_bytes(filtered.encode()),
            "initdb.roles": sha256_bytes(roles.encode()),
        },
    }
    return {
        "catalog": catalog,
        "optional": optional,
        "selection": selection,
        "caddyfile": filtered,
        "roles": roles,
        "stamp": stamp,
    }


def state_dir(project: Path) -> Path:
    return project / ".state" / "compose"


def cmd_render(project: Path, submodule: Path) -> None:
    inputs = render_inputs(project, submodule)
    target = state_dir(project)
    target.parent.mkdir(parents=True, exist_ok=True)
    os.chmod(target.parent, 0o755)
    target.mkdir(parents=True, exist_ok=True)
    os.chmod(target, 0o755)
    payloads = {
        "selection.yml": inputs["selection"],
        "Caddyfile": inputs["caddyfile"],
        "initdb.roles": inputs["roles"],
    }
    # Stage the complete render in a fresh sibling directory and verify all
    # files before installing each file with stamp.json last.
    staging = Path(tempfile.mkdtemp(prefix=".compose-render.", dir=str(target.parent)))
    try:
        os.chmod(staging, 0o755)
        for name, content in payloads.items():
            path = staging / name
            path.write_text(content)
            os.chmod(path, 0o644)
            if path.read_text() != content:
                raise StateError(f"staged render verification failed for {name}")
        stamp_path = staging / "stamp.json"
        stamp_path.write_text(json.dumps(inputs["stamp"], sort_keys=True, indent=2) + "\n")
        os.chmod(stamp_path, 0o644)
        for name in payloads:
            os.replace(staging / name, target / name)
        os.replace(stamp_path, target / "stamp.json")
    finally:
        shutil.rmtree(staging, ignore_errors=True)


def cmd_validate(project: Path, submodule: Path, root_only: bool) -> None:
    if root_only:
        parse_compose_root(project, submodule, load_catalog(submodule))
        return
    expected = render_inputs(project, submodule)
    target = state_dir(project)
    stamp_path = target / "stamp.json"
    if not stamp_path.is_file():
        raise StateError(f"missing Compose selection state stamp: {stamp_path}; run bootstrap.sh")
    try:
        actual = json.loads(stamp_path.read_text())
    except (OSError, json.JSONDecodeError) as exc:
        raise StateError(f"corrupt Compose selection state stamp: {exc}") from exc
    if actual != expected["stamp"]:
        raise StateError(
            "Compose selection state is stale or mismatched with the current catalog/root/Caddyfile; run bootstrap.sh then deploy.sh"
        )
    files = {
        "selection.yml": expected["selection"],
        "Caddyfile": expected["caddyfile"],
        "initdb.roles": expected["roles"],
    }
    for name, content in files.items():
        path = target / name
        if not path.is_file():
            raise StateError(f"missing generated Compose selection state file: {path}")
        if sha256_file(path) != sha256_bytes(content.encode()):
            raise StateError(
                f"generated Compose selection state file is stale or corrupt: {path}; run bootstrap.sh"
            )


def cmd_toolkit_copy(template: Path, target: Path) -> int:
    if not template.is_file():
        print(f"compose_state: template missing: {template}", file=sys.stderr)
        return 2
    if not target.exists() and not target.is_symlink():
        return 3
    if target.is_symlink():
        try:
            resolved = target.resolve(strict=True)
        except OSError:
            return 1
        return 0 if resolved == template.resolve() else 1
    if target.is_file() and target.read_bytes() == template.read_bytes():
        return 0
    return 1


def main(argv: list[str]) -> int:
    if len(argv) < 4:
        die("usage: compose_state.py <validate-root|selected-optional|render|validate|render-caddyfile|toolkit-copy> ...")
    command = argv[1]
    try:
        if command == "toolkit-copy":
            if len(argv) != 4:
                die("toolkit-copy requires template and target")
            return cmd_toolkit_copy(Path(argv[2]), Path(argv[3]))
        project = Path(argv[2]).resolve()
        submodule = Path(argv[3]).resolve()
        if command == "validate-root":
            parse_compose_root(project, submodule, load_catalog(submodule))
        elif command == "selected-optional":
            parsed = parse_compose_root(project, submodule, load_catalog(submodule))
            for item in parsed["optional"]:
                print(item)
        elif command == "render":
            cmd_render(project, submodule)
        elif command == "validate":
            root_only = "--root-only" in argv[4:]
            cmd_validate(project, submodule, root_only)
        elif command == "render-caddyfile":
            if len(argv) != 5:
                die("render-caddyfile requires project, submodule, and output path")
            inputs = render_inputs(project, submodule)
            out = Path(argv[4])
            out.parent.mkdir(parents=True, exist_ok=True)
            out.write_text(inputs["caddyfile"])
        elif command == "emit-selection":
            if len(argv) != 5:
                die("emit-selection requires project, submodule, and output path")
            inputs = render_inputs(project, submodule)
            out = Path(argv[4])
            out.parent.mkdir(parents=True, exist_ok=True)
            out.write_text(inputs["selection"])
        elif command == "emit-initdb":
            if len(argv) != 5:
                die("emit-initdb requires project, submodule, and output path")
            inputs = render_inputs(project, submodule)
            out = Path(argv[4])
            out.parent.mkdir(parents=True, exist_ok=True)
            out.write_text(inputs["roles"])
        else:
            die(f"unknown command: {command}")
    except StateError as exc:
        die(str(exc))
    return 0


if __name__ == "__main__":
    raise SystemExit(main(sys.argv))
