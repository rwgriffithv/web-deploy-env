#!/usr/bin/env bash
#
# scripts/lib/k3s-config.sh
#
# K3s values validation/query helpers. Source this file; defines functions only.
# The K3s values file uses a strict documented YAML subset (block/inline maps
# and sequences, plain/quoted scalars; no anchors, aliases, merge keys, tags, or
# duplicate keys anywhere). `yq` is the sole value parser and is mandatory; no
# awk fallback exists. A repo-owned python3 lexical pre-scan rejects forbidden
# constructs and duplicates before yq runs.

k3s_catalog_path() {
    if [[ -n "${K3S_CATALOG:-}" ]]; then
        printf '%s' "$K3S_CATALOG"
        return 0
    fi
    local lib_dir
    lib_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
    printf '%s/deploy/service-catalog.json' "$(cd -- "${lib_dir}/../.." && pwd)"
}

k3s_yq_pinned_version() {
    local lib_dir submodule_dir owner_file
    lib_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
    submodule_dir="$(cd -- "${lib_dir}/../.." && pwd)"
    owner_file="${submodule_dir}/docker/Dockerfile.dev-base"
    [[ -f "$owner_file" ]] || return 1
    sed -nE 's/^ARG YQ_VERSION=([^[:space:]]+).*$/\1/p' "$owner_file" | head -n1
}

k3s_require_yq() {
    command -v yq >/dev/null 2>&1 || {
        printf 'k3s-config: yq is required (install the pinned yq version; no awk fallback exists).\n' >&2
        return 1
    }
    local required actual
    required="$(k3s_yq_pinned_version || true)"
    if [[ -n "$required" ]]; then
        actual="$(yq --version 2>/dev/null | sed -nE 's/.*version v?([0-9]+(\.[0-9]+)+).*/\1/p' | head -n1)"
        if [[ "$actual" != "$required" ]]; then
            printf 'k3s-config: yq v%s is required (pinned by docker/Dockerfile.dev-base; found %s).\n' \
                "$required" "${actual:-unknown}" >&2
            return 1
        fi
    fi
}

k3s_require_catalog_lib() {
    if ! declare -F catalog_validate_selection >/dev/null 2>&1; then
        local lib_dir
        lib_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
        # shellcheck disable=SC1091
        source "${lib_dir}/catalog.sh" || return 1
    fi
}

