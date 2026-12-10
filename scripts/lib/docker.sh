#!/usr/bin/env bash
#
# scripts/lib/docker.sh
#
# Docker/Compose preflight and Compose-file helpers. Source this file; it
# defines functions only and has no side effects.
#
# Requires logging.sh for `fail`.
#
#   require_docker                 Fail when Docker is missing or the daemon is
#                                  unreachable.
#   require_compose                Fail when the Compose v2 plugin is missing.
#   require_image <image> [hint]   Fail when the image is absent; `hint` is an
#                                  actionable next step appended to the error.
#   compose_literal_images <file>  Print literal `image:` references, one per
#                                  line, sorted and deduplicated. Interpolated
#                                  references (${...}) are skipped because the
#                                  owning script builds or resolves them.

require_docker() {
    command -v docker >/dev/null 2>&1 || fail "Docker not found. Please install Docker."
    docker info >/dev/null 2>&1 || fail "Docker is installed but the daemon is not reachable. Ensure Docker is running and your user has access."
}

require_compose() {
    docker compose version >/dev/null 2>&1 || fail "Docker Compose v2 plugin not found. Install the 'docker compose' plugin."
}

require_image() {
    local image="${1:?require_image: image required}"
    local hint="${2:-}"
    if docker image inspect "$image" >/dev/null 2>&1; then
        return 0
    fi
    if [[ -n "$hint" ]]; then
        fail "Image ${image} not found. ${hint}"
    fi
    fail "Image ${image} not found."
}

compose_literal_images() {
    local compose_file="${1:?compose_literal_images: compose file required}"
    [[ -f "$compose_file" ]] || return 1
    sed -nE 's/^[[:space:]]*image:[[:space:]]*["'"'"']?([^"'"'"'[:space:]]+)["'"'"']?.*$/\1/p' "$compose_file" \
        | while IFS= read -r image; do
            [[ "$image" == *"\${"* ]] && continue
            printf '%s\n' "$image"
        done \
        | sort -u
}
