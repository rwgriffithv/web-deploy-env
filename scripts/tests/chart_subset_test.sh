#!/usr/bin/env bash
#
# Exercise the framework-subset and core-only K3s values fixtures with real
# Helm renders. Verifies selected workloads/routes only, bootstrap-owned PV vs
# namespaced PVC ownership, pod hardening, resource limits, and PDB replica
# derivation.
#
set -euo pipefail

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd -- "${SCRIPT_DIR}/../.." && pwd)"
strict_tools="${PARITY_REQUIRE_TOOLS:-0}"

fail_test() {
    printf 'FAIL: %s\n' "$*" >&2
    exit 1
}
skip_or_fail() {
    if [[ "$strict_tools" == "1" ]]; then
        fail_test "required chart test tooling unavailable: $*"
    fi
    printf 'SKIP: %s; K3s chart subset render not run locally.\n' "$*"
    exit 0
}
for tool in helm yq python3; do
    command -v "$tool" >/dev/null 2>&1 || skip_or_fail "$tool unavailable"
done

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
starter="${ROOT}/deploy/k3s/values/starter-values.yaml"
subset="${ROOT}/deploy/k3s/values/framework-subset-example.yaml"
core="${ROOT}/deploy/k3s/values/core-only-example.yaml"
caddyfile="${ROOT}/deploy/compose/Caddyfile"
app_config="${ROOT}/scripts/tests/fixtures/Caddyfile.app"
origin="https://subset.example.invalid"

helm lint "${ROOT}/deploy/k3s/charts/platform" -f "$starter" -f "$subset" \
    --set "publicOrigin=${origin}" --set media.pvName=media-pv-subset >/dev/null ||
    fail_test "platform chart lint failed for the subset fixture"
helm template platform "${ROOT}/deploy/k3s/charts/platform" -f "$starter" -f "$subset" \
    --set "publicOrigin=${origin}" --set media.pvName=media-pv-subset >"${tmp}/platform.yaml" ||
    fail_test "platform chart render failed for the subset fixture"
yq -o=json ea '[.]' "${tmp}/platform.yaml" >"${tmp}/platform.json" ||
    fail_test "unable to convert subset platform render to JSON"

app_args=(
    "${ROOT}/deploy/k3s/charts/app"
    -f "$starter" -f "$subset"
    --set "publicOrigin=${origin}"
    --set-file "caddy.caddyfile=${caddyfile}"
    --set-file "caddy.appConfig=${app_config}"
    --set-file "caddy.snippets.auth=${ROOT}/deploy/compose/caddy/services/auth.caddy"
    --set-file "caddy.snippets.media=${ROOT}/deploy/compose/caddy/services/media.caddy"
)
helm lint "${app_args[@]}" >/dev/null ||
    fail_test "app chart lint failed for the subset fixture"
helm template app "${app_args[@]}" >"${tmp}/app.yaml" ||
    fail_test "app chart render failed for the subset fixture"
yq -o=json ea '[.]' "${tmp}/app.yaml" >"${tmp}/app.json" ||
    fail_test "unable to convert subset app render to JSON"

helm lint "${ROOT}/deploy/k3s/charts/platform" -f "$core" \
    --set "publicOrigin=${origin}" >/dev/null ||
    fail_test "platform chart lint failed for the core-only fixture"
helm template platform "${ROOT}/deploy/k3s/charts/platform" -f "$core" \
    --set "publicOrigin=${origin}" >"${tmp}/core-platform.yaml" ||
    fail_test "platform chart render failed for the core-only fixture"
yq -o=json ea '[.]' "${tmp}/core-platform.yaml" >"${tmp}/core-platform.json" ||
    fail_test "unable to convert core-only platform render to JSON"

core_app_args=(
    "${ROOT}/deploy/k3s/charts/app"
    -f "$core"
    --set "publicOrigin=${origin}"
    --set-file "caddy.caddyfile=${caddyfile}"
    --set-file "caddy.appConfig=${app_config}"
    --set-file "caddy.snippets.auth=${ROOT}/deploy/compose/caddy/services/auth.caddy"
)
helm lint "${core_app_args[@]}" >/dev/null ||
    fail_test "app chart lint failed for the core-only fixture"