k3s_yaml_strict_prescan() {
    local file="${1:?k3s_yaml_strict_prescan: values file required}"
    python3 - "$file" <<'PY'
import re
import sys
from pathlib import Path


def fail(msg):
    print(f"k3s-config: strict YAML pre-scan: {msg}", file=sys.stderr)
    sys.exit(1)


path = Path(sys.argv[1])
try:
    raw_lines = path.read_text().splitlines()
except OSError as exc:
    fail(f"cannot read {path}: {exc}")


def strip_comment(line):
    out = []
    quote = None
    i = 0
    while i < len(line):
        ch = line[i]
        if quote:
            out.append(ch)
            if quote == '"' and ch == "\\" and i + 1 < len(line):
                out.append(line[i + 1])
                i += 2
                continue
            if ch == quote:
                if quote == "'" and i + 1 < len(line) and line[i + 1] == "'":
                    out.append(line[i + 1])
                    i += 2
                    continue
                quote = None
            i += 1
            continue
        if ch in ("'", '"'):
            quote = ch
            out.append(ch)
            i += 1
            continue
        if ch == "#" and (i == 0 or line[i - 1].isspace()):
            break
        out.append(ch)
        i += 1
    return "".join(out)


cleaned = [strip_comment(line) for line in raw_lines]

# Forbidden YAML constructs outside quotes/comments.
token_starts = set(" \t[{,:?-")
for lineno, line in enumerate(cleaned, 1):
    quote = None
    i = 0
    while i < len(line):
        ch = line[i]
        if quote:
            if quote == '"' and ch == "\\":
                i += 2
                continue
            if ch == quote:
                if quote == "'" and i + 1 < len(line) and line[i + 1] == "'":
                    i += 2
                    continue
                quote = None
            i += 1
            continue
        if ch in ("'", '"'):
            quote = ch
            i += 1
            continue
        prev = line[i - 1] if i > 0 else " "
        if ch in "&*!" and (i == 0 or prev in token_starts):
            what = {"&": "anchor", "*": "alias", "!": "tag"}[ch]
            fail(f"line {lineno}: YAML {what} is not in the supported strict subset")
        if ch == "<" and line[i : i + 2] == "<<" and re.match(r"^\s*:", line[i + 2 :]):
            fail(f"line {lineno}: YAML merge key is not in the supported strict subset")
        i += 1


def unquote_key(raw):
    raw = raw.strip()
    if len(raw) >= 2 and raw[0] == raw[-1] and raw[0] in ("'", '"'):
        return raw[1:-1]
    return raw


# Block mapping duplicate-key detection across nested indentation scopes.
stack = [(-1, set())]
for lineno, line in enumerate(cleaned, 1):
    if not line.strip():
        continue
    if re.match(r"^\s*(---|\.\.\.)\s*$", line):
        continue
    stripped = line.lstrip(" ")
    indent = len(line) - len(stripped)
    if "\t" in line[:indent]:
        fail(f"line {lineno}: tabs are not allowed for indentation")
    if stripped.startswith("- ") or stripped == "-":
        continue
    if not stripped:
        continue
    # Ignore content inside flow containers for block key detection.
    if stripped.startswith("[") or stripped.startswith("{") or stripped.startswith("}"):
        continue
    m = re.match(r"^([^:#][^:]*?)\s*:(?:\s|$)", stripped)
    if not m:
        # Could be continuation of a flow container; handled separately below.
        if ":" in stripped:
            fail(f"line {lineno}: malformed mapping entry: {stripped}")
        continue
    key = unquote_key(m.group(1))
    while stack and indent < stack[-1][0]:
        stack.pop()
    if not stack:
        stack = [(-1, set())]
    if indent > stack[-1][0]:
        stack.append((indent, set()))
    elif indent < stack[-1][0]:
        while stack and indent < stack[-1][0]:
            stack.pop()
        if not stack or indent > stack[-1][0]:
            stack.append((indent, set()))
    keys = stack[-1][1]
    if key in keys:
        fail(f"line {lineno}: duplicate mapping key: {key}")
    keys.add(key)

# Flow mapping duplicate-key detection (inline and multiline), respecting
# quotes and nested containers.
text = "\n".join(cleaned)
i = 0
n = len(text)
quote = None


def parse_flow_map(start):
    """Scan a balanced flow map starting at '{'; return content and end index."""
    global quote
    depth = 0
    j = start
    q = None
    while j < n:
        ch = text[j]
        if q:
            if q == '"' and ch == "\\":
                j += 2
                continue
            if ch == q:
                if q == "'" and j + 1 < n and text[j + 1] == "'":
                    j += 2
                    continue
                q = None
            j += 1
            continue
        if ch in ("'", '"'):
            q = ch
            j += 1
            continue
        if ch == "{":
            depth += 1
        elif ch == "}":
            depth -= 1
            if depth == 0:
                return text[start + 1 : j], j + 1
        j += 1
    return None, j


def split_top_level(content, sep):
    items = []
    buf = []
    depth = 0
    q = None
    j = 0
    while j < len(content):
        ch = content[j]
        if q:
            buf.append(ch)
            if q == '"' and ch == "\\" and j + 1 < len(content):
                buf.append(content[j + 1])
                j += 2
                continue
            if ch == q:
                q = None
            j += 1
            continue
        if ch in ("'", '"'):
            q = ch
            buf.append(ch)
            j += 1
            continue
        if ch in "[{":
            depth += 1
        elif ch in "]}":
            depth -= 1
        if ch == sep and depth == 0:
            items.append("".join(buf))
            buf = []
            j += 1
            continue
        buf.append(ch)
        j += 1
    items.append("".join(buf))
    return items


while i < n:
    ch = text[i]
    if ch in ("'", '"'):
        q = ch
        i += 1
        while i < n:
            c = text[i]
            if q == '"' and c == "\\":
                i += 2
                continue
            if c == q:
                if q == "'" and i + 1 < n and text[i + 1] == "'":
                    i += 2
                    continue
                i += 1
                break
            i += 1
        continue
    if ch == "{":
        content, end = parse_flow_map(i)
        if content is None:
            fail("unterminated flow mapping")
        seen = set()
        for item in split_top_level(content, ","):
            if not item.strip():
                continue
            pair = split_top_level(item, ":")
            if len(pair) < 2:
                continue
            key = unquote_key(pair[0])
            if key in seen:
                fail(f"duplicate flow mapping key: {key}")
            seen.add(key)
        i = end
        continue
    i += 1
PY
}

