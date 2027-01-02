# Media service image. The builder is the production Go build base (Go
# toolchain plus shared C/cgo build dependencies including libvips headers);
# the runtime is the common Go service base plus the libvips shared library.
# Neither deployment base carries dev/test tooling.
#
# Build context: web-deploy-env/ (media-server and go-authkit live under services/).
# Compose tags the built service as
# <IMAGE_REGISTRY>/<DEPLOYMENT_NAME>-media:latest.
ARG IMAGE_REGISTRY=local

FROM ${IMAGE_REGISTRY}/web-deploy-go-build:latest AS build
# The build base runs as non-root developer, so the build directories and
# copied sources must stay developer-owned for Go module metadata writes.
USER root
RUN install -d -m 0755 -o developer -g developer \
    /src \
    /src/services \
    /src/services/go-authkit \
    /src/services/media-server
USER developer
WORKDIR /src
# The service consumes the shared auth library through a relative replace.
# Copy only module metadata first so dependency downloads stay cached.
COPY --chown=developer:developer services/go-authkit/go.mod ./services/go-authkit/
COPY --chown=developer:developer services/media-server/go.mod services/media-server/go.sum ./services/media-server/
WORKDIR /src/services/media-server
RUN GOWORK=off go mod download
WORKDIR /src
COPY --chown=developer:developer services/go-authkit ./services/go-authkit
COPY --chown=developer:developer services/media-server ./services/media-server
WORKDIR /src/services/media-server
# The non-root developer user writes build artifacts to /tmp.
RUN GOWORK=off CGO_ENABLED=1 go build -trimpath -ldflags="-s -w" -o /tmp/server ./cmd/server

FROM ${IMAGE_REGISTRY}/web-deploy-go-base:latest AS prod
# libvips is a shared library: the runtime image needs it even though the Go
# binary itself is the only application artifact. libheif-plugin-aomenc
# supplies libvips' AV1 (AVIF) encoder. ffmpeg/ffprobe drive video/audio
# probes, posters, and transcodes, so they belong only in this image, never in
# the shared Go base that auth also uses.
USER root
RUN apt-get update && apt-get install -y --no-install-recommends \
    libvips42t64 \
    libheif-plugin-aomenc \
    ffmpeg \
    && rm -rf /var/lib/apt/lists/*
COPY --from=build /tmp/server /app/server
USER developer
CMD ["/app/server"]
