# Speech service image: sherpa-onnx (KWS/ASR), Opus decode, and DB-backed config.
#
# Build context is web-deploy-env/ so the sibling go-authkit replace directive
# resolves. Models are fetched and checksum-verified at build time; the running
# container never downloads them.
ARG IMAGE_REGISTRY=local

FROM ${IMAGE_REGISTRY}/web-deploy-dev-base:latest AS builder

USER root
RUN apt-get update && apt-get install -y --no-install-recommends \
    libopus-dev \
    && rm -rf /var/lib/apt/lists/*

RUN mkdir -p /src/out/lib /src/out/models \
    && chown -R developer:developer /src
USER developer

WORKDIR /src

COPY go-authkit ./go-authkit
COPY speech-server ./speech-server

WORKDIR /src/speech-server

# Download modules first so Docker caches the dependency layer across source
# changes. The module's prebuilt sherpa-onnx libraries are copied out of the
# module cache because their rpath does not exist at runtime.
RUN GOWORK=off go mod download
RUN GOWORK=off CGO_ENABLED=1 go build -tags nolibopusfile -trimpath \
    -ldflags="-s -w" -o /src/out/server ./cmd/server

RUN SHERPA_DIR="$(GOWORK=off go list -m -f '{{.Dir}}' github.com/k2-fsa/sherpa-onnx-go-linux/v2)" \
    && cp -a "$SHERPA_DIR"/lib/x86_64-unknown-linux-gnu/*.so /src/out/lib/ \
    && cp "$SHERPA_DIR/LICENSE" /src/out/lib/LICENSE-sherpa-onnx-go-linux.txt

RUN SPEECH_MODELS_DIR=/src/out/models bash ./scripts/fetch-models.sh kws asr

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