k3s_validate_values_shape() {
    local file="${1:?k3s_validate_values_shape: values file required}"
    local catalog="${2:-$(k3s_catalog_path)}"
    [[ -f "$file" ]] || {
        printf 'K3s values file not found: %s\n' "$file" >&2
        return 1
    }
    k3s_require_yq || return 1
    k3s_require_catalog_lib || return 1
    k3s_yaml_strict_prescan "$file" || return 1

    local has_public has_backup
    has_public="$(yq -r 'has("publicOrigin")' "$file" 2>/dev/null)" || {
        printf 'k3s-config: invalid YAML in %s\n' "$file" >&2
        return 1
    }
    has_backup="$(yq -r 'has("backup")' "$file" 2>/dev/null)" || return 1
    if [[ "$has_public" == "true" ]]; then
        printf 'k3s-config: top-level K3s values-file publicOrigin is removed; set DOMAIN in the project .env (PUBLIC_ORIGIN is derived from DOMAIN by deployment-name.sh).\n' >&2
        return 1
    fi
    if [[ "$has_backup" == "true" ]]; then
        printf 'k3s-config: top-level K3s values-file backup block is removed; set BACKUP_PERIOD, BACKUP_RETENTION_DAYS, and BACKUP_MAX_BYTES in the project .env.\n' >&2
        return 1
    fi

    local has_comp comp_tag
    has_comp="$(yq -r 'has("composition")' "$file")"
    if [[ "$has_comp" == "true" ]]; then
        comp_tag="$(yq -r '.composition | tag' "$file")"
        if [[ "$comp_tag" != "!!map" ]]; then
            printf 'k3s-config: composition must be a mapping (got %s); use composition.services for the optional service list.\n' "$comp_tag" >&2
            return 1
        fi
        local has_services
        has_services="$(yq -r '.composition | has("services")' "$file")"
        if [[ "$has_services" == "true" ]]; then
            local services_tag
            services_tag="$(yq -r '.composition.services | tag' "$file")"
            if [[ "$services_tag" != "!!seq" ]]; then
                printf 'k3s-config: composition.services must be a sequence of optional service IDs (got %s).\n' "$services_tag" >&2
                return 1
            fi
            local count idx item item_tag
            count="$(yq -r '.composition.services | length' "$file")"
            local selectable
            selectable="$(catalog_selectable_services "$catalog" 2>/dev/null)" || {
                printf 'k3s-config: cannot read catalog selectable services: %s\n' "$catalog" >&2
                return 1
            }
            local -a selected=()
            for ((idx = 0; idx < count; idx++)); do
                item_tag="$(yq -r ".composition.services[${idx}] | tag" "$file")"
                if [[ "$item_tag" != "!!str" ]]; then
                    printf 'k3s-config: composition.services[%d] must be a non-empty string service ID (got %s).\n' "$idx" "$item_tag" >&2
                    return 1
                fi
                item="$(yq -r ".composition.services[${idx}]" "$file")"
                if [[ -z "$item" || "$item" != "${item//[[:space:]]/}" ]]; then
                    printf 'k3s-config: composition.services[%d] must be a non-empty service ID without whitespace (got %q).\n' "$idx" "$item" >&2
                    return 1
                fi
                if ! printf '%s\n' "$selectable" | grep -Fxq "$item"; then
                    printf 'k3s-config: composition.services[%d] is not a selectable optional service ID: %s\n' "$idx" "$item" >&2
                    return 1
                fi
                selected+=("$item")
            done
            catalog_validate_selection "$catalog" "${selected[@]}" || return 1
        fi
    fi
}

