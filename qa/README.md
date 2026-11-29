# Tokamak QA

End-to-end flows for Tokamak — login, the organization console, the API-key
lifecycle, the organization RBAC matrix, the account surface and the gateway's
public contract — written as Playwright specs that run against the local compose stack or a
deployment you point them at.

- `flows/` — one plan per flow, in Playwright's planner markdown.
- `tests/` — the specs. `seed.spec.ts` is the setup project: it decides how the
  deployment is signed in to and saves one session per role; `fixtures.ts`
  holds every knob.
- `DOD.md` — the bar every flow clears.

## Flows

| # | Plan | Spec | Exercises |
| --- | --- | --- | --- |
| 01 | `flows/01-login.md` | `login.spec.ts` | the sign-in hand-off, the preview bootstrap, an owner landing in the console |
| 02 | `flows/02-organization-console.md` | `organization-console.spec.ts` | every Organization page renders with no 5xx behind it; the retired `general` path redirects |
| 03 | `flows/03-api-key-lifecycle.md` | `api-key-lifecycle.spec.ts` | mint → listed → authenticates as its owner (bearer and `x-api-key`) → revoke → refused |
| 04 | `flows/04-rbac-organization.md` | `rbac-organization.spec.ts` | owner / member / nobody against `/v1/me/*` and `/v1/admin/active-org/*` |
| 05 | `flows/05-account-surface.md` | `account-surface.spec.ts` | every Account page renders with no 5xx behind it |
| 06 | `flows/06-api-smoke.md` | `api-smoke.spec.ts` | `/healthz`, `/v1/version`, `/v1/auth-config` coherence, the model catalog |
| 07 | `flows/07-agents-lifecycle.md` | `agents-lifecycle.spec.ts` | Agents on service accounts: create with a first key, the key works as the agent and is refused on account routes, the member is read-only, disable/enable, delete (mutating; cleans up) |
| 08 | `flows/08-inference.md` | `inference.spec.ts` | the core path: chat completions (plain and streamed), Anthropic Messages (plain and streamed), Responses, `x-api-key`, an agent key calling models, and typed refusals — contract and token accounting, never model wording |
| 09 | `flows/09-model-catalog.md` | `model-catalog.spec.ts` | every text model `GET /v1/models` advertises answers a real completion; the finding lists each one that does not, with the gateway's error |
| 10 | `flows/10-page-sweep.md` | `page-sweep.spec.ts` | every static route of `tokamak-web` renders as the owner with no 5xx, uncaught exception, error screen or bounce to sign-in |
| 11 | `flows/11-edge-security.md` | `edge-security.spec.ts` | browser hardening headers on the web app and gateway; CORS never grants a foreign origin credentials |

Flows 03, 04, 06, 08, 09 and 11 are API flows: they drive the same gateway
the SPA uses, with the session the seed establishes (or none, for 11).

## Run locally

The login form regression suite uses synthetic auth responses on a loopback Vite
server. Run `pnpm --filter @tokamak/qa exec playwright test --config playwright.login.config.ts`
to check the homepage and login page across enabled methods, password/code
submissions and mobile layouts. It also checks that the homepage stays light with saved/system dark preferences without changing the preference on other routes. Screenshots stay under ignored `todos/screenshots/login/`.
These checks do not prove real Keycloak credentials, SMTP delivery or OAuth completion.

`login/onboarding.spec.ts` also checks bounded personal-account readiness before
password, email-code and mocked OIDC authentication, restored-session repair,
the personal welcome and shared organization chooser (first sign-in only; a returning user lands in the remembered organization), failed switching,
restricted access, invitation returns and platform-path exclusions. Run it with
`pnpm --filter @tokamak/qa exec playwright test --config playwright.login.config.ts onboarding.spec.ts`.
Synthetic screenshots stay under ignored `todos/screenshots/onboarding/`.
These checks do not verify deployed domain enrollment or membership propagation.

