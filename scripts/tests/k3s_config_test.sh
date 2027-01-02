#!/usr/bin/env bash
#
# K3s values/config parser, strict-subset, selection, topology, image, and
# lightweight lifecycle declaration tests. Values parsing requires the
# mandatory host/CI yq tool; when yq is unavailable locally the test asserts
# the named mandatory-parser failure and skips the parser corpus.
#
set -euo pipefail

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd -- "${SCRIPT_DIR}/../.." && pwd)"

# shellcheck source=../lib/logging.sh
# shellcheck disable=SC1091
source "${ROOT}/scripts/lib/logging.sh"
# shellcheck source=../lib/k3s-config.sh
# shellcheck disable=SC1091
source "${ROOT}/scripts/lib/k3s-config.sh"

tmp_dir="$(mktemp -d)"
trap 'rm -rf "$tmp_dir"' EXIT

fail_test() {
    printf 'FAIL: %s\n' "$*" >&2
    exit 1
}

assert_eq() {
    local actual="$1" expected="$2" label="$3"
    [[ "$actual" == "$expected" ]] || fail_test "${label}: got '${actual}', expected '${expected}'"
}

assert_fails() {
    local label="$1" pattern="$2" output status
    shift 2
    set +e
    output="$("$@" 2>&1)"
    status=$?
    set -e
    (( status != 0 )) || fail_test "${label}: expected failure"
    grep -Fq -- "$pattern" <<<"$output" ||
        fail_test "${label}: expected '${pattern}' in output: ${output}"
}

values="${tmp_dir}/starter-values.yaml"
subset="${tmp_dir}/subset-values.yaml"
core="${tmp_dir}/core-values.yaml"
cp "${ROOT}/deploy/k3s/values/starter-values.yaml" "$values"
cp "${ROOT}/deploy/k3s/values/framework-subset-example.yaml" "$subset"
cp "${ROOT}/deploy/k3s/values/core-only-example.yaml" "$core"

if ! command -v yq >/dev/null 2>&1; then
    assert_fails "mandatory yq parser" "yq is required" k3s_validate_values_shape "$values"
    printf 'SKIP: yq not available; K3s values parser/topology corpus deferred to CI/host.\n'
    exit 0
fi

# --- Values shape / strict YAML subset / selection --------------------------
k3s_validate_values_shape "$values" || fail_test "starter values shape should validate"
k3s_validate_values_shape "$subset" || fail_test "subset values shape should validate"
k3s_validate_values_shape "$core" || fail_test "core-only values shape should validate"

mapfile -t starter_services < <(k3s_composition_services "$values")
assert_eq "${starter_services[*]}" "media message speech" "starter composition services"
mapfile -t subset_services < <(k3s_composition_services "$subset")
assert_eq "${subset_services[*]}" "media" "subset composition services"
mapfile -t core_services < <(k3s_composition_services "$core")
assert_eq "${core_services[*]}" "" "core-only composition services"

removed_public="${tmp_dir}/removed-public-origin.yaml"
cp "$values" "$removed_public"
printf '\npublicOrigin: "https://example.invalid"\n' >>"$removed_public"
assert_fails "removed publicOrigin" "publicOrigin is removed" \
    k3s_validate_values_shape "$removed_public"
assert_fails "removed publicOrigin points to .env DOMAIN" ".env DOMAIN" \
    k3s_validate_values_shape "$removed_public"

removed_backup="${tmp_dir}/removed-backup.yaml"
cp "$values" "$removed_backup"
printf '\nbackup:\n  period: "24h"\n' >>"$removed_backup"
assert_fails "removed backup block" "backup block is removed" \
    k3s_validate_values_shape "$removed_backup"
assert_fails "removed backup block points to .env BACKUP_*" ".env BACKUP_" \
    k3s_validate_values_shape "$removed_backup"

quoted_removed="${tmp_dir}/quoted-removed.yaml"
{
    printf '"publicOrigin": "https://example.invalid"\n'
    cat "$core"
} >"$quoted_removed"
assert_fails "quoted removed publicOrigin" "publicOrigin is removed" \
    k3s_validate_values_shape "$quoted_removed"

missing_composition="${tmp_dir}/missing-composition.yaml"
python3 - "$core" "$missing_composition" <<'PY'
import sys
from pathlib import Path
text = Path(sys.argv[1]).read_text()
start = text.index("composition:\n")
end = text.index("\nhostRoles:", start)
Path(sys.argv[2]).write_text(text[:start] + text[end + 1:])
PY
k3s_validate_values_shape "$missing_composition" ||
    fail_test "missing composition should mean core-only"