# Shared lightweight K3s lifecycle declaration validator. Called directly by
# k3s/bootstrap.sh and k3s/deploy.sh before any mutation; requires only python3
# and mandatory yq (no Docker/Helm) and verifies canonical declaration, strict
# values shape/selection, and optional-selection/seed parity with the Compose
# root. Template/chart drift is owned by full checks/k3s-parity.sh.
k3s_validate_lifecycle_declaration() {
    local values="${1:?k3s_validate_lifecycle_declaration: values file required}"
    local project="${2:?k3s_validate_lifecycle_declaration: project dir required}"
    local submodule="${3:?k3s_validate_lifecycle_declaration: submodule dir required}"
    local catalog="${4:-$(k3s_catalog_path)}"
    if [[ ! -f "${project}/k3s-values.yaml" ]]; then
        printf 'k3s-config: K3s support is not declared for %s: canonical %s/k3s-values.yaml is missing.\n' \
            "$project" "$project" >&2
        return 1
    fi
    k3s_validate_values_shape "$values" "$catalog" || return 1
    k3s_require_yq || return 1
    [[ -f "${submodule}/scripts/lib/compose_state.py" ]] || {
        printf 'k3s-config: missing shared Compose root parser %s/scripts/lib/compose_state.py\n' "$submodule" >&2
        return 1
    }
    local compose_selection k3s_selection
    compose_selection="$(python3 "${submodule}/scripts/lib/compose_state.py" selected-optional "$project" "$submodule")" || {
        printf 'k3s-config: Compose root selection is invalid or missing for %s; fix the Compose root before running K3s lifecycle commands.\n' "$project" >&2
        return 1
    }
    k3s_selection="$(k3s_composition_services "$values")" || return 1
    local sorted_compose sorted_k3s
    sorted_compose="$(printf '%s\n' "$compose_selection" | sed '/^$/d' | LC_ALL=C sort)"
    sorted_k3s="$(printf '%s\n' "$k3s_selection" | sed '/^$/d' | LC_ALL=C sort)"
    if [[ "$sorted_compose" != "$sorted_k3s" ]]; then
        printf 'k3s-config: composition.services declaration drift between %s and the Compose root %s/docker-compose.yml: Compose=[%s] K3s=[%s].\n' \
            "$values" "$project" "$(printf '%s' "$sorted_compose" | paste -sd, -)" "$(printf '%s' "$sorted_k3s" | paste -sd, -)" >&2
        return 1
    fi
    # The standardized seed stage is mandatory in both modes. Compose root
    # parser already requires services/seed.yml; K3s renders the fixed app
    # chart seed Job, so verify that owned template remains present.
    if [[ ! -f "${submodule}/deploy/k3s/charts/app/templates/seed-job.yaml" ]]; then
        printf 'k3s-config: standardized K3s seed Job template is missing; restore the installed app chart.\n' >&2
        return 1
    fi
    return 0
}

k3s_composition_services() {
    local file="$1"
    k3s_require_yq || return 1
    yq -r '(.composition.services // [])[]' "$file" 2>/dev/null
}

