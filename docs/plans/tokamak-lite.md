# Tokamak Lite: plan

> **Status: implemented on `feat/tokamak-lite` (2026-12-03), one PR; not yet merged.** Tracking
> issue [#32](https://github.com/tokamakhq/tokamak/issues/32). The current behaviour is described in
> [docs/deployment.md](../deployment.md#tokamak-lite). The text below is the design record
> (researched against `main` @ `13ef0bc`) and is kept as written. Where the delivery differs:
>
> - **Variable names.** The auth switch is `TOKAMAK_AUTH_PASSWORD_DIRECTORY` (`keycloak` | `local`);
>   the billing signal is core's `TOKAMAK_CORE_BILLING_UI_DISABLED`, surfaced as
>   `billing_enabled` in `GET /v1/auth-config`; capture uses `TOKAMAK_CORE_CAPTURE_LOCAL_STORAGE_PATH`.
> - **Accounts.** The operator command is `auth-local-user` (`migrate`, `set-password`,
>   `seed-service-token`), wrapped as `tokamak-lite user set-password`. Auth migration
>   `000002_local_credentials`.
> - **Capture downloads.** Served through new core routes under the existing capture prefixes
>   (`.../captures/exports/:exportId/files/*fileName`, `.../captures/records/:executionId/raw`).
> - **First administrator.** Created once from `TOKAMAK_LITE_ADMIN_EMAIL` /
>   `TOKAMAK_LITE_ADMIN_PASSWORD` by `auth-local-user bootstrap-admin`, which records completion in
>   the auth database; later boots never recreate it, even if accounts are deleted. Later owners are
>   an explicit `tokamak-lite user set-password` operation.
> - **Database and proxy settings.** The launcher also accepts the database as
>   `TOKAMAK_LITE_DB_*` components (Compose uses one non-superuser role per service, created by `lite-db-init.sh`, each owning only its schema; `LITE_POSTGRES_SUPERUSER_PASSWORD`, `LITE_POSTGRES_AUTH_PASSWORD` and `LITE_POSTGRES_CORE_PASSWORD` are required),
>   and honours forwarding headers only from `TOKAMAK_LITE_TRUSTED_PROXIES`.
> - **Network.** The services listen on internal ports (18080, 18090, 18092) inside the container,
>   not on loopback only: unpublished, but reachable from the container's Docker network, as in the
>   full Compose stack.

## Goal

A lightweight package for self-hosting, evaluation and usage tracking: **one application container
plus one PostgreSQL**. Lite keeps routing, usage metering and limits, analytics and insights, data
capture, guardrails, API keys and RBAC. It drops billing, Keycloak, SMTP, Redis, MinIO and the
monitoring stack, and signs users in with an email and password stored by Tokamak itself.

The full multi-service deployment ([docs/deployment.md](../deployment.md)) remains the production
topology. Lite is not a supported upgrade path into it in this plan.

## Decisions

| Topic | Decision |
|---|---|
| Admin console | Served on its own port (`:8081`) with its own configuration and OAuth callback, as today |
| Billing | Off. The billing service is not shipped; core runs with `TOKAMAK_BILLING_MODE=DISABLED`; usage is still metered on `token_usage` |
| Login | Email and password only, stored in Postgres. No Keycloak, no SMTP, no self-signup by default |
| Purpose | Self-hosting, evaluation and tracking, including insights and security features |

## Current state and gaps

| Requirement | Today | Gap |
|---|---|---|
| Billing off, usage tracked | Core's `TOKAMAK_BILLING_MODE` defaults to `DISABLED` (`tokamak-services/services/core/internal/config/config.go`): no attempt rows, no billing calls, metering unchanged. The gateway does not mount `/v1/billing/*` when `TOKAMAK_BILLING_URL` is unset | The web app still has `routes/settings/billing.tsx` and calls `GET /v1/billing/config` (`tokamak-web/src/stores/billing-account-store.ts`); billing surfaces must hide when billing is absent |
| Email and password login | Password login exists but delegates to Keycloak through `CredentialDirectory` (`tokamak-services/services/auth/internal/application/password_auth_service.go`: "Tokamak never stores or hashes a password itself"). Email-code login already mints Tokamak-issued sessions through `SessionIssuer` (`email_login_service.go`) | A Postgres-backed `CredentialDirectory` implementation, and a login path that mints a Tokamak session after a local password check |
| Insights and data capture | Capture metadata is in Postgres; bodies go to S3 (MinIO locally, `infra/docker/tokamak/compose.capture.yml`). Insights summaries need a model endpoint (`TOKAMAK_INSIGHTS_SUMMARY_*`) | A local-filesystem body store, modeled on media's existing `MEDIA_STORAGE_BACKEND=local` |
| Guardrails, limits, analytics, keys, RBAC | In core and auth, no extra infrastructure found | None expected; confirm in end-to-end verification |
| Redis, monitoring | Optional (core uses Redis only when `TOKAMAK_CORE_REDIS_URL` is set) | Omit |

## Topology

```
┌──────────── tokamak-lite (one image) ─────────────┐
│ launcher                                           │
│  :8080  web + /docs (static); /v1, /api → gateway  │
│  :8081  admin console (static, own config)         │
│  supervises, bound to 127.0.0.1:                   │
│    gateway · core · auth        (no billing)       │
│  /data volume: capture bodies, generated secrets   │
└──────────────────────┬─────────────────────────────┘
                       │
                 PostgreSQL 18
```

The three services stay separate processes inside the container. Merging them into one Go binary
is out of scope: each is its own module with its server under `internal/`, each `main` calls
`configenv.Configure("<service>")` and would collide on process environment, and the servers exit
the process on fatal errors. Separate processes also keep the delegation-JWT boundary between
gateway, core and auth unchanged.

## Phases

### 1. Local password directory (auth)

- New `CredentialDirectory` implementation backed by a table in the `tokamak_auth` schema:
  argon2id hashes, constant-time comparison, one "invalid credentials" response for wrong,
  unknown, disabled and locked accounts, `HasSecondFactor` always false.
- Selected by `TOKAMAK_AUTH_DIRECTORY=local`; auth refuses to boot if Keycloak settings are also set.
- A successful check mints a Tokamak session through the existing `SessionIssuer`; refresh,
  logout and revocation reuse the current paths.
- Without SMTP: admin-created accounts are treated as verified, self-signup defaults off, and
  password reset is admin-driven (console action and a `tokamak-lite user reset-password` command).
- Migration: auth's next migration after `000001_baseline`; check the tree before numbering.
- Tests: login success and failure classes, disabled user, refresh and revoke, rate limiting, and
  unchanged Keycloak behavior when the local directory is not selected.

### 2. Local capture body storage (core)

- `CAPTURE_STORAGE_BACKEND=local` writing under `/data/capture`, with the same interface as the S3
  store; retention and quota enforcement unchanged. Presigned downloads become gateway-served reads
  under the same authorization.
- Insights summaries point at Lite's own gateway with an internal key, or stay off until configured.

### 3. Billing-off and Lite login UI (web, admin)

- Detect billing absence from the server (a 404 on `/v1/billing/config` or a capability field),
  never from a build flag. Hide billing navigation, routes and prompts; no wallet or credit-refusal
  messaging; analytics shows usage cost only, never described as wallet debits.
- Admin hides billing operations pages the same way.
- The login page shows only email and password when the local directory is active, driven by the
  existing sign-in settings.

### 4. Launcher and image

- New `tokamak-services/services/lite` module: starts gateway, core and auth with per-service
  environments, health-checks them, exits the container if any child dies, and serves the static
  web, docs and admin builds.
- First boot: generate missing secrets into `/data/secrets`, run core and auth migrations, seed the
  platform owner from `TOKAMAK_LITE_ADMIN_EMAIL` / `TOKAMAK_LITE_ADMIN_PASSWORD`.
- Deliverables: `infra/docker/tokamak/lite.Dockerfile`, `compose.lite.yml` (Lite plus Postgres),
  `make tokamak-lite-up`.

### 5. Documentation and verification

- A Lite section in [docs/deployment.md](../deployment.md), a customer-facing self-hosting guide in
  `tokamak-docs/content/docs/`, and the Lite topology in [ARCHITECT.md](../../ARCHITECT.md).
- End-to-end on a fresh stack: boot, log in, create an API key, run inference, then confirm usage,
  analytics, a guardrail block, a capture record and an insights summary.

## Assumptions and open points

- Lite runs behind a TLS-terminating proxy. HTTP on localhost needs a `lite` environment that
  relaxes the secure refresh-cookie check, for evaluation only; production profiles keep refusing it.
- One platform owner plus admin-created users; organizations, teams and RBAC behave as in the full
  stack.
- Phases 1 and 2 change authentication and capture storage and need the most review. Phases 3 and
  4 are packaging and UI.
