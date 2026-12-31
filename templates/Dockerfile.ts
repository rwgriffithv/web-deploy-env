# Multi-stage build for a Node/Next.js app (TypeScript/Node).
# Build context: the parent project root.
#
# This is an optional toolkit template. A parent selects it by symlinking its
# root Dockerfile to this file (checked in by the parent) or owns its own
# Dockerfile implementing the same app-service contract. bootstrap.sh
# preserves an existing root Dockerfile and never overwrites the selection.
#
# Compose passes APP_PROD_BASE_IMAGE (default: web-deploy-go-base:latest, which
# suits the Vue/Vite + Go template). A Node app using this template MUST set
# APP_PROD_BASE_IMAGE=web-deploy-ts-base:latest in its .env or build args. The
# Node runtime version is owned by docker/Dockerfile.ts-base and consumed
# through that toolkit base image; this template declares no Node literal.
#
# Targets:
#   build   Node build stage (npm ci, npm run build, optional build:seed)
#   caddy   Bare Caddy target (proxy-only; the parent Caddyfile.app proxies
#           application routes to the app service)
#   prod    Node runtime image with /app/start, /app/healthcheck, /app/seed
#           (seed wrapper only when dist/scripts/seed.js exists)
#
# Standalone manual build:
#
#   docker build -t local/app:dev \
#     --build-arg IMAGE_REGISTRY=local \
#     --build-arg APP_DEV_BASE_IMAGE=web-deploy-ts-base:latest \
#     --build-arg APP_PROD_BASE_IMAGE=web-deploy-ts-base:latest \
#     --target prod .
#
# APP_DEV_BASE_IMAGE and APP_PROD_BASE_IMAGE are toolkit base names relative to
# IMAGE_REGISTRY; CADDY_IMAGE is a full image reference.
ARG IMAGE_REGISTRY=local
ARG APP_DEV_BASE_IMAGE=web-deploy-ts-base:latest
ARG APP_PROD_BASE_IMAGE=web-deploy-ts-base:latest
ARG CADDY_IMAGE=caddy:2.11.9-alpine

FROM ${IMAGE_REGISTRY}/${APP_DEV_BASE_IMAGE} AS build
WORKDIR /app
USER root
# Manifests first so dependency installs stay cached when only source changes.
COPY package.json package-lock.json ./
RUN npm ci --ignore-scripts
COPY . .
RUN npm run build
# Optional one-shot initialization command (same release, different entrypoint).
# Apps without a build:seed script get an empty dist/ and must remove the seed
# service from docker-compose.yml; deploy.sh runs it whenever it is present.
RUN npm run build:seed --if-present && mkdir -p dist public

# Proxy-only Caddy target: a Node app serves its own routes and assets, so its
# Caddyfile.app proxies everything to /app via the shared (app_proxy) snippet.
FROM ${CADDY_IMAGE} AS caddy

FROM ${IMAGE_REGISTRY}/${APP_PROD_BASE_IMAGE} AS prod
ENV NODE_ENV=production
ENV HOSTNAME=0.0.0.0
ENV APP_SERVER_PORT=3000
WORKDIR /app
USER root
COPY --from=build /app/.next/standalone ./
COPY --from=build /app/.next/static ./.next/static
COPY --from=build /app/public ./public
COPY --from=build /app/dist ./dist
# App-service contract wrappers. Next's standalone server reads PORT, so
# /app/start maps APP_SERVER_PORT onto PORT.
RUN printf '%s\n' \
        '#!/bin/sh' \
        'set -eu' \
        'export PORT="${APP_SERVER_PORT:-3000}"' \
        'exec node server.js' \
        > /app/start \
    && printf '%s\n' \
        '#!/bin/sh' \
        'set -eu' \
        'node -e "fetch('\''http://127.0.0.1:'\'' + (process.env.APP_SERVER_PORT || 3000) + '\''/api/health'\'').then(r => process.exit(r.ok ? 0 : 1)).catch(() => process.exit(1))"' \
        > /app/healthcheck \
    && chmod 0755 /app/start /app/healthcheck \
    && if [ -f /app/dist/scripts/seed.js ]; then \
        printf '%s\n' \
            '#!/bin/sh' \
            'set -eu' \
            'exec node /app/dist/scripts/seed.js "$@"' \
            > /app/seed \
        && chmod 0755 /app/seed; \
    fi
USER developer
EXPOSE 3000
CMD ["/app/start"]