# Single owner for declared host ordering, bare-key grammar, and duplicate
# rejection. Hostnames must be bare YAML map keys matching
# [A-Za-z0-9][A-Za-z0-9._-]*; quoted/non-grammar keys and duplicates fail closed.
k3s_hosts() {
    local file="$1"
    k3s_require_yq || return 1
    python3 - "$file" <<'PY'
import re
import sys
from pathlib import Path


def fail(msg):
    print(f"hostRoles: {msg}", file=sys.stderr)
    sys.exit(1)


path = Path(sys.argv[1])
if not path.is_file():
    fail(f"K3s values file not found: {path}")
lines = path.read_text().splitlines()
in_sec = False
found = False
seen = set()
count = 0
for raw in lines:
    line = raw.rstrip("\r")
    line = re.sub(r"[ \t]*#.*$", "", line)
    if not line.strip():
        continue
    if re.match(r"^hostRoles\s*:", line):
        rest = line.split(":", 1)[1].strip()
        if rest:
            fail("must be a block map (inline hostRoles is not supported)")
        in_sec = True
        found = True
        continue
    if not in_sec:
        continue
    if re.match(r"^\S", line):
        in_sec = False
        continue
    m = re.match(r"^  (\S.*)$", line)
    if not m:
        continue
    keyline = m.group(1).rstrip()
    if not re.match(r"^[A-Za-z0-9][A-Za-z0-9._-]*:$", keyline):
        fail(
            "declared host key must be a bare hostname matching "
            f"[A-Za-z0-9][A-Za-z0-9._-]* (got: {keyline})"
        )
    name = keyline[:-1]
    if name in seen:
        fail(f"duplicate declared host key: {name}")
    seen.add(name)
    print(name)
    count += 1
if not found:
    fail("hostRoles map is missing")
if count == 0:
    fail("hostRoles map is empty")
PY
}

k3s_host_roles() {
    local file="$1" host="$2"
    k3s_hosts "$file" >/dev/null || return 1
    k3s_require_yq || return 1
    yq -r ".hostRoles[\"${host}\"][]" "$file" 2>/dev/null
}

k3s_export_host() {
    k3s_require_yq || return 1
    yq -r ".exportHosts.${2} // \"\"" "$1" 2>/dev/null
}

k3s_host_path() {
    k3s_require_yq || return 1
    yq -r ".hostPaths.${2} // \"\"" "$1" 2>/dev/null
}

k3s_uid_gid() {
    k3s_require_yq || return 1
    yq -r ".uidGid.${2} // \"\"" "$1" 2>/dev/null
}

k3s_image_digest() {
    k3s_require_yq || return 1
    yq -r ".imageDigests.${2} // \"\"" "$1" 2>/dev/null
}

k3s_top_value() {
    k3s_require_yq || return 1
    yq -r ".${2} // \"\"" "$1" 2>/dev/null
}

k3s_image_registry() {
    k3s_top_value "$1" imageRegistry
}

k3s_value() {
    k3s_top_value "$1" "$2"
}

k3s_replicas() {
    k3s_require_yq || return 1
    yq -r ".replicas.${2} // \"\"" "$1" 2>/dev/null
}

# Images owned by a K3s rollout derived from catalog metadata and selection.
k3s_required_images() {
    local file="$1"
    k3s_require_catalog_lib || return 1
    local catalog
    catalog="$(k3s_catalog_path)"
    local -a selected=()
    mapfile -t selected < <(k3s_composition_services "$file")
    catalog_active_images "$catalog" "${selected[@]}"
}

