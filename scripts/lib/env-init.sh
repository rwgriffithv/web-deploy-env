#!/usr/bin/env bash
#
# scripts/lib/env-init.sh
#
# Env-file write helpers. Source this file; it defines functions only and has
# no side effects. Callers keep their own `set -euo pipefail`.
#
# Requires: env.sh (env_value) and logging.sh (info, fail).
#
#   random_hex
#   persist_env_value <file> <key> <value>
#   ensure_env_secret <file> <key>
#   init_env_file_from_example <example> <target>
#   init_env_file_from_examples <target> <example>...
#   append_missing_env_keys <example> <target>
#   init_deployment_env_files <submodule-dir> <project-dir>
#       Initialize the complete deployment env-file set from the authoritative
#       deploy/compose examples and ensure generated deployment secrets/DSNs.
#
# Values are single-line. Callers pass machine-generated values (hex secrets,
# slugs) or values already valid for `.env` syntax. Values needing spaces, `#`,
# or `$` are quoted by the caller per env.md.
#
# Example files own their values: required active assignments ship empty, and
# `init_env_file_from_example` copies the example bytes verbatim.
# `init_env_file_from_examples` combines co-owned template sources verbatim
# (for example a toolkit template followed by the parent example).

random_hex() {
    local value
    if command -v openssl >/dev/null 2>&1; then
        value="$(openssl rand -hex 32)"
    else
        value="$(od -An -N32 -tx1 /dev/urandom | tr -d ' \n')"
    fi
    if [[ ! "$value" =~ ^[0-9a-f]{64}$ ]]; then
        printf 'Unable to generate a 32-byte hex value.\n' >&2
        return 1
    fi
    printf '%s' "$value"
}

# Replace an existing assignment, otherwise the first commented assignment for
# the key, otherwise append. The file is created with mode 600 when absent.
# `export KEY=` is preserved.
persist_env_value() {
    local file="${1:?persist_env_value: file required}"
    local key="${2:?persist_env_value: key required}"
    local value="${3:?persist_env_value: value required}"
    local escaped tmp

    [[ "$key" =~ ^[A-Za-z_][A-Za-z0-9_]*$ ]] ||
        fail "Invalid env key '${key}'."
    [[ "$value" != *$'\n'* ]] ||
        fail "${key} must be a single-line value."

    if [[ -e "$file" || -L "$file" ]]; then
        [[ -f "$file" ]] || fail "${file} exists but is not a regular file."
    else
        # Create and populate the file in one atomic move. Creating an empty
        # file first and writing later could leave an empty env file behind,
        # which copy-on-create would then refuse to populate.
        tmp="$(mktemp "${file}.XXXXXX")" || fail "Could not create ${file}."
        chmod 600 "$tmp" || {
            rm -f "$tmp"
            fail "Could not set mode 600 on ${file}."
        }
        printf '%s=%s\n' "$key" "$value" >"$tmp" || {
            rm -f "$tmp"
            fail "Could not write ${key} to ${file}."
        }
        mv -f "$tmp" "$file" || {
            rm -f "$tmp"
            fail "Could not create ${file}."
        }
        chmod 600 "$file" || fail "Could not set mode 600 on ${file}."
        return 0
    fi

    # Escape sed replacement metacharacters so any single-line value is safe.
    escaped="$(printf '%s' "$value" | sed -e 's/[\\&|]/\\&/g')"
    if grep -qE "^[[:space:]]*(export )?${key}=" "$file"; then
        sed -i -E "s|^([[:space:]]*(export )?${key})=.*$|\1=${escaped}|" "$file" ||
            fail "Could not update ${key} in ${file}."
    elif grep -qE "^[[:space:]]*#[[:space:]]*${key}=" "$file"; then
        # Fill the first commented assignment in place, preserving the file's
        # organization. Use ENVIRON so awk does not interpret escapes.
        tmp="$(mktemp "${file}.XXXXXX")" || fail "Could not create a temporary file for ${file}."
        if ! KEYVAL="$value" awk -v key="$key" '
            !done && $0 ~ "^[[:space:]]*#[[:space:]]*" key "=" {
                print key "=" ENVIRON["KEYVAL"]
                done = 1
                next
            }
            { print }
        ' "$file" >"$tmp"; then
            rm -f "$tmp"
            fail "Could not update ${key} in ${file}."
        fi
        chmod 600 "$tmp" || {
            rm -f "$tmp"
            fail "Could not set mode 600 on a temporary file for ${file}."
        }
        mv -f "$tmp" "$file" || {
            rm -f "$tmp"
            fail "Could not replace ${file}."
        }
    else
        # A hand-edited file may not end with a newline. Without this guard the
        # first appended key would be glued to the previous line and corrupt it.
        if [[ -s "$file" && -n "$(tail -c 1 "$file")" ]]; then
            printf '\n' >>"$file" || fail "Could not append to ${file}."
        fi
        printf '%s=%s\n' "$key" "$value" >>"$file" ||
            fail "Could not append ${key} to ${file}."
    fi
    chmod 600 "$file" || fail "Could not set mode 600 on ${file}."
}

