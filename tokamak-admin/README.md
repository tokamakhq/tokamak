# tokamak-admin — the platform-administrator console

A separate single-page application for platform operators, served from its own
origin. It is not a section of the customer app; it is a
different application with a different audience.

## Why it is separate

The [Platform → Organization wall](../tokamak-services/docs/architecture/rbac.md)
made platform standing insufficient for organization-scoped work. Once the two
audiences stopped sharing a surface, there was no reason for them to keep
sharing a bundle, an origin, or a session.

Splitting buys three things:

**A smaller attack surface.** The console ships no end-user API-key
management and, deliberately, no inference client: an administrative surface has
no reason to be able to run inference, and shipping the client would put that
capability into the most privileged bundle in the product.

**Response headers a customer app cannot have.** Its own origin means a strict
CSP (`script-src 'self'`, no `unsafe-eval`), `frame-ancestors 'none'`,
`Referrer-Policy: no-referrer` and `X-Robots-Tag: noindex` apply to the console
without constraining the product. The API is proxied same-origin, so
`connect-src` stays `'self'` and no CORS allowance is needed for this origin.

**A session that only administrators hold.** See below.

## Admin role required to sign in

The customer app signs everyone in and then decides which sections to show.
This console has no partially-admitted state:

1. Authenticate (OIDC, or preview-login on sandbox stacks).
2. Check platform-admin standing — forced, never from cache, so a revoked
   administrator does not keep the console for the life of a TTL.
3. Not an administrator → **sign out** and show a refusal.

The refused caller holds no token against this origin at all. That is the point
of a separate origin: an ordinary user's browser never stores a session for the
console, and never receives its bundle beyond the sign-in screen.

The backend remains the boundary. Every `/v1/admin/*` call is authorized
server-side regardless of what the client decides — this gate is about not
handing an administrative surface, or a session for it, to someone who cannot
use it.

## What is here

Organizations (with ownership assignment, transfer, and audited
impersonate-owner), the cross-org directory, access control, invites, the model
catalog (providers, provider models, catalogs, pricing), usage, usage limits,
feature flags, and platform settings.

**What is not here:** anything scoped to a single organization. Members and
settings belong to that organization's own admins and live in the customer
app. A platform operator who needs to act inside an organization uses
*Impersonate owner*, which is audited.

## Running it

```bash
pnpm --filter @tokamak/admin dev      # :3003, against TOKAMAK_API_BASE_URL
pnpm --filter @tokamak/admin build
```

With the local stack:

```bash
cd infra/docker/tokamak
docker compose --env-file ../../../tokamak-services/.env -p tokamak \
  -f compose.yml -f compose.preview.yml --profile admin up -d admin
```

The `admin` service listens on `ADMIN_PORT` (default 3003).

## Shared code

Shared primitives and tokens come from `@tokamak/ui`, and shared usage-analytics UI from `@tokamak/analytics`. Some usage-limits widgets under `src/components/admin/usage-limits/` are still specific to this console; promote anything both apps need into `packages/`.
