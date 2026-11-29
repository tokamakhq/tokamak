# Tokamak local setup walkthrough

> **Video:** an 84-second silent walkthrough of every step below is in [`assets/setup-walkthrough/setup-walkthrough.mp4`](assets/setup-walkthrough/setup-walkthrough.mp4) (download or open the raw file on GitHub).

> **Short path:** `make tokamak-start` then `make tokamak-onboard` now do steps 2-5 and 7-12 below in two commands; see [onboarding.md](onboarding.md). This walkthrough stays as the illustrated, step-by-step log of what those scripts do and of the consoles.

A step-by-step guide to running the whole Tokamak stack on one machine with Docker Compose,
signing in, connecting an upstream model provider, and proving that inference is routed and
metered. Every screenshot was taken from a real run of this guide; terminal captures are trimmed
but not edited, and secrets are redacted.

Prerequisites: Docker Engine 24+ with the Compose plugin, `make`, Node 22+ with pnpm 10+, and about
8 GB of RAM. Build time for the four Go services, the web app and the admin console is roughly
10 minutes on a 4-core machine.

![](assets/setup-walkthrough/01-prerequisites.png)

## 1. Install the JavaScript dependencies

```bash
git clone https://github.com/tokamakhq/tokamak.git && cd tokamak
pnpm install
```

Installs the customer web app, the admin console, the docs site and the shared packages.

![](assets/setup-walkthrough/02-clone-install.png)

## 2. Create the environment file

```bash
make tokamak-setup
```

Copies `tokamak-services/config/env.dev.example` to `tokamak-services/.env` (if it does not exist)
and generates the per-checkout billing secrets and the provider-key encryption key. The file is
git-ignored. It ships `PREVIEW_AUTH_MODE=local`, which lets you sign in without an identity provider.

![](assets/setup-walkthrough/03-tokamak-setup.png)

## 3. Start the database, auth and core, and seed the dev service token

```bash
make tokamak-up-dev
```

Starts Postgres and Redis, starts auth and core so their boot migrations create the schemas, seeds
the system organization and the dev service token that core's provider bootstrap needs, then
recreates auth and core so they pick the seed up. Expected: four containers running.

![](assets/setup-walkthrough/04-tokamak-up-dev.png)

## 4. Start the gateway, billing and the frontends

```bash
COMPOSE_PROFILES=api,web,admin make tokamak-up
```

Builds and starts the gateway (the only public API listener), billing, the customer web app, the
admin console and the docs site.

![](assets/setup-walkthrough/05-tokamak-up.png)

## 5. Check health

```bash
make tokamak-health
docker compose ps
```

`tokamak-health` checks Postgres and the gateway. All containers should report `healthy`.

![](assets/setup-walkthrough/06-health-and-containers.png)

> The screenshots in this guide come from a stack that publishes every port on a non-default number
> (gateway 48080, customer app 48001, admin console 48003) so that it can run next to other
> projects. With the defaults the addresses are `http://localhost:8080`, `:3001` and `:3003`.

## 6. Sign in to the admin console

Open the admin console. With preview login enabled, **Sign in** signs you in as the local
platform administrator `dev@tokamak.local` with no password.

![](assets/setup-walkthrough/07-admin-sign-in.png)

![](assets/setup-walkthrough/08-admin-home.png)

## 7. Sign in to the customer app and pick an organization

A fresh database has no organization yet. Create one,
then open the customer app. On the first sign-in it asks which organization to use.

```bash
J=$(curl -s -X POST http://localhost:8080/auth/preview-login | jq -r .access_token)
curl -s -X POST http://localhost:8080/v1/admin/organizations -H "Authorization: Bearer $J" \
  -H 'Content-Type: application/json' -d '{"name":"Acme Local","owner_email":"dev@tokamak.local"}'
```

![](assets/setup-walkthrough/09-web-first-sign-in.png)

![](assets/setup-walkthrough/10-web-home.png)

## 8. Register an upstream provider

A provider is any OpenAI-compatible endpoint. Register it in the admin console (**Models >
Providers > Add Provider**) or with the admin API. Tokamak stores the key encrypted and never
returns it.

