#!/usr/bin/env bash
#
# scripts/validators/image-lineage.sh
#
# Single lineage/derived-declaration checker for toolkit image owners:
# - Node runtime owner: docker/Dockerfile.ts-base (NODE_VERSION)
# - TypeScript build owner: docker/Dockerfile.ts-build (inherits ts-base)
# - Debian runtime owner: docker/Dockerfile.go-base
# - Go build owner: docker/Dockerfile.go-build (GO_VERSION, inherits go-base)
# - development/test tooling owner: docker/Dockerfile.dev-base (inherits
#   go-build, copies Node from ts-build, owns yq/Helm/Docker CLI/Compose pins)
# - external image refs owner: deploy/service-catalog.json
#
# Verifies owners/consumers, registry-relative toolkit image refs, derived
# literals in templates/Compose/Helm/CI/scripts, base build order, CI tool
# pins, and optional reference-parent/agent derived declarations.
#
set -euo pipefail

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
ROOT="${SCRIPT_DIR}/../.."
PARENT_ROOT=""
AGENT_ROOT=""

usage() {
    cat <<'EOF'
Usage: image-lineage.sh [options]

Options:
  --root DIR          web-deploy-env root (default: script parent)
  --parent-root DIR   Also check reference parent derived declarations
                      (.nvmrc, package engines, server/go.mod, CI Node/Go)
  --agent-root DIR    Also check agent-dev-env dev/remote-dev image lineage
  --all               Auto-detect sibling parent and agent-dev-env roots
  -h, --help          Show this help

The service catalog (deploy/service-catalog.json) is required and owns
external image references; there is no fallback pin list.
EOF
}