mapfile -t missing_services < <(k3s_composition_services "$missing_composition")
assert_eq "${missing_services[*]}" "" "missing composition services"

null_composition="${tmp_dir}/null-composition.yaml"
cat >"$null_composition" <<'YAML'
composition: null
YAML
assert_fails "null composition" "composition must be a mapping" \
    k3s_validate_values_shape "$null_composition"

missing_services_decl="${tmp_dir}/missing-services-decl.yaml"
cat >"$missing_services_decl" <<'YAML'
composition: {}
YAML
k3s_validate_values_shape "$missing_services_decl" ||
    fail_test "composition without services should mean core-only"
mapfile -t no_services < <(k3s_composition_services "$missing_services_decl")
assert_eq "${no_services[*]}" "" "composition without services"

null_services="${tmp_dir}/null-services.yaml"
cat >"$null_services" <<'YAML'
composition:
  services: null
YAML
assert_fails "null composition.services" "composition.services must be a sequence" \
    k3s_validate_values_shape "$null_services"

for invalid_item in \
    'services: [auth]' \
    'services: [media, media]' \
    'services: [unknown]' \
    'services: [media, 1]' \
    'services: [""]' \
    'services: [" media"]'; do
    case_file="${tmp_dir}/invalid-item-${RANDOM}.yaml"
    cat >"$case_file" <<YAML
composition:
  $invalid_item
YAML
    if k3s_validate_values_shape "$case_file" >/dev/null 2>&1; then
        fail_test "invalid composition selection accepted: ${invalid_item}"
    fi
done

anchor_file="${tmp_dir}/anchor.yaml"
printf 'x: &anchor value\n' >"$anchor_file"
assert_fails "YAML anchor rejected" "anchor" k3s_yaml_strict_prescan "$anchor_file"

alias_file="${tmp_dir}/alias.yaml"
printf 'x: *anchor\n' >"$alias_file"
assert_fails "YAML alias rejected" "alias" k3s_yaml_strict_prescan "$alias_file"

tag_file="${tmp_dir}/tag.yaml"
printf 'x: !custom value\n' >"$tag_file"
assert_fails "YAML tag rejected" "tag" k3s_yaml_strict_prescan "$tag_file"

merge_file="${tmp_dir}/merge.yaml"
printf 'x:\n  <<: {a: 1}\n' >"$merge_file"
assert_fails "YAML merge key rejected" "merge key" k3s_yaml_strict_prescan "$merge_file"

dup_key_file="${tmp_dir}/dup-key.yaml"
printf 'imageRegistry: a\nimageRegistry: b\n' >"$dup_key_file"
assert_fails "duplicate block key rejected" "duplicate mapping key" \
    k3s_yaml_strict_prescan "$dup_key_file"

dup_flow_file="${tmp_dir}/dup-flow.yaml"
printf 'x: {a: 1, a: 2}\n' >"$dup_flow_file"
assert_fails "duplicate flow key rejected" "duplicate flow mapping key" \
    k3s_yaml_strict_prescan "$dup_flow_file"

# --- Query helpers and host grammar -----------------------------------------
mapfile -t node_a_roles < <(k3s_host_roles "$values" node-a)
assert_eq "${node_a_roles[*]}" "k3s-control-plane oci-registry-host auth-key-host" "node-a roles"
assert_eq "$(k3s_export_host "$values" media)" "node-c" "exportHosts.media"
assert_eq "$(k3s_export_host "$values" backup)" "node-b" "exportHosts.backup"
assert_eq "$(k3s_export_host "$values" registry)" "node-a" "exportHosts.registry"
assert_eq "$(k3s_host_path "$values" mediaExport)" "/srv/web-deploy/media" "hostPaths.mediaExport"
assert_eq "$(k3s_uid_gid "$values" backup)" "1000:1000" "uidGid.backup"
assert_eq "$(k3s_uid_gid "$values" authKeys)" "1000:1000" "uidGid.authKeys"
assert_eq "$(k3s_image_registry "$values")" "" "starter imageRegistry fallback"

hosts_json="$(k3s_hosts_json "$values")"
printf '%s' "$hosts_json" | python3 -c '
import json, sys
data = json.load(sys.stdin)
assert data["node-a"] == ["k3s-control-plane", "oci-registry-host", "auth-key-host"], data
assert data["node-c"] == ["k3s-control-plane", "nfs-media-export"], data
' || fail_test "k3s_hosts_json is not valid expected JSON"