```bash
curl -s -X POST http://localhost:8080/v1/admin/providers -H "Authorization: Bearer $J" \
  -H 'Content-Type: application/json' -d '{
    "name": "Upstream (example)", "vendor": "custom", "base_url": "https://api.example.com/v1",
    "api_key": "sk-…REDACTED", "active": true, "category": "llm",
    "auto_enable_new_models": false, "selected_model_ids": ["example-model"]}'
```

A vendor can be registered only once per stack, so use `custom` (or another vendor name) for a
second provider. The provider's models are discovered from `GET {base_url}/models`.

![](assets/setup-walkthrough/11-register-provider.png)

![](assets/setup-walkthrough/12-admin-providers.png)

## 9. Expose and price the model

A model is served only when an active offering has a price. In **Models** open the model, add a
price version on its offering (micro-USD per 1,000 tokens: `usd_per_million x 1000`) and activate
the offering. The local boot gate in `AUTHORITY` billing mode refuses unpriced servable models.

![](assets/setup-walkthrough/13-admin-models.png)

![](assets/setup-walkthrough/14-admin-pricing.png)

## 10. Create an API key

In the customer app open **Account > API keys > Create API key**. The secret is shown once; the
screenshot below has it blurred.

![](assets/setup-walkthrough/15-web-api-keys.png)

![](assets/setup-walkthrough/16-web-api-key-create.png)

![](assets/setup-walkthrough/17-web-api-key-created.png)

## 11. Call the model through the gateway

```bash
curl -s http://localhost:8080/v1/models -H "X-API-Key: $TOKAMAK_API_KEY"
```

![](assets/setup-walkthrough/18-models-list.png)

Chat Completions, plain and streamed:

![](assets/setup-walkthrough/19-inference-chat.png)

Anthropic Messages and OpenAI Responses, the other two wire-frozen dialects:

![](assets/setup-walkthrough/20-inference-messages-responses.png)

## 12. See the usage metered

Every request writes a usage row with token counts, cost and the credential source. The cost here
is `prompt_tokens x $0.02/M + completion_tokens x $0.10/M` for the rates entered in step 9.

![](assets/setup-walkthrough/21-usage-metered.png)

The same data in the customer app:

![](assets/setup-walkthrough/22-web-analytics.png)

![](assets/setup-walkthrough/23-web-usage.png)

## 13. Billing