# Generate a secret only when the key is missing or empty. A non-empty value is
# never overwritten. A commented assignment is filled in place; otherwise the
# key is appended.
ensure_env_secret() {
    local file="${1:?ensure_env_secret: file required}"
    local key="${2:?ensure_env_secret: key required}"
    local value secret

    value="$(env_value "$file" "$key" || true)"
    if [[ -n "$value" ]]; then
        return 0
    fi
    secret="$(random_hex)" || fail "Could not generate ${key} in ${file}."
    persist_env_value "$file" "$key" "$secret"
    info "Generated ${key} in $(basename -- "$file")."
}

# Create the real env file from one or more examples when the target is absent.
# Each example is copied verbatim in order, with a blank line between non-empty
# sources; required active assignments ship empty in the examples. An existing
# target is only re-moded to 600; its bytes are never changed.
init_env_file_from_examples() {
    local target="${1:?init_env_file_from_examples: target required}"
    shift
    local primary example tmp has_content=false

    (( $# > 0 )) || fail "init_env_file_from_examples: at least one example required."
    primary="$1"
    for example in "$@"; do
        [[ -f "$example" ]] || fail "Missing env example: ${example}."
    done

    if [[ -e "$target" ]]; then
        [[ -f "$target" ]] || fail "${target} exists but is not a regular file."
        chmod 600 "$target" || fail "Could not set mode 600 on ${target}."
        info "Using existing ${target}."
        return 0
    fi

    tmp="$(mktemp "${target}.XXXXXX")" || fail "Could not create a temporary file for ${target}."
    for example in "$@"; do
        [[ -s "$example" ]] || continue
        if [[ "$has_content" == true ]]; then
            if [[ -n "$(tail -c 1 "$tmp")" ]]; then
                printf '\n' >>"$tmp" || {
                    rm -f "$tmp"
                    fail "Could not write a temporary file for ${target}."
                }
            fi
            printf '\n' >>"$tmp" || {
                rm -f "$tmp"
                fail "Could not write a temporary file for ${target}."
            }
        fi
        if ! cat -- "$example" >>"$tmp"; then
            rm -f "$tmp"
            fail "Could not read ${example}."
        fi
        has_content=true
    done
    chmod 600 "$tmp" || {
        rm -f "$tmp"
        fail "Could not set mode 600 on a temporary file for ${target}."
    }
    mv -f "$tmp" "$target" || {
        rm -f "$tmp"
        fail "Could not create ${target} from ${primary}."
    }
    info "Created ${target} from $(basename -- "$primary")."
}

# Create the real env file from its single example when the target is absent.
# The example is copied verbatim; required active assignments ship empty in the
# example. An existing target is only re-moded to 600; its bytes are never
# changed.
init_env_file_from_example() {
    local example="${1:?init_env_file_from_example: example required}"
    local target="${2:?init_env_file_from_example: target required}"
    init_env_file_from_examples "$target" "$example"
}

# Add active keys from an example that the target does not define. Existing
# values, comments, and order are preserved; added keys are empty. The target
# must already exist (toolkit bootstrap creates it). Atomic and idempotent.
# Reads keys with env.sh's parser so `export` and whitespace forms agree with
# every other consumer.
append_missing_env_keys() {
    local example="${1:?append_missing_env_keys: example required}"
    local target="${2:?append_missing_env_keys: target required}"
    local line key added=0 present=" " tmp

    [[ -f "$example" ]] || fail "Missing env example: ${example}."
    [[ -e "$target" ]] || fail "Missing ${target}; run the toolkit bootstrap first."
    [[ -f "$target" ]] || fail "${target} exists but is not a regular file."

    while IFS= read -r line || [[ -n "$line" ]]; do
        parse_env_line "$line" || continue
        present+="${ENV_KEY} "
    done <"$target"

    tmp="$(mktemp "${target}.XXXXXX")" || fail "Could not create a temporary file for ${target}."
    if ! cp -- "$target" "$tmp"; then
        rm -f "$tmp"
        fail "Could not read ${target}."
    fi

    while IFS= read -r line || [[ -n "$line" ]]; do
        parse_env_line "$line" || continue
        key="$ENV_KEY"
        [[ -n "$key" ]] || continue
        [[ "$present" == *" ${key} "* ]] && continue
        if [[ -s "$tmp" && -n "$(tail -c 1 "$tmp")" ]]; then
            printf '\n' >>"$tmp" || {
                rm -f "$tmp"
                fail "Could not append to ${target}."
            }
        fi
        printf '%s=\n' "$key" >>"$tmp" || {
            rm -f "$tmp"
            fail "Could not append ${key} to ${target}."
        }
        present+="${key} "
        added=$((added + 1))
    done <"$example"

    if ((added > 0)); then
        chmod 600 "$tmp" || {
            rm -f "$tmp"
            fail "Could not set mode 600 on ${target}."
        }
        mv -f "$tmp" "$target" || {
            rm -f "$tmp"
            fail "Could not replace ${target}."
        }
        info "Added ${added} missing key(s) to $(basename -- "$target")."
    else
        rm -f "$tmp"
        chmod 600 "$target" || fail "Could not set mode 600 on ${target}."
        info "No missing keys in $(basename -- "$target")."
    fi
}

# Generate a per-service PostgreSQL DSN when the target key is missing/empty.
ensure_deployment_env_db_dsn() {
    local file="$1" key="$2" role="$3" db="$4" password_key="$5" password current
    current="$(env_value "$file" "$key" || true)"
    [[ -n "$current" ]] && return 0
    password="$(env_value "$file" "$password_key" || true)"
    [[ -n "$password" ]] || fail "${password_key} is required to build ${key}."
    persist_env_value "$file" "$key" "postgres://${role}:${password}@postgres:5432/${db}?sslmode=disable"
    info "Generated ${key} in $(basename -- "$file")."
}

# Create the full deployment env-file set from the authoritative examples and
# ensure generated secrets/DSNs in the owning file. Shared by Compose and K3s
# bootstrap so both deployment paths provision the same env contract.
init_deployment_env_files() {
    local submodule_dir="${1:?init_deployment_env_files: submodule dir required}"
    local project_dir="${2:?init_deployment_env_files: project dir required}"
    shift 2
    local -a selected=("$@")
    local catalog="${submodule_dir}/deploy/service-catalog.json"
    local examples="${submodule_dir}/deploy/compose"
    local lib_dir="${submodule_dir}/scripts/lib"
    # Load the shared parser and catalog query API; this function owns the
    # selection-plan execution for both Compose and K3s bootstrap.
    # shellcheck disable=SC1091
    source "${lib_dir}/env.sh"
    # shellcheck disable=SC1091
    source "${lib_dir}/catalog.sh"

    local entry file example parent_example project_example
    while IFS= read -r entry; do
        [[ -n "$entry" ]] || continue
        file="$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])["file"])' "$entry")"
        example="$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])["example"])' "$entry")"
        parent_example="$(python3 -c 'import json,sys; print(json.loads(sys.argv[1]).get("parentExample",""))' "$entry")"
        local parent_mode
        parent_mode="$(python3 -c 'import json,sys; print(json.loads(sys.argv[1]).get("parentExampleMode","append"))' "$entry")"
        project_example=""
        if [[ -n "$parent_example" && -f "${project_dir}/${parent_example}" ]]; then
            project_example="${project_dir}/${parent_example}"
        fi
        if [[ -n "$project_example" && "$parent_mode" == "replace" ]]; then
            init_env_file_from_example "$project_example" "${project_dir}/${file}"
        elif [[ -n "$project_example" ]]; then
            init_env_file_from_examples "${project_dir}/${file}" "${examples}/${example}" "$project_example"
        else
            init_env_file_from_example "${examples}/${example}" "${project_dir}/${file}"
        fi
    done < <(catalog_env_files "$catalog" "${selected[@]}")

    local kind key kind_file
    while IFS= read -r entry; do
        [[ -n "$entry" ]] || continue
        kind="$(python3 -c 'import json,sys; print(json.loads(sys.argv[1]).get("kind",""))' "$entry")"
        file="$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])["file"])' "$entry")"
        key="$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])["key"])' "$entry")"
        kind_file="${project_dir}/${file}"
        case "$kind" in
            secret)
                ensure_env_secret "$kind_file" "$key"
                ;;
            dsn)
                local role database password_key
                role="$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])["role"])' "$entry")"
                database="$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])["database"])' "$entry")"
                password_key="$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])["passwordKey"])' "$entry")"
                ensure_deployment_env_db_dsn "$kind_file" "$key" "$role" "$database" "$password_key"
                ;;
            *)
                fail "Unsupported env generation kind '${kind}' in catalog plan."
                ;;
        esac
    done < <(catalog_env_generations "$catalog" "${selected[@]}")

    local warn_key
    while IFS= read -r warn_key; do
        [[ -n "$warn_key" ]] || continue
        if ! env_value "${project_dir}/.env" "$warn_key" >/dev/null 2>&1; then
            warn "${warn_key} is not set in .env (required before deploying/backing up)."
        fi
    done < <(catalog_get "$catalog" "env.operatorWarnings")
}
