#!/usr/bin/env bash
#
# Self-tests for scripts/check-deploy-parity.sh with injectable docker/helm/yq
# stubs. Starts from a passing fixture, then mutates one contract at a time
# and requires each mutated tree to fail closed.
#
set -euo pipefail

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd -- "${SCRIPT_DIR}/../.." && pwd)"

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

fail_test() {
    printf 'FAIL: %s\n' "$*" >&2
    exit 1
}

make_tree() {
    local dest="$1"
    mkdir -p "$dest/scripts" "$dest/deploy" "$dest/docker" "$dest/templates" \
        "$dest/services/auth-server/cmd/server" "$dest/fixtures"
    cp -a "$ROOT/scripts/." "$dest/scripts/"
    rm -rf "$dest/scripts/tests"
    mkdir -p "$dest/scripts/tests"
    cp -a "$ROOT/deploy/." "$dest/deploy/"
    cp -a "$ROOT/docker/." "$dest/docker/"
    if [[ -d "$ROOT/templates" ]]; then cp -a "$ROOT/templates/." "$dest/templates/"; fi
    cp "$ROOT/services/auth-server/cmd/server/keys.go" "$dest/services/auth-server/cmd/server/keys.go"
    cp "$ROOT/scripts/tests/fixtures/parity-compose.json" "$dest/fixtures/compose.json"
    cp "$ROOT/scripts/tests/fixtures/parity-platform.json" "$dest/fixtures/platform.json"
    cp "$ROOT/scripts/tests/fixtures/parity-app.json" "$dest/fixtures/app.json"
    cp "$ROOT/scripts/tests/fixtures/Caddyfile.app" "$dest/Caddyfile.app"

    mkdir -p "$dest/bin"
    cat >"$dest/bin/docker" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
if [[ " $* " == *" config "* ]]; then
    cat "${PARITY_FIXTURE_DIR:?}/compose.json"
    exit 0
fi
printf 'unexpected docker invocation: %s\n' "$*" >&2
exit 2
STUB
    cat >"$dest/bin/helm" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
if [[ "${1:-}" == "lint" ]]; then
    exit 0
fi
if [[ "${1:-}" == "template" ]]; then
    release="${2:-}"
    if [[ "$release" == "platform" ]]; then
        printf 'PARITY_PLATFORM_DOC\n'
    else
        printf 'PARITY_APP_DOC\n'
    fi
    exit 0
fi
printf 'unexpected helm invocation: %s\n' "$*" >&2
exit 2
STUB
    cat >"$dest/bin/yq" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
for arg in "$@"; do last="$arg"; done
if [[ "$*" == *".composition.services"* ]]; then
    awk '
        /^composition:/ { in_sec=1; next }
        in_sec && /^[^[:space:]]/ { in_sec=0 }
        in_sec && /^  services:/ {
            line=$0
            sub(/^  services:[[:space:]]*\[/, "", line)
            sub(/\].*$/, "", line)
            n=split(line, parts, ",")
            for (i=1; i<=n; i++) {
                v=parts[i]; gsub(/^[[:space:]]+|[[:space:]]+$/, "", v)
                gsub(/^["'"'"']|["'"'"']$/, "", v)
                if (v != "") print v
            }
        }
    ' "$last"
    exit 0
fi
if grep -Fq 'PARITY_PLATFORM_DOC' "$last"; then
    cat "${PARITY_FIXTURE_DIR:?}/platform.json"
elif grep -Fq 'PARITY_APP_DOC' "$last"; then
    cat "${PARITY_FIXTURE_DIR:?}/app.json"
else
    printf 'unexpected yq input %s\n' "$last" >&2
    exit 2
fi
STUB
    chmod +x "$dest/bin/docker" "$dest/bin/helm" "$dest/bin/yq"
}

run_parity() {
    local tree="$1"
    PATH="${tree}/bin:${PATH}" \
    PARITY_ROOT="$tree" \
    PARITY_PROJECT_DIR="$tree" \
    PARITY_CADDYFILE_APP="${tree}/Caddyfile.app" \
    PARITY_FIXTURE_DIR="${tree}/fixtures" \
    bash "${tree}/scripts/check-deploy-parity.sh"
}

