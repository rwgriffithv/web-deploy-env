#!/usr/bin/env bash
#
# scripts/lib/base-images.sh
#
# Toolkit base-image build order shared by bootstrap, setup-host, and K3s
# lifecycle scripts. Source this file; it defines functions only and has no
# side effects.
#
# Requires logging.sh (`fail`) and docker.sh (`build_image_if_needed`). The
# caller owns FORCE_OVERWRITE; true rebuilds existing images.
#
#   build_production_base_images <submodule-dir> <image-registry>
#   build_dev_base_image <submodule-dir> <image-registry>
#   build_toolkit_base_images <submodule-dir> <image-registry>
#
# Production bases (runtime -> build) in dependency order:
#   1. web-deploy-ts-base       (Node runtime owner, Dockerfile.ts-base)
#   2. web-deploy-go-base       (Debian runtime owner, Dockerfile.go-base)
#   3. web-deploy-ts-build      (FROM ts-base, Dockerfile.ts-build)
#   4. web-deploy-go-build      (FROM go-base + Go toolchain, Dockerfile.go-build)
#
# Development base (never a production prerequisite):
#   5. web-deploy-dev-base      (FROM go-build + Node copied from ts-build,
#                               Dockerfile.dev-base)
#
build_production_base_images() {
    local submodule_dir="${1:?build_production_base_images: submodule dir required}"
    local image_registry="${2:-local}"
    image_registry="${image_registry%/}"
    [[ -n "$image_registry" ]] || fail "build_production_base_images: image registry is empty."

    local docker_dir="${submodule_dir}/docker"
    local dockerfile
    for dockerfile in Dockerfile.ts-base Dockerfile.go-base Dockerfile.ts-build Dockerfile.go-build; do
        [[ -f "${docker_dir}/${dockerfile}" ]] ||
            fail "Missing toolkit Dockerfile: ${docker_dir}/${dockerfile}"
    done

    build_image_if_needed "Node/TypeScript base image" \
        "${image_registry}/web-deploy-ts-base:latest" \
        "${docker_dir}/Dockerfile.ts-base" "${submodule_dir}"

    build_image_if_needed "Go service base image" \
        "${image_registry}/web-deploy-go-base:latest" \
        "${docker_dir}/Dockerfile.go-base" "${submodule_dir}"

    build_image_if_needed "TypeScript build image" \
        "${image_registry}/web-deploy-ts-build:latest" \
        "${docker_dir}/Dockerfile.ts-build" "${submodule_dir}" \
        --build-arg "IMAGE_REGISTRY=${image_registry}"

    build_image_if_needed "Go build image" \
        "${image_registry}/web-deploy-go-build:latest" \
        "${docker_dir}/Dockerfile.go-build" "${submodule_dir}" \
        --build-arg "IMAGE_REGISTRY=${image_registry}"
}

build_dev_base_image() {
    local submodule_dir="${1:?build_dev_base_image: submodule dir required}"
    local image_registry="${2:-local}"
    image_registry="${image_registry%/}"
    [[ -n "$image_registry" ]] || fail "build_dev_base_image: image registry is empty."

    local docker_dir="${submodule_dir}/docker"
    local dockerfile="Dockerfile.dev-base"
    [[ -f "${docker_dir}/${dockerfile}" ]] ||
        fail "Missing toolkit Dockerfile: ${docker_dir}/${dockerfile}"

    build_image_if_needed "development base image" \
        "${image_registry}/web-deploy-dev-base:latest" \
        "${docker_dir}/${dockerfile}" "${submodule_dir}" \
        --build-arg "IMAGE_REGISTRY=${image_registry}"
}

build_toolkit_base_images() {
    local submodule_dir="${1:?build_toolkit_base_images: submodule dir required}"
    local image_registry="${2:-local}"
    build_production_base_images "${submodule_dir}" "${image_registry}"
    build_dev_base_image "${submodule_dir}" "${image_registry}"
}