The frontend consumes `POST /v1/me/bootstrap` with optional
`onboarding_eligible` and `personal_org: { state, organization_id }`.
States are `pending`, `active`, `failed` and `unavailable`; excluded identities
return `onboarding_eligible: false` and omit `personal_org`, so restricted users
can sign in and reach the existing `/auth/me` access gate. Eligible users must
receive a status even when provisioning is disabled. Readiness requires the
personal organization to appear in `GET /v1/me/organizations` with `is_personal`.
The server must preserve an existing valid effective organization, including its
implicit shared default when no active-org value is persisted, and reconcile
shared enrollment before reporting readiness. Before provisioning, the frontend
persists that implicit shared selection through `PUT /v1/me/active-organization`.
Repair compares effective IDs before and after bootstrap, restores a still-valid
prior organization on drift, and reloads scoped state if either observed scope
changed. Root repair loads the current organizations before starting bootstrap.
Organization-list requests have a 10-second deadline, including waiting for a
shared token refresh, so a stalled read cannot indefinitely disable setup retry.
Excluded zero-organization accounts see an explicit organization-access message
rather than a promise that personal provisioning is in progress. The root keeps
a stable content container across route suspension so stale setup content cannot
remain visible above the current screen.
Polling allows 90 seconds of readiness waits, bounded to 61 attempts and a
100-second request deadline; after
`active`, it polls only memberships to avoid repeated bootstrap login records.
Pending-bootstrap calls still need the backend's login-history deduplication.
Failed, unavailable or timed-out provisioning preserves access to an existing
server-confirmed membership with an explicit retryable warning. Unavailable
provisioning also completes authentication with zero memberships and shows a
recoverable setup screen on organization-scoped pages. Failed or timed-out setup
without memberships remains on the login/setup screen.
An approved zero-org invitee can finish authentication with an explicit warning
when returning to a validated local `/invites/:token` destination, allowing the
server-authorized acceptance flow to proceed. This exception does not grant
membership or bypass the account access gate. Password, code and OIDC cases are
covered by synthetic browser tests.
Restored-session repair is bound to the current token and a cancellable effect;
refresh aborts old-token polling and starts a fresh repair. Stale completions and
errors cannot update the new session. Unit and browser regressions cover a late
old-token 401, implicit shared-default preservation and server scope drift.

For the organization analytics (Home and Analytics; not the Insights product) and creation UI, a separate suite uses synthetic API responses and
starts an isolated Vite server on loopback port 3127. It needs no login, database seed,
or deployed data. Run from the repository root:

```sh
pnpm --filter @tokamak/qa exec playwright test --config playwright.insights.config.ts
```

It covers role scopes, spending drill-down, request/result evidence, exact amounts,
unavailable states, organization changes, keyboard controls and narrow layouts.
`insights/managed-agents.spec.ts` additionally covers exact-team agent management,
member read-only UI, observed Codex CLI attribution and foreign-organization list
refusal, with screenshots. These use synthetic responses; real auth/store
lifecycle coverage is `TestAgentsOverHTTP` with `TOKAMAK_AUTH_TEST_DB_DSN` pointing
only to a disposable Postgres database.
Creation checks cover the customer journey heading, accessible validation and service
errors, and retrying a failed switch without creating a duplicate organization.
`insights/budgets-acceptance.spec.ts` checks rolling team-budget remaining/exhausted
states and refuses mismatched-organization or failed-refresh data. The no-spend
database/SMTP acceptance procedure is in the budget review.
The review and plan distinguish these mocked
browser checks from read-only observations of a deployed stack and local-stack observations.

Bring the stack up with preview auth (see `.claude/skills/tokamak-local-stack`),
with the web image built against the local gateway:

```sh
cd infra/docker/tokamak
C="docker compose --env-file ../../../tokamak-services/.env -p tokamak -f compose.yml -f compose.preview.yml"
API_PUBLIC_URL=http://localhost:8080/ $C --profile web build web
$C --profile api --profile web up -d
```

Then, from the repository root:

```sh
pnpm install --filter @tokamak/qa
pnpm --filter @tokamak/qa exec playwright install chromium   # once
E2E_API_URL=http://localhost:8080 pnpm --filter @tokamak/qa test
```

Auth runs in preview mode there, so the suite signs in through
`/auth/preview-login` as `dev@tokamak.local` (an owner) and needs no credentials. On
a fresh database that login has no organization yet; give it one first (the
"fresh database" section of the local-stack skill), or the seed fails naming
the problem. The member row of the RBAC flow needs a second login: mint an
inference key for a plain member and pass it as `E2E_MEMBER_API_KEY`.

To exercise the sandbox's authentication path locally, provide locally minted
owner and member keys and set `E2E_AUTH_MODE=api_key`. Each persona gets its own
browser context, and setup checks that its saved browser credential belongs to
that persona and that both credentials resolve to the same organization.
The Agents lifecycle runs with the owner alone; its separate member-denial test
is explicitly skipped when no plain-member credential is provided. For complete
RBAC coverage, provide the member credential too. Browser artifacts go under
ignored `todos/screenshots/`.

`pnpm --filter @tokamak/qa test:contracts` checks the identity response
shapes used by setup and RBAC through the pinned `tsx` loader, including on
Node 20 without native TypeScript support. A nonzero key-bound `organization_id` wins over
browser selection; a zero or absent ID falls back to the server-resolved
`active_organization_id` for sessions with an implicit default organization.

## Route sweep (screenshots)

`route-sweep.mjs` is the visual companion to the flows: it opens every route of
the customer app and the admin console as a signed-in user, saves a full-page
PNG per route, and writes `results.json` with the final URL, console errors,
failed requests and any permission banner found in the page text.

```bash
SESSION_TOKEN=<jwt> OUT_DIR=./sweep-out pnpm --filter @tokamak/qa sweep
```

Seed a **session token**, not an inference API key. Org-gated pages (billing,
organisation settings) are gated client-side on `/v1/me/permissions`, and for an
API-key principal that map carries no organisation scopes, so those pages render
a "you cannot view" banner while the API would have answered 200. A key-seeded
sweep is clean by HTTP status and wrong by content; the summary marks such
routes `BANNER` so it cannot pass unnoticed. A platform admin can mint a session
for any user with `POST /v1/admin/users/impersonate`. `WEB_URL` and `ADMIN_URL`
default to dev.

## Knobs (`tests/fixtures.ts`)

| Variable | Purpose |
| --- | --- |
| `QA_BASE_URL` / `PLAYWRIGHT_BASE_URL` | the web app's origin; set by the replay from `base_url` |
| `E2E_API_URL` | the gateway origin the SPA calls; derived when unset (`dev.example.com` → `api-dev.example.com`, `localhost:3001` → `localhost:8080`) |
| `E2E_API_KEY` | an inference key minted by an organization **owner**; the sandbox credential for `dev` |
| `E2E_USER_EMAIL`, `E2E_USER_PASSWORD` | an owner login for the SSO ceremony, where the identity provider is reachable |
| `E2E_MEMBER_API_KEY`, or `E2E_MEMBER_EMAIL` / `E2E_MEMBER_PASSWORD` | a plain member of the **same** organization; unlocks the denied row of the RBAC matrix |
| `E2E_AUTH_MODE` | `preview`, `password` or `api_key`: force the sign-in method instead of detecting it. `E2E_AUTH_MODE=api_key E2E_API_KEY=sk_live_… ` against the local stack runs the suite exactly the way the `dev` sandbox will |
| `E2E_AGENT_API_KEY` | a key of an existing agent in the owner's organization; flow 08 calls models as it (skipped without it) |
| `E2E_INFERENCE_MODEL` | the cheap catalog model flow 08 calls; skipped without it |
| `E2E_CREDENTIAL_SCOPE` | `STAG`: every credential above is read only as `E2E_STAG_<rest>` (`E2E_STAG_API_KEY`, `E2E_STAG_MEMBER_API_KEY`, …), with no fallback to the bare name |

Every knob here is `E2E_`-prefixed.

