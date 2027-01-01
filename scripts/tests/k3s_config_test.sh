#!/usr/bin/env bash
#
# K3s values/config parser and deployment-selection tests. Exercises the awk
# fallback without yq by running in a restricted PATH, validates topology
# checks, required image selection, rendered replica/connection-budget math,
# and fleet backup configuration loading.
#
set -euo pipefail

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd -- "${SCRIPT_DIR}/../.." && pwd)"

# shellcheck source=../lib/k3s-config.sh
# shellcheck disable=SC1091
source "${ROOT}/scripts/lib/k3s-config.sh"
# shellcheck source=../lib/backup-config.sh
# shellcheck disable=SC1091
source "${ROOT}/scripts/lib/backup-config.sh"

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

restricted_bin="${tmp_dir}/bin"
mkdir -p "$restricted_bin"
for command_name in awk cat chmod cp cut dirname grep head hostname id ln ls mkdir mktemp mv od openssl paste python3 readlink rm sed sort tail tr uniq wc; do
    target="$(command -v "$command_name" 2>/dev/null || true)"
    [[ -n "$target" ]] || continue
    ln -s "$target" "${restricted_bin}/${command_name}"
done
values="${tmp_dir}/starter-values.yaml"
subset="${tmp_dir}/subset-values.yaml"
cp "${ROOT}/deploy/k3s/values/starter-values.yaml" "$values"
cp "${ROOT}/deploy/k3s/values/framework-subset-example.yaml" "$subset"

