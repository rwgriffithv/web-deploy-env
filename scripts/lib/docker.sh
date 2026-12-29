#!/usr/bin/env bash
#
# scripts/lib/docker.sh
#
# Docker, Compose, and image helpers. Source this file; it defines functions
# only and has no side effects.
#
# Requires logging.sh for `fail`, `info`, and `success`.
#
#   require_docker                 Fail when Docker is missing or the daemon is
#                                  unreachable.
#   require_compose                Fail when the Compose v2 plugin is missing.
#   image_exists <image>           Report whether an image is present; no output
#                                  and no failure on a miss.
#   build_image_if_needed <label> <image> <dockerfile> <context> [args...]
#                                  Build an image when it is absent or
#                                  FORCE_OVERWRITE=true; otherwise reuse it.
#   require_image <image> [hint]   Fail when the image is absent; `hint` is an
#                                  actionable next step appended to the error.
#   compose_literal_images <file>  Print literal `image:` references, one per
#                                  line, sorted and deduplicated. Interpolated
#                                  references (${...}) are skipped because the
#                                  owning script builds or resolves them.
#   dockerfile_arg_default <file> <arg>
#                                  Print the default value of an `ARG <arg>=...`
#                                  line in a Dockerfile, or fail when absent.

require_docker() {
    command -v docker >/dev/null 2>&1 || fail "Docker not found. Please install Docker."
    docker info >/dev/null 2>&1 || fail "Docker is installed but the daemon is not reachable. Ensure Docker is running and your user has access."
}

require_compose() {
    docker compose version >/dev/null 2>&1 || fail "Docker Compose v2 plugin not found. Install the 'docker compose' plugin."
}

image_exists() {
    local image="${1:?image_exists: image required}"
    docker image inspect "$image" >/dev/null 2>&1
}

build_image_if_needed() {
    local label="${1:?build_image_if_needed: label required}"
    local image="${2:?build_image_if_needed: image required}"
    local dockerfile="${3:?build_image_if_needed: dockerfile required}"
    local context="${4:?build_image_if_needed: context required}"
    shift 4

    if [[ "${FORCE_OVERWRITE:-false}" == true ]] || ! image_exists "$image"; then
        info "Building ${label}: ${image}..."
        docker build -t "$image" "$@" -f "$dockerfile" "$context"
        success "Built ${label}: ${image}."
    else
        success "Existing ${label} kept: ${image} (use --force to rebuild after Dockerfile changes)."
    fi
}

require_image() {
    local image="${1:?require_image: image required}"
    local hint="${2:-}"
    if image_exists "$image"; then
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

dockerfile_arg_default() {
    local dockerfile="${1:?dockerfile_arg_default: dockerfile required}"
    local arg="${2:?dockerfile_arg_default: arg required}"
    [[ -f "$dockerfile" ]] || return 1
    local value
    value="$(sed -nE "s/^[[:space:]]*ARG[[:space:]]+${arg}=([^[:space:]]+).*$/\\1/p" "$dockerfile" | head -n 1)"
    [[ -n "$value" ]] || return 1
    printf '%s\n' "$value"
}