## Complete disposable customer journeys

Use the isolated stack and fixture instructions in
[the local fixture guide](CUSTOMER_UX.md). The opt-in
`customer-ux/customer-ux.spec.ts` (run with `--config playwright.customer-ux.config.ts`, so a default run never collects it) requires the named `tokamak-customer-ux` Compose project,
Atlas/Borealis/personal organizations and seeded teams, plus local credited
fake-provider purchases. It refuses remote origins. It creates disposable
identities/invitations, temporarily stops and restarts only that project's
Mailpit service to test delivery failure, and changes selected fixture organizations.
There are no real email recipients or payment credentials.

```powershell
./qa/scripts/seed-customer-ux.ps1 -OrganizationId 1
$env:QA_BASE_URL = 'http://localhost:33001'
$env:E2E_API_URL = 'http://localhost:38080'
$env:E2E_CUSTOMER_UX = '1'
$uxSessions = Get-Content todos/ux/sessions.json -Raw | ConvertFrom-Json
$env:E2E_MEMBER_SESSION_TOKEN = $uxSessions.member.access_token
pnpm --filter @tokamak/qa typecheck
pnpm --filter @tokamak/qa test
```

`E2E_SESSION_TOKEN` and `E2E_MEMBER_SESSION_TOKEN` can seed actual session
credentials instead of inference keys; this is necessary to verify the scoped
permission maps used by the shell. Keep tokens and Playwright storage/traces
under ignored local paths. The customer fixture suite disables traces because
invitation links and temporary credentials occur in its requests.

The suite distinguishes owner/member/billing administrator/personal navigation,
fixed-role denial fixtures, roster read/write boundaries, checklist persistence,
analytics errors/bookmarks, receipt downloads, invitation recovery, delayed
organization responses, keyboard commands and 320/390px reflow. OAuth ceremony
checks do not apply to preview auth and must be tested separately in an OAuth
test deployment. Human completion-time and comprehension targets require participants.

## Billing simplification regressions

Run `pnpm --filter @tokamak/qa exec playwright test --config playwright.billing-ux.config.ts` from the repository root. The [suite](billing/billing-ux.spec.ts) starts the customer app on loopback port 3137 with the dev payment adapter and intercepts all API/provider requests with synthetic data. External requests are blocked. No deployed financial records or payment settings are changed. It checks the compact overview, quote review and dialog recovery, card-to-auto-top-up setup, explicit enable/disable, permissions, unavailable history, and narrow layouts in both themes. Real provider redirects, webhooks and financial reconciliation still require the intended disposable billing environment.

## The e2e form (`*.e2e.ts`)

Some flows also exist as plain-language agent tests replayed through
[tester-army/e2e](https://github.com/tester-army/e2e): each test states a goal
(`agent.act('open the Organization settings')`) and asserts with locators. The
first recording lands in `qa/.e2e/cache`; later runs replay it with **no model**,
`--strict-cache` (a stale recording is a named failure, never a quiet model call),
`--retries 0` and the `judgment`-tagged tests excluded.

Flows 02 (organization console) and 03 (API key lifecycle, bearer and `x-api-key`,
organization scope) exist in this form. No recording is committed: record one
against your own stack first. A strict replay requires every end anchor it
recorded to be on screen, by value (for example the organization's name), so a
recording replayed against an organization with another name is `REPLAY_STALE`,
not a pass.

    pnpm --filter @tokamak/qa record:e2e   # record: a read-write run (misses and stale steps are written to .e2e/cache); needs QA_MODEL and LLM_BASE_URL (an OpenAI-compatible endpoint)
    pnpm --filter @tokamak/qa test:e2e     # replay from the cache: strict, no judgment tests, no model key

`qa/tests/auth.setup.e2e.ts` signs in once and saves the `owner` session under
`qa/.e2e/sessions/`, which holds a live bearer and is gitignored along with
everything under `.e2e/` except the cache. `--no-cache` turns the cache off for
reads and writes alike: use it for a live reproduction, not for recording.
