#!/usr/bin/env bash
#
# scripts/lib/key-ops.sh
#
# Shared helpers for deployment auth-key maintenance scripts. Source this
# file; defines functions only. Callers set PROJECT_DIR, SUBMODULE_DIR,
# ENV_FILE, HOST_AUTH_KEY_DIR, BACKUP_DIR, and source logging/env helpers.
#
# Host key directory marker: pending-operation.json (owned by the auth CLI).
# Script run state lives outside the key directory under .state/key-ops/.


# Shared provision validation/no-op check. Call under the key-operation lock
# before creating any run state. Prints "noop" when valid completed keys exist
# (keys.json + exactly one active KID + referenced non-symlink 0600 .pem files,
# no pending marker/sentinel/run state/unexpected files), prints "absent" when
# no keys.json and no stray key files exist, and fails closed with diagnostics
# for invalid/conflicting state. Never generates keys or repairs metadata.
key_ops_provision_noop_status() {
    local dir="${1:?key_ops_provision_noop_status: key dir required}"
    local state_dir
    [[ -d "$dir" ]] || {
        printf 'Auth key directory is missing: %s\n' "$dir" >&2
        return 1
    }
    [[ ! -e "${dir}/pending-operation.json" ]] || {
        printf 'Auth key provision no-op refused: pending-operation.json exists in %s.\n' "$dir" >&2
        return 1
    }
    [[ ! -e "${dir}/.k3s-operation-sentinel" ]] || {
        printf 'Auth key provision no-op refused: leftover .k3s-operation-sentinel exists in %s.\n' "$dir" >&2
        return 1
    }
    state_dir="$(key_ops_state_dir)"
    if [[ -d "$state_dir" ]]; then
        shopt -s nullglob
        local states=("$state_dir"/*.json)
        shopt -u nullglob
        if (( ${#states[@]} > 0 )); then
            printf 'Auth key provision no-op refused: run state exists in %s.\n' "$state_dir" >&2
            return 1
        fi
    fi
    if [[ ! -e "${dir}/keys.json" && ! -L "${dir}/keys.json" ]]; then
        local stray
        while IFS= read -r stray; do
            [[ -n "$stray" ]] || continue
            [[ "$(basename "$stray")" == ".key-ops.lock" ]] && continue
            printf 'Auth key provision refused: key directory has unexpected file without keys.json: %s\n' "$stray" >&2
            return 1
        done < <(find "$dir" -maxdepth 1 -mindepth 1 -print)
        printf 'absent'
        return 0
    fi
    [[ -f "${dir}/keys.json" && ! -L "${dir}/keys.json" ]] || {
        printf 'Auth key provision no-op refused: keys.json is missing or not a regular non-symlink file.\n' >&2
        return 1
    }
    [[ "$(stat -c '%a' "${dir}/keys.json")" == "600" ]] || {
        printf 'Auth key provision no-op refused: keys.json must be mode 0600.\n' >&2
        return 1
    }
    command -v python3 >/dev/null 2>&1 || {
        printf 'Auth key provision no-op requires python3 for keys.json validation.\n' >&2
        return 1
    }
    local rc=0
    python3 - "${dir}/keys.json" <<'PYKEY' || rc=$?
import json, re, sys
path = sys.argv[1]
try:
    with open(path, encoding="utf-8") as handle:
        data = json.load(handle)
except Exception as exc:
    print(f"Auth key provision no-op refused: keys.json is not valid JSON: {exc}", file=sys.stderr)
    sys.exit(1)
if not isinstance(data, dict):
    print("Auth key provision no-op refused: keys.json must be a JSON object.", file=sys.stderr)
    sys.exit(1)
if data.get("version") != 1:
    print("Auth key provision no-op refused: keys.json version must be 1.", file=sys.stderr)
    sys.exit(1)
active = data.get("activeKid")
if not isinstance(active, str) or not re.match(r"^[A-Za-z0-9_-]+$", active):
    print("Auth key provision no-op refused: keys.json activeKid is invalid.", file=sys.stderr)
    sys.exit(1)
keys = data.get("keys")
if not isinstance(keys, list) or not keys:
    print("Auth key provision no-op refused: keys.json keys must be a non-empty list.", file=sys.stderr)
    sys.exit(1)
seen = set()
active_count = 0
for entry in keys:
    if not isinstance(entry, dict):
        print("Auth key provision no-op refused: keys.json key entry is not an object.", file=sys.stderr)
        sys.exit(1)
    kid = entry.get("kid")
    status = entry.get("status")
    if not isinstance(kid, str) or not re.match(r"^[A-Za-z0-9_-]+$", kid):
        print("Auth key provision no-op refused: keys.json contains an invalid kid.", file=sys.stderr)
        sys.exit(1)
    if kid in seen:
        print(f"Auth key provision no-op refused: duplicate kid {kid}.", file=sys.stderr)
        sys.exit(1)
    seen.add(kid)
    if status not in ("active", "retiring", "retired"):
        print(f"Auth key provision no-op refused: invalid status for kid {kid}.", file=sys.stderr)
        sys.exit(1)
    if status == "active":
        active_count += 1
if active_count != 1:
    print("Auth key provision no-op refused: keys.json must have exactly one active key.", file=sys.stderr)
    sys.exit(1)
if active not in seen:
    print("Auth key provision no-op refused: activeKid is not present in keys.", file=sys.stderr)
    sys.exit(1)
active_entries = [e for e in keys if e.get("kid") == active and e.get("status") == "active"]
if len(active_entries) != 1:
    print("Auth key provision no-op refused: activeKid must be the active key entry.", file=sys.stderr)
    sys.exit(1)
PYKEY
    (( rc == 0 )) || return 1
    local kid expected=false
    declare -A referenced=()
    while IFS= read -r kid; do
        [[ -n "$kid" ]] || continue
        referenced["$kid"]=1
        [[ -f "${dir}/${kid}.pem" && ! -L "${dir}/${kid}.pem" ]] || {
            printf 'Auth key provision no-op refused: referenced key file missing or not regular: %s/%s.pem\n' "$dir" "$kid" >&2
            return 1
        }
        [[ "$(stat -c '%a' "${dir}/${kid}.pem")" == "600" ]] || {
            printf 'Auth key provision no-op refused: key file must be mode 0600: %s/%s.pem\n' "$dir" "$kid" >&2
            return 1
        }
        expected=true
    done < <(grep -oE '"kid"[[:space:]]*:[[:space:]]*"[^"]+"' "${dir}/keys.json" |
        sed -E 's/.*"([^"]+)"$/\1/' | sort -u)
    [[ "$expected" == true ]] || {
        printf 'Auth key provision no-op refused: keys.json references no keys.\n' >&2
        return 1
    }
    local entry base
    while IFS= read -r entry; do
        [[ -n "$entry" ]] || continue
        base="$(basename "$entry")"
        case "$base" in
            keys.json|.key-ops.lock) ;;
            *.pem)
                [[ -n "${referenced[${base%.pem}]:-}" ]] || {
                    printf 'Auth key provision no-op refused: unexpected unreferenced key file %s.\n' "$entry" >&2
                    return 1
                }
                ;;
            *)
                printf 'Auth key provision no-op refused: unexpected file in key directory: %s\n' "$entry" >&2
                return 1
                ;;
        esac
        [[ ! -L "$entry" ]] || {
            printf 'Auth key provision no-op refused: symlink in key directory: %s\n' "$entry" >&2
            return 1
        }
        [[ ! -d "$entry" ]] || {
            printf 'Auth key provision no-op refused: unexpected directory in key directory: %s\n' "$entry" >&2
            return 1
        }
    done < <(find "$dir" -maxdepth 1 -mindepth 1 -print)
    printf 'noop'
}

key_ops_lock_path() {
    printf '%s/.key-ops.lock' "$HOST_AUTH_KEY_DIR"
}

# Shared script-level key-operation lock. Both key mutation scripts and backup
# key-archive capture serialize on this file in the key directory so they see
# the same lock across Compose and K3s key-host containers.
key_ops_lock() {
    local timeout="${1:-60}" lock
    lock="$(key_ops_lock_path)"
    [[ -d "$HOST_AUTH_KEY_DIR" ]] || {
        printf 'Auth key directory is missing: %s\n' "$HOST_AUTH_KEY_DIR" >&2
        return 1
    }
    if [[ ! -e "$lock" ]]; then
        (umask 077; : >"$lock") || return 1
        chmod 600 "$lock" || return 1
    fi
    exec 8>"$lock" || return 1
    if ! flock -w "$timeout" 8; then
        { exec 8>&-; } 2>/dev/null || true
        printf 'Key-operation lock is busy (%s); another key operation or archive capture is in progress.\n' "$lock" >&2
        return 1
    fi
    KEY_OPS_LOCK_HELD=true
}

key_ops_unlock() {
    if [[ "${KEY_OPS_LOCK_HELD:-false}" == "true" ]]; then
        flock -u 8 2>/dev/null || true
        { exec 8>&-; } 2>/dev/null || true
        KEY_OPS_LOCK_HELD=false
    fi
}

key_ops_state_dir() {
    printf '%s/.state/key-ops' "${SUBMODULE_DIR:-${PROJECT_DIR}}"
}

key_ops_new_operation_id() {
    local kind="$1" rand
    rand="$(od -An -N4 -tx1 /dev/urandom | tr -d ' \n')"
    printf '%s-%s-%s' "$(date -u +%Y%m%dT%H%M%SZ)" "$kind" "$rand"
}

key_ops_run_state_path() {
    printf '%s/%s.json' "$(key_ops_state_dir)" "$1"
}

key_ops_write_run_state() {
    local operation_id="$1" kind="$2" phase="$3" archive_done="${4:-false}" path tmp
    path="$(key_ops_run_state_path "$operation_id")"
    mkdir -p "$(key_ops_state_dir)"
    tmp="$(mktemp "${path}.XXXXXX")"
    printf '{"operationId":"%s","kind":"%s","phase":"%s","archiveDone":%s}\n' \
        "$operation_id" "$kind" "$phase" "$archive_done" >"$tmp"
    chmod 600 "$tmp"
    mv -f "$tmp" "$path"
}

key_ops_read_run_state_field() {
    local operation_id="$1" field="$2" path
    path="$(key_ops_run_state_path "$operation_id")"
    [[ -f "$path" ]] || return 1
    sed -nE "s/.*\"${field}\"[[:space:]]*:[[:space:]]*\"?([^\",}]+)\"?.*/\1/p" "$path" | head -n 1
}

key_ops_remove_run_state() {
    rm -f "$(key_ops_run_state_path "$1")"
}

key_ops_marker_path() {
    printf '%s/pending-operation.json' "$HOST_AUTH_KEY_DIR"
}

key_ops_fail_closed_state() {
    local marker run_state_dir
    marker="$(key_ops_marker_path)"
    run_state_dir="$(key_ops_state_dir)"
    if [[ -e "$marker" ]] && [[ ! -d "$run_state_dir" || -z "$(ls -A "$run_state_dir" 2>/dev/null)" ]]; then
        printf 'Named recovery action: a pending-operation marker exists in %s but no script run state exists. Do not start a new operation; restore the matching run-state file under %s (or contact the operator) and rerun the same operation.\n' "$HOST_AUTH_KEY_DIR" "$run_state_dir" >&2
        return 1
    fi
    return 0
}

key_ops_resolve_recipient() {
    local recipient="${AUTH_KEY_ARCHIVE_RECIPIENT:-${AGE_RECIPIENT:-}}"
    [[ -n "$recipient" ]] || {
        printf 'AUTH_KEY_ARCHIVE_RECIPIENT (age public recipient) is required to capture the encrypted auth key archive.\n' >&2
        return 1
    }
    printf '%s' "$recipient"
}

key_ops_recipient_fingerprint() {
    local recipient="$1"
    printf '%s' "$recipient" | sha256sum | cut -d' ' -f1
}

key_ops_capture_archive() {
    local operation_id="$1" kind="$2" backup_window="${3:-}"
    if [[ "${KEY_OPS_LOCK_HELD:-false}" == "true" ]]; then
        key_ops_capture_archive_locked "$operation_id" "$kind" "$backup_window"
        return $?
    fi
    local rc=0
    key_ops_lock 60 || return 1
    key_ops_capture_archive_locked "$operation_id" "$kind" "$backup_window" || rc=$?
    key_ops_unlock
    return "$rc"
}

key_ops_capture_archive_locked() {
    local operation_id="$1" kind="$2" backup_window="${3:-}"
    local recipient fingerprint key_dir staging archive entry_id entry_file now
    recipient="$(key_ops_resolve_recipient)" || return 1
    fingerprint="$(key_ops_recipient_fingerprint "$recipient")"
    key_dir="$HOST_AUTH_KEY_DIR"
    [[ -f "${key_dir}/keys.json" ]] || {
        printf 'Missing %s/keys.json; cannot capture key archive.\n' "$key_dir" >&2
        return 1
    }
    [[ ! -e "${key_dir}/pending-operation.json" ]] || {
        printf 'Refusing to archive while pending-operation.json exists in %s.\n' "$key_dir" >&2
        return 1
    }
    command -v age >/dev/null 2>&1 || {
        printf 'age is required to encrypt the auth key archive.\n' >&2
        return 1
    }
    mkdir -p "${BACKUP_DIR}/artifacts/keys" "${BACKUP_DIR}/catalog/entries"
    chmod 700 "$BACKUP_DIR" "${BACKUP_DIR}/artifacts" "${BACKUP_DIR}/artifacts/keys" "${BACKUP_DIR}/catalog" "${BACKUP_DIR}/catalog/entries" 2>/dev/null || true
    staging="$(mktemp -d "${TMPDIR:-/tmp}/key-archive.XXXXXX")"
    # Copy metadata first, then exactly its referenced .pem files; detect
    # mid-copy changes by re-validating metadata hash before sealing.
    cp -p "${key_dir}/keys.json" "${staging}/keys.json"
    local before_hash after_hash kid
    before_hash="$(sha256sum "${key_dir}/keys.json" | cut -d' ' -f1)"
    while IFS= read -r kid; do
        [[ -n "$kid" ]] || continue
        [[ "$kid" =~ ^[A-Za-z0-9_-]+$ ]] || {
            printf 'Auth key metadata contains an invalid KID: %s\n' "$kid" >&2
            rm -rf "$staging"
            return 1
        }
        [[ -f "${key_dir}/${kid}.pem" && ! -L "${key_dir}/${kid}.pem" ]] || {
            printf 'Referenced key file missing or not regular: %s/%s.pem\n' "$key_dir" "$kid" >&2
            rm -rf "$staging"
            return 1
        }
        cp -p "${key_dir}/${kid}.pem" "${staging}/${kid}.pem"
    done < <(grep -oE '\"kid\"[[:space:]]*:[[:space:]]*\"[^\"]+\"' "${key_dir}/keys.json" | sed -E 's/.*\"([^\"]+)\"$/\1/' | sort -u)
    [[ -f "${staging}/keys.json" ]] || { rm -rf "$staging"; return 1; }
    if ! find "$staging" -maxdepth 1 -type f -name '*.pem' | grep -q .; then
        printf 'Auth key metadata references no key files.\n' >&2
        rm -rf "$staging"
        return 1
    fi
    after_hash="$(sha256sum "${key_dir}/keys.json" | cut -d' ' -f1)"
    [[ "$before_hash" == "$after_hash" ]] || {
        printf 'Auth key metadata changed during archive capture; aborting.\n' >&2
        rm -rf "$staging"
        return 1
    }
    [[ ! -e "${key_dir}/pending-operation.json" ]] || {
        printf 'pending-operation.json appeared during archive capture; aborting.\n' >&2
        rm -rf "$staging"
        return 1
    }
    archive="${BACKUP_DIR}/artifacts/keys/key_archive_${operation_id}.tar.gz.age"
    tar -C "$staging" -czf - . 2>/dev/null | age -r "$recipient" -o "$archive.tmp" || {
        rm -rf "$staging"
        rm -f "$archive.tmp"
        return 1
    }
    rm -rf "$staging"
    mv -f "$archive.tmp" "$archive"
    chmod 600 "$archive"
    local archive_sha archive_size
    archive_sha="$(sha256sum "$archive" | cut -d' ' -f1)"
    archive_size="$(stat -c '%s' "$archive")"
    now="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
    entry_id="${operation_id}"
    entry_file="${BACKUP_DIR}/catalog/entries/${entry_id}.json"
    local tmp_entry
    tmp_entry="$(mktemp "${entry_file}.XXXXXX")"
    # KIDs are recorded as a simple array of strings from metadata.
    local kids
    kids="$(grep -oE '"kid"[[:space:]]*:[[:space:]]*"[^"]+"' "${key_dir}/keys.json" | sed -E 's/.*"([^"]+)"$/"\1"/' | paste -sd, -)"
    [[ -n "$kids" ]] || kids=""
    printf '{"entryType":"key-operation","keyArchiveId":"%s","operationId":"%s","kind":"%s","captureTime":"%s","kids":[%s],"ageRecipientFingerprint":"%s","backupWindowId":"%s","artifact":{"path":"artifacts/keys/%s","sha256":"%s","size":%s}}\n' \
        "$entry_id" "$operation_id" "$kind" "$now" "$kids" "$fingerprint" "$backup_window" "$(basename "$archive")" "$archive_sha" "$archive_size" >"$tmp_entry"
    chmod 600 "$tmp_entry"
    mv -f "$tmp_entry" "$entry_file"
    printf '%s\n' "$entry_file"
}

key_ops_verify_jwks_replicas() {
    local required_active_kid="${1:-}"
    # Wait for the auth service healthcheck, then verify the public JWKS when a
    # local curl binary and public endpoint are available. The domain endpoint
    # is the source of truth; if curl is unavailable, report that verification
    # must be completed from an operator host.
    if ! command -v curl >/dev/null 2>&1; then
        printf 'curl unavailable; verify JWKS manually at https://%s/.well-known/jwks.json\n' "${DOMAIN:-}" >&2
        return 0
    fi
    local url="https://${DOMAIN}/.well-known/jwks.json" attempt=1 body
    while (( attempt <= 10 )); do
        attempt=$((attempt + 1))
        if body="$(curl -fsS --max-time 10 "$url" 2>/dev/null)"; then
            if [[ -n "$required_active_kid" && "$body" != *"\"$required_active_kid\""* ]]; then
                printf 'JWKS at %s does not yet expose active KID %s; retrying...\n' "$url" "$required_active_kid" >&2
                sleep 2
                continue
            fi
            printf '%s' "$body"
            return 0
        fi
        sleep 2
    done
    printf 'Could not verify JWKS at %s after auth restart.\n' "$url" >&2
    return 1
}
