# Multi-stage build for the Next.js webapp (TypeScript/Node).
# Build context: the parent project root (bootstrap.sh symlinks this file to
# ./Dockerfile; .dockerignore is symlinked from templates/.dockerignore).
#
#   docker build -t local/webapp:latest \
#     --build-arg DEV_BASE_IMAGE=local/web-deploy-ts-base:latest \
#     --build-arg PROD_BASE_IMAGE=local/web-deploy-ts-base:latest \
#     --target prod .
#
# Both stages use web-deploy-ts-base (Node runtime + UID 1000 developer). The
# build stage compiles the app from the project manifests; prod ships the
# Next.js standalone output and runs as the non-root developer user.
ARG IMAGE_REGISTRY=local
ARG DEV_BASE_IMAGE=${IMAGE_REGISTRY}/web-deploy-ts-base:latest
ARG PROD_BASE_IMAGE=${IMAGE_REGISTRY}/web-deploy-ts-base:latest

FROM ${DEV_BASE_IMAGE} AS build
WORKDIR /app
USER root
# Manifests first so dependency installs stay cached when only source changes.
COPY package.json package-lock.json ./
RUN npm ci --ignore-scripts
COPY . .
RUN npm run build

FROM ${PROD_BASE_IMAGE} AS prod
ENV NODE_ENV=production
ENV HOSTNAME=0.0.0.0
ENV PORT=3000
WORKDIR /app
COPY --from=build /app/.next/standalone ./
COPY --from=build /app/.next/static ./.next/static
COPY --from=build /app/public ./public
USER developer
EXPOSE 3000
CMD ["node", "server.js"]