make_tree "$tmp/base"
run_parity "$tmp/base" >/dev/null || fail_test "baseline parity check failed"
printf 'parity baseline passed\n'

# Mutation harness. Each mutation must fail with the intended parity reason,
# not a generic setup/runtime failure.
mutation_index=0
expect_failure() {
    local label="$1" expected="$2" mutate_fn="$3" dir stderr_file
    mutation_index=$((mutation_index + 1))
    dir="$tmp/mut-${mutation_index}"
    cp -a "$tmp/base" "$dir"
    "$mutate_fn" "$dir"
    stderr_file="$dir/parity.stderr"
    if PATH="${dir}/bin:${PATH}" \
        PARITY_ROOT="$dir" PARITY_PROJECT_DIR="$dir" \
        PARITY_CADDYFILE_APP="${dir}/Caddyfile.app" \
        PARITY_FIXTURE_DIR="${dir}/fixtures" \
        bash "${dir}/scripts/check-deploy-parity.sh" >/dev/null 2>"$stderr_file"; then
        fail_test "mutation '${label}' unexpectedly passed parity check"
    fi
    if ! grep -Eq -- "$expected" "$stderr_file"; then
        printf 'parity stderr for mutation %s:\n' "$label" >&2
        cat "$stderr_file" >&2
        fail_test "mutation '${label}' failed for an unexpected reason; expected /${expected}/"
    fi
    printf 'mutation rejected: %s\n' "$label"
}

py_mutate() {
    local dir="$1" script="$2"
    python3 - "$dir" <<PY
import json, re, sys
from pathlib import Path
root = Path(sys.argv[1])
def load(name):
    return json.loads((root/"fixtures"/name).read_text())
def save(name, data):
    (root/"fixtures"/name).write_text(json.dumps(data))
$script
PY
}

m_corrupt_caddy() { printf '\n# corrupted parity byte\n' >>"$1/deploy/compose/Caddyfile"; }
m_caddy_mode() {
    py_mutate "$1" '
data=load("app.json")
for d in data:
    if d.get("kind")=="Deployment" and d["metadata"]["name"]=="caddy":
        for v in d["spec"]["template"]["spec"]["volumes"]:
            if v["name"]=="caddyfile":
                v["configMap"]["defaultMode"]=0o644
save("app.json",data)'
}
m_caddy_missing_app_mount() {
    py_mutate "$1" '
data=load("app.json")
for d in data:
    if d.get("kind")=="Deployment" and d["metadata"]["name"]=="caddy":
        c=d["spec"]["template"]["spec"]["containers"][0]
        c["volumeMounts"]=[m for m in c["volumeMounts"] if m["mountPath"]!="/etc/caddy/Caddyfile.app"]
save("app.json",data)'
}
m_deployment_mode_env() {
    py_mutate "$1" '
data=load("compose.json")
data["services"]["auth"]["environment"]["DEPLOYMENT_MODE"]="k3s"
save("compose.json",data)'
}
m_duplicate_initdb() {
    mkdir -p "$1/docker/dup"
    cp "$1/docker/initdb/01-provision.sh" "$1/docker/dup/01-provision.sh"
}
m_liveness_healthz() {
    py_mutate "$1" '
data=load("platform.json")
data[0]["spec"]["template"]["spec"]["containers"][0]["livenessProbe"]={"httpGet":{"path":"/healthz","port":"http"}}
save("platform.json",data)'
}
m_port_mismatch() {
    py_mutate "$1" '
data=load("platform.json")
data[0]["spec"]["template"]["spec"]["containers"][0]["env"].append({"name":"AUTH_PORT","value":"9999"})
save("platform.json",data)'
}
m_composition_mismatch() {
    sed -i 's/services: \[auth, media, message, speech\]/services: [auth, media, message]/' "$1/deploy/k3s/values/starter-values.yaml"
}
m_sqlite_token() {
    printf '\n# sqlite3 legacy probe\n' >>"$1/scripts/deploy.sh"
}
m_grace_below_budget() {
    py_mutate "$1" '
data=load("platform.json")
for d in data:
    if d.get("kind")=="Deployment" and d["metadata"]["name"]=="media":
        d["spec"]["template"]["spec"]["terminationGracePeriodSeconds"]=60
save("platform.json",data)'
}
m_speech_pdb_blocks_drain() {
    py_mutate "$1" '
data=load("platform.json")
for d in data:
    if d.get("kind")=="PodDisruptionBudget" and d["metadata"]["name"]=="speech":
        d["spec"]["minAvailable"]=2
save("platform.json",data)'
}
m_connection_budget_overflow() {
    sed -i 's/K3S_PG_MAX_CONNECTIONS:-400/K3S_PG_MAX_CONNECTIONS:-100/' "$1/scripts/k3s-deploy.sh"
}
m_missing_image_digest() {
    py_mutate "$1" '
data=load("platform.json")
for d in data:
    if d.get("kind")=="Deployment" and d["metadata"]["name"]=="auth":
        d["spec"]["template"]["spec"]["containers"][0]["image"]="registry.local/web-deploy/auth"
save("platform.json",data)'
}
m_removed_speech() {
    py_mutate "$1" '
for name in ("platform.json","app.json"):
    data=load(name)
    out=[]
    for d in data:
        meta=d.get("metadata",{}).get("name")
        if name=="platform.json" and meta=="speech":
            continue
        if name=="app.json" and d.get("kind")=="ConfigMap" and meta=="caddy-services":
            d.setdefault("data",{}).pop("speech.caddy",None)
        out.append(d)
    save(name,out)'
}
m_writer_quiesce() {
    printf '\n# scale deployment media --replicas=0\n' >>"$1/scripts/k3s-backup.sh"
}
m_registry_no_readonly() {
    sed -i 's/^k3s_registry_readonly_enter .*/# removed read-only entry/' "$1/scripts/k3s-backup.sh"
}
m_unallowlisted_env() {
    py_mutate "$1" '
data=load("platform.json")
data[0]["spec"]["template"]["spec"]["containers"][0]["env"].append({"name":"KUBE_MODE","value":"1"})
save("platform.json",data)'
}

