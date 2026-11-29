# syntax=docker/dockerfile:1.7-labs
# Build context is the monorepo root (see infra/docker/tokamak/apps-web.yml).

# Compose/dev proxy to the standalone docs server. Staging bundles the same
# static export as production; BuildKit skips the unused docs stage.
ARG DOCS_MODE=proxy

FROM alpine:3.23 AS docs-proxy
RUN mkdir /out
COPY tokamak-web/nginx-docs-proxy.conf /docs.conf

FROM node:22-slim@sha256:e9f565d32859f0cbfb52125eafe8be39390f24dac302dc3cdf566e8ba3ab21ee AS docs-static
RUN corepack enable
WORKDIR /repo
COPY pnpm-workspace.yaml pnpm-lock.yaml package.json .npmrc ./
# Keep this manifest list aligned with the web deps stage below; each filtered
# install needs the same workspace graph, but a different dependency subset.
COPY --parents tokamak-web/package.json tokamak-docs/package.json packages/*/package.json ./
RUN --mount=type=cache,id=pnpm,target=/root/.local/share/pnpm/store \
    pnpm install --frozen-lockfile --filter @tokamak/docs... --ignore-scripts
COPY tokamak-docs tokamak-docs
ARG NEXT_PUBLIC_MAIN_SITE_URL=https://tokamak.sh
ENV NEXT_PUBLIC_MAIN_SITE_URL=$NEXT_PUBLIC_MAIN_SITE_URL
RUN BUILD_MODE=export pnpm --filter @tokamak/docs run build && \
    mv tokamak-docs/out /out
COPY tokamak-web/nginx-docs-static.conf /docs.conf

FROM docs-${DOCS_MODE} AS docs

# ─── deps: resolve workspace dependencies with pnpm ────────────────────────────
FROM node:22-slim@sha256:e9f565d32859f0cbfb52125eafe8be39390f24dac302dc3cdf566e8ba3ab21ee AS deps

# Enable corepack so the pinned pnpm version (package.json#packageManager) is used.
RUN corepack enable

WORKDIR /repo

# Root-level workspace manifests + lockfile + npmrc.
COPY pnpm-workspace.yaml pnpm-lock.yaml package.json .npmrc ./

# Per-workspace package.json files (pnpm needs them to validate the workspace graph
# even when we only filter-install one package).
# All workspace package.json files (preserves directory structure via --parents).
# packages/* auto-extends for new workspace packages; the two app dirs are explicit.
COPY --parents tokamak-web/package.json tokamak-docs/package.json packages/*/package.json ./

# Source for any workspace packages that get *injected* (not symlinked) into a
# consumer app. `inject-workspace-packages=true` makes pnpm snapshot the package
# contents at install time, so the snapshot must include `src/` — otherwise
# the injected copy is missing every exports-field target and resolution fails
# in the build stage. tokamak-web currently gets a direct symlink (its React
# peers satisfy @tokamak/ui's peer-dep set) so the symptom is invisible here, but
# the dependency is the same so we keep the Dockerfile shape symmetric with the
# other app Dockerfiles that build against @tokamak/ui.
COPY packages/ui/src packages/ui/src/
# @tokamak/analytics (the shared usage-analytics kit) is injected the same way.
COPY packages/analytics/src packages/analytics/src/

# BuildKit cache mount keeps pnpm's content-addressed store warm across builds.
RUN --mount=type=cache,id=pnpm,target=/root/.local/share/pnpm/store \
    pnpm install --frozen-lockfile --filter @tokamak/web...

# ─── build: produce the Vite static output ────────────────────────────────────
FROM node:22-slim@sha256:e9f565d32859f0cbfb52125eafe8be39390f24dac302dc3cdf566e8ba3ab21ee AS build

RUN corepack enable
WORKDIR /repo

# Bring forward the installed deps from the deps stage.
COPY --from=deps /repo /repo

# Now copy the actual source code.
COPY tokamak-web tokamak-web

ARG TOKAMAK_API_BASE_URL
ARG ENVIRONMENT
# Card-entry adapter (decision D2) and the checkout-origin allow-list. All three
# are Vite defines read at build time; an unset TOKAMAK_STRIPE_ADAPTER builds
# the real Stripe.js adapter, and the stub is compiled in only when it is
# literally "stub" (the billing-dev compose overlay does that).
ARG TOKAMAK_STRIPE_ADAPTER
ARG TOKAMAK_FAKESTRIPE_URL
ARG TOKAMAK_FAKEAIRWALLEX_URL
ARG TOKAMAK_CHECKOUT_ORIGINS
ENV TOKAMAK_API_BASE_URL=$TOKAMAK_API_BASE_URL
ENV ENVIRONMENT=$ENVIRONMENT
ENV TOKAMAK_STRIPE_ADAPTER=$TOKAMAK_STRIPE_ADAPTER
ENV TOKAMAK_FAKESTRIPE_URL=$TOKAMAK_FAKESTRIPE_URL
ENV TOKAMAK_FAKEAIRWALLEX_URL=$TOKAMAK_FAKEAIRWALLEX_URL
ENV TOKAMAK_CHECKOUT_ORIGINS=$TOKAMAK_CHECKOUT_ORIGINS

WORKDIR /repo/tokamak-web

# Select nginx download routes at build time, independently of Vite's installer
# defaults. Empty/dev/stag builds retain local CLI serving; prod uses a fixed origin.
RUN node tooling/cli-asset-routing.mjs "$ENVIRONMENT" /tmp/tokamak-cli-assets.conf && \
    rm -rf dist && \
    find . -maxdepth 1 -name '*.tsbuildinfo' -delete && \
    pnpm run build

# ─── runner: nginx serves the static output (unchanged from npm-era image) ────
FROM nginx:alpine AS runner

COPY tokamak-web/nginx.conf /etc/nginx/nginx.conf
COPY tokamak-web/security-headers.conf /etc/nginx/security-headers.conf
COPY --from=build /tmp/tokamak-cli-assets.conf /etc/nginx/tokamak-cli-assets/routes.conf
COPY --from=docs /docs.conf /etc/nginx/tokamak-docs.conf
COPY --from=docs /out /usr/share/nginx/html/docs
COPY --from=build /repo/tokamak-web/dist /usr/share/nginx/html

# Run as the unprivileged nginx user: it listens above 1024 and only needs to
# write its pid, cache and (admin) rendered config.
RUN touch /var/run/nginx.pid \
 && chown -R nginx:nginx /var/run/nginx.pid /var/cache/nginx /etc/nginx
USER nginx

HEALTHCHECK --interval=30s --timeout=10s --retries=3 --start-period=40s \
  CMD wget -q --spider http://127.0.0.1:3001/health || exit 1

EXPOSE 3001

CMD ["nginx", "-g", "daemon off;"]
