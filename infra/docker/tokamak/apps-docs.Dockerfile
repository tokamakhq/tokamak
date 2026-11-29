# syntax=docker/dockerfile:1.7-labs
# Build context is the monorepo root (see infra/docker/tokamak/apps-docs.yml).
# Serves the standalone Next.js + Fumadocs docs app at /docs.

# ─── deps: resolve workspace dependencies with pnpm ────────────────────────────
FROM node:22-slim@sha256:e9f565d32859f0cbfb52125eafe8be39390f24dac302dc3cdf566e8ba3ab21ee AS deps

# Enable corepack so the pinned pnpm version (package.json#packageManager) is used.
RUN corepack enable

WORKDIR /repo

# Root-level workspace manifests + lockfile + npmrc.
COPY pnpm-workspace.yaml pnpm-lock.yaml package.json .npmrc ./

# All workspace package.json files (preserves directory structure via --parents).
# pnpm needs them to validate the workspace graph even when filter-installing one.
COPY --parents tokamak-web/package.json tokamak-docs/package.json packages/*/package.json ./

# BuildKit cache mount keeps pnpm's content-addressed store warm across builds.
# --ignore-scripts: this stage only copies package.json (not source), so the
# fumadocs-mdx `postinstall` would fail — `source.config.ts` isn't here yet.
# The build stage's `next build` regenerates .source via the createMDX plugin,
# and esbuild/sharp ship their binaries through optional deps (no script needed).
RUN --mount=type=cache,id=pnpm,target=/root/.local/share/pnpm/store \
    pnpm install --frozen-lockfile --filter @tokamak/docs... --ignore-scripts

# ─── build: produce the Next.js standalone output ─────────────────────────────
FROM node:22-slim@sha256:e9f565d32859f0cbfb52125eafe8be39390f24dac302dc3cdf566e8ba3ab21ee AS build

RUN corepack enable
WORKDIR /repo

# Bring forward the installed deps from the deps stage.
COPY --from=deps /repo /repo

# Now copy the actual source code.
COPY tokamak-docs tokamak-docs

ARG NEXT_PUBLIC_MAIN_SITE_URL=http://localhost:3001
ENV NEXT_PUBLIC_MAIN_SITE_URL=$NEXT_PUBLIC_MAIN_SITE_URL
ENV BUILD_MODE=standalone

RUN pnpm --filter @tokamak/docs run build

# ─── runner: run the traced standalone server ─────────────────────────────────
FROM node:22-slim@sha256:e9f565d32859f0cbfb52125eafe8be39390f24dac302dc3cdf566e8ba3ab21ee AS runner

WORKDIR /app
ENV NODE_ENV=production

# `outputFileTracingRoot` is the monorepo root, so the standalone bundle keeps the
# tokamak-docs/ path prefix and ships the workspace node_modules alongside it.
COPY --from=build /repo/tokamak-docs/.next/standalone ./
COPY --from=build /repo/tokamak-docs/.next/static ./tokamak-docs/.next/static
COPY --from=build /repo/tokamak-docs/public ./tokamak-docs/public

# The node image ships an unprivileged `node` user.
USER node

HEALTHCHECK --interval=10s --timeout=5s --retries=3 --start-period=10s \
  CMD node -e "fetch('http://127.0.0.1:3000/docs/').then(r=>{if(!r.ok)throw r.status}).catch(()=>process.exit(1))"

EXPOSE 3000

ENV PORT=3000
ENV HOSTNAME="0.0.0.0"

CMD ["node", "tokamak-docs/server.js"]