With the billing development override (preview auth, a fake Stripe and Airwallex, billing in
`AUTHORITY` mode) the wallet, deposits and the operator console work locally. See
[Billing development](#billing-development-override) below.

![](assets/setup-walkthrough/24-web-billing.png)

![](assets/setup-walkthrough/25-admin-billing.png)

## End-to-end results

Everything the repository defines was run against this stack. "Skipped" lists the reason.

![](assets/setup-walkthrough/26-e2e-go-suites.png)

![](assets/setup-walkthrough/27-e2e-cli.png)

![](assets/setup-walkthrough/28-e2e-playwright.png)

| Suite | Command | Result |
|---|---|---|
| Auth | `make -C tokamak-services test-e2e-auth` | 4 passed |
| Delegation | `make -C tokamak-services test-e2e-delegation` | 1 passed |
| Boundary | `make -C tokamak-services test-e2e-boundary` | 14 passed (needs a platform-only identity, an owned org, an ownerless org and impersonation enabled) |
| Usage | `make -C tokamak-services test-e2e-usage` | 5 passed |
| Billing | `make -C tokamak-services test-e2e-billing` | 25 passed (Stripe 18, Airwallex 6, enforced wallet 1) |
| Bring your own key | `make -C tokamak-services test-e2e-byok` | 26 checks passed |
| CLI | `bash tokamak-services/tests/e2e/cli/run-tests.sh` | 310 passed, 9 skipped (no PowerShell, no live API for `claude -p`), 11 suites |
| Playwright flows 01-11 | `pnpm --filter @tokamak/qa test` | 111 passed, 9 skipped (member credential, real SSO login) |
| Playwright login + onboarding | `playwright.login.config.ts` | 42 passed |
| Playwright console teams | `playwright.console-teams.config.ts` | 3 passed |
| Playwright operations | `playwright.operations.config.ts` | 1 passed |
| Playwright billing UX | `playwright.billing-ux.config.ts` | 13 passed |
| Playwright insights | `playwright.insights.config.ts` | 75 passed |
| QA contracts, token economics | `test:contracts`, `unittest` | 4 and 3 passed |
| e2e replay (`*.e2e.ts`) | `pnpm --filter @tokamak/qa test:e2e` | 10 passed (the one model-recorded journey is now a locator-driven click; the model-judged check stays in `judgment.e2e.ts`, excluded from replay) |
| Not run | customer-ux, MCP local stack | need PowerShell seeding or a dedicated disposable stack |

### Billing development override

```bash
make -C infra/docker/tokamak up-billing-dev
```

Adds the preview-login override, `fakestripe` and `fakeairwallex`, and runs core in `AUTHORITY`
mode, so an enforced wallet is actually charged and an empty one answers `402`. It also enables the
personal-organization provisioning driver.

## Troubleshooting

These are the problems hit while writing this guide, with the fix for each.

| Symptom | Cause | Fix |
|---|---|---|
| The web app shows a Google sign-in button, or `/v1/auth-config` says `"auth_mode":"oauth"` | `PREVIEW_AUTH_MODE` in `.env` reached auth but not core | Fixed in `services-core.yml`; on an older checkout use `make tokamak-start-preview` |
| `403 Access restricted to internal and invited users only` on every `/v1` admin call | `INTERNAL_EMAIL` in `.env` was not passed to core or auth | Fixed in `services-core.yml` and `services-auth.yml` |
| `make tokamak-up-dev` fails with `container 'tokamak-api-db-1' not found` or "is not running" | The seed script assumed the default compose project name | Fixed: it follows `COMPOSE_PROJECT_NAME` |
| The web app calls a remote API host and every request fails | `API_PUBLIC_URL` is baked into the bundle at build time and the template pointed at a remote host | Fixed in `env.dev.example`; set it to your gateway origin and rebuild the web image |
| Auth and core crash-loop with `dial tcp ...:<port> (api-db): connection refused` after you change the database port | `POSTGRES_PORT` is also the port in the service DSNs | Keep `POSTGRES_PORT=5432` and remap only the host side of the published port |
| Billing logs `connection refused` on `tokamak-gateway:<port>/.well-known/tokamak-authz-jwks.json` | `TOKAMAK_DELEGATION_JWKS_URL` still names port 8080 after `GATEWAY_HTTP_PORT` changed | Change both together |
| The admin console Billing page says "Billing operator surface is not configured" | Core was never given the billing operator token | Fixed in `services-core.yml` (`TOKAMAK_CORE_BILLING_OPS_TOKEN`) |
| `make tokamak-health` reports the gateway healthy while your gateway is down | The target probed port 8080 regardless of `GATEWAY_HTTP_PORT`, so another stack answered | Fixed: it honours `GATEWAY_HTTP_PORT` |
| Registering a second provider fails with `provider with vendor already exists` | One provider per vendor per stack | Use another vendor name (`custom`, `groq`, ...) |
| A model shows in the catalog but answers `404` | The offering is inactive or unpriced | Price the offering and activate it (step 9) |
| `POST .../provider-credentials/discover` answers `500 cannot get array length of a scalar` | An unpriced model row stores a JSON `null` for its price lines | Fixed in `orgcredentialrepo` |
| A billing e2e test fails with `wallet_not_found` right after `billing-dev-reset` | The reset drops the wallet | Run `make -C infra/docker/tokamak billing-dev-provision` |
| The checkout success leg answers `404` | `TOKAMAK_BILLING_CHECKOUT_RETURN_BASE_URL` pointed at a gateway on another port | Set it to the public gateway origin |
| `launch claude` tests fail, `Could not verify native Claude routing` | The CLI now probes `/v1/models` for a routing header; the CLI test mock did not send it | Fixed in the CLI test harness |
| Insights specs fail with `Could not preserve your organization selection`, or cannot find the Leaderboard, Efficiency, Budgets & policies or Value tab | The app persists the implicit organization selection at sign-in (`PUT /v1/me/active-organization`, then `POST /v1/me/bootstrap`), and the detail level defaults to Simple, which hides those tabs | Fixed in the specs: fixtures answer the sign-in writes, and tab specs seed `ui-preferences-storage` with `detailMode: advanced` |