# Worst-case PostgreSQL connection budget for the active listener-marked
# services (derived from catalog metadata; auth is core) and rendered values
# replicas (default chart replicas are 2). Additional arguments are the
# selected optional service IDs.
k3s_postgres_connection_budget() {
    local file="$1" open_conns="$2" lock_conns="$3"
    shift 3
    k3s_require_catalog_lib || return 1
    local catalog listeners_raw budget=32 replicas svc
    catalog="$(k3s_catalog_path)"
    listeners_raw="$(catalog_listener_services "$catalog" "$@")" || return 1
    local -a listeners=()
    if [[ -n "$listeners_raw" ]]; then
        mapfile -t listeners <<<"$listeners_raw"
    fi
    replicas="$(k3s_replicas "$file" app)"
    [[ -n "$replicas" ]] || replicas=2
    [[ "$replicas" =~ ^[1-9][0-9]*$ ]] ||
        { printf 'replicas.app must be a positive integer (got %q).\n' "$replicas" >&2; return 1; }
    budget=$(( budget + replicas * (open_conns + lock_conns + 1) ))
    for svc in "${listeners[@]}"; do
        replicas="$(k3s_replicas "$file" "$svc")"
        [[ -n "$replicas" ]] || replicas=2
        [[ "$replicas" =~ ^[1-9][0-9]*$ ]] ||
            { printf 'replicas.%s must be a positive integer (got %q).\n' "$svc" "$replicas" >&2; return 1; }
        budget=$(( budget + replicas * (open_conns + lock_conns + 1 + 1) ))
    done
    printf '%s' "$budget"
}

k3s_hosts_json() {
    local file="$1"
    k3s_hosts "$file" >/dev/null || return 1
    k3s_require_yq || return 1
    yq -o=json '.hostRoles' "$file"
}

k3s_host_with_role() {
    local file="$1" want="$2" host hosts
    hosts="$(k3s_hosts "$file")" || return 1
    while IFS= read -r host; do
        [[ -n "$host" ]] || continue
        if k3s_host_roles "$file" "$host" | grep -Fxq "$want"; then
            printf '%s\n' "$host"
            return 0
        fi
    done <<<"$hosts"
    return 1
}

k3s_role_allowed() {
    local role="$1"
    k3s_require_catalog_lib || return 1
    local catalog
    catalog="$(k3s_catalog_path)"
    catalog_k3s_allowed_roles "$catalog" | grep -Fxq "$role"
}

