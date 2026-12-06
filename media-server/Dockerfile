ARG IMAGE_REGISTRY=local
FROM ${IMAGE_REGISTRY}/web-deploy-base:latest AS build

USER root
WORKDIR /app
COPY package.json package-lock.json ./
RUN npm ci --ignore-scripts

COPY tsconfig.json tsconfig.build.json ./
COPY src ./src
RUN npm run build

FROM ${IMAGE_REGISTRY}/web-deploy-base:latest AS prod

USER root
ENV NODE_ENV=production
ENV MEDIA_PORT=8081
WORKDIR /app

COPY package.json package-lock.json ./
RUN npm ci --omit=dev --ignore-scripts

COPY --from=build /app/dist ./dist

USER developer
EXPOSE 8081
CMD ["node", "dist/server.js"]
