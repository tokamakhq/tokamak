# Onboarding: from `git clone` to a metered request

Three commands take a clean clone to a working Tokamak: a provider registered and priced, an organization, an
API key, and one chat plus one streamed request proven in the usage data. Every screenshot below was taken from a
real run of the scripts on a fresh, isolated stack.

```bash
git clone https://github.com/tokamakhq/tokamak.git && cd tokamak
make tokamak-start      # setup, build, migrate, seed, start everything
make tokamak-onboard    # provider, prices, organization, API key, smoke test
```

![The three commands](assets/onboarding/01-clone-and-start.png)

**Prerequisites:** Docker Engine 24+ with the Compose plugin, `make`, Python 3.10+ (standard library only), `curl`,
about 8 GB of RAM. Node and pnpm are not needed to run the stack: the images install their own dependencies.
On Windows use WSL or Git Bash; the onboarding scripts are not ported to native PowerShell.

> **Development only.** Onboarding signs in with the preview login (`PREVIEW_AUTH_MODE=local`, the platform admin
> `dev@tokamak.local`) and relies on the dev service token that `make tokamak-up-dev` seeds. Both exist so a
> laptop works with no identity provider. Never enable them on a deployment, and do not use this flow to seed one:
> the script refuses preview sign-in against a non-loopback gateway unless you pass `--insecure-preview`.

## 1. `make tokamak-start`

Runs, in order: `make tokamak-setup` (writes `tokamak-services/.env` and generates the per-checkout secrets), a
read-only preflight of the `.env` and the host ports, an image build, `make tokamak-up-dev` (Postgres and Redis,
auth and core so their migrations create the schemas, the dev service token seed, a restart of both), and every
service in `COMPOSE_PROFILES` (default `api,web,admin,demo`: gateway, billing, customer app, admin console, docs
and the demo upstream). Export `COMPOSE_PROFILES` to choose your own set. It ends by checking the containers and
the gateway; `make tokamak-health` is the same check and now fails when auth or core is down.

![make tokamak-start finishing](assets/onboarding/02-start-ready.png)