helm template app "${core_app_args[@]}" >"${tmp}/core-app.yaml" ||
    fail_test "app chart render failed for the core-only fixture"
yq -o=json ea '[.]' "${tmp}/core-app.yaml" >"${tmp}/core-app.json" ||
    fail_test "unable to convert core-only app render to JSON"

python3 - "${tmp}/platform.json" "${tmp}/app.json" "${tmp}/core-platform.json" "${tmp}/core-app.json" \
    "$caddyfile" "$app_config" <<'PY'
import json
import sys
from pathlib import Path

platform_path, app_path, core_platform_path, core_app_path, caddyfile_path, app_config_path = sys.argv[1:]
platform = json.loads(Path(platform_path).read_text())
app = json.loads(Path(app_path).read_text())
core_platform = json.loads(Path(core_platform_path).read_text())
core_app = json.loads(Path(core_app_path).read_text())


def docs(data):
    out = []

    def add(item):
        if isinstance(item, list):
            for element in item:
                add(element)
        elif isinstance(item, dict):
            if "kind" in item:
                out.append(item)
            elif isinstance(item.get("items"), list):
                add(item["items"])

    add(data)
    return out


def by_kind(items, kind):
    return [item for item in items if item.get("kind") == kind]


def fail(message):
    print(f"chart subset: FAIL: {message}", file=sys.stderr)
    sys.exit(1)


platform_docs = docs(platform)
app_docs = docs(app)

platform_deployments = sorted(d["metadata"]["name"] for d in by_kind(platform_docs, "Deployment"))
if platform_deployments != ["auth", "media"]:
    fail(f"subset platform Deployments must be [auth, media], got {platform_deployments}")
services = sorted(d["metadata"]["name"] for d in by_kind(platform_docs, "Service"))
if services != ["auth", "media"]:
    fail(f"subset platform Services must be [auth, media], got {services}")
pdbs = sorted(d["metadata"]["name"] for d in by_kind(platform_docs, "PodDisruptionBudget"))
if pdbs != ["auth", "media"]:
    fail(f"subset platform PodDisruptionBudgets must be [auth, media], got {pdbs}")
config = next((d for d in by_kind(platform_docs, "ConfigMap") if d["metadata"]["name"] == "platform-runtime"), None)
data = (config or {}).get("data") or {}
if data.get("composition.services") != "auth,media":
    fail(f"subset platform-runtime composition.services mismatch: {data}")
if data.get("database.listenerConnections") != "2":
    fail(f"subset platform-runtime listener count mismatch: {data}")
if data.get("media.mountPath") != "/var/lib/media":
    fail(f"subset platform-runtime media.mountPath mismatch: {data}")

# Cluster-scoped PVs are bootstrap-owned; the chart renders only the
# namespaced consumer PVC referencing the derived PV name.
if by_kind(platform_docs, "PersistentVolume"):
    fail("platform chart must not render cluster-scoped PersistentVolumes")
pvcs = by_kind(platform_docs, "PersistentVolumeClaim")
if len(pvcs) != 1:
    fail(f"media subset must render one PVC, got {len(pvcs)}")
pvc = pvcs[0]
if pvc["metadata"]["name"] != "media-shared":
    fail(f"subset PVC must be media-shared, got {pvc['metadata'].get('name')}")
if (pvc.get("spec") or {}).get("volumeName") != "media-pv-subset":
    fail(f"media PVC must reference derived PV media-pv-subset: {(pvc.get('spec') or {}).get('volumeName')}")
if (pvc.get("spec") or {}).get("accessModes") != ["ReadWriteMany"]:
    fail(f"media PVC accessModes mismatch: {(pvc.get('spec') or {}).get('accessModes')}")
if (pvc.get("metadata") or {}).get("annotations", {}).get("helm.sh/resource-policy") != "keep":
    fail("media PVC must carry helm.sh/resource-policy keep")

