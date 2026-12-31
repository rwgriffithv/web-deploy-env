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
        exec 8>&- 2>/dev/null || true
        printf 'Key-operation lock is busy (%s); another key operation or archive capture is in progress.\n' "$lock" >&2
        return 1
    fi
    KEY_OPS_LOCK_HELD=true
}

key_ops_unlock() {
    if [[ "${KEY_OPS_LOCK_HELD:-false}" == "true" ]]; then
        flock -u 8 2>/dev/null || true
        exec 8>&- 2>/dev/null || true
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
