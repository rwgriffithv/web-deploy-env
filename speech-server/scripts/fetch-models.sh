#!/usr/bin/env bash
# Fetch and verify the pinned speech model archives.
#
# Usage: fetch-models.sh [role ...]
#
# Roles default to every active entry in models.lock. Each archive is verified
# against its pinned SHA-256 before extraction. Existing directories are reused
# only when their recorded checksum matches the lock; otherwise they are
# replaced. The running service never calls this script.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SPEECH_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
LOCK_FILE="${SPEECH_DIR}/models.lock"
MODELS_DIR="${SPEECH_MODELS_DIR:-${SPEECH_DIR}/models}"

log() {
    printf '[fetch-models] %s\n' "$*"
}

fail() {
    printf '[fetch-models] error: %s\n' "$*" >&2
    exit 1
}

[[ -f "$LOCK_FILE" ]] || fail "missing lock file: $LOCK_FILE"

requested=("$@")
if [[ ${#requested[@]} -eq 0 ]]; then
    while IFS=$'\t' read -r role _rest; do
        [[ -z "$role" || "$role" == \#* ]] && continue
        requested+=("$role")
    done < "$LOCK_FILE"
fi
[[ ${#requested[@]} -gt 0 ]] || fail "models.lock contains no active entries"

command -v curl >/dev/null 2>&1 || fail "curl is required"
command -v sha256sum >/dev/null 2>&1 || fail "sha256sum is required"
command -v tar >/dev/null 2>&1 || fail "tar is required"
command -v realpath >/dev/null 2>&1 || fail "realpath is required"

mkdir -p "$MODELS_DIR"
work_dir="$(mktemp -d "${TMPDIR:-/tmp}/speech-models.XXXXXX")"
trap 'rm -rf "$work_dir"' EXIT

lookup_archive() {
    local wanted="$1" role name url sha license notice
    while IFS=$'\t' read -r role name url sha license notice; do
        [[ -z "$role" || "$role" == \#* ]] && continue
        if [[ "$role" == "$wanted" ]]; then
            ARCHIVE_NAME="$name"
            ARCHIVE_URL="$url"
            ARCHIVE_SHA="$sha"
            ARCHIVE_LICENSE="$license"
            ARCHIVE_NOTICE="$notice"
            return 0
        fi
    done < "$LOCK_FILE"
    return 1
}

verify_archive_paths() {
    local archive="$1" entry
    while IFS= read -r entry; do
        [[ -z "$entry" ]] && continue
        if [[ "$entry" == /* || "/$entry/" == *"/../"* ]]; then
            fail "archive contains an unsafe path: $entry"
        fi
    done < <(tar -tjf "$archive")
}

for role in "${requested[@]}"; do
    lookup_archive "$role" || fail "no models.lock entry for role '$role'"
    case "$role" in
        *[!a-z0-9_-]*) fail "invalid role name: $role" ;;
    esac

    destination="${MODELS_DIR}/${role}"
    marker="${destination}/.archive.sha256"
    if [[ -f "$marker" && "$(cat "$marker")" == "$ARCHIVE_SHA" ]]; then
        log "reusing ${role} (${ARCHIVE_NAME})"
        continue
    fi

    log "fetching ${role} (${ARCHIVE_NAME})"
    archive="${work_dir}/${role}.tar.bz2"
    curl --fail --location --silent --show-error \
        --retry 3 --proto '=https' --tlsv1.2 \
        --output "$archive" "$ARCHIVE_URL"
    printf '%s  %s\n' "$ARCHIVE_SHA" "$archive" | sha256sum -c - >/dev/null \
        || fail "checksum mismatch for ${role} (${ARCHIVE_NAME})"
    verify_archive_paths "$archive"

    extract_dir="${work_dir}/${role}"
    mkdir -p "$extract_dir"
    tar -xjf "$archive" -C "$extract_dir" --strip-components=1

    rm -rf "$destination"
    mkdir -p "$destination"
    cp -a "${extract_dir}/." "$destination/"
    printf '%s\n' "$ARCHIVE_SHA" > "$marker"
    log "installed ${role} at ${destination} (${ARCHIVE_LICENSE})"

    notice_path="${SPEECH_DIR}/${ARCHIVE_NOTICE}"
    notice_dest="${MODELS_DIR}/NOTICE-${role}.txt"
    if [[ ! -f "$notice_path" ]]; then
        fail "missing notice for ${role}: ${notice_path}"
    fi
    if [[ "$(realpath -m "$notice_path")" != "$(realpath -m "$notice_dest")" ]]; then
        cp "$notice_path" "$notice_dest"
    fi
done

# The notices reference this checked-in Apache-2.0 text; ship it beside the
# extracted models so the image contains the complete attribution.
license_path="${SPEECH_DIR}/models/LICENSE-APACHE-2.0.txt"
license_dest="${MODELS_DIR}/LICENSE-APACHE-2.0.txt"
[[ -f "$license_path" ]] || fail "missing model license: $license_path"
if [[ "$(realpath -m "$license_path")" != "$(realpath -m "$license_dest")" ]]; then
    cp "$license_path" "$license_dest"
fi

cp "$LOCK_FILE" "${MODELS_DIR}/models.lock"
log "models ready in ${MODELS_DIR}"
