# Media service image. The builder is the shared development base (Go
# toolchain + libvips headers); the runtime is the common Go service base plus
# the libvips shared library. Neither deployment base carries dev tooling.
#
# Compose tags the built service as
# <IMAGE_REGISTRY>/<DEPLOYMENT_NAME>-media:latest.
ARG IMAGE_REGISTRY=local

FROM ${IMAGE_REGISTRY}/web-deploy-dev-base:latest AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# The development base runs as the non-root developer user, so the artifact
# goes to /tmp (writable) instead of a root-owned /out.
RUN CGO_ENABLED=1 go build -trimpath -ldflags="-s -w" -o /tmp/server ./cmd/server

FROM ${IMAGE_REGISTRY}/web-deploy-go-base:latest AS prod
# libvips is a shared library: the runtime image needs it even though the Go
# binary itself is the only application artifact. ffmpeg/ffprobe are the video
# poster pipeline (ingest extracts one frame per video), so they belong only in
# this image, never in the shared Go base that auth also uses.
USER root
RUN apt-get update && apt-get install -y --no-install-recommends \
    libvips42t64 \
    ffmpeg \
    && rm -rf /var/lib/apt/lists/*
COPY --from=build /tmp/server /app/server
USER developer
CMD ["/app/server"]
