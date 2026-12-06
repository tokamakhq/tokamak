# syntax=docker/dockerfile:1.7-labs
#
# Tokamak Lite: one image with the gateway, core and auth services, the
# customer app, the platform console and the docs, run by the tokamak-lite
# launcher. It needs only a PostgreSQL database. Billing is not included.
#
#   docker build -f infra/docker/tokamak/lite.Dockerfile -t tokamak-lite .
#
# Build context is the monorepo root. See docs/deployment.md#tokamak-lite.

ARG VERSION_TAG=dev

# ─── Go: the three services, the local-user command and the launcher ──────────
# Builder pinned like the per-service images; keep it equal to the toolchain
# line of the module go.mod files.
FROM golang:1.26.11-bookworm@sha256:ea47ee45f1284d60f9cc09cb2c3bb4f508c256b640bd8bb30342ff13d1adcb52 AS go
ARG VERSION_TAG
ENV GOWORK=off CGO_ENABLED=0 GOOS=linux
WORKDIR /src/services
COPY tokamak-services/services/contract ./contract
COPY tokamak-services/services/tools ./tools
COPY tokamak-services/services/gateway ./gateway
COPY tokamak-services/services/core ./core
COPY tokamak-services/services/auth ./auth
COPY tokamak-services/services/lite ./lite
RUN --mount=type=cache,target=/root/go/pkg/mod \
    cd gateway && go mod download && cd ../core && go mod download && cd ../auth && go mod download
RUN --mount=type=cache,target=/root/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    mkdir -p /out && \
    (cd gateway && go build -o /out/gateway ./cmd/gateway) && \
    (cd core && go build -ldflags="-X tokamak/core/internal/config.Version=${VERSION_TAG}" -o /out/core ./cmd/core) && \
    (cd auth && go build -o /out/auth ./cmd/auth && go build -o /out/auth-local-user ./cmd/auth-local-user) && \
    (cd lite && go build -o /out/tokamak-lite ./cmd/tokamak-lite)

# ─── Node: dependencies for the customer app, the console and the docs ───────
FROM node:22-slim@sha256:be979e5523c76fa4d5ca4ebd3099078f220aa47ec39c48ad5b5df9314debd6eb AS deps
RUN corepack enable
WORKDIR /repo
COPY pnpm-workspace.yaml pnpm-lock.yaml package.json .npmrc ./
COPY --parents tokamak-admin/package.json tokamak-web/package.json tokamak-docs/package.json packages/*/package.json ./
COPY packages/ui/src packages/ui/src/
COPY packages/analytics/src packages/analytics/src/
RUN --mount=type=cache,id=pnpm,target=/root/.local/share/pnpm/store \
    pnpm install --frozen-lockfile --filter @tokamak/web... --filter @tokamak/admin...
# The docs postinstall needs the docs sources; like the web image, install its
# dependencies without scripts and let the build generate what it needs.
RUN --mount=type=cache,id=pnpm,target=/root/.local/share/pnpm/store \
    pnpm install --frozen-lockfile --filter @tokamak/web... --filter @tokamak/admin... --filter @tokamak/docs... --ignore-scripts

# Both apps call the API on their own origin ("/"): the launcher forwards
# /v1, /auth and /api to the gateway on each port, so no CORS is involved and
# one image serves any domain.
FROM deps AS web
COPY tokamak-web tokamak-web
ENV TOKAMAK_API_BASE_URL=/
RUN cd tokamak-web && rm -rf dist && pnpm run build

FROM deps AS admin
COPY tokamak-admin tokamak-admin
ENV TOKAMAK_API_BASE_URL=/
RUN cd tokamak-admin && rm -rf dist && pnpm run build

FROM deps AS docs
COPY tokamak-docs tokamak-docs
# The docs site's canonical origin (page metadata and links back to the app).
# It must be absolute; pass --build-arg NEXT_PUBLIC_MAIN_SITE_URL=https://your.domain
# for a deployment that is not on localhost.
ARG NEXT_PUBLIC_MAIN_SITE_URL=http://localhost:8080
ENV NEXT_PUBLIC_MAIN_SITE_URL=$NEXT_PUBLIC_MAIN_SITE_URL
RUN BUILD_MODE=export pnpm --filter @tokamak/docs run build && mv tokamak-docs/out /out

# ─── Runtime ─────────────────────────────────────────────────────────────────
FROM debian:bookworm-slim
ARG VERSION_TAG
ENV TOKAMAK_IMAGE_VERSION=${VERSION_TAG}
RUN apt-get update && \
    apt-get install -y --no-install-recommends ca-certificates curl && \
    rm -rf /var/lib/apt/lists/*
RUN useradd --system --home /app --no-create-home --uid 10001 appuser && \
    mkdir -p /app/.cache /data && chown appuser:appuser /app/.cache /data
WORKDIR /app
COPY --from=go /out/ /app/
# Core reads its migrations and API description relative to /app.
COPY --from=go /src/services/core/migrations /app/migrations
COPY --from=go /src/services/core/swagger /app/docs/swagger
COPY --from=web /repo/tokamak-web/dist /app/web
COPY --from=admin /repo/tokamak-admin/dist /app/admin
COPY --from=docs /out /app/public-docs
RUN ln -s /app/tokamak-lite /usr/local/bin/tokamak-lite

USER appuser
VOLUME ["/data"]
EXPOSE 8080 8081
ENV TOKAMAK_LITE_DATA_DIR=/data TOKAMAK_LITE_BIN_DIR=/app
HEALTHCHECK --interval=15s --timeout=5s --start-period=120s --retries=5 \
    CMD curl -fsS "http://127.0.0.1:${TOKAMAK_LITE_WEB_PORT:-8080}/healthz" >/dev/null || exit 1
ENTRYPOINT ["/app/tokamak-lite"]