for dep in by_kind(platform_docs, "Deployment"):
    name = dep["metadata"]["name"]
    spec = dep.get("spec") or {}
    if spec.get("replicas") != 2:
        fail(f"{name} default replicas expected 2, got {spec.get('replicas')}")
    pod = (spec.get("template") or {}).get("spec") or {}
    if pod.get("automountServiceAccountToken") is not False:
        fail(f"{name} must disable automountServiceAccountToken")
    pod_security = pod.get("securityContext") or {}
    if not pod_security.get("runAsNonRoot") or (pod_security.get("seccompProfile") or {}).get("type") != "RuntimeDefault":
        fail(f"{name} pod securityContext must be non-root with RuntimeDefault seccomp")
    containers = pod.get("containers") or []
    if not containers:
        fail(f"{name} has no containers")
    for container in containers:
        security = container.get("securityContext") or {}
        if security.get("allowPrivilegeEscalation") is not False:
            fail(f"{name} container must disallow privilege escalation")
        if security.get("readOnlyRootFilesystem") is not True:
            fail(f"{name} container must use a read-only root filesystem")
        if (security.get("capabilities") or {}).get("drop") != ["ALL"]:
            fail(f"{name} container must drop ALL capabilities")
        resources = container.get("resources") or {}
        if not (resources.get("requests") and resources.get("limits")):
            fail(f"{name} container must declare resource requests and limits")
        image = str(container.get("image", ""))
        if "/default/" not in image:
            fail(f"{name} image must use the release namespace segment: {image}")
    resources = dep["spec"]["template"]["spec"].get("resources")
    if resources is not None:
        fail(f"{name} must not set pod-level resources; use container resources")

for service in by_kind(platform_docs, "Service") + by_kind(app_docs, "Service"):
    if (service.get("spec") or {}).get("type", "ClusterIP") != "ClusterIP":
        fail(f"Service/{service['metadata']['name']} must stay ClusterIP")

app_deployments = sorted(d["metadata"]["name"] for d in by_kind(app_docs, "Deployment"))
if app_deployments != ["app", "caddy", "tunnel"]:
    fail(f"app chart Deployments mismatch: {app_deployments}")
if not any(d["metadata"]["name"] == "app-seed" for d in by_kind(app_docs, "Job")):
    fail("app chart missing app-seed Job")
caddy_services = next((d for d in by_kind(app_docs, "ConfigMap") if d["metadata"]["name"] == "caddy-services"), None)
if caddy_services is None:
    fail("app chart missing caddy-services ConfigMap")
if sorted((caddy_services.get("data") or {}).keys()) != ["auth.caddy", "media.caddy"]:
    fail(f"subset caddy-services keys mismatch: {sorted((caddy_services.get('data') or {}).keys())}")
for name, source in (("caddy-config", caddyfile_path), ("caddy-app-config", app_config_path)):
    cm = next((d for d in by_kind(app_docs, "ConfigMap") if d["metadata"]["name"] == name), None)
    expected = Path(source).read_text()
    if cm is None or expected not in ((cm.get("data") or {}).values()):
        fail(f"{name} ConfigMap does not contain the expected source bytes")

# Core-only fixture: auth is always rendered; no optional workload, route,
# PVC, media mount, or inactive optional env key appears.
core_platform_docs = docs(core_platform)
core_app_docs = docs(core_app)
if sorted(d["metadata"]["name"] for d in by_kind(core_platform_docs, "Deployment")) != ["auth"]:
    fail("core-only platform must render only the core auth Deployment")
if by_kind(core_platform_docs, "PersistentVolumeClaim"):
    fail("core-only selection must not render a media PVC")
core_config = next((d for d in by_kind(core_platform_docs, "ConfigMap") if d["metadata"]["name"] == "platform-runtime"), None)
core_data = (core_config or {}).get("data") or {}
if core_data.get("composition.services") != "auth":
    fail(f"core-only composition.services mismatch: {core_data}")
if "media.mountPath" in core_data:
    fail(f"core-only platform-runtime must not include inert media fields: {core_data}")
if sorted(d["metadata"]["name"] for d in by_kind(core_app_docs, "Deployment")) != ["app", "caddy", "tunnel"]:
    fail("core-only app chart must still render core Deployments")
core_caddy_services = next((d for d in by_kind(core_app_docs, "ConfigMap") if d["metadata"]["name"] == "caddy-services"), None)
if sorted(((core_caddy_services or {}).get("data") or {}).keys()) != ["auth.caddy"]:
    fail("core-only caddy-services must contain only auth.caddy")
PY

printf 'K3s chart subset tests passed\n'
