#!/usr/bin/env bash
#
# scripts/lib/base-images.sh
#
# Toolkit base-image build order shared by bootstrap, setup-host, and K3s
# lifecycle scripts. Source this file; it defines a function only and has no
# side effects.
#
# Requires logging.sh (`fail`) and docker.sh (`build_image_if_needed`). The
# caller owns FORCE_OVERWRITE; true rebuilds existing images.
#
#   build_toolkit_base_images <submodule-dir> <image-registry>
#
# Builds the toolkit bases in dependency order:
#   1. web-deploy-ts-base       (Node owner, Dockerfile.ts-base)
#   2. web-deploy-go-toolchain  (Go owner, Dockerfile.go-toolchain)
#   3. web-deploy-go-base       (Debian runtime owner, Dockerfile.go-base)
#   4. web-deploy-dev-base      (inherits ts-base, copies Go from go-toolchain)
#
build_toolkit_base_images() {
    local submodule_dir="${1:?build_toolkit_base_images: submodule dir required}"
    local image_registry="${2:-local}"
    image_registry="${image_registry%/}"
    [[ -n "$image_registry" ]] || fail "build_toolkit_base_images: image registry is empty."

    local docker_dir="${submodule_dir}/docker"
    local dockerfile
    for dockerfile in Dockerfile.ts-base Dockerfile.go-toolchain Dockerfile.go-base Dockerfile.dev-base; do
        [[ -f "${docker_dir}/${dockerfile}" ]] ||
            fail "Missing toolkit Dockerfile: ${docker_dir}/${dockerfile}"
    done

    build_image_if_needed "Node/TypeScript base image" \
        "${image_registry}/web-deploy-ts-base:latest" \
        "${docker_dir}/Dockerfile.ts-base" "${submodule_dir}"

    build_image_if_needed "Go toolchain image" \
        "${image_registry}/web-deploy-go-toolchain:latest" \
        "${docker_dir}/Dockerfile.go-toolchain" "${submodule_dir}"

    build_image_if_needed "Go service base image" \
        "${image_registry}/web-deploy-go-base:latest" \
        "${docker_dir}/Dockerfile.go-base" "${submodule_dir}"

    build_image_if_needed "development base image" \
        "${image_registry}/web-deploy-dev-base:latest" \
        "${docker_dir}/Dockerfile.dev-base" "${submodule_dir}" \
        --build-arg "IMAGE_REGISTRY=${image_registry}"
}