k3s_validate_role_topology "$values" || fail_test "starter topology should validate"
k3s_validate_role_topology "$subset" || fail_test "subset topology should validate"
k3s_validate_role_topology "$core" || fail_test "core-only topology should validate"
assert_eq "$(k3s_host_with_role "$values" nfs-media-export)" "node-c" "host_with_role"

mapfile -t ordered_hosts < <(k3s_hosts "$values")
assert_eq "${ordered_hosts[*]}" "node-a node-b node-c" "k3s_hosts order"
assert_eq "$(k3s_host_in_roles_map "$values" node-b && echo yes)" "yes" "host in roles map"
if k3s_host_in_roles_map "$values" node-z >/dev/null 2>&1; then
    fail_test "undeclared host should not be in roles map"
fi

quoted_hosts="${tmp_dir}/quoted-hosts.yaml"
cat >"$quoted_hosts" <<'YAML'
hostRoles:
  "node-a":
    - k3s-control-plane
YAML
assert_fails "quoted hostRoles key" "bare hostname" k3s_hosts "$quoted_hosts"
assert_fails "k3s_host_roles rejects quoted key" "bare hostname" k3s_host_roles "$quoted_hosts" node-a
assert_fails "k3s_host_in_roles_map rejects quoted key" "bare hostname" \
    k3s_host_in_roles_map "$quoted_hosts" node-a

bad_key_hosts="${tmp_dir}/bad-key-hosts.yaml"
cat >"$bad_key_hosts" <<'YAML'
hostRoles:
  node/a:
    - k3s-control-plane
YAML
assert_fails "hostRoles key outside grammar" "bare hostname" k3s_hosts "$bad_key_hosts"

dup_hosts="${tmp_dir}/dup-hosts.yaml"
cat >"$dup_hosts" <<'YAML'
hostRoles:
  node-a:
    - k3s-control-plane
  node-a:
    - k3s-agent
YAML
assert_fails "duplicate hostRoles key" "duplicate declared host key: node-a" k3s_hosts "$dup_hosts"

inline_hosts="${tmp_dir}/inline-hosts.yaml"
cat >"$inline_hosts" <<'YAML'
hostRoles: {node-a: [k3s-control-plane]}
YAML
assert_fails "inline hostRoles map" "must be a block map" k3s_hosts "$inline_hosts"

missing_hosts="${tmp_dir}/missing-hosts.yaml"
cat >"$missing_hosts" <<'YAML'
composition:
  services: []
YAML
assert_fails "missing hostRoles map" "hostRoles map is missing" k3s_hosts "$missing_hosts"

export_mismatch="${tmp_dir}/export-mismatch.yaml"
sed 's/^  backupTimer: node-b$/  backupTimer: node-c/' "$values" >"$export_mismatch"
assert_fails "exportHosts disagreement" "disagrees with hostRoles" \
    k3s_validate_role_topology "$export_mismatch"

fewer_controls="${tmp_dir}/fewer-controls.yaml"
sed 's/    - k3s-control-plane/    - k3s-agent/' "$values" >"$fewer_controls"
assert_fails "fewer than three control planes" "At least three k3s-control-plane" \
    k3s_validate_role_topology "$fewer_controls"

missing_backup="${tmp_dir}/missing-backup.yaml"
sed '/^    - nfs-backup-export$/d' "$values" >"$missing_backup"
assert_fails "missing nfs-backup-export" "Missing required singleton role nfs-backup-export" \
    k3s_validate_role_topology "$missing_backup"

same_media_backup="${tmp_dir}/same-media-backup.yaml"
python3 - "$values" "$same_media_backup" <<'PY'
import sys
from pathlib import Path
text = Path(sys.argv[1]).read_text()
text = text.replace(
    "    - nfs-backup-export\n    - backup-timer-host",
    "    - nfs-backup-export\n    - backup-timer-host\n    - nfs-media-export",
)
text = text.replace(
    "  node-c:\n    - k3s-control-plane\n    - nfs-media-export\n",
    "  node-c:\n    - k3s-control-plane\n",
)
Path(sys.argv[2]).write_text(text)
PY
assert_fails "same media and backup export host" "must resolve to distinct hosts" \
    k3s_validate_role_topology "$same_media_backup"

missing_auth_path="${tmp_dir}/missing-auth-path.yaml"
python3 - "$values" "$missing_auth_path" <<'PY'
import sys
from pathlib import Path
text = Path(sys.argv[1]).read_text()
text = text.replace("  authKeys: /var/lib/web-deploy/auth-keys\n", "")
Path(sys.argv[2]).write_text(text)
PY
assert_fails "active authKeys hostPath required" "hostPaths.authKeys must be an absolute path" \
    k3s_validate_role_topology "$missing_auth_path"