while [[ $# -gt 0 ]]; do
    case "$1" in
        --root)
            [[ $# -ge 2 ]] || { printf 'image-lineage: --root requires a directory\n' >&2; exit 2; }
            ROOT="$2"
            shift
            ;;
        --parent-root)
            [[ $# -ge 2 ]] || { printf 'image-lineage: --parent-root requires a directory\n' >&2; exit 2; }
            PARENT_ROOT="$2"
            shift
            ;;
        --agent-root)
            [[ $# -ge 2 ]] || { printf 'image-lineage: --agent-root requires a directory\n' >&2; exit 2; }
            AGENT_ROOT="$2"
            shift
            ;;
        --all)
            if [[ -z "$PARENT_ROOT" ]]; then
                PARENT_ROOT="$(cd -- "${ROOT}/.." && pwd)"
            fi
            if [[ -z "$AGENT_ROOT" && -d "${PARENT_ROOT}/agent-dev-env" ]]; then
                AGENT_ROOT="${PARENT_ROOT}/agent-dev-env"
            fi
            ;;
        -h|--help)
            usage
            exit 0
            ;;
        *)
            printf 'image-lineage: unknown option: %s\n' "$1" >&2
            exit 2
            ;;
    esac
    shift
done

ROOT="$(cd -- "$ROOT" && pwd)"
if [[ -n "$PARENT_ROOT" ]]; then
    PARENT_ROOT="$(cd -- "$PARENT_ROOT" && pwd)"
fi
if [[ -n "$AGENT_ROOT" ]]; then
    AGENT_ROOT="$(cd -- "$AGENT_ROOT" && pwd)"
fi

command -v python3 >/dev/null 2>&1 || {
    printf 'image-lineage: python3 is required\n' >&2
    exit 1
}

python3 - "$ROOT" "$PARENT_ROOT" "$AGENT_ROOT" <<'PY'
import json
import re
import sys
from pathlib import Path

root = Path(sys.argv[1])
parent_root = Path(sys.argv[2]) if sys.argv[2] else None
agent_root = Path(sys.argv[3]) if sys.argv[3] else None
failures = []


def fail(message):
    failures.append(message)


def read_rel(base, rel, required=True):
    path = base / rel
    if not path.is_file():
        if required:
            fail(f"missing required file: {rel}")
        return None
    return path.read_text()


def arg_defaults(text):
    out = {}
    for match in re.finditer(r"^ARG\s+([A-Z0-9_]+)=(.+?)\s*$", text or "", re.M):
        out[match.group(1)] = match.group(2)
    return out


def from_lines(text):
    return re.findall(r"^FROM\s+(.+?)\s*$", text or "", re.M)


# --- Required canonical owner: deploy/service-catalog.json -----------------
catalog_path = root / "deploy" / "service-catalog.json"
if not catalog_path.is_file():
    print(
        "image-lineage: missing canonical owner deploy/service-catalog.json "
        "(owns external image refs for postgres, cloudflared, and caddy); "
        "create the service catalog before running this check.",
        file=sys.stderr,
    )
    sys.exit(1)
try:
    catalog = json.loads(catalog_path.read_text())
except Exception as exc:  # noqa: BLE001 - report malformed owner clearly
    print(
        f"image-lineage: deploy/service-catalog.json is not valid JSON: {exc}",
        file=sys.stderr,
    )
    sys.exit(1)

external_patterns = {
    "postgres": re.compile(r"^postgres:[A-Za-z0-9][A-Za-z0-9._-]*$"),
    "cloudflared": re.compile(r"^(?:cloudflare/)?cloudflared:[A-Za-z0-9][A-Za-z0-9._-]*$"),
    "caddy": re.compile(r"^caddy:[A-Za-z0-9][A-Za-z0-9._-]*$"),
}
external = {name: set() for name in external_patterns}


def normalize_external(candidate):
    candidate = candidate.strip()
    for prefix in ("docker.io/library/", "docker.io/"):
        if candidate.startswith(prefix):
            candidate = candidate[len(prefix):]
    return candidate


def walk_catalog(value):
    if isinstance(value, dict):
        tag = None
        for key, item in value.items():
            if key.lower() in {"tag", "version"} and isinstance(item, str):
                tag = item.strip()
        for key, item in value.items():
            if isinstance(item, str):
                candidate = normalize_external(item)
                if tag and candidate in {"postgres", "cloudflare/cloudflared", "caddy"}:
                    candidate = f"{candidate}:{tag}"
                for name, pattern in external_patterns.items():
                    if pattern.fullmatch(candidate):
                        external[name].add(candidate)
            else:
                walk_catalog(item)
    elif isinstance(value, list):
        for item in value:
            walk_catalog(item)


walk_catalog(catalog)
external_refs = {}
for name in external_patterns:
    found = sorted(external[name])
    if not found:
        fail(
            f"deploy/service-catalog.json missing external image reference for {name} "
            "(expected a pinned postgres:, cloudflare/cloudflared:, or caddy: ref)"
        )
        external_refs[name] = None
    elif len(found) > 1:
        fail(f"deploy/service-catalog.json has duplicate {name} external image refs: {found}")
        external_refs[name] = found[0]
    else:
        external_refs[name] = found[0]
        if found[0].endswith(":latest") or "@sha256:" not in found[0] and ":" not in found[0]:
            fail(f"deploy/service-catalog.json {name} external image ref must be version-pinned: {found[0]}")

# --- Owner Dockerfiles ------------------------------------------------------
ts_base = read_rel(root, "docker/Dockerfile.ts-base")
ts_args = arg_defaults(ts_base or "")
node_version = ts_args.get("NODE_VERSION")
if not node_version or not re.fullmatch(r"\d+\.\d+\.\d+", node_version):
    fail("docker/Dockerfile.ts-base must declare ARG NODE_VERSION=<X.Y.Z>")
if "FROM node:${NODE_VERSION}-trixie-slim" not in (ts_base or ""):
    fail("docker/Dockerfile.ts-base must build FROM node:${NODE_VERSION}-trixie-slim")
if "ARG GO_VERSION" in (ts_base or "") or "golang:" in (ts_base or ""):
    fail("docker/Dockerfile.ts-base must not own the Go toolchain")

ts_build = read_rel(root, "docker/Dockerfile.ts-build") or ""
ts_build_args = arg_defaults(ts_build)
if ts_build_args.get("IMAGE_REGISTRY") != "local":
    fail("docker/Dockerfile.ts-build must default ARG IMAGE_REGISTRY=local")
if not re.search(
    r"^FROM\s+\$\{IMAGE_REGISTRY\}/web-deploy-ts-base:latest(?:\s+AS\s+[A-Za-z0-9_.-]+)?\s*$",
    ts_build,
    re.M,
):
    fail("docker/Dockerfile.ts-build must inherit ${IMAGE_REGISTRY}/web-deploy-ts-base:latest")
if "ARG NODE_VERSION" in ts_build or re.search(r"^FROM\s+.*\bnode:\d", ts_build, re.M):
    fail("docker/Dockerfile.ts-build must not own Node")
if "ARG GO_VERSION" in ts_build or "golang:" in ts_build:
    fail("docker/Dockerfile.ts-build must not own the Go toolchain")

go_base = read_rel(root, "docker/Dockerfile.go-base")
if not re.search(r"^FROM\s+debian:trixie-\d{8}-slim\s*$", go_base or "", re.M):
    fail("docker/Dockerfile.go-base must pin a dated debian:trixie-<date>-slim runtime base")
if re.search(r"^FROM\s+.*(?:golang|node):", go_base or "", re.M) or "ARG GO_VERSION" in (go_base or ""):
    fail("docker/Dockerfile.go-base must stay a toolchain-free runtime base")

go_build = read_rel(root, "docker/Dockerfile.go-build") or ""
go_build_args = arg_defaults(go_build)
go_version = go_build_args.get("GO_VERSION")
if not go_version or not re.fullmatch(r"\d+\.\d+\.\d+", go_version):
    fail("docker/Dockerfile.go-build must declare ARG GO_VERSION=<X.Y.Z>")
if "FROM golang:${GO_VERSION}-trixie AS go-toolchain" not in go_build:
    fail("docker/Dockerfile.go-build must build FROM golang:${GO_VERSION}-trixie as an internal toolchain stage")
if not re.search(
    r"^FROM\s+\$\{IMAGE_REGISTRY\}/web-deploy-go-base:latest(?:\s+AS\s+[A-Za-z0-9_.-]+)?\s*$",
    go_build,
    re.M,
):
    fail("docker/Dockerfile.go-build must inherit ${IMAGE_REGISTRY}/web-deploy-go-base:latest")
if not re.search(r"^COPY\s+--from=go-toolchain\s+/usr/local/go\s+/usr/local/go\s*$", go_build, re.M):
    fail("docker/Dockerfile.go-build must copy /usr/local/go from its internal go-toolchain stage")
if "ARG NODE_VERSION" in go_build or re.search(r"^FROM\s+.*\bnode:\d", go_build, re.M):
    fail("docker/Dockerfile.go-build must not own Node")
if re.search(r"apt-get[^\n]*\bgolang-go\b", go_build):
    fail("docker/Dockerfile.go-build must not reinstall Go packages")
if "web-deploy-dev-base" in go_build:
    fail("docker/Dockerfile.go-build must not consume the development base")

dev_base = read_rel(root, "docker/Dockerfile.dev-base")
dev_text = dev_base or ""
dev_base_args = arg_defaults(dev_text)
pin_specs = {
    "YQ_VERSION": (
        "mikefarah/yq/releases/download/v${YQ_VERSION}/yq_linux_",
        "/usr/local/bin/yq",
        "yq",
    ),
    "HELM_VERSION": (
        "get.helm.sh/helm-v${HELM_VERSION}-linux-",
        "/usr/local/bin/helm",
        "Helm",
    ),
    "DOCKER_CLI_VERSION": (
        "download.docker.com/linux/static/stable/",
        "/usr/local/bin/docker",
        "Docker CLI",
    ),
    "DOCKER_COMPOSE_VERSION": (
        "docker/compose/releases/download/v${DOCKER_COMPOSE_VERSION}/docker-compose-linux-",
        "/usr/local/lib/docker/cli-plugins/docker-compose",
        "Docker Compose plugin",
    ),
}
dev_pins = {}
helm_version = None
for key, (url_fragment, install_path, label) in pin_specs.items():
    value = dev_base_args.get(key)
    if not value or not re.fullmatch(r"\d+\.\d+\.\d+", value):
        fail(f"docker/Dockerfile.dev-base must declare ARG {key}=<X.Y.Z> as the single {label} owner")
    dev_pins[key] = value
    if key == "HELM_VERSION":
        helm_version = value
    if url_fragment not in dev_text or install_path not in dev_text:
        fail(f"docker/Dockerfile.dev-base must install the pinned {label} binary into {install_path}")
yq_version = dev_pins["YQ_VERSION"]
if "docker compose version" not in dev_text:
    fail("docker/Dockerfile.dev-base must verify the Docker Compose plugin")
if not re.search(r"postgresql-17\b", dev_text) or "postgresql-client" not in dev_text:
    fail("docker/Dockerfile.dev-base must install PostgreSQL 17 server and client packages")
if "GO_VERSION" in dev_text or "golang:" in dev_text:
    fail("docker/Dockerfile.dev-base must not declare an independent Go version or golang: base")
if re.search(r"^FROM\s+.*\bnode:\d", dev_text, re.M) or "NODE_VERSION" in dev_text:
    fail("docker/Dockerfile.dev-base must not consume a Node literal")
if not re.search(r"^ARG\s+IMAGE_REGISTRY=local\s*$", dev_text, re.M):
    fail("docker/Dockerfile.dev-base must default ARG IMAGE_REGISTRY=local")
if not re.search(r"^FROM\s+\$\{IMAGE_REGISTRY\}/web-deploy-ts-build:latest\s+AS\s+ts-build\s*$", dev_text, re.M):
    fail("docker/Dockerfile.dev-base must copy Node from ${IMAGE_REGISTRY}/web-deploy-ts-build:latest as ts-build")
if not re.search(r"^FROM\s+\$\{IMAGE_REGISTRY\}/web-deploy-go-build:latest\s*$", dev_text, re.M):
    fail("docker/Dockerfile.dev-base must inherit ${IMAGE_REGISTRY}/web-deploy-go-build:latest")
for copy_source in (
    r"^COPY\s+--from=ts-build\s+/usr/local/bin/node\s+/usr/local/bin/node\s*$",
    r"^COPY\s+--from=ts-build\s+/usr/local/lib/node_modules\s+/usr/local/lib/node_modules\s*$",
):
    if not re.search(copy_source, dev_text, re.M):
        fail("docker/Dockerfile.dev-base must copy the Node/npm distribution from ts-build")
if re.search(r"apt-get[^\n]*\bgolang-go\b", dev_text):
    fail("docker/Dockerfile.dev-base must not reinstall Go packages")

ops_tools = read_rel(root, "docker/Dockerfile.ops-tools")
if not re.search(r"^ARG\s+IMAGE_REGISTRY=local\s*$", ops_tools or "", re.M):
    fail("docker/Dockerfile.ops-tools must default ARG IMAGE_REGISTRY=local")
if not re.search(
    r"^FROM\s+\$\{IMAGE_REGISTRY\}/web-deploy-go-base:latest\s*$",
    ops_tools or "",
    re.M,
):
    fail("docker/Dockerfile.ops-tools must inherit ${IMAGE_REGISTRY}/web-deploy-go-base:latest")
if "debian:" in (ops_tools or ""):
    fail("docker/Dockerfile.ops-tools must not declare its own Debian base tag")

go_service = read_rel(root, "docker/Dockerfile.go-service")
go_service_args = arg_defaults(go_service or "")
if go_service_args.get("GO_BUILD_IMAGE") != "web-deploy-go-build:latest":
    fail("docker/Dockerfile.go-service must default GO_BUILD_IMAGE=web-deploy-go-build:latest")
if not re.search(
    r"^FROM\s+\$\{IMAGE_REGISTRY\}/\$\{GO_BUILD_IMAGE\}\s+AS\s+build\s*$",
    go_service or "",
    re.M,
):
    fail("docker/Dockerfile.go-service build stage must use ${IMAGE_REGISTRY}/${GO_BUILD_IMAGE}")
if not re.search(
    r"^FROM\s+\$\{IMAGE_REGISTRY\}/web-deploy-go-base:latest\s+AS\s+prod\s*$",
    go_service or "",
    re.M,
):
    fail("docker/Dockerfile.go-service runtime stage must use ${IMAGE_REGISTRY}/web-deploy-go-base:latest")
if "web-deploy-dev-base" in (go_service or ""):
    fail("docker/Dockerfile.go-service must not consume the development base")

vite_go = read_rel(root, "templates/Dockerfile.vite-go")
vite_args = arg_defaults(vite_go or "")
for key, expected in {
    "IMAGE_REGISTRY": "local",
    "TS_BUILD_IMAGE": "web-deploy-ts-build:latest",
    "APP_PROD_BASE_IMAGE": "web-deploy-go-base:latest",
    "GO_BUILD_IMAGE": "web-deploy-go-build:latest",
}.items():
    if vite_args.get(key) != expected:
        fail(f"templates/Dockerfile.vite-go must default {key}={expected}")
if external_refs["caddy"] and vite_args.get("CADDY_IMAGE") != external_refs["caddy"]:
    fail(
        "templates/Dockerfile.vite-go CADDY_IMAGE default "
        f"{vite_args.get('CADDY_IMAGE')!r} must equal catalog {external_refs['caddy']!r}"
    )
for pattern, message in (
    (r"^FROM\s+\$\{IMAGE_REGISTRY\}/\$\{TS_BUILD_IMAGE\}\s+AS\s+web-build\s*$", "web-build"),
    (r"^FROM\s+\$\{CADDY_IMAGE\}\s+AS\s+caddy\s*$", "caddy"),
    (r"^FROM\s+\$\{IMAGE_REGISTRY\}/\$\{GO_BUILD_IMAGE\}\s+AS\s+server-build\s*$", "server-build"),
    (r"^FROM\s+\$\{IMAGE_REGISTRY\}/\$\{APP_PROD_BASE_IMAGE\}\s+AS\s+prod\s*$", "prod"),
):
    if not re.search(pattern, vite_go or "", re.M):
        fail(f"templates/Dockerfile.vite-go must define stage {message} from its declared toolkit args")
if "web-deploy-dev-base" in (vite_go or ""):
    fail("templates/Dockerfile.vite-go must not consume the development base")

dockerfile_ts = read_rel(root, "templates/Dockerfile.ts")
ts_template_args = arg_defaults(dockerfile_ts or "")
for key, expected in {
    "IMAGE_REGISTRY": "local",
    "TS_BUILD_IMAGE": "web-deploy-ts-build:latest",
    "APP_PROD_BASE_IMAGE": "web-deploy-ts-base:latest",
}.items():
    if ts_template_args.get(key) != expected:
        fail(f"templates/Dockerfile.ts must default {key}={expected}")
if external_refs["caddy"] and ts_template_args.get("CADDY_IMAGE") != external_refs["caddy"]:
    fail(
        "templates/Dockerfile.ts CADDY_IMAGE default "
        f"{ts_template_args.get('CADDY_IMAGE')!r} must equal catalog {external_refs['caddy']!r}"
    )
for pattern, message in (
    (r"^FROM\s+\$\{IMAGE_REGISTRY\}/\$\{TS_BUILD_IMAGE\}\s+AS\s+build\s*$", "build"),
    (r"^FROM\s+\$\{CADDY_IMAGE\}\s+AS\s+caddy\s*$", "caddy"),
    (r"^FROM\s+\$\{IMAGE_REGISTRY\}/\$\{APP_PROD_BASE_IMAGE\}\s+AS\s+prod\s*$", "prod"),
):
    if not re.search(pattern, dockerfile_ts or "", re.M):
        fail(f"templates/Dockerfile.ts must define stage {message} from its declared toolkit args")
if "web-deploy-dev-base" in (dockerfile_ts or ""):
    fail("templates/Dockerfile.ts must not consume the development base")


def stage_text(text, stage_name):
    match = re.search(
        rf"^FROM\s+\S+\s+AS\s+{re.escape(stage_name)}\s*$(.*?)(?=^FROM\s+|\Z)",
        text or "",
        re.M | re.S,
    )
    return match.group(1) if match else ""


def check_developer_go_build_stage(label, text, stage_name):
    stage = stage_text(text, stage_name)
    if not stage:
        fail(f"{label} missing {stage_name} stage")
    if not re.search(r"^USER\s+developer\s*$", stage, re.M):
        fail(f"{label} {stage_name} stage must run as the non-root developer user")
    if not re.search(r"^RUN\s+install\s+-d[^\n]*-o developer -g developer", stage, re.M):
        fail(f"{label} {stage_name} stage must create developer-owned build directories")
    for line in stage.splitlines():
        if re.match(r"^COPY\s+", line) and "--chown=developer:developer" not in line:
            fail(f"{label} {stage_name} stage source COPY must use --chown=developer:developer")


check_developer_go_build_stage("templates/Dockerfile.vite-go", vite_go or "", "server-build")
check_developer_go_build_stage("docker/Dockerfile.go-service", go_service or "", "build")

for rel in ("services/media-server/Dockerfile", "services/speech-server/Dockerfile"):
    service_text = read_rel(root, rel)
    if not re.search(r"^FROM\s+\$\{IMAGE_REGISTRY\}/web-deploy-go-build:latest\s+AS\s+\w+", service_text or "", re.M):
        fail(f"{rel} builder must inherit ${{IMAGE_REGISTRY}}/web-deploy-go-build:latest")
    if not re.search(r"^FROM\s+\$\{IMAGE_REGISTRY\}/web-deploy-go-base:latest(?:\s+AS\s+\w+)?\s*$", service_text or "", re.M):
        fail(f"{rel} runtime must inherit ${{IMAGE_REGISTRY}}/web-deploy-go-base:latest")
    if "web-deploy-dev-base" in (service_text or ""):
        fail(f"{rel} must not consume the development base")
    builder_name = "builder" if "AS builder" in (service_text or "") else "build"
    if "apt-get" in stage_text(service_text or "", builder_name):
        fail(f"{rel} builder must rely on the shared go-build base instead of apt-get")
    check_developer_go_build_stage(rel, service_text or "", builder_name)

# --- Global forbidden literals / registry-relative toolchain refs -----------
source_roots = [
    root / "docker",
    root / "templates",
    root / "deploy" / "compose",
    root / "deploy" / "k3s",
    root / ".github" / "workflows",
    root / "scripts",
]
source_files = []
for base in source_roots:
    if not base.is_dir():
        continue
    for path in sorted(base.rglob("*")):
        if not path.is_file():
            continue
        rel = path.relative_to(root).as_posix()
        if rel.startswith(("scripts/tests/", "scripts/validators/")):
            continue
        if path.suffix not in {".sh", ".yml", ".yaml", ".tmpl", ".example", ".env"} and not path.name.startswith(
            ("Dockerfile", ".env")
        ):
            continue
        source_files.append((rel, path))
for rel in sorted((root / "services").glob("*/Dockerfile")):
    source_files.append((rel.relative_to(root).as_posix(), rel))

for rel, path in source_files:
    text = path.read_text(errors="replace")
    if rel != "docker/Dockerfile.go-build" and "golang:" in text:
        fail(f"{rel}: golang: literal is only allowed in docker/Dockerfile.go-build")
    if rel != "docker/Dockerfile.ts-base":
        if re.search(r"^ARG\s+NODE_VERSION=", text, re.M) or re.search(r"\bnode:\d", text):
            fail(f"{rel}: Node version/base literal is only allowed in docker/Dockerfile.ts-base")
    if rel != "docker/Dockerfile.go-base" and "debian:" in text:
        fail(f"{rel}: Debian base literal is only allowed in docker/Dockerfile.go-base")
    if rel != "docker/Dockerfile.go-build" and re.search(r"^ARG\s+GO_VERSION=", text, re.M):
        fail(f"{rel}: GO_VERSION is only allowed in docker/Dockerfile.go-build")
    for pin_key in ("YQ_VERSION", "HELM_VERSION", "DOCKER_CLI_VERSION", "DOCKER_COMPOSE_VERSION"):
        if rel != "docker/Dockerfile.dev-base" and re.search(rf"^ARG\s+{pin_key}=", text, re.M):
            fail(f"{rel}: {pin_key} ownership belongs only to docker/Dockerfile.dev-base")
    if rel.endswith("Dockerfile") or "/Dockerfile." in rel:
        for match in re.finditer(r"^FROM\s+([^\s]+)", text, re.M):
            image = match.group(1)
            if image.startswith(("node:", "golang:", "debian:")):
                owner = {
                    "node": "docker/Dockerfile.ts-base",
                    "golang": "docker/Dockerfile.go-build",
                    "debian": "docker/Dockerfile.go-base",
                }[image.split(":", 1)[0]]
                if rel != owner:
                    fail(f"{rel}: FROM {image} must come from owner {owner}")
            if "web-deploy-" in image and not image.startswith("${IMAGE_REGISTRY}/"):
                fail(f"{rel}: toolkit image ref {image} must be registry-relative via ${{IMAGE_REGISTRY}}/")
    if rel not in ("docker/Dockerfile.dev-base",) and not rel.startswith(".github/workflows/"):
        for tool_url in ("mikefarah/yq/releases/download", "get.helm.sh/helm-v", "download.docker.com/linux/static", "docker/compose/releases/download"):
            if tool_url in text:
                fail(f"{rel}: downloaded tool URL {tool_url} is only owned by docker/Dockerfile.dev-base or CI workflows")

# --- External image derived literals: Compose / env / Helm / K3s scripts ----
def catalog_refs_in(text):
    refs = set()
    refs.update(re.findall(r"cloudflare/cloudflared:[A-Za-z0-9._-]+", text))
    refs.update(re.findall(r"(?<![A-Za-z0-9_/-])postgres:\d+\.\d+[A-Za-z0-9._-]*", text))
    refs.update(re.findall(r"(?<![A-Za-z0-9_/-])caddy:\d+\.\d+\.\d+[A-Za-z0-9._-]*", text))
    return refs


def check_refs(rel, text):
    expected = {ref for ref in external_refs.values() if ref}
    for ref in sorted(catalog_refs_in(text)):
        if ref not in expected:
            fail(f"{rel}: external image ref {ref!r} does not match deploy/service-catalog.json ({sorted(expected)})")


for rel, path in source_files:
    check_refs(rel, path.read_text(errors="replace"))

compose_files = sorted(
    path
    for path in (root / "deploy" / "compose").rglob("*")
    if path.is_file() and path.suffix in {".yml", ".yaml"}
)
compose_text = "\n".join(path.read_text(errors="replace") for path in compose_files)
if not re.search(
    r"GO_BUILD_IMAGE=\$\{GO_BUILD_IMAGE:-web-deploy-go-build:latest\}",
    compose_text,
):
    fail("deploy/compose files must pass GO_BUILD_IMAGE=${GO_BUILD_IMAGE:-web-deploy-go-build:latest}")
if not re.search(
    r"TS_BUILD_IMAGE=\$\{TS_BUILD_IMAGE:-web-deploy-ts-build:latest\}", compose_text
):
    fail("deploy/compose files must pass TS_BUILD_IMAGE default web-deploy-ts-build:latest")
if not re.search(
    r"APP_PROD_BASE_IMAGE=\$\{APP_PROD_BASE_IMAGE:-web-deploy-go-base:latest\}", compose_text
):
    fail("deploy/compose files must pass APP_PROD_BASE_IMAGE default web-deploy-go-base:latest")
if external_refs["caddy"] and f"CADDY_IMAGE=${{CADDY_IMAGE:-{external_refs['caddy']}}}" not in compose_text:
    fail(f"deploy/compose files CADDY_IMAGE default must equal catalog {external_refs['caddy']}")
if external_refs["postgres"] and f"image: {external_refs['postgres']}" not in compose_text:
    fail(f"deploy/compose files must use catalog postgres image {external_refs['postgres']}")
if external_refs["cloudflared"] and f"image: {external_refs['cloudflared']}" not in compose_text:
    fail(f"deploy/compose files must use catalog cloudflared image {external_refs['cloudflared']}")

for path in compose_files:
    rel = path.relative_to(root).as_posix()
    text = path.read_text()
    check_refs(rel, text)
    for match in re.finditer(r"^\s+image:\s*['\"]?([^'\"\s#]+)", text, re.M):
        image = match.group(1)
        if "${" in image:
            continue
        expected = {ref for ref in external_refs.values() if ref}
        if image not in expected:
            fail(f"{rel}: literal image {image!r} is not a catalog-owned external ref; use a registry-relative/derived ref")

env_example = read_rel(root, "deploy/compose/.env.example") or ""
for line in (
    "# TS_BUILD_IMAGE=web-deploy-ts-build:latest",
    "# APP_PROD_BASE_IMAGE=web-deploy-go-base:latest",
    "# GO_BUILD_IMAGE=web-deploy-go-build:latest",
):
    if line not in env_example:
        fail(f"deploy/compose/.env.example must document '{line}'")
if external_refs["caddy"]:
    caddy_line = f"# CADDY_IMAGE={external_refs['caddy']}"
    if caddy_line not in env_example:
        fail(f"deploy/compose/.env.example must document '{caddy_line}'")
check_refs("deploy/compose/.env.example", env_example)
for env_path in sorted((root / "deploy" / "compose").glob(".env*.example")):
    rel = env_path.relative_to(root).as_posix()
    check_refs(rel, env_path.read_text())

for path in sorted((root / "deploy" / "k3s").rglob("*")):
    if not path.is_file() or path.suffix not in {".yml", ".yaml", ".tmpl"}:
        continue
    rel = path.relative_to(root).as_posix()
    text = path.read_text()
    check_refs(rel, text)
    for match in re.finditer(r"^\s*image:\s*['\"]?([^'\"\s]+)", text, re.M):
        image = match.group(1)
        if image.startswith(("__", "{{", "${")):
            continue
        if image not in {ref for ref in external_refs.values() if ref}:
            fail(f"{rel}: Helm/job literal image {image!r} must be a catalog-owned external ref or digest placeholder")

for rel in ("scripts/k3s/deploy.sh", ".github/workflows/ci.yml"):
    text = read_rel(root, rel, required=False)
    if text is not None:
        check_refs(rel, text)

# --- Bootstrap/base-image build order ---------------------------------------
base_helper = read_rel(root, "scripts/lib/base-images.sh") or ""
prod_fn_match = re.search(
    r"^build_production_base_images\(\)\s*\{(.*?)^\}", base_helper, re.M | re.S
)
if not prod_fn_match:
    fail("scripts/lib/base-images.sh must define build_production_base_images")
else:
    prod_fn = prod_fn_match.group(1)
    order_tokens = [
        "web-deploy-ts-base:latest",
        "web-deploy-go-base:latest",
        "web-deploy-ts-build:latest",
        "web-deploy-go-build:latest",
    ]
    positions = []
    for token in order_tokens:
        pos = prod_fn.find(token)
        if pos < 0:
            fail(f"scripts/lib/base-images.sh build_production_base_images must build {token}")
        positions.append(pos)
    if all(pos >= 0 for pos in positions) and positions != sorted(positions):
        fail("scripts/lib/base-images.sh must build production bases in order: ts-base, go-base, ts-build, go-build")
    if "web-deploy-dev-base" in prod_fn or "Dockerfile.dev-base" in prod_fn or "build_dev_base_image" in prod_fn:
        fail("scripts/lib/base-images.sh build_production_base_images must not build the development base")
dev_fn_match = re.search(r"^build_dev_base_image\(\)\s*\{(.*?)^\}", base_helper, re.M | re.S)
if not dev_fn_match or "web-deploy-dev-base:latest" not in dev_fn_match.group(1):
    fail("scripts/lib/base-images.sh must define build_dev_base_image for web-deploy-dev-base:latest")
toolkit_fn_match = re.search(r"^build_toolkit_base_images\(\)\s*\{(.*?)^\}", base_helper, re.M | re.S)
if not toolkit_fn_match or "build_production_base_images" not in toolkit_fn_match.group(1) or "build_dev_base_image" not in toolkit_fn_match.group(1):
    fail("scripts/lib/base-images.sh build_toolkit_base_images must compose production + development bases")

for rel in (
    "scripts/bootstrap.sh",
    "scripts/setup-host.sh",
):
    text = read_rel(root, rel) or ""
    if "build_toolkit_base_images" not in text:
        fail(f"{rel} must call build_toolkit_base_images")
    if "FORCE_OVERWRITE" not in text or "--force" not in text:
        fail(f"{rel} must support --force base image rebuilds")
k3s_deploy_text = read_rel(root, "scripts/k3s/deploy.sh") or ""
if "build_production_base_images" not in k3s_deploy_text:
    fail("scripts/k3s/deploy.sh must build/preload production base images through build_production_base_images")
if "build_toolkit_base_images" in k3s_deploy_text or "web-deploy-dev-base" in k3s_deploy_text or "Dockerfile.dev-base" in k3s_deploy_text:
    fail("scripts/k3s/deploy.sh must not require/build the development base")
if "FORCE_OVERWRITE" not in k3s_deploy_text:
    fail("scripts/k3s/deploy.sh must rebuild production base images with FORCE_OVERWRITE for digest rollout")

# --- CI image build order and tool pins -------------------------------------
def workflow_job(text, name):
    match = re.search(
        rf"(?ms)^  {re.escape(name)}:\n(.*?)(?=^  [A-Za-z0-9_-]+:\n|\Z)",
        text,
    )
    return match.group(1) if match else ""


ci_text = read_rel(root, ".github/workflows/ci.yml") or ""
images_job = workflow_job(ci_text, "images")
if not images_job:
    fail(".github/workflows/ci.yml must define the images job")
else:
    build_order = [
        "Dockerfile.ts-base",
        "Dockerfile.go-base",
        "Dockerfile.ts-build",
        "Dockerfile.go-build",
        "Dockerfile.dev-base",
        "Dockerfile.ops-tools",
    ]
    positions = []
    for token in build_order:
        pos = images_job.find(token)
        if pos < 0:
            fail(f".github/workflows/ci.yml images job must build {token}")
        positions.append(pos)
    if all(pos >= 0 for pos in positions) and positions != sorted(positions):
        fail(
            ".github/workflows/ci.yml images job must build in order: "
            "ts-base, go-base, ts-build, go-build, dev-base, ops-tools"
        )
    if "--build-arg IMAGE_REGISTRY=local" not in images_job:
        fail(".github/workflows/ci.yml images job must pass IMAGE_REGISTRY=local to toolkit base builds")
    for derived_dockerfile in (
        "Dockerfile.ts-build",
        "Dockerfile.go-build",
        "Dockerfile.dev-base",
        "Dockerfile.ops-tools",
    ):
        matching_lines = [line for line in images_job.splitlines() if derived_dockerfile in line]
        if not any("--build-arg IMAGE_REGISTRY=local" in line for line in matching_lines):
            fail(
                f".github/workflows/ci.yml images job must pass --build-arg IMAGE_REGISTRY=local "
                f"to the {derived_dockerfile} build"
            )
    for tag in (
        "local/web-deploy-ts-base:latest",
        "local/web-deploy-go-base:latest",
        "local/web-deploy-ts-build:latest",
        "local/web-deploy-go-build:latest",
        "local/web-deploy-dev-base:latest",
        "local/web-deploy-ops-tools:latest",
    ):
        if tag not in images_job:
            fail(f".github/workflows/ci.yml images job must build and tag {tag}")

workflow_files = sorted((root / ".github" / "workflows").glob("*.yml"))
staticcheck_versions = set()
for path in workflow_files:
    rel = path.relative_to(root).as_posix()
    text = path.read_text()
    for pattern, reason in (
        (r"get-helm-3", "unpinned Helm get-helm-3 installer fetch"),
        (r"raw\.githubusercontent\.com/[^\s\"']*/main/", "unpinned main-branch script fetch"),
        (r"https?://[^\s\"']*get\.k3s\.io", "unpinned k3s installer fetch in CI"),
        (r"/releases/latest(?:/|\b)", "floating latest release download"),
    ):
        if re.search(pattern, text):
            fail(f"{rel}: {reason}")
    for line in text.splitlines():
        if "curl" in line:
            for url in re.findall(r"https?://[^\s\"'\\]+", line):
                if not re.search(r"(?:v?\d+\.\d+(?:\.\d+)?|\d{4}\.\d)", url):
                    fail(f"{rel}: curl download URL is not explicitly version-pinned: {url}")
    for match in re.finditer(r"go install\s+(\S+)@([^\s]+)", text):
        version = match.group(2)
        if not re.fullmatch(r"v?\d+\.\d+(?:\.\d+)?(?:[-+][A-Za-z0-9.-]+)?", version):
            fail(f"{rel}: go install {match.group(1)}@{version} is not explicitly version-pinned")
        if "staticcheck" in match.group(1):
            staticcheck_versions.add(version)
    for match in re.finditer(r"^\s*YQ_VERSION:\s*['\"]?([^'\"\s#]+)", text, re.M):
        if yq_version and match.group(1) != yq_version:
            fail(
                f"{rel}: workflow YQ_VERSION {match.group(1)!r} must equal yq owner "
                f"docker/Dockerfile.dev-base YQ_VERSION {yq_version!r}"
            )
    for match in re.finditer(r"mikefarah/yq/releases/download/v([^/\"'\s]+)/", text):
        if yq_version and match.group(1) != yq_version:
            fail(
                f"{rel}: yq download v{match.group(1)} must equal yq owner "
                f"docker/Dockerfile.dev-base YQ_VERSION {yq_version!r}"
            )
    for match in re.finditer(r"^\s*HELM_VERSION:\s*['\"]?([^'\"\s#]+)", text, re.M):
        if helm_version and match.group(1) != helm_version:
            fail(
                f"{rel}: workflow HELM_VERSION {match.group(1)!r} must equal Helm owner "
                f"docker/Dockerfile.dev-base HELM_VERSION {helm_version!r}"
            )
    for match in re.finditer(r"get\.helm\.sh/helm-v([^/\"'\s-]+)-", text):
        if helm_version and match.group(1) != helm_version:
            fail(
                f"{rel}: Helm download v{match.group(1)} must equal Helm owner "
                f"docker/Dockerfile.dev-base HELM_VERSION {helm_version!r}"
            )
    for match in re.finditer(r"download\.docker\.com/linux/static/stable/[^/]+/docker-([^/\"'\s]+)\.tgz", text):
        if dev_pins["DOCKER_CLI_VERSION"] and match.group(1) != dev_pins["DOCKER_CLI_VERSION"]:
            fail(
                f"{rel}: Docker CLI download {match.group(1)!r} must equal owner "
                f"docker/Dockerfile.dev-base DOCKER_CLI_VERSION {dev_pins['DOCKER_CLI_VERSION']!r}"
            )
    for match in re.finditer(r"docker/compose/releases/download/v([^/\"'\s]+)/", text):
        if dev_pins["DOCKER_COMPOSE_VERSION"] and match.group(1) != dev_pins["DOCKER_COMPOSE_VERSION"]:
            fail(
                f"{rel}: Docker Compose download v{match.group(1)} must equal owner "
                f"docker/Dockerfile.dev-base DOCKER_COMPOSE_VERSION {dev_pins['DOCKER_COMPOSE_VERSION']!r}"
            )
    workflow_go_versions = [
        match.group(1)
        for match in re.finditer(
            r"^\s*GO_VERSION:\s*['\"]?([^'\"\s#]+)", text, re.M
        )
    ]
    for value in workflow_go_versions:
        if go_version and value != go_version:
            fail(
                f"{rel}: workflow GO_VERSION {value!r} must equal Go toolchain owner GO_VERSION {go_version!r}"
            )
    for match in re.finditer(r"^\s*go-version:\s*['\"]?([^'\"\s]+)", text, re.M):
        value = match.group(1)
        if value.startswith("${{"):
            if "env.GO_VERSION" in value and not workflow_go_versions:
                fail(f"{rel}: setup-go references env.GO_VERSION without a workflow GO_VERSION owner")
            continue
        if go_version and value != go_version:
            fail(
                f"{rel}: setup-go go-version {value!r} must equal Go toolchain owner GO_VERSION {go_version!r}"
            )
if len(staticcheck_versions) > 1:
    fail(f".github/workflows: staticcheck has multiple pinned versions: {sorted(staticcheck_versions)}")

# --- Optional reference parent derived declarations -------------------------
if parent_root is not None:
    nvmrc_path = parent_root / ".nvmrc"
    if not nvmrc_path.is_file():
        fail("parent: missing .nvmrc")
    else:
        nvmrc = nvmrc_path.read_text().strip()
        if node_version and nvmrc != node_version:
            fail(f"parent: .nvmrc {nvmrc!r} must equal toolkit NODE_VERSION {node_version!r}")
    pkg_path = parent_root / "package.json"
    if not pkg_path.is_file():
        fail("parent: missing package.json")
    else:
        try:
            pkg = json.loads(pkg_path.read_text())
        except Exception as exc:  # noqa: BLE001
            fail(f"parent: package.json is not valid JSON: {exc}")
            pkg = {}
        engines_node = (pkg.get("engines") or {}).get("node")
        if node_version:
            major = node_version.split(".")[0]
            expected_engine = f">={major}.0.0 <{int(major) + 1}.0.0"
            if engines_node != expected_engine:
                fail(
                    f"parent: package.json engines.node {engines_node!r} must be {expected_engine!r} "
                    f"for toolkit NODE_VERSION {node_version!r}"
                )
    go_mod_path = parent_root / "server" / "go.mod"
    if not go_mod_path.is_file():
        fail("parent: missing server/go.mod")
    else:
        go_mod_match = re.search(r"^go\s+(\d+\.\d+\.\d+)\s*$", go_mod_path.read_text(), re.M)
        if not go_mod_match:
            fail("parent: server/go.mod must pin a full go X.Y.Z version")
        elif go_version and go_mod_match.group(1) != go_version:
            fail(
                f"parent: server/go.mod Go {go_mod_match.group(1)} must equal toolkit GO_VERSION {go_version}"
            )
    parent_workflow_path = parent_root / ".github" / "workflows" / "ci.yml"
    if not parent_workflow_path.is_file():
        fail("parent: missing .github/workflows/ci.yml")
    else:
        parent_ci = parent_workflow_path.read_text()
        parent_build_order = [
            "Dockerfile.ts-base",
            "Dockerfile.go-base",
            "Dockerfile.ts-build",
            "Dockerfile.go-build",
            "Dockerfile.dev-base",
        ]
        if any(token in parent_ci for token in parent_build_order):
            positions = [parent_ci.find(token) for token in parent_build_order]
            if any(pos < 0 for pos in positions) or positions != sorted(positions):
                fail(
                    "parent: CI base image build order must be ts-base, go-base, ts-build, go-build, dev-base"
                )
        for match in re.finditer(r"^\s*node-version:\s*['\"]?([^'\"\s]+)", parent_ci, re.M):
            value = match.group(1)
            if value.startswith("${{"):
                continue
            if node_version and value != node_version:
                fail(
                    f"parent: CI setup-node node-version {value!r} must equal toolkit NODE_VERSION {node_version!r}"
                )
        for match in re.finditer(r"^\s*node-version-file:\s*['\"]?([^'\"\s]+)", parent_ci, re.M):
            if match.group(1) != ".nvmrc":
                fail(f"parent: CI setup-node node-version-file must be .nvmrc, got {match.group(1)!r}")
        for match in re.finditer(r"^\s*go-version:\s*['\"]?([^'\"\s]+)", parent_ci, re.M):
            value = match.group(1)
            if value.startswith("${{"):
                continue
            if go_version and value != go_version:
                fail(f"parent: CI setup-go go-version {value!r} must equal toolkit GO_VERSION {go_version!r}")
        for match in re.finditer(r"^\s*go-version-file:\s*['\"]?([^'\"\s]+)", parent_ci, re.M):
            if match.group(1) != "server/go.mod":
                fail(f"parent: CI setup-go go-version-file must be server/go.mod, got {match.group(1)!r}")
        for match in re.finditer(r"^\s*YQ_VERSION:\s*['\"]?([^'\"\s#]+)", parent_ci, re.M):
            if yq_version and match.group(1) != yq_version:
                fail(
                    f"parent: CI YQ_VERSION {match.group(1)!r} must equal yq owner "
                    f"docker/Dockerfile.dev-base YQ_VERSION {yq_version!r}"
                )
        for match in re.finditer(r"mikefarah/yq/releases/download/v([^/\"'\s]+)/", parent_ci):
            if yq_version and match.group(1) != yq_version:
                fail(
                    f"parent: CI yq download v{match.group(1)} must equal yq owner "
                    f"docker/Dockerfile.dev-base YQ_VERSION {yq_version!r}"
                )
        for match in re.finditer(r"^\s*HELM_VERSION:\s*['\"]?([^'\"\s#]+)", parent_ci, re.M):
            if helm_version and match.group(1) != helm_version:
                fail(
                    f"parent: CI HELM_VERSION {match.group(1)!r} must equal Helm owner "
                    f"docker/Dockerfile.dev-base HELM_VERSION {helm_version!r}"
                )
        for match in re.finditer(r"get\.helm\.sh/helm-v([^/\"'\s-]+)-", parent_ci):
            if helm_version and match.group(1) != helm_version:
                fail(
                    f"parent: CI Helm download v{match.group(1)} must equal Helm owner "
                    f"docker/Dockerfile.dev-base HELM_VERSION {helm_version!r}"
                )
        check_refs("parent .github/workflows/ci.yml", parent_ci)
    parent_env_example = parent_root / ".env.example"
    if parent_env_example.is_file():
        parent_env = parent_env_example.read_text()
    dockerfile_path = parent_root / "Dockerfile"
    if dockerfile_path.is_symlink():
        target = dockerfile_path.resolve()
        if not target.is_file():
            fail(f"parent: Dockerfile symlink target missing: {dockerfile_path.readlink()}")
        elif target.parent.name == "templates":
            template_text = target.read_text()
    elif dockerfile_path.is_file():
        parent_df = dockerfile_path.read_text()

# --- Optional agent-dev-env / remote-dev lineage ----------------------------
if agent_root is not None:
    dev_dockerfile_path = agent_root / ".devcontainer" / "base" / "Dockerfile"
    if not dev_dockerfile_path.is_file():
        fail("agent-dev-env: missing .devcontainer/base/Dockerfile")
    else:
        dev_agent = dev_dockerfile_path.read_text()
        dev_agent_args = arg_defaults(dev_agent)
        if dev_agent_args.get("AGENT_DEV_BASE_IMAGE") != "web-deploy-dev-base:latest":
            fail("agent-dev-env: .devcontainer/base/Dockerfile must default AGENT_DEV_BASE_IMAGE=web-deploy-dev-base:latest")
        if "FROM ${IMAGE_REGISTRY}/${AGENT_DEV_BASE_IMAGE}" not in dev_agent:
            fail("agent-dev-env: .devcontainer/base/Dockerfile must inherit ${IMAGE_REGISTRY}/${AGENT_DEV_BASE_IMAGE}")
        for forbidden in (
            "GO_VERSION",
            "golang:",
            "NODE_VERSION",
            "YQ_VERSION",
            "HELM_VERSION",
            "DOCKER_CLI_VERSION",
            "DOCKER_COMPOSE_VERSION",
            "mikefarah/yq",
            "get.helm.sh",
            "download.docker.com",
        ):
            if forbidden in dev_agent:
                fail(
                    f"agent-dev-env: .devcontainer/base/Dockerfile must not declare {forbidden} "
                    "(inherits toolkit base toolchains and pins)"
                )
        if re.search(r"\bnode:\d", dev_agent):
            fail("agent-dev-env: .devcontainer/base/Dockerfile must not declare a Node literal")
    remote_dockerfile_path = agent_root / "remote-dev" / "Dockerfile"
    if not remote_dockerfile_path.is_file():
        fail("agent-dev-env: missing remote-dev/Dockerfile")
    else:
        remote_df = remote_dockerfile_path.read_text()
        remote_args = arg_defaults(remote_df)
        if remote_args.get("GO_BUILD_IMAGE") != "web-deploy-go-build:latest":
            fail("agent-dev-env: remote-dev/Dockerfile must default GO_BUILD_IMAGE=web-deploy-go-build:latest")
        if not re.search(r"^FROM\s+\$\{IMAGE_REGISTRY\}/\$\{GO_BUILD_IMAGE\}\s+AS\s+\w+", remote_df, re.M):
            fail("agent-dev-env: remote-dev/Dockerfile build stage must use ${IMAGE_REGISTRY}/${GO_BUILD_IMAGE}")
        for forbidden in ("GO_VERSION", "golang:", "NODE_VERSION"):
            if forbidden in remote_df:
                fail(f"agent-dev-env: remote-dev/Dockerfile must not declare {forbidden}")
        if not re.search(r"^FROM\s+\$\{REMOTE_DEV_BASE_IMAGE[^\s]*\}\s+AS\s+runtime", remote_df, re.M):
            fail("agent-dev-env: remote-dev/Dockerfile runtime stage must inherit the agent image")
        check_developer_go_build_stage("agent-dev-env/remote-dev/Dockerfile", remote_df, "build")
    remote_compose_path = agent_root / "remote-dev" / "docker-compose.yml"
    if remote_compose_path.is_file():
        remote_compose = remote_compose_path.read_text()
        check_refs("agent-dev-env/remote-dev/docker-compose.yml", remote_compose)

if failures:
    for message in failures:
        print(f"image-lineage: {message}", file=sys.stderr)
    sys.exit(1)
print("image-lineage check passed")
PY
