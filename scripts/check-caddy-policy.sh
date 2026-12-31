#!/usr/bin/env bash
#
# scripts/check-caddy-policy.sh
#
# Source-level Caddy edge-policy check derived from
# deploy/service-catalog.json edgePolicy. Asserts the shared edge-policy snippet
# preserves CF-Connecting-IP, strips X-Client-IP and X-Forwarded-For, owns the
# shared security headers, is imported by the Caddyfile and every reverse_proxy
# block, and never introduces trusted_proxies. Optional derived-copy and
# form-local Caddyfile checks support remote-dev's byte-equal local copy later.
#
# Requires python3 (stdlib only). No Docker/Caddy binary is required; use
# `caddy validate` separately as a syntax-only check.
set -euo pipefail

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
SUBMODULE_DIR="$(cd -- "${SCRIPT_DIR}/.." && pwd)"
ROOT="${PARITY_ROOT:-$SUBMODULE_DIR}"
CATALOG="${CATALOG_FILE:-}"

usage() {
    cat <<'USAGE'
Usage: check-caddy-policy.sh [options]

Options:
  --root PATH                 web-deploy-env root (default PARITY_ROOT or script parent)
  --catalog PATH              service catalog path (default <root>/deploy/service-catalog.json)
  --copy PATH                 Byte-compare a derived local edge-policy copy to the owner
  --derived-caddyfile PATH    Validate a form-local Caddyfile (for example remote-dev)
                              that imports a byte-equal local copy (requires --copy)
  -h, --help                  Show this help and exit

Environment:
  PARITY_ROOT                 Default web-deploy-env root
  CATALOG_FILE                Default catalog path override
USAGE
}

