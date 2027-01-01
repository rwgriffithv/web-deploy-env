#!/usr/bin/env bash
#
# scripts/lib/k3s-config.sh
#
# K3s configuration/values parsing and declared host-role validation helpers.
# Source this file; defines functions only. It parses the framework values map
# (hostRoles, exportHosts, hostPaths, composition.services, imageDigests, backup)
# with yq when available and a small indentation-aware awk fallback.
# k3s_backup_config_init requires backup-config.sh (backup_config_init).

k3s_role_valid() {
    local role="$1"
    local allowed_roles="k3s-control-plane k3s-agent nfs-media-export nfs-backup-export oci-registry-host auth-key-host backup-timer-host"
    [[ " $allowed_roles " == *" $role "* ]]
}

k3s_values_awk() {
    local file="$1" section="$2" key="$3" mode="${4:-scalar}"
    awk -v section="$section" -v key="$key" -v mode="$mode" '
        function trim(s) { sub(/^[[:space:]]+/, "", s); sub(/[[:space:]]+$/, "", s); return s }
        function unquote(s) {
            s = trim(s)
            if (s ~ /^".*"$/ || s ~ /^'"'"'.*'"'"'$/) s = substr(s, 2, length(s) - 2)
            return s
        }
        {
            line = $0
            sub(/[[:space:]]*#.*$/, "", line)
            if (line ~ /^[[:space:]]*$/) next
            if (line ~ "^" section ":") { in_sec = 1; next }
            if (in_sec && line ~ /^[^[:space:]]/) { in_sec = 0 }
            if (!in_sec) next
            if (key == "") {
                if (mode == "list") {
                    t = trim(line)
                    if (t ~ /^\[/) { gsub(/^\[|\]$/, "", t); split(t, parts, ","); for (i = 1; i <= length(parts); i++) print unquote(parts[i]) }
                    else if (t ~ /^- /) { sub(/^- /, "", t); print unquote(t) }
                }
                next
            }
            if (line ~ "^  " key ":") {
                v = line
                sub("^  " key ":[[:space:]]*", "", v)
                sub(/[[:space:]]*#.*$/, "", v)
                if (v ~ /^\[/) {
                    gsub(/^\[|\]$/, "", v)
                    split(v, parts, ",")
                    for (i = 1; i <= length(parts); i++) print unquote(parts[i])
                } else if (v != "") {
                    print unquote(v)
                } else {
                    in_key = 1
                    next
                }
            }
            if (in_key) {
                if (line ~ /^    - /) {
                    v = line
                    sub(/^    - /, "", v)
                    print unquote(v)
                } else if (line ~ /^  [^ ]/) {
                    in_key = 0
                }
            }
        }
    ' "$file"
}

k3s_composition_services() {
    local file="$1"
    if command -v yq >/dev/null 2>&1; then
        yq -r '.composition.services[]' "$file" 2>/dev/null
    else
        k3s_values_awk "$file" composition services list
    fi
}

# Single owner for declared host ordering, bare-key grammar, and duplicate
# rejection. Hostnames must be bare YAML map keys matching
# [A-Za-z0-9][A-Za-z0-9._-]*; quoted/non-grammar keys and duplicates fail closed.
k3s_hosts() {
    local file="$1"
    [[ -f "$file" ]] || {
        printf 'K3s values file not found: %s\n' "$file" >&2
        return 1
    }
    awk '
        function fail(msg) { print "hostRoles: " msg > "/dev/stderr"; exit 2 }
        BEGIN { in_sec = 0; found = 0; count = 0 }
        {
            line = $0
            sub(/\r$/, "", line)
            sub(/[[:space:]]*#.*$/, "", line)
            if (line ~ /^[[:space:]]*$/) next
            if (line ~ /^hostRoles:/) {
                rest = line; sub(/^hostRoles:/, "", rest); gsub(/[[:space:]]/, "", rest)
                if (rest != "") fail("must be a block map (inline hostRoles is not supported)")
                in_sec = 1; found = 1; next
            }
            if (!in_sec) next
            if (line ~ /^[^[:space:]]/) { in_sec = 0; next }
            if (line ~ /^  [^[:space:]]/) {
                keyline = line
                sub(/[[:space:]]+$/, "", keyline)
                if (keyline !~ /^  [A-Za-z0-9][A-Za-z0-9._-]*:[[:space:]]*$/) {
                    fail("declared host key must be a bare hostname matching [A-Za-z0-9][A-Za-z0-9._-]* (got: " keyline ")")
                }
                name = keyline
                sub(/^  /, "", name)
                sub(/:.*/, "", name)
                if (seen[name]++) fail("duplicate declared host key: " name)
                print name
                count++
            }
        }
        END {
            if (!found) fail("hostRoles map is missing")
            if (count == 0) fail("hostRoles map is empty")
        }
    ' "$file"
}

k3s_host_roles() {
    local file="$1" host="$2"
    k3s_hosts "$file" >/dev/null || return 1
    if command -v yq >/dev/null 2>&1; then
        yq -r ".hostRoles[\"${host}\"][]" "$file" 2>/dev/null
    else
        awk -v host="$host" '
            function trim(s) { sub(/^[[:space:]]+/, "", s); sub(/[[:space:]]+$/, "", s); return s }
            function unquote(s) { s = trim(s); if (s ~ /^".*"$/ || s ~ /^'"'"'.*'"'"'$/) s = substr(s, 2, length(s)-2); return s }
            { line=$0; sub(/[[:space:]]*#.*$/, "", line); if (line ~ /^[[:space:]]*$/) next
              if (line ~ /^hostRoles:/) { in_sec=1; next }
              if (in_sec && line ~ /^[^[:space:]]/) { in_sec=0 }
              if (!in_sec) next
              if (line ~ /^  [A-Za-z0-9][A-Za-z0-9._-]*:/) {
                  name=line; sub(/^  /, "", name); sub(/:.*/, "", name); in_host=(name==host); next
              }
              if (in_host && line ~ /^    - /) { v=line; sub(/^    - /, "", v); print unquote(v) }
            }
        ' "$file"
    fi
}

k3s_export_host() {
    local file="$1" key="$2"
    if command -v yq >/dev/null 2>&1; then
        yq -r ".exportHosts.${key} // \"\"" "$file" 2>/dev/null
    else
        k3s_values_awk "$file" exportHosts "$key" scalar
    fi
}

k3s_host_path() {
    local file="$1" key="$2"
    if command -v yq >/dev/null 2>&1; then
        yq -r ".hostPaths.${key} // \"\"" "$file" 2>/dev/null
    else
        k3s_values_awk "$file" hostPaths "$key" scalar
    fi
}

k3s_uid_gid() {
    local file="$1" key="$2"
    if command -v yq >/dev/null 2>&1; then
        yq -r ".uidGid.${key} // \"\"" "$file" 2>/dev/null
    else
        k3s_values_awk "$file" uidGid "$key" scalar
    fi
}

k3s_image_digest() {
    local file="$1" key="$2"
    if command -v yq >/dev/null 2>&1; then
        yq -r ".imageDigests.${key} // \"\"" "$file" 2>/dev/null
    else
        k3s_values_awk "$file" imageDigests "$key" scalar
    fi
}

k3s_top_value() {
    local file="$1" key="$2"
    if command -v yq >/dev/null 2>&1; then
        yq -r ".${key} // \"\"" "$file" 2>/dev/null
        return 0
    fi
    awk -v key="$key" '
        { line=$0; sub(/[[:space:]]*#.*$/, "", line) }
        line ~ "^" key ":[[:space:]]*" {
            v=line
            sub("^" key ":[[:space:]]*", "", v)
            gsub(/^["'"'"']|["'"'"']$/, "", v)
            print v
            exit
        }
    ' "$file"
}

k3s_image_registry() {
    k3s_top_value "$1" imageRegistry
}

k3s_value() {
    k3s_top_value "$1" "$2"
}

k3s_backup_value() {
    local file="$1" key="$2"
    if command -v yq >/dev/null 2>&1; then
        yq -r ".backup.${key} // \"\"" "$file" 2>/dev/null
    else
        k3s_values_awk "$file" backup "$key" scalar
    fi
}

k3s_replicas() {
    local file="$1" key="$2"
    if command -v yq >/dev/null 2>&1; then
        yq -r ".replicas.${key} // \"\"" "$file" 2>/dev/null
    else
        k3s_values_awk "$file" replicas "$key" scalar
    fi
}

# Images owned by a K3s rollout: app release images, the selected platform
# services, and the helper/initdb images used by lifecycle Jobs.
k3s_required_images() {
    local file="$1" svc
    printf '%s\n' app caddy tunnel
    while IFS= read -r svc; do
        [[ -n "$svc" ]] && printf '%s\n' "$svc"
    done < <(k3s_composition_services "$file")
    printf '%s\n' opsTools postgresInitdb
}

# Worst-case PostgreSQL connection budget for the declared service selection
# and rendered values replicas (default chart replicas are 2).
k3s_postgres_connection_budget() {
    local file="$1" open_conns="$2" lock_conns="$3"
    shift 3
    local budget=32 replicas svc
    replicas="$(k3s_replicas "$file" app)"
    [[ -n "$replicas" ]] || replicas=2
    [[ "$replicas" =~ ^[1-9][0-9]*$ ]] ||
        { printf 'replicas.app must be a positive integer (got %q).\n' "$replicas" >&2; return 1; }
    budget=$(( budget + replicas * (open_conns + lock_conns + 1) ))
    for svc in "$@"; do
        replicas="$(k3s_replicas "$file" "$svc")"
        [[ -n "$replicas" ]] || replicas=2
        [[ "$replicas" =~ ^[1-9][0-9]*$ ]] ||
            { printf 'replicas.%s must be a positive integer (got %q).\n' "$svc" "$replicas" >&2; return 1; }
        budget=$(( budget + replicas * (open_conns + lock_conns + 1 + 1) ))
    done
    printf '%s' "$budget"
}

# Load fleet backup configuration from the K3s values file into the shared
# backup-config contract. The values file is the fleet owner; missing keys fall
# back to env/default values through backup_config_init.
k3s_backup_config_init() {
    local file="${1:?k3s_backup_config_init: values file required}"
    local period retention max_bytes
    period="$(k3s_backup_value "$file" period)"
    retention="$(k3s_backup_value "$file" retentionDays)"
    max_bytes="$(k3s_backup_value "$file" maxBytes)"
    [[ -z "$period" ]] || BACKUP_PERIOD="$period"
    [[ -z "$retention" ]] || BACKUP_RETENTION_DAYS="$retention"
    [[ -z "$max_bytes" ]] || BACKUP_MAX_BYTES="$max_bytes"
    export BACKUP_PERIOD BACKUP_RETENTION_DAYS BACKUP_MAX_BYTES
    backup_config_init
}

k3s_hosts_json() {
    local file="$1"
    k3s_hosts "$file" >/dev/null || return 1
    if command -v yq >/dev/null 2>&1; then
        yq -o=json '.hostRoles' "$file"
        return 0
    fi
    printf '{\n'
    awk '
        function trim(s) { sub(/^[[:space:]]+/, "", s); sub(/[[:space:]]+$/, "", s); return s }
        function unquote(s) { s = trim(s); if (s ~ /^".*"$/ || s ~ /^'"'"'.*'"'"'$/) s = substr(s, 2, length(s)-2); return s }
        function json_escape(s) { gsub(/\\/, "\\\\", s); gsub(/"/, "\\\"", s); return s }
        function flush_host() {
            if (host == "") return
            if (seen) printf ",\n"
            printf "  \"%s\": [", json_escape(host)
            for (i = 1; i <= count; i++) { printf "%s\"%s\"", (i>1?",":""), json_escape(roles[i]) }
            printf "]"
            seen=1; count=0
        }
        { line=$0; sub(/[[:space:]]*#.*$/, "", line); if (line ~ /^[[:space:]]*$/) next
          if (line ~ /^hostRoles:/) { in_sec=1; next }
          if (in_sec && line ~ /^[^[:space:]]/) { flush_host(); host=""; in_sec=0 }
          if (!in_sec) next
          if (line ~ /^  [A-Za-z0-9][A-Za-z0-9._-]*:/) {
              flush_host()
              host=line; sub(/^  /, "", host); sub(/:.*/, "", host); next
          }
          if (line ~ /^    - /) { v=line; sub(/^    - /, "", v); roles[++count]=unquote(v) }
        }
        END { flush_host(); printf "\n" }
    ' "$file"
    printf '}\n'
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

k3s_validate_role_topology() {
    local file="$1" host role control=0 agent=0
    local -A singleton_seen=()
    local hosts
    hosts="$(k3s_hosts "$file")" || return 1
    [[ -n "$hosts" ]] || {
        printf 'hostRoles map is missing or empty.\n' >&2
        return 1
    }
    while IFS= read -r host; do
        [[ -n "$host" ]] || continue
        local host_roles=()
        while IFS= read -r role; do
            [[ -n "$role" ]] || continue
            if ! k3s_role_valid "$role"; then
                printf 'Unknown host role "%s" for host "%s".\n' "$role" "$host" >&2
                return 1
            fi
            host_roles+=("$role")
            case "$role" in
                k3s-control-plane) control=$((control + 1)) ;;
                k3s-agent) agent=$((agent + 1)) ;;
                nfs-media-export|nfs-backup-export|oci-registry-host|auth-key-host|backup-timer-host)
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
    for role in nfs-media-export nfs-backup-export oci-registry-host auth-key-host backup-timer-host; do
        [[ -n "${singleton_seen[$role]:-}" ]] || {
            printf 'Missing required singleton role %s in hostRoles.\n' "$role" >&2
            return 1
        }
    done
    if [[ "${singleton_seen[nfs-media-export]}" == "${singleton_seen[nfs-backup-export]}" ]]; then
        printf 'nfs-media-export and nfs-backup-export must resolve to distinct hosts.\n' >&2
        return 1
    fi
    # exportHosts, when present, must agree with the roles map.
    local role_for_key
    for pair in "media:nfs-media-export" "backup:nfs-backup-export" "registry:oci-registry-host" "authKeys:auth-key-host" "backupTimer:backup-timer-host"; do
        role_for_key="${pair%%:*}"
        local role_id="${pair##*:}"
        local configured
        configured="$(k3s_export_host "$file" "$role_for_key")"
        if [[ -n "$configured" && "$configured" != "${singleton_seen[$role_id]}" ]]; then
            printf 'exportHosts.%s (%s) disagrees with hostRoles %s (%s).\n' "$role_for_key" "$configured" "$role_id" "${singleton_seen[$role_id]}" >&2
            return 1
        fi
    done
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