The first build takes about 10 minutes on 4 cores and is unattended; later runs reuse the Docker cache.
Measured timings are in [Timings](#timings).

## 2. `make tokamak-onboard`

On a terminal it asks for a preset and, for real providers, the key (hidden), the models and their prices. With
flags or environment variables it never prompts, so it also runs in CI:

```bash
make tokamak-onboard                                    # interactive
make tokamak-onboard ARGS="--preset demo --yes"         # no prompts, no external account
```

![Interactive prompts](assets/onboarding/03-onboard-interactive.png)

Each step prints one line: `[ok]` (did it), `[skip]` (already done), `[warn]` or `[fail]` with the fix. The run ends
with a summary box (URLs, the key, a curl, OpenAI SDK and CLI snippets):

![Summary box](assets/onboarding/04-onboard-summary.png)

The new API key is printed **once**, on a terminal, and saved to `.tokamak-onboard/credentials.env` (mode 0600,
directory 0700, git-ignored) together with `TOKAMAK_BASE_URL`. When stdout is not a terminal the key is only in the
file unless you pass `--show-key`.

![The pasted curl](assets/onboarding/05-curl.png)

### Presets

| Preset | Upstream | Needs | Notes |
|---|---|---|---|
| `demo` | the bundled `usagestub` (`http://usagestub:9876/v1`, vendor `custom`) | nothing | **Synthetic replies**, not a model. Fixed usage per request: 13 prompt tokens (3 are cache reads) and 7 completion tokens, priced at the demo rate of $1000 / $2000 per 1M tokens, so each request meters exactly $0.024. |
| `openai` | `https://api.openai.com/v1`, vendor `openai` | `OPENAI_API_KEY`, `--models`, prices | One provider per vendor: a second OpenAI endpoint needs the `compatible` preset. |
| `anthropic` | `https://api.anthropic.com/v1`, vendor `anthropic` | `ANTHROPIC_API_KEY`, `--models`, prices | Same. |
| `compatible` | your `--base-url` (vLLM, Ollama, LiteLLM, another gateway), vendor `custom` | `--base-url`, `--models`, prices; a key if the endpoint needs one | Several are allowed; give each its own `--provider-name`. Core calls the URL from inside the Compose network: `localhost` there is the container, so use a service name or `host.docker.internal`. |

`presets.json` keeps prices only for `demo`. Real providers change prices and model ids, so you supply both:
`--price-in` and `--price-out` are **USD per 1M tokens** (use `0` for a self-hosted model). The script refuses to
leave a model unpriced, because an unpriced model is costed at an invented fallback rate ($3 / $6 per 1M) that
would make the first usage number a lie. Prices are stored as micro-USD per 1K tokens (`usd_per_million x 1000`);
a price finer than that is rejected.

Using a real provider (the key is typed hidden, or read from the environment; this run registered an
OpenAI-compatible endpoint, listed its models, priced one and proved it with a chat and a stream):

```bash
export OPENAI_API_KEY=...              # read from the environment, never from argv; or --api-key-stdin
make tokamak-onboard ARGS="--preset openai --models gpt-4o-mini --price-in 0.15 --price-out 0.6 --yes"
```

The provider is **tested before it is saved** (`POST /v1/admin/providers/preview-models`, core fetches the
provider's `/models`): a wrong URL or key fails with the upstream's answer and nothing is stored. The smoke test
then makes exactly one chat and one streamed request with `max_tokens: 16`, never retries on `429`, and so spends a
few cents at most.

### Flags and environment

Flags win over environment variables; every prompt has a flag.

| Flag | Environment | Default |
|---|---|---|
| `--preset demo\|openai\|anthropic\|compatible` | `ONBOARD_PRESET` | prompt; `demo` when non-interactive |
| `--base-url URL` | `ONBOARD_BASE_URL` | the preset's; required for `compatible` |
| `--api-key-env NAME` | | the preset's variable, else `ONBOARD_PROVIDER_KEY` |
| `--api-key-stdin` | | off; reads one line from stdin |
| `--models a,b` | `ONBOARD_MODELS` | the preset's; otherwise choose from the discovered list (interactive) |
| `--price-in USD`, `--price-out USD` | `ONBOARD_PRICE_IN`, `ONBOARD_PRICE_OUT` | the preset's (demo); otherwise asked, or required |
| `--provider-name NAME` | `ONBOARD_PROVIDER_NAME` | `Tokamak onboarding - <preset>` |
| `--org NAME` | `ONBOARD_ORG` | `Tokamak Local` (the only existing organization is reused when no name is given) |
| `--gateway URL` | `GATEWAY_URL` | `http://localhost:<gateway port from the .env>` |
| `--token JWT` | `TOKAMAK_ADMIN_TOKEN` | preview sign-in. Prefer the variable: argv is visible in `ps`. |
| `--reset-key` | | reuse the saved key while it works |
| `--show-key` | | print a new key only on a terminal |
| `--yes` | `CI=1` | prompt when stdin is a terminal |
| `--json` | | one JSON document on stdout; the key is never in it |
| `--doctor`, `--only a,b` | | see [Doctor](#3-make-tokamak-doctor) |
| `--env-file`, `--project` | `COMPOSE_ENV_FILE`, `COMPOSE_PROJECT_NAME` | `tokamak-services/.env`, `tokamak` |
| `--insecure-preview` | | refuse preview sign-in on a non-loopback gateway |

### Idempotency

Rerun it any time. The organization, provider, prices and key are looked up first and only created when missing:
a second run makes no create call, reuses a saved key that still works, and just repeats the smoke test.

![A rerun creates nothing](assets/onboarding/06-rerun-idempotent.png)

- **Organization**: reused by name; with no `--org` and exactly one organization, that one.
- **Provider**: matched by name. A provider with the same name but another URL is an error (`--provider-name`
  registers a second endpoint), never a silent reuse.
- **Prices**: an open override equal to the target writes nothing.
- **Key**: `.tokamak-onboard/credentials.env` is reused while `GET /v1/models` accepts it. A key's secret cannot be
  recovered, so if the file is lost a new key named `onboard-<timestamp>` is minted. `--reset-key` forces one.

### What the screens show afterwards

Customer app (`http://localhost:3001`): signed in, the organization, the key and the metered request.

| | |
|---|---|
| ![Customer app home](assets/onboarding/07-web-home.png) | ![API keys](assets/onboarding/08-web-api-keys.png) |
| ![Analytics](assets/onboarding/09-web-analytics.png) | |

Admin console (`http://localhost:3003`): the provider, the model with its price and the platform status.

| | |
|---|---|
| ![Providers](assets/onboarding/10-admin-providers.png) | ![Model and price](assets/onboarding/11-admin-model-price.png) |
| ![Status](assets/onboarding/12-admin-status.png) | |

## 3. `make tokamak-doctor`

Read-only, exits non-zero on any `FAIL`, and prints the fix for everything that is not a `PASS`:

| Check | What it looks at |
|---|---|
| `python`, `docker` | interpreter and Compose versions |
| `containers` | each service of the project is running and healthy (auth, core, gateway, database and cache are required; billing, web, admin and the demo upstream are warnings) |
| `env` | the generated secrets are present, `POSTGRES_PORT` is 5432, and the port rules: `API_PUBLIC_URL`, `TOKAMAK_DELEGATION_JWKS_URL`, `ADMIN_BACKEND_URL` against the gateway port, the CORS and auth origins against the web and admin ports |
| `ports` | a host port the stack needs is held by another process (names the process and the variable to change) |
| `gateway`, `auth`, `login` | `/healthz`, `auth_mode`, the preview sign-in and its CORS reflection |
| `status` | `GET /v1/admin/status`: core and auth operational; other features that are not operational are listed as one warning |
| `catalog` | active provider models, each with a price |
| `provider` | core can fetch each active provider's `/models` (reachability from inside the network, not from your host) |
| `billing` | what status reports for billing (disabled by default) |
| `credentials` | `.tokamak-onboard/credentials.env` is 0600 and its key still works |

![Doctor passing](assets/onboarding/13-doctor-pass.png)

A deliberate failure, `tokamak-core` stopped, names the container and the fix:

![Doctor failing](assets/onboarding/14-doctor-fail.png)

Run a subset with `ARGS="--only containers,ports"`.

## Point the `tokamak` CLI at your gateway

The CLI reads `TOKAMAK_API_KEY` and `TOKAMAK_BASE_URL` and, when both are set, ignores its config file. Onboarding
saves exactly that pair, so no login is needed:

```bash
set -a; . .tokamak-onboard/credentials.env; set +a
tokamak launch claude --model <id from /v1/models> --no-pin-claude      # or codex | opencode | pi
```

`tokamak launch claude` is verified end to end (one prompt, metered, visible in Analytics): see
[Launch Claude Code against your local stack](launch-claude-local.md) for the exact commands, what leaves your machine
(`TOKAMAK_DISABLE_AUTO_UPDATE=1`, `CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1`), the model mapping and a troubleshooting
table. `tokamak usage` and, from this branch, `tokamak status` read the pair. `TOKAMAK_BASE_URL` is the **gateway**
origin (default `http://localhost:8080`), not the web app. The interactive `tokamak auth --api-url http://localhost:8080`
(browser approval) works for a default-port stack; the CLI treats any loopback base as a local stack, honours an explicit
four-digit `8xxx` port as the gateway and otherwise assumes `8080` and web `3001`. For any other gateway port use the
environment pair above.

## Call it from code

```python
import os
from openai import OpenAI
client = OpenAI(base_url=os.environ["TOKAMAK_BASE_URL"] + "/v1", api_key=os.environ["TOKAMAK_API_KEY"])
print(client.chat.completions.create(model="usagestub-mini", messages=[{"role": "user", "content": "Hello"}]))
```

Use the model id `GET /v1/models` returns; it can differ from the upstream's id.

## Moving a port

The `*_PORT` variable alone is not enough. Tokamak publishes `host:container` with the same number for the gateway
and the services read each other by Compose name, so:

| You change | Also set | Then |
|---|---|---|
| `GATEWAY_HTTP_PORT` | `TOKAMAK_DELEGATION_JWKS_URL`, `ADMIN_BACKEND_URL=http://tokamak-gateway:<port>`, `API_PUBLIC_URL=http://localhost:<port>/` | rebuild the web image: the API origin is baked into the bundle |
| `WEB_PORT` or `ADMIN_PORT` | the new origin in `CORS_ALLOWED_ORIGINS` and `TOKAMAK_AUTH_BROWSER_ORIGINS` | recreate the stack |
| the database host port | `POSTGRES_HOST_PORT` (never `POSTGRES_PORT`: it is the port inside every DSN) | |
| a second stack on the machine | `COMPOSE_PROJECT_NAME`, `TOKAMAK_NETWORK_NAME` (a shared network lets the two `api-db` hosts hijack each other), and distinct ports | |

`make tokamak-doctor` checks every row, and `make tokamak-start` runs the `env` and `ports` checks before building.

## Troubleshooting

| Symptom | Cause | Fix |
|---|---|---|
| `make tokamak-start` stops at "host port N is already in use" | something else listens there (often 8080, 5432, 3000) | set the variable the message names; see [Moving a port](#moving-a-port) |
| `[fail] error preview sign-in is off (404)` | `PREVIEW_AUTH_MODE` is not `local` on core and auth | set it in the `.env`, recreate core and auth, or pass an admin `--token` |
| `preview sign-in refused the account (403)` | `INTERNAL_EMAIL` did not reach core and auth | `INTERNAL_EMAIL=tokamak.local` in the `.env` |
| every admin call answers `403 rbac: platform access denied` right after a fresh start | a fresh database grants platform admin only to users that exist when auth boots, and the preview user is created by the first sign-in | onboarding restarts `tokamak-auth` once and signs in again; by hand: `docker compose -p tokamak restart tokamak-auth` |
| `could not reach the provider (500)` at the test-connect step | wrong URL or key, or `localhost` in the URL (core is in a container) | fix the URL (service name or `host.docker.internal`); nothing was saved |
| `the 'compatible' preset needs a base URL` / `no price for <model>` / `no models selected` | a required flag is missing in non-interactive mode | pass `--base-url`, `--price-in/--price-out`, `--models` |
| `a provider with vendor 'openai' already exists` | one provider per vendor | use `--preset compatible --provider-name ...` (vendor `custom`) |
| `chat completion: ... (402)` or `503 billing_unavailable` | billing is enforced for the organization | see [Billing](#billing-enforced-stacks) |
| `chat completion: the request was refused (403)` with an HTML or Cloudflare body | the upstream (often behind a WAF) refuses core's non-browser client | register an endpoint it accepts, or a pass-through you control |
| `429` from the smoke test | the upstream rate-limited; a probe can arm a per-model cooldown for minutes | wait; onboarding never retries |
| the customer app shows "Personal account setup is unavailable. Please retry account setup." | personal-organization provisioning is off on the base stack (`ORG_PROVISIONING_ENABLED`); onboarding creates the organization explicitly, so the app works | ignore it, or enable provisioning on core and auth (the billing override does) |
| the customer app calls a remote API host | `API_PUBLIC_URL` in an old `.env` is baked into the web image | set it to your gateway origin and `make tokamak-reload-web` |
| `metering mismatch` (demo) or usage not visible | ingestion is asynchronous; a mismatch means the price or the ingest path is wrong | `make tokamak-doctor`; a timeout alone is only a warning |
| `make tokamak-down` left containers running (older checkouts) | `down` only handled the active profiles | fixed: it now uses every profile |

The older, illustrated problem log is [setup-walkthrough.md](setup-walkthrough.md).

## Billing-enforced stacks

The default stack runs billing `DISABLED`: no wallet is needed and the smoke test passes. Under the billing
development override (`make -C infra/docker/tokamak up-billing-dev`, core in `AUTHORITY` mode) an organization with
no wallet answers `503 billing_unavailable` and an empty wallet answers `402` on a paid model. Onboarding then stops
at the smoke test with that explanation; it does not move money. Price models before starting core in `AUTHORITY`
mode (core refuses to boot with servable models unpriced), provision the wallet with
`make -C infra/docker/tokamak billing-dev-provision`, enrol it with `billing-dev-enroll`, and deposit through the
customer app (fakestripe completes the payment). The billing runbook is in
[tokamak-services/docs](../tokamak-services/docs/README.md).

## What onboarding does, call by call

All calls go through the gateway. `onboard.py` is the executable version of this table, so you can do it by hand.

| Step | Call | Notes |
|---|---|---|
| Wait | `GET /healthz` | up to 120 s |
| Sign in | `POST /auth/preview-login` (or your `--token`) | 404 = preview off, 403 = `INTERNAL_EMAIL` |
| Platform admin | `GET /v1/admin/status` | a 403 on a fresh database triggers one `restart tokamak-auth` and a new sign-in |
| User | `POST /v1/me/bootstrap` | idempotent; not required for the next step, kept because the apps call it |
| Organization | `GET /v1/me/organizations`, else `POST /v1/organizations {"name","template":"api_only"}`, then `PUT /v1/me/active-organization` | the auth-side list is filled asynchronously (a few seconds); the numeric id comes from it |
| Test connect | `POST /v1/admin/providers/preview-models` | nothing is saved |
| Provider | `GET /v1/admin/providers`, then `POST /v1/admin/providers` (or `POST .../{id}/sync`) with `auto_enable_new_models` and `selected_model_ids` | the key goes in the body only; auth stores it |
| Price | `GET /v1/admin/models/provider-models`, `GET/POST /v1/admin/models/manage/models/{id}/prices` (an override **on the offering**), `PATCH .../offerings/{id} {"active":true}` | same flow as `tokamak-services/scripts/dev/seed-usagestub-provider.sh`; the script fails unless the offering's billing price is populated |
| Key | `GET /auth/api-keys`, `POST /auth/api-keys {"name","organization_id","kind":"inference"}` | the secret is returned once |
| Smoke test | `GET /v1/models`, `POST /v1/chat/completions` (plain, then `"stream":true`) with the new key | |
| Meter | `GET /v1/usage/me?start_date=&end_date=` | polled up to 40 s; compares the before/after difference |

## Verifying the onboarding yourself

`scripts/onboard/e2e.sh` is the acceptance test. It builds a completely isolated stack (own Compose project and
network, fresh volumes, a throwaway env file, host ports 49000-49999 only), then runs `make start`, onboarding,
an idempotent rerun, independent curl assertions, the metering check, the doctor, a doctor failure with core
stopped, and a refused unreachable provider, and removes only its own project. Unit tests need nothing:

```bash
python3 -m unittest discover -s scripts/onboard/tests -p 'test_*.py'
bash scripts/onboard/e2e.sh            # about 5 minutes with a warm cache, about 15 from nothing
```

Optional hooks `E2E_REAL_BASE_URL`, `E2E_REAL_KEY_ENV`, `E2E_REAL_MODEL`, `E2E_REAL_PRICE_IN/OUT` also onboard one
real OpenAI-compatible endpoint; that spends real money, keep it tiny.

## Design notes: questions settled while building this

| Question | Answer |
|---|---|
| Does `POST /v1/organizations` as the preview user leave a usable organization, and does the key mint take the id from `GET /v1/me/organizations`? | Yes. The creator becomes owner. The auth-side list is filled asynchronously (a few seconds), so onboarding polls it; the key is minted with that list's numeric `id`. |
| Does vendor `custom` with the stub work? | Yes: discovery, sync, plain and streamed chat. The demo uses `custom` because the existing billing seed's vendor `openai` would block registering a real OpenAI provider later. |
| Is `POST /v1/me/bootstrap` required first? | No: organization creation returned 201 without it on a fresh database. It stays as an idempotent call. A different step is required: the platform-admin grant needs one `tokamak-auth` restart after the first sign-in (see troubleshooting); this was not in the proposal. |
| Which URL does the CLI need? | The gateway origin, via `TOKAMAK_BASE_URL`; see [Point the CLI](#point-the-tokamak-cli-at-your-gateway). Both `--api-url` examples in the repo work for default ports. |
| Can a price be zero? | Yes. A zero price populates the offering's billing price and the model is served, so `--price-in 0 --price-out 0` is the honest way to onboard a free self-hosted model. |
| `/v1/usage/me` shape | `total_usage.request_count`, `total_prompt_tokens`, `total_completion_tokens`, `cache_read_tokens`, `estimated_cost_usd` (a decimal string). The stub's 13 prompt tokens meter as 10 billable plus 3 cache reads, so a demo request costs $0.024, not $0.027. |
| Does the `api_only` template hide pages in the customer app? | The customer app shows Analytics, the API keys page and the organization pages for an `api_only` organization (screenshots above). |
| Do the demo service and the billing override both define `usagestub`? | They merge by service name (profiles are unioned, the override adds the published port). The demo service lives in the base project (`demo-upstream.yml`, profile `demo`) rather than an overlay, so `down` and `--remove-orphans` treat it like every other service. |

Defects found and fixed along the way: `make tokamak-health` ignored auth and core; `make tokamak-down` and
`down-clean` skipped services whose profile was not active; the Compose network name and the database host port could
not be changed without breaking the stack (`TOKAMAK_NETWORK_NAME`, `POSTGRES_HOST_PORT`); `make tokamak-setup`
could only write `tokamak-services/.env` (`ENV_FILE`).

## Timings

Measured on a 4-core, 15 GB machine with a warm Docker build cache (a cold build adds roughly 10 minutes):

| Step | Wall clock | Notes |
|---|---|---|
| Image build (`docker compose build`) | 61 s warm cache (e2e); within the 5 m 46 s below on a clean copy | the first build on a machine with no cache is the slow, unattended part |
| `make tokamak-start` on a clean copy of the tree (setup, preflight, build of every changed layer, migrate, seed, start) | 5 m 46 s | measured from a fresh export of the repository with no `.env`; most layers came from the local build cache |
| `make tokamak-start` once images exist | about 45-50 s | database, migrations, seed, restart, every service healthy |
| `make tokamak-onboard` (demo preset, includes one auth restart on a fresh database) | about 8 s non-interactive | typing the prompts is the rest |
| `make tokamak-onboard` rerun | about 3 s | creates nothing |
| `scripts/onboard/e2e.sh` end to end | about 2 minutes with a warm cache | 18 assertions |
