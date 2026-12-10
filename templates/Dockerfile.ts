# Multi-stage build for the Next.js app (TypeScript/Node).
# Build context: the parent project root (bootstrap.sh syncs this file to
# ./Dockerfile: symlink by default, copy with --copy; .dockerignore is synced
# from templates/.dockerignore the same way).
#
# Compose tags the built app as
# <IMAGE_REGISTRY>/<DEPLOYMENT_NAME>-app:latest.
# For a standalone manual build:
#
#   docker build -t local/app:dev \
#     --build-arg IMAGE_REGISTRY=local \
#     --build-arg APP_DEV_BASE_IMAGE=web-deploy-ts-base:latest \
#     --build-arg APP_PROD_BASE_IMAGE=web-deploy-ts-base:latest \
#     --target prod .
#
# Both stages use web-deploy-ts-base (Node runtime + UID 1000 developer). The
# build stage compiles the app from the project manifests; prod ships the
# Next.js standalone output and runs as the non-root developer user.
#
# APP_DEV_BASE_IMAGE and APP_PROD_BASE_IMAGE are registry-relative names;
# IMAGE_REGISTRY is the single registry prefix (matching Dockerfile.go-service).
ARG IMAGE_REGISTRY=local
ARG APP_DEV_BASE_IMAGE=web-deploy-ts-base:latest
ARG APP_PROD_BASE_IMAGE=web-deploy-ts-base:latest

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
RUN npm run build:seed --if-present && mkdir -p dist

FROM ${IMAGE_REGISTRY}/${APP_PROD_BASE_IMAGE} AS prod
ENV NODE_ENV=production
ENV HOSTNAME=0.0.0.0
ENV PORT=3000
WORKDIR /app
COPY --from=build /app/.next/standalone ./
COPY --from=build /app/.next/static ./.next/static
COPY --from=build /app/public ./public
COPY --from=build /app/dist ./dist
USER developer
EXPOSE 3000
CMD ["node", "server.js"]
