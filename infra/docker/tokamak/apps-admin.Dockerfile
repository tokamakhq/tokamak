# syntax=docker/dockerfile:1.7-labs
# The platform-administrator console (admin.tokamak.sh).
# Build context is the monorepo root (see infra/docker/tokamak/apps-admin.yml).
#
# Deliberately a separate image from the customer app: the two have different
# audiences and different blast radii, and this one ships neither the chat
# surface nor the inference client.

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
COPY --parents tokamak-admin/package.json tokamak-web/package.json tokamak-docs/package.json packages/*/package.json ./

# Source for any workspace packages that get *injected* (not symlinked) into a
# consumer app. `inject-workspace-packages=true` makes pnpm snapshot the package
# contents at install time, so the snapshot must include `src/` — otherwise
# the injected copy is missing every exports-field target and resolution fails
# in the build stage. tokamak-admin currently gets a direct symlink (its React
# peers satisfy @tokamak/ui's peer-dep set) so the symptom is invisible here, but
# the dependency is the same so we keep the Dockerfile shape symmetric with the
# other app Dockerfiles that build against @tokamak/ui.
COPY packages/ui/src packages/ui/src/
# @tokamak/analytics (the shared usage-analytics kit) is injected the same way.
COPY packages/analytics/src packages/analytics/src/

# BuildKit cache mount keeps pnpm's content-addressed store warm across builds.
RUN --mount=type=cache,id=pnpm,target=/root/.local/share/pnpm/store \
    pnpm install --frozen-lockfile --filter @tokamak/admin...

# ─── build: produce the Vite static output ────────────────────────────────────
FROM node:22-slim@sha256:e9f565d32859f0cbfb52125eafe8be39390f24dac302dc3cdf566e8ba3ab21ee AS build

RUN corepack enable
WORKDIR /repo

# Bring forward the installed deps from the deps stage.
COPY --from=deps /repo /repo

# Now copy the actual source code.
COPY tokamak-admin tokamak-admin

ARG TOKAMAK_API_BASE_URL
ARG ENVIRONMENT
ENV TOKAMAK_API_BASE_URL=$TOKAMAK_API_BASE_URL
ENV ENVIRONMENT=$ENVIRONMENT

WORKDIR /repo/tokamak-admin

RUN rm -rf dist && \
    find . -maxdepth 1 -name '*.tsbuildinfo' -delete && \
    pnpm run build

# ─── runner: nginx serves the static output (unchanged from npm-era image) ────
FROM nginx:alpine AS runner

# nginx.conf is a TEMPLATE, rendered by the base image's docker-entrypoint on
# every start: /etc/nginx/templates/*.template -> the ENVSUBST output dir.
# Pointing the output dir at /etc/nginx makes it write /etc/nginx/nginx.conf.
# The FILTER restricts substitution to ^TOKAMAK_ names, so nginx's own runtime
# variables ($host, $scheme, $uri, ...) survive envsubst untouched.
ENV NGINX_ENVSUBST_OUTPUT_DIR=/etc/nginx
ENV NGINX_ENVSUBST_FILTER=^TOKAMAK_

# Default upstream = the compose service name, so `docker compose --profile admin`
# behaves exactly as before. Kubernetes overrides it with the gateway's in-cluster
# Service (see your deployment manifests).
ENV TOKAMAK_BACKEND=http://tokamak-gateway:8080

COPY tokamak-admin/nginx.conf.template /etc/nginx/templates/nginx.conf.template
COPY tokamak-admin/security-headers.conf /etc/nginx/security-headers.conf
COPY --from=build /repo/tokamak-admin/dist /usr/share/nginx/html

# Run as the unprivileged nginx user: it listens above 1024 and only needs to
# write its pid, cache and (admin) rendered config.
RUN touch /var/run/nginx.pid \
 && chown -R nginx:nginx /var/run/nginx.pid /var/cache/nginx /etc/nginx
USER nginx

HEALTHCHECK --interval=30s --timeout=10s --retries=3 --start-period=40s \
  CMD wget -q --spider http://127.0.0.1:3003/health || exit 1

EXPOSE 3003

CMD ["nginx", "-g", "daemon off;"]