# --- Required images, replicas, and connection budget -----------------------
mapfile -t required < <(k3s_required_images "$values")
assert_eq "${required[*]}" "app caddy tunnel auth opsTools postgresInitdb media message speech" "starter required images"
mapfile -t subset_required < <(k3s_required_images "$subset")
assert_eq "${subset_required[*]}" "app caddy tunnel auth opsTools postgresInitdb media" "subset required images"
mapfile -t core_required < <(k3s_required_images "$core")
assert_eq "${core_required[*]}" "app caddy tunnel auth opsTools postgresInitdb" "core-only required images"

assert_eq "$(k3s_postgres_connection_budget "$values" 8 8 "${starter_services[@]}")" "210" "starter default replicas budget"
assert_eq "$(k3s_postgres_connection_budget "$core" 8 8)" "102" "core-only default replicas budget"
reordered_values="${tmp_dir}/replicas-values.yaml"
cat >"$reordered_values" <<'YAML'
composition:
  services: [media]
replicas:
  app: 3
  auth: 4
  media: 1
YAML
assert_eq "$(k3s_postgres_connection_budget "$reordered_values" 8 8 media)" "173" "custom replicas budget"
assert_eq "$(k3s_replicas "$reordered_values" auth)" "4" "replicas.auth"
assert_eq "$(k3s_replicas "$reordered_values" message)" "" "missing replicas key"

bad_replicas="${tmp_dir}/bad-replicas.yaml"
cat >"$bad_replicas" <<'YAML'
composition:
  services: []
replicas:
  app: 0
YAML
if k3s_postgres_connection_budget "$bad_replicas" 8 8 >/dev/null 2>&1; then
    fail_test "zero replicas should fail budget computation"
fi

# --- Lightweight lifecycle declaration validator -----------------------------
fixture_parent="${tmp_dir}/lifecycle-project"
fixture_submodule="${fixture_parent}/web-deploy-env"
mkdir -p "$fixture_submodule/deploy" "$fixture_submodule/scripts/lib" \
    "$fixture_submodule/deploy/k3s/charts/app/templates"
cp -R "${ROOT}/deploy/compose" "$fixture_submodule/deploy/compose"
cp "${ROOT}/deploy/service-catalog.json" "$fixture_submodule/deploy/service-catalog.json"
cp "${ROOT}/deploy/k3s/charts/app/templates/seed-job.yaml" \
    "$fixture_submodule/deploy/k3s/charts/app/templates/seed-job.yaml"
cp "${ROOT}/scripts/lib/compose_state.py" "$fixture_submodule/scripts/lib/compose_state.py"
cp "${ROOT}/deploy/compose/docker-compose.yml" "$fixture_parent/docker-compose.yml"
cp "$values" "${fixture_parent}/k3s-values.yaml"

k3s_validate_lifecycle_declaration "${fixture_parent}/k3s-values.yaml" \
    "$fixture_parent" "$fixture_submodule" "$fixture_submodule/deploy/service-catalog.json" ||
    fail_test "matching dual-mode lifecycle declaration should validate"

mv "${fixture_parent}/k3s-values.yaml" "${fixture_parent}/other-values.yaml"
assert_fails "undeclared K3s project" "canonical ${fixture_parent}/k3s-values.yaml is missing" \
    k3s_validate_lifecycle_declaration "${fixture_parent}/other-values.yaml" \
    "$fixture_parent" "$fixture_submodule" "$fixture_submodule/deploy/service-catalog.json"
mv "${fixture_parent}/other-values.yaml" "${fixture_parent}/k3s-values.yaml"

cp "$values" "${tmp_dir}/drift-values.yaml"
sed -i 's/^  services: \[media, message, speech\]$/  services: [media]/' \
    "${tmp_dir}/drift-values.yaml"
assert_fails "selection drift between Compose and K3s" "composition.services declaration drift" \
    k3s_validate_lifecycle_declaration "${tmp_dir}/drift-values.yaml" \
    "$fixture_parent" "$fixture_submodule" "$fixture_submodule/deploy/service-catalog.json"

rm "${fixture_submodule}/deploy/k3s/charts/app/templates/seed-job.yaml"
assert_fails "missing K3s seed Job template" "seed Job template is missing" \
    k3s_validate_lifecycle_declaration "${fixture_parent}/k3s-values.yaml" \
    "$fixture_parent" "$fixture_submodule" "$fixture_submodule/deploy/service-catalog.json"

printf 'k3s config tests passed\n'