copies=()
derived_caddyfiles=()
while [[ $# -gt 0 ]]; do
    case "$1" in
        --root)
            [[ $# -ge 2 ]] || { printf 'check-caddy-policy: --root requires a path\n' >&2; exit 2; }
            ROOT="$2"
            shift
            ;;
        --catalog)
            [[ $# -ge 2 ]] || { printf 'check-caddy-policy: --catalog requires a path\n' >&2; exit 2; }
            CATALOG="$2"
            shift
            ;;
        --copy)
            [[ $# -ge 2 ]] || { printf 'check-caddy-policy: --copy requires a path\n' >&2; exit 2; }
            copies+=("$2")
            shift
            ;;
        --derived-caddyfile)
            [[ $# -ge 2 ]] || { printf 'check-caddy-policy: --derived-caddyfile requires a path\n' >&2; exit 2; }
            derived_caddyfiles+=("$2")
            shift
            ;;
        -h|--help)
            usage
            exit 0
            ;;
        *)
            printf 'Unknown option: %s\n' "$1" >&2
            exit 2
            ;;
    esac
    shift
done

[[ -f "$ROOT/deploy/service-catalog.json" || -n "$CATALOG" ]] || {
    printf 'caddy-policy: FAIL: missing catalog under %s\n' "$ROOT" >&2
    exit 1
}
if [[ -z "$CATALOG" ]]; then
    CATALOG="$ROOT/deploy/service-catalog.json"
fi
[[ -f "$CATALOG" ]] || {
    printf 'caddy-policy: FAIL: catalog not found: %s\n' "$CATALOG" >&2
    exit 1
}

args=(python3 - "$CATALOG" "$ROOT")
for copy_path in "${copies[@]}"; do
    args+=(--copy "$copy_path")
done
for caddy_path in "${derived_caddyfiles[@]}"; do
    args+=(--derived-caddyfile "$caddy_path")
done

"${args[@]}" <<'PY'
import json
import re
import sys
from pathlib import Path

catalog_path = Path(sys.argv[1])
root = Path(sys.argv[2])
copies = []
derived_caddyfiles = []
i = 3
while i < len(sys.argv):
    flag = sys.argv[i]
    value = sys.argv[i + 1] if i + 1 < len(sys.argv) else ""
    if flag == "--copy":
        copies.append(Path(value))
    elif flag == "--derived-caddyfile":
        derived_caddyfiles.append(Path(value))
    else:
        print(f"caddy-policy: FAIL: unexpected checker argument {flag}", file=sys.stderr)
        sys.exit(2)
    i += 2

failures = []


def fail(message):
    failures.append(message)


def read_text(path, label=None):
    try:
        return path.read_text()
    except OSError as exc:
        fail(f"cannot read {label or path}: {exc}")
        return None


def active_text(text):
    lines = []
    for raw in text.splitlines():
        line = raw.split("#", 1)[0]
        lines.append(line.rstrip())
    return "\n".join(lines)


def read_active(path, label=None):
    text = read_text(path, label)
    if text is None:
        return None
    return active_text(text)


def normalize_block_name(name):
    return name.strip()


def extract_snippet(text, name):
    lines = text.splitlines()
    pattern = re.compile(r"^\s*\(\s*" + re.escape(name) + r"\s*\)\s*\{\s*$")
    for idx, raw in enumerate(lines):
        active = raw.split("#", 1)[0]
        if pattern.match(active):
            depth = 0
            body = []
            started = False
            for inner in lines[idx:]:
                segment = inner.split("#", 1)[0]
                for ch in segment:
                    if ch == "{":
                        depth += 1
                        started = True
                    elif ch == "}":
                        depth -= 1
                if started:
                    body.append(inner)
                if started and depth == 0:
                    return "\n".join(body)
    return None


def iter_blocks(text, header_pattern):
    lines = text.splitlines()
    blocks = []
    idx = 0
    rx = re.compile(header_pattern)
    while idx < len(lines):
        active = lines[idx].split("#", 1)[0]
        if not rx.search(active):
            idx += 1
            continue
        depth = 0
        started = False
        body = []
        complete = False
        cursor = idx
        while cursor < len(lines):
            segment = lines[cursor].split("#", 1)[0]
            for ch in segment:
                if ch == "{":
                    depth += 1
                    started = True
                elif ch == "}":
                    depth -= 1
            if started:
                body.append(lines[cursor])
            if started and depth <= 0:
                complete = True
                break
            cursor += 1
        blocks.append((idx + 1, body, started and complete))
        idx = max(cursor + 1, idx + 1)
    return blocks


def check_header_blocks(path_label, text, local_headers, shared_headers):
    header_blocks = []
    for _, body, complete in iter_blocks(text, r"^\s*header\s*\{"):
        if not complete:
            fail(f"{path_label}: unterminated header block")
        header_blocks.append("\n".join(body))
    joined_headers = "\n".join(header_blocks)
    for header in local_headers:
        rx = re.compile(r"^\s*" + re.escape(header) + r"\b", re.M)
        if not rx.search(joined_headers):
            fail(f"{path_label}: missing form-local {header} inside a header block")
    active = active_text(text)
    for header in shared_headers:
        rx = re.compile(r"^\s*" + re.escape(header) + r"\b", re.M)
        if rx.search(active):
            fail(f"{path_label}: shared {header} must come from edge_security_headers, not the form-local Caddyfile")


def check_proxy_blocks(path_label, text):
    active = active_text(text)
    for line in active.splitlines():
        if re.match(r"^\s*header_up\b", line):
            fail(f"{path_label}: direct header_up outside the shared edge-policy snippet")
            break
    blocks = iter_blocks(text, r"\breverse_proxy\b")
    for line_no, body, complete in blocks:
        if not complete:
            fail(f"{path_label}:{line_no}: unterminated reverse_proxy block")
            continue
        body_active = active_text("\n".join(body))
        if not re.search(r"^\s*import\s+edge_proxy_headers\s*$", body_active, re.M):
            fail(f"{path_label}:{line_no}: reverse_proxy block must import edge_proxy_headers")


def check_forbidden(path_label, text):
    active = active_text(text)
    for directive in forbidden:
        if re.search(r"\b" + re.escape(directive) + r"\b", active):
            fail(f"{path_label}: forbidden Caddy directive {directive}")


try:
    catalog = json.loads(catalog_path.read_text())
except (OSError, json.JSONDecodeError) as exc:
    print(f"caddy-policy: FAIL: invalid catalog {catalog_path}: {exc}", file=sys.stderr)
    sys.exit(1)

edge = catalog.get("edgePolicy")
if not isinstance(edge, dict):
    print("caddy-policy: FAIL: catalog missing edgePolicy object", file=sys.stderr)
    sys.exit(1)

owner_rel = edge.get("ownerFile")
caddyfile_rel = edge.get("caddyfile")
route_dir_rel = edge.get("routeDir")
required_imports = edge.get("requiredImports") or []
required_snippets = edge.get("requiredSnippets") or []
preserve_header = edge.get("preserveClientIpHeader")
strip_headers = edge.get("stripHeaders") or []
required_security = edge.get("requiredSecurityHeaders") or []
local_only = edge.get("localOnlySecurityHeaders") or []
forbidden = edge.get("forbiddenDirectives") or []
caddy_app_import = edge.get("caddyAppImport")
derived_copies = edge.get("derivedCopies") or []

for key, value in (
    ("ownerFile", owner_rel),
    ("caddyfile", caddyfile_rel),
    ("routeDir", route_dir_rel),
    ("preserveClientIpHeader", preserve_header),
):
    if not value:
        fail(f"catalog edgePolicy.{key} is required")

if failures:
    for message in failures:
        print(f"caddy-policy: FAIL: {message}", file=sys.stderr)
    sys.exit(1)

owner_path = root / owner_rel
caddyfile_path = root / caddyfile_rel
route_dir = root / route_dir_rel
owner_text = read_text(owner_path, owner_rel)
if owner_text is None:
    for message in failures:
        print(f"caddy-policy: FAIL: {message}", file=sys.stderr)
    sys.exit(1)
owner_active = active_text(owner_text)
owner_bytes = owner_path.read_bytes()

check_forbidden(owner_rel, owner_text)

if f"header_up {preserve_header} {{http.request.header.{preserve_header}}}" not in owner_active:
    fail(f"{owner_rel}: must preserve {preserve_header} with header_up {preserve_header} {{http.request.header.{preserve_header}}}")
for header in strip_headers:
    if not re.search(r"^\s*header_up\s+-" + re.escape(header) + r"\s*$", owner_active, re.M):
        fail(f"{owner_rel}: must strip {header} with header_up -{header}")

proxy_snippet = None
security_snippet = None
for name in required_snippets:
    snippet = extract_snippet(owner_text, name)
    if snippet is None:
        fail(f"{owner_rel}: missing snippet ({name})")
    elif name == "edge_proxy_headers":
        proxy_snippet = snippet
    elif name == "edge_security_headers":
        security_snippet = snippet

if proxy_snippet is not None:
    proxy_active = active_text(proxy_snippet)
    expected_proxy_line = f"header_up {preserve_header} {{http.request.header.{preserve_header}}}"
    if expected_proxy_line not in proxy_active:
        fail(f"{owner_rel}: (edge_proxy_headers) must contain {expected_proxy_line}")
    for header in strip_headers:
        if not re.search(r"^\s*header_up\s+-" + re.escape(header) + r"\s*$", proxy_active, re.M):
            fail(f"{owner_rel}: (edge_proxy_headers) must strip {header}")

if security_snippet is not None:
    security_active = active_text(security_snippet)
    for header in required_security:
        if not re.search(r"^\s*" + re.escape(header) + r"\b", security_active, re.M):
            fail(f"{owner_rel}: (edge_security_headers) is missing {header}")

for header in local_only:
    if re.search(r"\b" + re.escape(header) + r"\b", owner_active):
        fail(f"{owner_rel}: form-specific {header} must not live in the shared edge-policy snippet")

caddyfile_text = read_text(caddyfile_path, caddyfile_rel)
if caddyfile_text is not None:
    caddyfile_active = active_text(caddyfile_text)
    check_forbidden(caddyfile_rel, caddyfile_text)
    for import_path in required_imports:
        if not re.search(r"^\s*import\s+" + re.escape(import_path) + r"\s*$", caddyfile_active, re.M):
            fail(f"{caddyfile_rel}: missing required import {import_path}")
    if caddy_app_import and not re.search(r"^\s*import\s+" + re.escape(caddy_app_import) + r"\s*$", caddyfile_active, re.M):
        fail(f"{caddyfile_rel}: missing parent import {caddy_app_import}")
    if not re.search(r"^\s*import\s+edge_security_headers\s*$", caddyfile_active, re.M):
        fail(f"{caddyfile_rel}: must import edge_security_headers")
    check_proxy_blocks(caddyfile_rel, caddyfile_text)
    check_header_blocks(caddyfile_rel, caddyfile_text, local_only, required_security)

if not route_dir.is_dir():
    fail(f"missing route snippet directory {route_dir_rel}")
else:
    for snippet_path in sorted(route_dir.glob("*.caddy")):
        label = str(snippet_path.relative_to(root))
        snippet_text = read_text(snippet_path, label)
        if snippet_text is None:
            continue
        if not snippet_text.strip():
            fail(f"{label}: route snippet is empty")
            continue
        check_forbidden(label, snippet_text)
        check_proxy_blocks(label, snippet_text)

for rel in derived_copies:
    derived_path = root / rel
    derived_text = read_text(derived_path, rel)
    if derived_text is None:
        continue
    if derived_path.read_bytes() != owner_bytes:
        fail(f"{rel}: derived edge-policy copy differs from {owner_rel}")
    check_forbidden(rel, derived_text)

for copy_path in copies:
    copy_text = read_text(copy_path)
    if copy_text is None:
        continue
    try:
        copy_bytes = copy_path.read_bytes()
    except OSError as exc:
        fail(f"cannot read derived copy {copy_path}: {exc}")
        continue
    if copy_bytes != owner_bytes:
        fail(f"{copy_path}: derived edge-policy copy is not byte-equal to {owner_rel}")
    check_forbidden(str(copy_path), copy_text)

if derived_caddyfiles and not copies:
    fail("--derived-caddyfile requires --copy for the local byte-equal edge-policy copy")

for derived_path in derived_caddyfiles:
    derived_text = read_text(derived_path)
    if derived_text is None:
        continue
    label = str(derived_path)
    derived_active = active_text(derived_text)
    check_forbidden(label, derived_text)
    if not re.search(r"^\s*import\s+\S*edge-policy\.caddy\s*$", derived_active, re.M):
        fail(f"{label}: must import a local byte-equal edge-policy.caddy copy")
    if not re.search(r"^\s*import\s+edge_security_headers\s*$", derived_active, re.M):
        fail(f"{label}: must import edge_security_headers")
    check_proxy_blocks(label, derived_text)
    check_header_blocks(label, derived_text, local_only, required_security)

if failures:
    for message in failures:
        print(f"caddy-policy: FAIL: {message}", file=sys.stderr)
    sys.exit(1)

print("caddy-policy: OK")
PY