# Run every parser assertion without yq so the awk fallback is the tested path.
(
    PATH="$restricted_bin"

    mapfile -t services < <(k3s_composition_services "$values")
    assert_eq "${services[*]}" "auth media message speech" "starter composition services"
    mapfile -t subset_services < <(k3s_composition_services "$subset")
    assert_eq "${subset_services[*]}" "auth media" "subset composition services"

    mapfile -t node_a_roles < <(k3s_host_roles "$values" node-a)
    assert_eq "${node_a_roles[*]}" "k3s-control-plane oci-registry-host auth-key-host" "node-a roles"
    assert_eq "$(k3s_export_host "$values" media)" "node-c" "exportHosts.media"
    assert_eq "$(k3s_export_host "$values" backup)" "node-b" "exportHosts.backup"
    assert_eq "$(k3s_export_host "$values" registry)" "node-a" "exportHosts.registry"
    assert_eq "$(k3s_host_path "$values" mediaExport)" "/srv/web-deploy/media" "hostPaths.mediaExport"
    assert_eq "$(k3s_uid_gid "$values" backup)" "1000:1000" "uidGid.backup"
    assert_eq "$(k3s_image_registry "$values")" "" "starter imageRegistry fallback"
    assert_eq "$(k3s_value "$values" publicOrigin)" "https://starter.example.invalid" "publicOrigin"

    assert_eq "$(k3s_backup_value "$values" period)" "24h" "backup.period"
    assert_eq "$(k3s_backup_value "$values" retentionDays)" "7" "backup.retentionDays"
    assert_eq "$(k3s_backup_value "$values" maxBytes)" "107374182400" "backup.maxBytes"

    hosts_json="$(k3s_hosts_json "$values")"
    printf '%s' "$hosts_json" | python3 -c '
import json, sys
data = json.load(sys.stdin)
assert data["node-a"] == ["k3s-control-plane", "oci-registry-host", "auth-key-host"], data
assert data["node-c"] == ["k3s-control-plane", "nfs-media-export"], data
' || fail_test "k3s_hosts_json fallback is not valid expected JSON"

    k3s_validate_role_topology "$values" || fail_test "starter topology should validate"
    assert_eq "$(k3s_host_with_role "$values" nfs-media-export)" "node-c" "host_with_role"

    mapfile -t required < <(k3s_required_images "$values")
    assert_eq "${required[*]}" "app caddy tunnel auth media message speech opsTools postgresInitdb" "starter required images"
    mapfile -t subset_required < <(k3s_required_images "$subset")
    assert_eq "${subset_required[*]}" "app caddy tunnel auth media opsTools postgresInitdb" "subset required images"

    assert_eq "$(k3s_postgres_connection_budget "$values" 8 8 "${services[@]}")" "210" "starter default replicas budget"
    reordered_values="${tmp_dir}/replicas-values.yaml"
    cat >"$reordered_values" <<'YAML'
composition:
  services: [auth, media]
replicas:
  app: 3
  auth: 4
  media: 1
YAML
    assert_eq "$(k3s_postgres_connection_budget "$reordered_values" 8 8 auth media)" "173" "custom replicas budget"
    assert_eq "$(k3s_replicas "$reordered_values" auth)" "4" "replicas.auth"
    assert_eq "$(k3s_replicas "$reordered_values" message)" "" "missing replicas key"

    bad_replicas="${tmp_dir}/bad-replicas.yaml"
    cat >"$bad_replicas" <<'YAML'
replicas:
  app: 0
YAML
    if k3s_postgres_connection_budget "$bad_replicas" 8 8 auth >/dev/null 2>&1; then
        fail_test "zero replicas should fail budget computation"
    fi

    # Backup configuration comes from the values file, not .env defaults.
    BACKUP_PERIOD=1h BACKUP_RETENTION_DAYS=99 BACKUP_MAX_BYTES=5
    k3s_backup_config_init "$values" || fail_test "values backup config should validate"
    assert_eq "$BACKUP_PERIOD" "24h" "values backup period"
    assert_eq "$BACKUP_RETENTION_DAYS" "7" "values backup retention"
    assert_eq "$BACKUP_MAX_BYTES" "107374182400" "values backup max bytes"

    custom_backup="${tmp_dir}/backup-values.yaml"
    cat >"$custom_backup" <<'YAML'
backup:
  period: "12h"
  retentionDays: 3
  maxBytes: 1000
YAML
    k3s_backup_config_init "$custom_backup" || fail_test "custom values backup config should validate"
    assert_eq "$BACKUP_PERIOD" "12h" "custom backup period"
    assert_eq "$BACKUP_RETENTION_DAYS" "3" "custom backup retention"
    assert_eq "$BACKUP_MAX_BYTES" "1000" "custom backup max bytes"

    invalid_backup="${tmp_dir}/invalid-backup.yaml"
    cat >"$invalid_backup" <<'YAML'
backup:
  period: "every day"
YAML
    if (k3s_backup_config_init "$invalid_backup") >/dev/null 2>&1; then
        fail_test "invalid values backup period should fail"
    fi

    # k3s_hosts is the single owner for ordered host enumeration, bare-key
    # grammar, and duplicate rejection (both awk and yq paths call it first).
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
    if (k3s_hosts "$quoted_hosts") >/dev/null 2>"${tmp_dir}/quoted.err"; then
        fail_test "quoted hostRoles key should fail"
    fi
    grep -Fq "bare hostname" "${tmp_dir}/quoted.err" ||
        fail_test "quoted hostRoles key diagnostic missing bare-name message"
    if (k3s_host_roles "$quoted_hosts" node-a) >/dev/null 2>&1; then
        fail_test "k3s_host_roles must reject quoted hostRoles keys"
    fi
    if (k3s_host_in_roles_map "$quoted_hosts" node-a) >/dev/null 2>&1; then
        fail_test "k3s_host_in_roles_map must reject quoted hostRoles keys"
    fi

    bad_key_hosts="${tmp_dir}/bad-key-hosts.yaml"
    cat >"$bad_key_hosts" <<'YAML'
hostRoles:
  node/a:
    - k3s-control-plane
YAML
    if (k3s_hosts "$bad_key_hosts") >/dev/null 2>&1; then
        fail_test "hostRoles key outside grammar should fail"
    fi

    dup_hosts="${tmp_dir}/dup-hosts.yaml"
    cat >"$dup_hosts" <<'YAML'
hostRoles:
  node-a:
    - k3s-control-plane
  node-a:
    - k3s-agent
YAML
    if (k3s_hosts "$dup_hosts") >/dev/null 2>"${tmp_dir}/dup.err"; then
        fail_test "duplicate hostRoles key should fail"
    fi
    grep -Fq "duplicate declared host key: node-a" "${tmp_dir}/dup.err" ||
        fail_test "duplicate hostRoles key diagnostic missing"

    inline_hosts="${tmp_dir}/inline-hosts.yaml"
    cat >"$inline_hosts" <<'YAML'
hostRoles: {node-a: [k3s-control-plane]}
YAML
    if (k3s_hosts "$inline_hosts") >/dev/null 2>&1; then
        fail_test "inline hostRoles map should fail"
    fi

    missing_hosts="${tmp_dir}/missing-hosts.yaml"
    cat >"$missing_hosts" <<'YAML'
composition:
  services: [auth]
YAML
    if (k3s_hosts "$missing_hosts") >/dev/null 2>&1; then
        fail_test "missing hostRoles map should fail"
    fi

    export_mismatch="${tmp_dir}/export-mismatch.yaml"
    sed 's/^  backupTimer: node-b$/  backupTimer: node-c/' "$values" >"$export_mismatch"
    if k3s_validate_role_topology "$export_mismatch" >/dev/null 2>&1; then
        fail_test "exportHosts disagreement should fail topology validation"
    fi

    # Topology failures: fewer than three control planes and missing singleton.
    fewer_controls="${tmp_dir}/fewer-controls.yaml"
    sed 's/    - k3s-control-plane/    - k3s-agent/' "$values" >"$fewer_controls"
    if k3s_validate_role_topology "$fewer_controls" >/dev/null 2>&1; then
        fail_test "topology with fewer than three control planes should fail"
    fi
    missing_backup="${tmp_dir}/missing-backup.yaml"
    sed 's/    - nfs-backup-export/    - k3s-agent/' "$values" >"$missing_backup"
    if k3s_validate_role_topology "$missing_backup" >/dev/null 2>&1; then
        fail_test "topology missing nfs-backup-export should fail"
    fi
)

printf 'k3s config tests passed\n'