expect_failure "one corrupted Caddy byte" "rendered caddy-config Caddyfile bytes differ" m_corrupt_caddy
expect_failure "wrong Caddy ConfigMap mode/file" "caddy volume caddyfile defaultMode .* expected 0444" m_caddy_mode
expect_failure "missing Caddyfile.app mount" "caddy Deployment missing mount /etc/caddy/Caddyfile.app" m_caddy_missing_app_mount
expect_failure "injected deployment-mode env" "DEPLOYMENT_MODE" m_deployment_mode_env
expect_failure "duplicate init SQL" "duplicate init SQL copy: docker/dup/01-provision.sh" m_duplicate_initdb
expect_failure "liveness changed to /healthz" "auth liveness probe must be TCP" m_liveness_healthz
expect_failure "service DNS/port mismatch" "auth Helm AUTH_PORT=.* expected 8082" m_port_mismatch
expect_failure "composition selected-set mismatch" "composition selected-set mismatch" m_composition_mismatch
expect_failure "old layout/SQLite token" "SQLite CLI/token token found in scripts/deploy.sh" m_sqlite_token
expect_failure "grace below budget" "media Helm terminationGracePeriodSeconds 60 below Compose stop_grace_period" m_grace_below_budget
expect_failure "speech PDB blocks drain" "speech PDB minAvailable=2 blocks drain" m_speech_pdb_blocks_drain
expect_failure "connection budget overflow" "connection budget overflow: K3s max_connections" m_connection_budget_overflow
expect_failure "missing image digest" "Deployment/auth image is not a real digest reference" m_missing_image_digest
expect_failure "removed speech service" "composition selected-set mismatch|Caddy route snippet set mismatch" m_removed_speech
expect_failure "writer-quiesce reintroduced in backup" "k3s-backup.sh must not scale writers to zero" m_writer_quiesce
expect_failure "registry archive without read-only mode" "k3s-backup.sh missing registry read-only maintenance step" m_registry_no_readonly
expect_failure "unallowlisted env-key exception" "unallowlisted Helm env-key exception: .*KUBE_MODE" m_unallowlisted_env

printf 'parity tests passed\n'
