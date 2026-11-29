# Airwallex setup runbook

How to register Airwallex as a **second** payment provider on a Tokamak
deployment that already takes card payments through Stripe — and what that does
and does not change. Read [../reference/billing.md](../reference/billing.md) §2.7
for the operator model (one port, N adapters, MP-1..MP-16) and
[../reference/env.md](../reference/env.md) for every knob's exact contract; this
runbook is the ordered procedure.

> **What this runbook does NOT do.** It does not make Airwallex the default
> provider. Registering the adapter changes nothing for existing customers: every
> stored deposit, saved card, refund and dispute keeps routing to the provider
> recorded on its row (MP-4). New purchases using a saved card use that card's
> provider; other new purchases use `TOKAMAK_BILLING_DEFAULT_PAYMENT_PROVIDER`,
> which stays `stripe`. Switching the
> default is a separate, gated change (multi-provider plan §10 Q1/Q2) with its
> own procedure; this runbook ends one step before it.

## 0. Before you start — the one knob every deployment needs first

`TOKAMAK_BILLING_DEFAULT_PAYMENT_PROVIDER` is **the payments switch**, and it is
never inferred (MP-5). While it is unset, billing ignores every payment credential
and the deposit surface stays off. A Stripe-only deployment upgraded to the
multi-provider billing service **takes no payments** until it names its default:

```
TOKAMAK_BILLING_DEFAULT_PAYMENT_PROVIDER=stripe
```

Set this on the Stripe-only deployment first and deploy it. Only then add a
second provider. (On an existing database the upgrade from a Stripe-only schema runs a bounded
write pause on `deposits`, `payment_methods` and `refund_orders` while six unique
indexes build, then a brief read/write lock to replace the refund CHECK without
scanning, and validates the audit CHECK in its own transaction afterwards. A fresh
install gets the final schema from `services/billing/migrations/000001_baseline.up.sql`.
Schedule an in-place upgrade accordingly.)

## 1. Prerequisites

| You need | Why |
|---|---|
| An Airwallex account with **Payments** enabled, in the environment that matches the deployment: **demo** for a `test`-band deployment, **production** for a `live`-band one | Airwallex has no key prefix and no `livemode` flag; billing pairs `TOKAMAK_BILLING_AIRWALLEX_ENV` with `TOKAMAK_BILLING_DEPLOYMENT_BAND` at boot and refuses a mismatch (MP-8). |
| An API **client id + API key** pair from Airwallex → Developer → API keys, with Payments scopes (payment intents, payment consents / saved cards, refunds, disputes) | The adapter logs in once at boot. A **rejected** credential (401/403) refuses boot; an **unreachable** Airwallex registers the adapter as unavailable and retries in the background (MP-12). |
| A webhook **notification URL** you control and its **HMAC secret** (Airwallex → Developer → Webhooks) | Presence of the secret gates the mount of `POST /v1/billing/webhooks/airwallex`. Signature is verified over `x-timestamp ‖ raw body` with a 5-minute skew tolerance, before anything is stored. |
| The public gateway base URL of the deployment | The webhook URL and the checkout return leg are built from it (`TOKAMAK_BILLING_CHECKOUT_RETURN_BASE_URL`). |
| `TOKAMAK_BILLING_DEPOSIT_BINDING_SECRETS` already set | The product binding (an HMAC over deposit id, subject, gross, quote version) travels in the Airwallex intent's metadata exactly as in a Stripe session's. Without it a provider object that carries no id of ours is refused, not credited. |

## 2. Configure billing

Add these to the billing service's environment. The client id, API key and
environment are required to register the adapter; a missing credential half or
invalid environment refuses boot. The webhook secret separately gates the
webhook route: omitting it does not refuse boot, but leaves that route unmounted.
Configure it for this rollout so payment notifications can be received:

```
TOKAMAK_BILLING_AIRWALLEX_CLIENT_ID=<client id>
TOKAMAK_BILLING_AIRWALLEX_API_KEY=<api key>
TOKAMAK_BILLING_AIRWALLEX_ENV=demo            # or prod, and only on the live band
TOKAMAK_BILLING_AIRWALLEX_WEBHOOK_SECRET=<webhook secret>
```

