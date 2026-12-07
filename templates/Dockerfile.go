# Multi-stage build for Go backend services (auth-server, media-server).
# Build context: the service directory (go.mod at its root).
#
#   docker build -t local/auth-server:latest \
#     --build-arg IMAGE_REGISTRY=local \
#     -f Dockerfile.go web-deploy-env/auth-server
#
# Runtime is web-deploy-go-base (Debian slim + CA certs + UID 1000 developer),
# built by bootstrap.sh from Dockerfile.go-base. It is separate from the Node
# webapp image on purpose: Go services ship static binaries and need no Node.
ARG IMAGE_REGISTRY=local
ARG GO_IMAGE=golang:1.27.4-bookworm

FROM ${GO_IMAGE} AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# Static binary: the runtime image has no libc toolchain or Node.
ARG MAIN_PACKAGE=./cmd/server
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/server ${MAIN_PACKAGE}

FROM ${IMAGE_REGISTRY}/web-deploy-go-base:latest AS prod
COPY --from=build /out/server /app/server
USER developer
# The service binary owns its port (service config defaults) and exposes a
# `healthcheck` subcommand for Docker/Compose health checks.
CMD ["/app/server"]