k3s_validate_role_topology() {
    local file="$1"
    k3s_require_catalog_lib || return 1
    local catalog
    catalog="$(k3s_catalog_path)"
    local host role control=0
    local -A singleton_seen=()
    local hosts
    hosts="$(k3s_hosts "$file")" || return 1
    [[ -n "$hosts" ]] || {
        printf 'hostRoles map is missing or empty.\n' >&2
        return 1
    }
    local -a allowed_roles=()
    mapfile -t allowed_roles < <(catalog_k3s_allowed_roles "$catalog")
    while IFS= read -r host; do
        [[ -n "$host" ]] || continue
        local -a host_roles=()
        while IFS= read -r role; do
            [[ -n "$role" ]] || continue
            if ! printf '%s\n' "${allowed_roles[@]}" | grep -Fxq "$role"; then
                printf 'Unknown host role "%s" for host "%s".\n' "$role" "$host" >&2
                return 1
            fi
            host_roles+=("$role")
            case "$role" in
                k3s-control-plane) control=$((control + 1)) ;;
                k3s-agent) ;;
                *)
                    if [[ -n "${singleton_seen[$role]:-}" && "${singleton_seen[$role]}" != "$host" ]]; then
                        printf 'Role %s must be assigned to exactly one host (found %s and %s).\n' "$role" "${singleton_seen[$role]}" "$host" >&2
                        return 1
                    fi
                    singleton_seen["$role"]="$host"
                    ;;
            esac
        done < <(k3s_host_roles "$file" "$host")
        if printf '%s\n' "${host_roles[@]}" | grep -Fxq 'k3s-control-plane' &&
           printf '%s\n' "${host_roles[@]}" | grep -Fxq 'k3s-agent'; then
            printf 'Host "%s" cannot be both k3s-control-plane and k3s-agent.\n' "$host" >&2
            return 1
        fi
    done <<<"$hosts"
    if (( control < 3 )); then
        printf 'At least three k3s-control-plane hosts are required for embedded-etcd quorum (found %s).\n' "$control" >&2
        return 1
    fi
    local -a selected=()
    mapfile -t selected < <(k3s_composition_services "$file")
    local -a required_roles=()
    mapfile -t required_roles < <(catalog_k3s_required_roles "$catalog" "${selected[@]}")
    for role in "${required_roles[@]}"; do
        [[ -n "$role" ]] || continue
        case "$role" in
            k3s-control-plane)
                (( control >= 3 )) || return 1
                ;;
            *)
                [[ -n "${singleton_seen[$role]:-}" ]] || {
                    printf 'Missing required singleton role %s in hostRoles for the active composition.\n' "$role" >&2
                    return 1
                }
                ;;
        esac
    done
    local media_active=false
    if printf '%s\n' "${selected[@]}" | grep -Fxq media; then
        media_active=true
    fi
    if [[ "$media_active" == true &&
          -n "${singleton_seen[nfs-media-export]:-}" &&
          -n "${singleton_seen[nfs-backup-export]:-}" &&
          "${singleton_seen[nfs-media-export]}" == "${singleton_seen[nfs-backup-export]}" ]]; then
        printf 'nfs-media-export and nfs-backup-export must resolve to distinct hosts.\n' >&2
        return 1
    fi
    # exportHosts, when present for an active service, must agree with hostRoles.
    local -a active_infra=()
    mapfile -t active_infra < <(catalog_k3s_active_infra "$catalog" "${selected[@]}")
    local export_key role_id host_path_key uid_key configured path_value uid_value
    while IFS= read -r line; do
        [[ -n "$line" ]] || continue
        export_key="$(python3 -c 'import json,sys; d=json.loads(sys.argv[1]); print(d.get("exportHost",""))' "$line")"
        role_id="$(python3 -c 'import json,sys; d=json.loads(sys.argv[1]); print(d.get("role",""))' "$line")"
        host_path_key="$(python3 -c 'import json,sys; d=json.loads(sys.argv[1]); print(d.get("hostPath",""))' "$line")"
        uid_key="$(python3 -c 'import json,sys; d=json.loads(sys.argv[1]); print(d.get("uidGid",""))' "$line")"
        if [[ -n "$role_id" ]]; then
            [[ -n "${singleton_seen[$role_id]:-}" ]] || {
                printf 'Missing required singleton role %s in hostRoles for the active composition.\n' "$role_id" >&2
                return 1
            }
            if [[ -n "$export_key" ]]; then
                configured="$(k3s_export_host "$file" "$export_key")"
                [[ -n "$configured" ]] || {
                    printf 'exportHosts.%s is required for active role %s.\n' "$export_key" "$role_id" >&2
                    return 1
                }
                if [[ "$configured" != "${singleton_seen[$role_id]}" ]]; then
                    printf 'exportHosts.%s (%s) disagrees with hostRoles %s (%s).\n' "$export_key" "$configured" "$role_id" "${singleton_seen[$role_id]}" >&2
                    return 1
                fi
            fi
        fi
        if [[ -n "$host_path_key" ]]; then
            path_value="$(k3s_host_path "$file" "$host_path_key")"
            [[ -n "$path_value" && "$path_value" == /* ]] || {
                printf 'hostPaths.%s must be an absolute path for the active composition.\n' "$host_path_key" >&2
                return 1
            }
        fi
        if [[ -n "$uid_key" ]]; then
            uid_value="$(k3s_uid_gid "$file" "$uid_key")"
            [[ "$uid_value" =~ ^[0-9]+:[0-9]+$ ]] || {
                printf 'uidGid.%s must be UID:GID for the active composition (got %q).\n' "$uid_key" "$uid_value" >&2
                return 1
            }
        fi
    done < <(printf '%s\n' "${active_infra[@]}")
    return 0
}

k3s_host_in_roles_map() {
    local file="$1" host="$2" candidate hosts
    hosts="$(k3s_hosts "$file")" || return 1
    while IFS= read -r candidate; do
        [[ "$candidate" == "$host" ]] && return 0
    done <<<"$hosts"
    return 1
}
