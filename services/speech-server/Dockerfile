# Speech service image: sherpa-onnx (ASR/TTS), Opus decode/encode,
# piper-phonemize, and DB-backed config.
#
# Build context is web-deploy-env/ so the sibling go-authkit replace directive
# under services/ resolves. The builder is the production Go build base (Go
# toolchain plus shared cgo/Opus build dependencies) and the runtime is the
# common Go service base. Models are fetched and checksum-verified at build
# time; the running container never downloads them.
ARG IMAGE_REGISTRY=local

FROM ${IMAGE_REGISTRY}/web-deploy-go-build:latest AS builder

USER root
RUN install -d -m 0755 -o developer -g developer \
    /src \
    /src/services \
    /src/services/go-authkit \
    /src/services/speech-server \
    /src/out \
    /src/out/lib \
    /src/out/models
USER developer

WORKDIR /src

COPY --chown=developer:developer services/go-authkit ./services/go-authkit
COPY --chown=developer:developer services/speech-server ./services/speech-server

WORKDIR /src/services/speech-server

# Download modules first so Docker caches the dependency layer across source
# changes. The module's prebuilt sherpa-onnx libraries are copied out of the
# module cache because their rpath does not exist at runtime.
RUN GOWORK=off go mod download
RUN GOWORK=off CGO_ENABLED=1 go build -tags nolibopusfile -trimpath \
    -ldflags="-s -w" -o /src/out/server ./cmd/server

RUN SHERPA_DIR="$(GOWORK=off go list -m -f '{{.Dir}}' github.com/k2-fsa/sherpa-onnx-go-linux/v2)" \
    && cp -a "$SHERPA_DIR"/lib/x86_64-unknown-linux-gnu/*.so /src/out/lib/ \
    && cp "$SHERPA_DIR/LICENSE" /src/out/lib/LICENSE-sherpa-onnx-go-linux.txt

# piper-phonemize ships prebuilt libraries per architecture; the Go linker's
# rpath points into the module cache, so copy them beside the sherpa libraries
# and let the runtime image resolve them through LD_LIBRARY_PATH.
RUN set -eux; \
    piper_dir="$(GOWORK=off go list -m -f '{{.Dir}}' github.com/csukuangfj/piper-phonemize-go-linux)"; \
    case "$(GOWORK=off go env GOARCH)" in \
        amd64) piper_arch=x86_64-unknown-linux-gnu ;; \
        arm64) piper_arch=aarch64-unknown-linux-gnu ;; \
        *) echo "unsupported piper-phonemize architecture" >&2; exit 1 ;; \
    esac; \
    cp -a "$piper_dir/lib/$piper_arch"/*.so /src/out/lib/

RUN SPEECH_MODELS_DIR=/src/out/models bash ./scripts/fetch-models.sh asr tts

FROM ${IMAGE_REGISTRY}/web-deploy-go-base:latest

USER root
RUN apt-get update && apt-get install -y --no-install-recommends \
    libgomp1 \
    libopus0 \
    libstdc++6 \
    && rm -rf /var/lib/apt/lists/*
USER developer

WORKDIR /app

COPY --from=builder /src/out/server /app/server
COPY --from=builder /src/out/lib/ /app/lib/
COPY --from=builder /src/out/models/ /app/models/

ENV LD_LIBRARY_PATH=/app/lib

ENTRYPOINT ["/app/server"]