Leave these at their defaults unless you know why not:

| Knob | Default | Leave it because |
|---|---|---|
| `TOKAMAK_BILLING_AIRWALLEX_BASE_URL` | empty (= the environment's API base) | Only the local dev stack points it at `scripts/dev/fakeairwallex`. It is refused on the `live` band. |
| `TOKAMAK_BILLING_AIRWALLEX_IDEMPOTENCY_WINDOW_HOURS` | `0` = unknown | Airwallex does not document `request_id` retention (plan §10 Q1). At `0` a create whose response was lost is **parked** for an operator, never re-driven; a nonzero value is an assertion you are making on Airwallex's behalf and is logged loudly at boot. |
| `TOKAMAK_BILLING_DEFAULT_PAYMENT_PROVIDER` | (your existing `stripe`) | See the box at the top. |

Deploy. At boot the log shows the registered providers and the Airwallex login;
a band mismatch or a rejected credential is fatal and says which.

## 3. Register the webhook subscription

Use a distinct signing secret for every deployment's subscription, including
local sandbox, dev, staging, and production. Never reuse a demo signing secret
on a live listener. Some event types carry no Tokamak metadata, so environment
isolation must not rely on metadata checks alone. Store each secret in that
deployment's own secret item; verify they differ before enabling the listener.
The service cannot compare secrets held by other deployments at boot.

Airwallex's [official verification steps](https://www.airwallex.com/docs/developer-tools/webhooks/listen-for-webhook-events#check-webhook-signatures)
specify `hex(HMAC-SHA256(subscription_secret, x-timestamp + raw_body))`.
Preserve the timestamp text and raw body exactly. Positive real-subscription
delivery evidence, separate from fake signatures and bad-signature tests, is
recorded in the sandbox validation report.

In Airwallex → Developer → Webhooks, add a notification URL:

```
https://<public gateway base>/v1/billing/webhooks/airwallex
```

Subscribe to these events. The adapter classifies exactly this vocabulary; other
events are stored and have no effect.

| Event | What billing does with it |
|---|---|
| `payment_intent.succeeded` | the paid claim → re-read the intent, credit the deposit once |
| `payment_intent.pending`, `payment_intent.pending_review` | status hint, processing |
| `payment_intent.payment_failed`, `payment_intent.cancelled` | a **re-read request** (MP-16): the authoritative read decides, the deposit stays payable unless the read says otherwise |
| `payment_attempt.authorization_failed`, `.authentication_failed`, `.risk_declined`, `.failed_to_process`, `.expired`, `.cancelled` | re-read requests with the attempt's failure code |
| `payment_attempt.*` (other) | stored, no effect — the intent event carries the fact |
| `refund.*` (every refund lifecycle event, including `refund.succeeded` and `refund.settled`) | refund order settlement after an authoritative re-read — `SUCCEEDED` and `SETTLED` map to terminal success; `RECEIVED` and `ACCEPTED` remain pending (MP-7) |
| `payment_dispute.*` | dispute stage/status mapping, wallet freeze on an open dispute |
| `payment_consent.verified`, `payment_consent.disabled` | saved card attached / detached |
| `payment_method.detached`, `payment_method.disabled` | saved card removed at the provider |

Two safety nets exist for what a subscription misses: the deposit sweep re-reads
every nonterminal deposit through the adapter, and the **dispute discovery pass**
lists Airwallex disputes by update time over a closed, shrinking window
(billing.md §2.8), so a lost `payment_dispute.*` cannot leave a wallet frozen or
a chargeback unrecorded.

## 4. Verify

1. `GET /v1/billing/config` (with `org.billing.view` in the active organization) now lists `airwallex` under
   `providers` with its `env`, and `default_provider` still says `stripe`.
2. The billing log at boot: the Airwallex adapter registered, login succeeded,
   webhook route mounted.
3. Send a test event from the Airwallex dashboard: it lands in the inbox
   (`/internal/v1/ops/inbox` with an ops token) with `provider = airwallex`; a
   bad signature is refused before storage.
4. Metrics: after the first full sweep
   `tokamak_billing_dispute_discovery_watermark_age_seconds{provider="airwallex"}`
   exists and stays small; `tokamak_billing_dispute_discovery_truncated_total`
   stays flat. An unavailable adapter answers its purchase surface with
   a retryable `503` and logs the background login retries. Registry unavailability
   uses `billing_unavailable`; adapter transport failures use `payment_provider_unavailable`.
   Discovery truncation is labeled by `reason`: `budget`, `provider_error`, or
   `settlement_error`, counted once per provider pass and reason. Individual
   bad items increment `tokamak_billing_dispute_discovery_items_total{outcome="error"}`;
   worker logs distinguish `item_failures`, `provider_failures`, and budget
   `truncated` windows. A bad item leaves the watermark fixed while healthy
   items continue; an incomplete listing still halves the window.
   Customer, refund, and consent pagination have one 20-second budget for the
   whole read, including its pages and supporting requests. A shorter caller
   deadline wins; an incomplete read returns an error, never a complete snapshot.

Nothing customer-facing changes at this point, because the default is still
Stripe. To exercise a real Airwallex purchase before any switch, use a
**staging** deployment whose default is `airwallex`, or the local dev stack below.

## 5. What is deliberately not enabled

These are open questions in the plan (§10) and the implementation fails closed
on each; do not work around them with configuration:

| Behaviour | Status |
|---|---|
| Default provider switch to Airwallex | gated on Q1 (idempotency retention) and Q2 |
| Saving a card during a payment (`save_payment_method: true`) on Airwallex | refused 422 until Q4; cards are saved through the setup flow |
| The success-callback credential for an Airwallex hosted-page return | Q3 (the appended parameter name); the callback refuses such a return, and the customer app uses its own return URL |
| Automatic re-drive of a crashed Airwallex create | parked for an operator at `IDEMPOTENCY_WINDOW_HOURS=0` |

## 6. The local dev stack (no Airwallex account)

`infra/docker/tokamak/compose.billing-dev.yml` runs `fakeairwallex` beside
`fakestripe` with a dev-only credential on the `demo` environment:

```
make -C tokamak-services setup                                     # generate all local secrets
make -C infra/docker/tokamak up-billing-dev                          # both fakes
make -C infra/docker/tokamak billing-dev-default PROVIDER=stripe     # matrix phase 1 requires Stripe
make -C infra/docker/tokamak billing-dev-seed-provider                # priced inference fixture
```

The preview account must own an active organization and have `org.billing.manage`;
provision its wallet with `make -C infra/docker/tokamak billing-dev-provision`.
On a fresh database, follow the service-token and active-organization setup in
the billing end-to-end suite
before provisioning. Then run the matrix with `TEST_PREVIEW_LOGIN=1` and
`TEST_LLM_API_URL` / `TEST_GATEWAY_URL` pointing at that test stack:

```
make -C tokamak-services test-e2e-billing                            # switches defaults itself
```

The matrix resets the local billing schema and fake-provider state for phase 2;
run it only on a disposable test stack. For a manual Airwallex walk, switch with
`make -C infra/docker/tokamak billing-dev-default PROVIDER=airwallex` after the
matrix, then restore `PROVIDER=stripe` when finished.

The fake's `/_control/*` endpoints pay, dispute and refund an intent; its
webhooks are signed with the same HMAC scheme as the real ones.

### Real sandbox validation

Use a separate billing schema and ignored environment file when replacing the
fake with an actual sandbox account. Set the provider environment to `demo`,
clear the fake base-URL override, use the real SDK, and set the gateway CORS
allow-list to the local web origin. When using an alternate Compose env file,
also set `ENV_FILE` to its absolute path: the included services use that value
for their `env_file` entries. Expose only the exact webhook endpoint through a
local tunnel; preview login and operator endpoints must remain local.

An account-scoped sandbox API key needs Payment Acceptance write and Payment
Disputes read access. Store the webhook subscription's signing secret locally;
a generated fake-provider secret cannot authenticate actual Airwallex events.
This was verified with webhook API version `2026-08-21`.

Card saving uses the separate **Add a card** flow. The pinned SDK's consent-only
flow needs `recurringOptions` with the verification currency; `payment_consent`
selects a PaymentIntent-based flow and cannot replace it without changing setup.
Mount each element before registering its event listeners. The embedded card
forms allow only cards, and payment-mode forms disable provider-side vaulting.
Unfilled setup consents are not listed as saved cards. Paused or pending consents
that already contain a payment method stay attached but cannot be charged until
the provider reports them usable. A payment-method detach event re-reads the
affected consents and detaches only those authoritatively reported gone; a
disabled consent returns an empty card ID and is removed from the local list.

Run real sandbox checks in addition to the fake matrix: payment, saved-card
setup and charge, 3DS success/failure, decline/retry, signed duplicate delivery,
refund acceptance and auto top-up. Verify ledger effects and a metered request,
not just the SDK success callback. A refund can remain accepted until the
account's settlement date; reserved credit includes pending refunds as well as
inference requests. Do not report refund settlement before observing it.

For the refund check, record acceptance separately from completion. Wait for an
authoritative provider re-read to confirm `SUCCEEDED` or `SETTLED`, then verify
the local refund order completed, exactly one refund debit exists, and its
reservation was released. A dashboard settlement estimate or an accepted API
response alone is insufficient. If early inbox events need replay, use the
audited operator replay action after checking the provider state; do not edit
financial tables. Re-delivery must not produce a second debit.

After testing auto top-up, turn it off for the test organization. A webhook-only
tunnel must keep running while pending events are being delivered; update the
sandbox subscription before reusing a changed tunnel URL.

The 2026-09-06 validation report
records the observed results, including eventual refund settlement. This
isolated sandbox test does not clear the production rollout gates above.

## 7. Rolling back

Unset the four `TOKAMAK_BILLING_AIRWALLEX_*` variables and redeploy. The adapter
is not registered, its webhook route is not mounted, and any row already
recorded with `provider = airwallex` is **refused, not re-routed** (MP-4): a
listing that includes such a row fails, and an Airwallex deposit cannot be
credited until the adapter is back. Roll back only if no Airwallex object was
created, or accept that those rows wait.

## Related

- Operator model and every knob: [../reference/billing.md](../reference/billing.md) §2.7–2.9a
- Env contract: [../reference/env.md](../reference/env.md)
- The plan, its rules and open questions: [../plans/multi-provider-billing.md](../plans/multi-provider-billing.md)
- Turning billing on at all: [../reference/billing-activation-runbook.md](../reference/billing-activation-runbook.md)

## Compatibility notes for a later default-provider change

Keep `TOKAMAK_BILLING_AIRWALLEX_IDEMPOTENCY_WINDOW_HOURS=0`. The sweep's
`redriveAllowed` gate then prevents a second create/confirm alongside the first
interactive attempt. A bound intent is re-read; an ambiguous confirm past its
grace is parked without confirming again. Airwallex documents `request_id`
idempotency but does not specify a concurrent-confirm guarantee or retention
window. A positive override requires provider confirmation of **both** before
use. The API changelog's 409 duplicate-in-progress guarantee is explicitly for
transfers and must not be assumed to cover payment confirmations. See the
[PaymentIntent guide](https://www.airwallex.com/docs/payments/get-started/using-payments-intent-api)
and [API changelog](https://www.airwallex.com/docs/api/2022-09-09/changelog).

Keep Stripe as the default during registration. If a later rollout switches the
default to Airwallex, `/v1/billing/config` omits the legacy top-level Stripe
`publishable_key`. Deploy the provider-aware frontend first and require stale
Stripe-only browser clients to reload before activation. Existing provider-bound
cards continue to route to their own provider.

`TOKAMAK_BILLING_CHECKOUT_RETURN_BASE_URL` is trusted deployment configuration;
request parameters and webhook payloads must never override it. Airwallex's
`HostedSessions` and `ServerMintedCheckoutURL` capabilities remain false. The
unresolved hosted callback design (plan Q3) blocks Airwallex hosted checkout
activation, including production; the implemented Airwallex flow uses Elements.

Airwallex has no customer-level default-card mirror (`ProviderDefaultCard=false`).
Only Stripe mirrors the chosen card before the local default write. If a concurrent
detach makes that local write fail, refresh the card list and retry a still-attached
card. Auto top-up always reads Tokamak's own default. Provider/local mirror
reconciliation remains a Stripe follow-up; this rollout does not add that ordering
to Airwallex.
