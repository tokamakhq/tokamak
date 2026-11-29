# Billing — the operator's entry point

This is the page to open when billing is on fire, when an alert fires, or when
support asks "why was this customer refused". It collates the knobs, the
signals and the refusal vocabulary. It does not restate the protocol: for
*why* the system is shaped this way, read the ADRs.

To turn billing ON for the first time, or for a customer, go to the
[activation runbook](./billing-activation-runbook.md) instead — this page
assumes it is already running.

---

## 1. The shape, in one paragraph

Every billable request obtains a durable, grant-allocated **credit
authorization** from the billing service before a provider is contacted; the
settlement resolves that authorization exactly once, to `CAPTURE` (customer
charge ≤ authorized) or `RELEASE`. Core owns the metering half — the attempt
state machine, admission, settlement, the resolution outbox and the
reconciler. The `tokamak-billing` service owns the money half — wallets,
grants, the append-only ledger, the explicit debt account, deposits, disputes
and refunds. Nothing in core holds a balance and nothing in billing knows what
a token costs.

- Protocol: [ADR-0001 credit authorization](../adr/0001-credit-authorization-protocol.md) ·
  [ADR-0002 attempt / admission / settlement](../adr/0002-attempt-admission-settlement.md) ·
  [ADR-0003 ledger, grants, debt](../adr/0003-ledger-grants-debt.md)
- Who gets billed: [billing-subject-contract.md](../architecture/billing-subject-contract.md)
- What billing owes core: [billing-internal-status-contract.md](../architecture/billing-internal-status-contract.md)
- The settlement half, in prose: [microservices.md § Billing settlement](../architecture/microservices.md#billing-settlement-core-owned)
- Customer credit purchases: [review and payment recovery](./customer-billing.md)
- Customer-visible surfaces: [billing-parity-surfaces.md](./billing-parity-surfaces.md)
- Metering and pricing underneath it: [usage-metering.md](./usage-metering.md)

---

## 2. Every knob

Defaults are the ones the binaries actually apply. `env.md` is the canonical
per-variable reference; this table is grouped by the decision an operator
makes with it.

### 2.1 Core — the activation ceiling

| Variable | Default | What it decides |
|---|---|---|
| `TOKAMAK_BILLING_MODE` | `DISABLED` | The **ceiling** on what billing's per-org answer may mean here, never an assertion about any org. `DISABLED` = billing is not consulted. `SHADOW` = consulted, and the answer is capped at SHADOW (an org billing calls ENFORCED is observed, never charged) — the §9 soak gate. `AUTHORITY` = the answer is used verbatim; **this is the setting under which money moves.** The per-org state names (`ENFORCING`/`ENFORCED`/`PAUSED_CLOSED`) are refused at boot: a blanket ENFORCED would enrol every org at once. |
| `TOKAMAK_BILLING_URL` | *(none)* | The billing peer. No default, deliberately — a default URL makes a missing configuration look like a working one. Core refuses to boot above `DISABLED` without it. |
| `TOKAMAK_BILLING_SERVICE_TOKEN` | *(none)* | Core's credential for billing's `/internal/v1/*`. Same rule. |
| `TOKAMAK_BILLING_OPS_TOKEN` | *(none)* | Core's credential for billing's operator surface, relayed to the admin console under `/v1/admin/billing/ops`. A separate secret from the admission token, on purpose. |
| `TOKAMAK_BILLING_SERVICE_TOKEN_SCOPE` | `billing:internal` | Logged only; billing verifies the token. |
| `TOKAMAK_BILLING_HTTP_TIMEOUT` | `3s` | One admission call. It is on the request path **before** the provider is contacted, so it is also the worst case admission adds to latency. |
| `TOKAMAK_BILLING_ACTIVATION_LEASE_TTL` | `30s` | The activation cache's bound, and the ceiling a status lease is checked against (AZ-35). A lease may not outlive the activation entry. |

**Unpriced models at boot.** Under `SHADOW` or `AUTHORITY`, core checks every servable provider-model row for a catalog price at boot, by the units admission requires of its dialect (`AdmissionBillable`; see [models.md](models.md#model-visibility)): a row inference can route (active, not paused, on an active provider, of a listed live model or of none; a draft's offering activated before launch is neither counted nor deactivated, see [models.md](models.md#model-visibility)). `AUTHORITY` deactivates each active unpriced row (audited as `provider_model.deactivate_unpriced`), so it answers 404 like an unknown model for every organization, and it stays inactive after it is priced until re-activated. Since #666 both happen in the console's Models area, not on the provider-model PATCH, which refuses a price or activation change with 409: set the model's sell price (`POST /v1/admin/models/manage/models/:modelId/prices`, or `PUT /v1/admin/models/manage/offerings/:offeringId/price` for an offering with no model), then activate the offering (`PATCH /v1/admin/models/manage/offerings/:offeringId` with `"active": true`). `SHADOW` only logs such rows. Boot still fails when no servable row is priced at all, or the catalog cannot be read. Rows are judged in two phases: a row with a price of its own on that tariff alone, then an empty-price row against the key's rows that remain priced, so an empty-price row never lends its key a rate and the verdicts do not depend on row order ([models.md](models.md#model-visibility)). A model that loses its price while core runs is refused `422 not_safely_billable` for an `ENFORCED` organization.

### 2.2 Core — the attempt clock

| Variable | Default | What it decides |
|---|---|---|
| `TOKAMAK_BILLING_MAX_REQUEST_DURATION` | `1h` | With the skew below, derives `stale_after` (AT-9) and the reaper minimum age. Boot refuses a value shorter than `STREAM_TIMEOUT` when billing is above `DISABLED`. The default protects a live one-hour generation, but also delays recovery of an abandoned hold to at least 61 minutes. To retain shorter recovery, lower both bounds together; do not shorten the reaper independently. |
| `TOKAMAK_BILLING_CLOCK_SKEW` | `1m` | The skew allowance in `stale_after` and in activation expiry. |
| `TOKAMAK_BILLING_EVIDENCE_WINDOW` | `24h` | AT-34's single-resolution window for an UNCERTAIN attempt. At its expiry the finalizer releases at `EXPOSURE_ONLY` and pages. |
| `TOKAMAK_BILLING_REAPER_INTERVAL` | `30s` | Compensation sweep cadence. |
| `TOKAMAK_BILLING_SETTLE_PERSIST_TIMEOUT` | `30s` | Bounds the synchronous settlement tail. It is **not** cancelled by a client disconnect (AT-21): the tokens were generated and they are not free. |

### 2.3 Core — ceilings and per-subject caps

Opaque inference requests carry their outbound UTF-8 body size (after model
substitution and stream-usage insertion) separately from the
usage-limit token estimate. The billing input reserve starts at the larger of
that byte count and the estimate, adds a configurable allowance (default 1,024
tokens) for provider-side framing and
injected instructions, then applies the percentage margin and catalog context
cap. This avoids treating `characters / 4 + 25%` as sufficient for token-dense
text or tiny prompts. The pricing snapshot records `input_bytes` and
`input_envelope_tokens`; fallback repricing carries the adjusted, pre-context-cap
count without adding the allowance again. Actual usage and customer settlement
are unchanged, but temporary holds can be larger and may affect credit admission.

The envelope allowance is a conservative budget, not an exact count of an
arbitrary provider's hidden prompt. Remote media, server-side expansion, and
adapters adding more instructions still require provider-specific bounding.
The overage breaker remains the loss guard; this change does not clear it or
change the price-version hash.

Set `TOKAMAK_CORE_BILLING_CEILING_OPAQUE_INPUT_ENVELOPE_TOKENS` in the core
deployment to raise the allowance for a different adapter, then restart core.
Unset or zero uses 1,024; negative values fail startup. This changes the reserve,
not the token price or actual settlement. Snapshot values record the allowance
used for each request; fallback repricing does not apply it a second time.

For the staging Opus incident, a 29-token input estimate reserved for 37 tokens;
the upstream reported 133 input tokens and one output token. At the recorded
prices, actual cost was `$0.000690000000` against a `$0.000256250000` ceiling.
The resulting `messages.create` breaker affected every model sharing that
provider and price version. Recovery requires deploying the estimator repair,
reviewing the affected triple, then using the audited `billingbreaker.Clear`
operation with the responsible actor. Preserve the trip history. Do not change
correct catalog prices, delete breaker rows, or disable billing to re-enable it.

| Variable | Default | What it decides |
|---|---|---|
| `TOKAMAK_BILLING_CEILING_INPUT_SAFETY_BPS` | `2500` (+25%) | Inflates the prompt estimate before it is priced into the ceiling. The two error directions cost different things: an under-estimate makes the settlement exceed its ceiling, which trips the AZ-29 breaker and fails every subsequent enforced admission on that route until a human reviews it. A **negative** value means "no margin" explicitly; `0` means "use the default". |
| `TOKAMAK_BILLING_MAX_IN_FLIGHT_PER_SUBJECT` | `64` | Cap on unsettled authorizations per subject. `0` disables. |
| `TOKAMAK_BILLING_MAX_EXPOSURE_PER_SUBJECT` | `"250"` | Cap on the SUM of ceilings per subject. A decimal **string**, because it is money — a float env value would put a rounding error into a figure compared against `numeric(24,12)` sums. Empty or `0` disables. |
| `TOKAMAK_BILLING_MAX_IMAGES_PER_REQUEST` | `10` | `/v1/images/*` validates nothing about `n`, so an unbounded count is an unbounded cost. The gate **clamps** rather than rejecting. `0` does **not** disable it. |
| `TOKAMAK_BILLING_MAX_WEB_SEARCHES_PER_REQUEST` | `5` | The `per_web_search` bound for a request that declares server-side search without its own limit. Ignored for a model with no `per_web_search` price line. Nothing in core sets `WebSearchEnabled` any more — `/v1/messages` forwards Anthropic's server-tool declarations untouched instead of intercepting them — so this knob currently has no live trigger; it stays wired for a provider dialect that bills search server-side. `POST /v1/web_search` does not use it: each call declares exactly one search ([web-search.md](./web-search.md)). |
| `TOKAMAK_BILLING_MAX_CHOICES_PER_REQUEST` | `8` | Caps OpenAI `n`. Chat completions, messages and responses are all forwarded byte-for-byte and **cannot clamp it** (the bytes are the customer's), so above the cap a request becomes UNBOUNDABLE → 422 for an org that needs a bounded ceiling, served unchanged for DISABLED/SHADOW/unenrolled. `0` disables. |

### 2.3a Core — 1h and 5m cache writes

Anthropic lists a cache write with `cache_control.ttl: "1h"` at 2x base input
and a default five-minute write at 1.25x. Core meters the two separately:

- **Parse.** The passthrough usage scanner reads
  `usage.cache_creation.ephemeral_1h_input_tokens` as the 1h part of
  `cache_creation_input_tokens`. A report with only the flat figure is all 5m. A
  1h figure larger than the total is a contradiction and settles with no rated
  figure, like every other inconsistent report.
- **Store.** `token_usage.cache_creation_1h_tokens` is a subset
  of `cache_creation_tokens`: the 5m part is the difference, and
  `total_tokens` does not count it twice. Rows written before the split was stored read 0
  (all 5m). There is no backfill, because the split was never stored.
- **Catalog unit.** `per_1k_cache_creation_1h_tokens` prices 1h writes. A
  catalog without it prices them at `per_1k_cache_creation_tokens`, never at
  zero, and that holds for pricing snapshots frozen before the unit existed.
- **Ceiling.** The prompt side is priced at the highest of the prompt,
  cache-write, 1h cache-write and cache-read rates, so the ceiling is at least
  the settlement for every fresh/5m/1h/read split. A model that gets a 1h line
  therefore reserves at the 1h rate on every request, including requests that
  only write 5m caches (about 60% more held on the prompt side at list ratios).
  Reading the request's `cache_control.ttl` to avoid that is a separate,
  undecided change.
- **Metrics.** `tokamak_usage_tokens_total{kind}` gains `cache_creation_5m` and
  `cache_creation_1h`, which sum to `cache_creation`. Never add all three.

**Add 1h catalog lines last.** A replica on a build that predates the 1h unit refuses
any model whose catalog carries the new unit (`collapse` fails closed on an
unknown unit), so adding a 1h line while an old replica is still serving takes
that model offline on the old replica. The order is:

1. Deploy a build that knows the 1h unit to every core replica and confirm no
   replica runs an older image.
2. Watch `tokamak_usage_tokens_total{kind="cache_creation_1h"}` to see the 1h
   population, and confirm `tokamak_billing_breaker_work_pending` is flat.
3. Only then add `per_1k_cache_creation_1h_tokens` lines (2x base input at
   Anthropic list price) to the models served by metered upstreams. This PR adds
   none.
4. After the lines land, `tokamak_billing_breaker_work_pending` should stay flat;
   a rise means a settlement exceeded its ceiling and needs review before
   `billingbreaker.Clear`.

The 1h client opt-ins (the Tokamak CLI's Claude Code `promptCacheTtl` and omp
`PI_CACHE_RETENTION=long`) are off by default and should be offered only after
step 1.

### 2.4 Core — the three loops

All three start in **every** deployment, billing-disabled ones included: a job
that only runs once billing is enabled is a job nobody has seen run, and
activation day is the worst time to discover a wiring mistake.

| Variable | Default | What it decides |
|---|---|---|
| `TOKAMAK_BILLING_CHARGE_DISPATCH_INTERVAL` | `5s` | Charge-outbox drain cadence. |
| `TOKAMAK_BILLING_CHARGE_DISPATCH_BATCH` | `50` | Rows per pass. |
| `TOKAMAK_BILLING_CHARGE_CLAIM_LEASE` | `2m` | Dispatch claim exclusivity. **Must exceed `TOKAMAK_BILLING_HTTP_TIMEOUT`** — boot-checked. |
| `TOKAMAK_BILLING_CHARGE_BACKOFF_BASE` | `5s` | Doubles per delivery failure. |
| `TOKAMAK_BILLING_CHARGE_BACKOFF_MAX` | `10m` | Backoff cap. |
| `TOKAMAK_BILLING_CHARGE_MAX_ATTEMPTS` | `12` | Attempts before dead-letter. A dead-lettered row is money owed and needs a human. |
| `TOKAMAK_BILLING_FINALIZER_INTERVAL` | `30s` | Abandoned-attempt sweep cadence. |
| `TOKAMAK_BILLING_FINALIZER_BATCH` | `50` | Attempts per pass. |
| `TOKAMAK_BILLING_FINALIZER_LEASE` | `2m` | Fence-claim exclusivity. Must exceed `TOKAMAK_BILLING_HTTP_TIMEOUT` — boot-checked. |
| `TOKAMAK_BILLING_RECONCILE_ENABLED` | `false` | Row-level reconciliation. **Off by default and ON is a §9 gate** — the ≥1wk green run is measured here. |
| `TOKAMAK_BILLING_RECONCILE_INTERVAL` | `1m` | Pass cadence, forward from the watermark. |
| `TOKAMAK_BILLING_RECONCILE_BATCH` | `500` | Settled attempts per pass. |
| `TOKAMAK_BILLING_OUTBOX_DISPATCH_INTERVAL` | `5s` | The **lifecycle** outbox (org facts to billing), not the charge outbox. |

### 2.5 Billing service — boot and identity

| Variable | Default | What it decides |
|---|---|---|
| `HTTP_PORT` / `METRICS_PORT` | `8093` / `9094` | Listen ports. |
| `TOKAMAK_BILLING_DB_DSN` | *(falls back to `DB_POSTGRESQL_WRITE_DSN`, then required)* | No DSN, no process. There is no DB-less mode. |
| `TOKAMAK_BILLING_DB_SCHEMA` | `tokamak_billing` | Validated as a Postgres identifier. |
| `TOKAMAK_BILLING_DB_MAX_CONNS` | `16` | Every money operation holds a wallet row lock, so this is the real concurrency bound. |
| `TOKAMAK_DELEGATION_JWKS_URL` | *(empty)* | The gateway's JWKS. **Unset ⇒ `/v1/billing/*` is not registered at all** — a 404, not an unauthenticated 200. |
| `TOKAMAK_BILLING_DELEGATION_AUDIENCE` | `tokamak-billing` | Expected `aud`. Blank is a boot error. |
| `TOKAMAK_DELEGATION_PERMISSIVE_REVOCATION` | *(off)* | **Dev/CI only.** There is no revocation checker yet, so the verifier fails closed without this opt-in. Never set it in production. |
| `TOKAMAK_BILLING_INTERNAL_TOKENS` | *(empty, csv)* | Core-facing `/internal/v1/*` money API. ≥32 chars each. Unset ⇒ routes absent. |
| `TOKAMAK_BILLING_OPS_TOKENS` | *(empty, csv)* | `/internal/v1/ops/*` — the operator surface: the verbs (stuck inbox, replay, provider re-read, manual close, refund, activation, freeze) and the read surface (`/report` for the whole book, `/wallets` and `/wallets/{subject}`, `/fee-schedules`). ≥32 chars each. |

### 2.6 Billing service — money and the replay horizon

| Variable | Default | What it decides |
|---|---|---|
| `TOKAMAK_BILLING_CURRENCY` | `USD` | The one currency this deployment sells credit in. **Published on `GET /v1/billing/credits`** since D2, so a client no longer has to assume it. |
| `TOKAMAK_BILLING_REPLAY_HORIZON_HOURS` | `720` (30d) | State-creating operations older than this are refused `410 outside_replay_horizon`. |
| `TOKAMAK_BILLING_TOMBSTONE_RETENTION_HOURS` | `9600` (400d) | **Must be ≥ the replay horizon or billing refuses to boot** (AZ-I10): a tombstone that expires inside the replay window turns a replayed cancel into a new authorization. |
| `TOKAMAK_BILLING_CLOCK_SKEW_SECONDS` | `120` | Future-epoch allowance (AZ-20). |
| `TOKAMAK_BILLING_CREDIT_LIFETIME_HOURS` | `8760` (365d) | Purchased-lot lifetime. `0` = never expires. |
| `TOKAMAK_BILLING_REFUND_WINDOW_HOURS` | `24` | LG-22 R1's unused-refund window. |

### 2.7 Billing service — payment providers and the deposit flow

The deposit flow talks to payment providers through **one port with N adapters**
(`docs/plans/multi-provider-billing.md`, MP-1). Two adapters exist: Stripe and
Airwallex. The surface is enabled when **any** credential is present; each
adapter is registered by its own credential; every stored row carries the
`provider` that created it and is routed back to that adapter — never to the
default, never to a fallback (MP-4). The default only decides where NEW
purchases and NEW saved-card setups go, and it must be named explicitly.

**The redirect leg on a provider without hosted sessions.** The success
callback (`GET /v1/billing/checkout/success/:depositId`) authorises by the
one-shot capability token or by the `session_id` Stripe substitutes into the
URL. Airwallex has no session; it appends the intent id to the return URL under
a parameter name that is plan §10 **Q3, still open**, so the callback has no
credential it can verify for an Airwallex return and **refuses it** (invalid
capability) — it never accepts one. An Airwallex intent's `return_url` is the
bare, tokenless callback (no Stripe placeholder). The customer app launches the
Airwallex hosted page with its **own** return URL (`/settings/billing?deposit=`)
and re-reads the deposit there, so no Airwallex-hosted purchase reaches the
callback in practice; the fallback is added when Q3 is answered.

| Variable | Default | What it decides |
|---|---|---|
| `TOKAMAK_BILLING_DEFAULT_PAYMENT_PROVIDER` | *(none)* | **The payments switch.** Unset ⇒ payments are off: billing drops every Stripe and Airwallex credential at load, whatever the secret store holds, and the production boot check needs no live band. Set ⇒ `stripe` or `airwallex`, and it must be a configured provider. **MP-5: never inferred.** Published as `default_provider` on `GET /v1/billing/config`. Moving a deployment to `airwallex` is a separate change gated on plan §10 Q1/Q2. |
| `TOKAMAK_BILLING_STRIPE_SECRET_KEY` | *(empty)* | `sk_`/`rk_`. Registers the Stripe adapter when a default provider is set. **No credential of any provider, or no default provider ⇒ the entire deposit surface is unregistered** — no checkout, no callbacks, no webhook. Credits and the money API still serve. |
| `TOKAMAK_BILLING_DEPLOYMENT_BAND` | *(none, no default)* | `test` or `live`, verified against the key prefix **at boot**. A mismatch either direction is fatal. In production, a set default provider additionally requires `live`. |
| `TOKAMAK_BILLING_STRIPE_WEBHOOK_SECRET` | *(empty)* | `whsec_`. Presence gates mounting the webhook route. |
| `TOKAMAK_BILLING_DEPOSIT_BINDING_SECRETS` | *(empty, csv)* | HMAC secrets binding a deposit to the metadata of its PROVIDER object (a Stripe session or intent, an Airwallex intent); a metadata-only settlement is re-read through the row's own adapter credential. First mints, all verify — which is how they are rotated. ≥32 chars. |
| `TOKAMAK_BILLING_CHECKOUT_RETURN_BASE_URL` | *(required with a key)* | Absolute base for checkout redirects. **Never client-supplied**: a caller-provided return URL on a route that mints a capability is an open redirect that leaks the capability through the Referer. |
| `TOKAMAK_BILLING_CHECKOUT_APP_RETURN_URL` | *(empty)* | Where the browser goes after the callback. Empty ⇒ a JSON response. |
| `TOKAMAK_BILLING_CHECKOUT_SESSION_TTL_SECONDS` | `3600` | Bounded to Stripe's [30m, 24h]; outside it, boot fails. |
| `TOKAMAK_BILLING_CHECKOUT_CALLBACK_TTL_HOURS` | `48` | **Must exceed the session TTL** or boot is refused: a capability that dies before the session it guards makes the success leg unreachable. |
| `TOKAMAK_BILLING_PROVIDER_IDEMPOTENCY_WINDOW_HOURS` | `24` | Bounds automatic checkout re-drive. Negative disables it. |
| `TOKAMAK_BILLING_STRIPE_PUBLISHABLE_KEY` | *(empty)* | `pk_test_`/`pk_live_`, the credential Stripe.js needs in the browser. Band-checked against `TOKAMAK_BILLING_DEPLOYMENT_BAND` at boot like the secret key. **Empty is allowed**: `GET /v1/billing/config` reports `""` and an `elements` purchase is refused `503 card_entry_unavailable` rather than minting an intent nobody can confirm; `checkout` mode is unaffected. |
| `TOKAMAK_BILLING_CARD_ENTRY` | `elements` | The **default** card-entry surface: `elements` (in-page form, PaymentIntent-anchored deposit) or `checkout` (hosted session). A purchase may name either in its `mode`. Published on `GET /v1/billing/config`. An unknown value is a boot failure. |
| `TOKAMAK_BILLING_RECEIPT_MODE` | `both` | Which receipt links a deposit publishes: `stripe` (`receipt_url`, the charge's own), `tokamak` (`tokamak_receipt_url` → `GET /v1/billing/deposits/{id}/receipt`, SUCCEEDED only) or `both`. |
| `TOKAMAK_BILLING_STRIPE_BASE_URL` | *(empty = api.stripe.com)* | Redirects the Stripe client — to `scripts/dev/fakestripe` on a dev stack, or an httptest server. **Refused at construction on the `live` band**: a live key talking to something that is not Stripe has one meaning and no legitimate use, so setting it in production is a boot failure rather than a silent redirection. `compose.billing-dev.yml` is the only place that sets it. |
| `TOKAMAK_BILLING_AIRWALLEX_CLIENT_ID` + `TOKAMAK_BILLING_AIRWALLEX_API_KEY` | *(empty)* | Registers the Airwallex adapter. Configured **together or not at all**. One login at boot: a rejected credential **refuses boot**; an unreachable Airwallex registers the adapter as *unavailable* (purchases on it answer `503`, the rest of billing is unaffected) and retries in the background (MP-12). |
| `TOKAMAK_BILLING_AIRWALLEX_ENV` | *(none — required with a credential)* | `demo` or `prod`. Airwallex has no `livemode`, so this declares the band and is checked against `TOKAMAK_BILLING_DEPLOYMENT_BAND` at boot: `prod` ⇔ `live`, otherwise boot is refused (MP-8). Every intent and consent we create carries `tokamak_livemode` in its metadata and every event is checked against it before storage. Published as `providers.airwallex.env` — the only thing the drop-in needs. |
| `TOKAMAK_BILLING_AIRWALLEX_WEBHOOK_SECRET` | *(empty)* | HMAC secret. Presence gates mounting `POST /v1/billing/webhooks/airwallex` (signature over `x-timestamp` ‖ body, 5-minute tolerance). |
| `TOKAMAK_BILLING_AIRWALLEX_BASE_URL` | *(empty = the env's API base)* | Redirects the adapter to `scripts/dev/fakeairwallex`. Refused on the `live` band. |
| `TOKAMAK_BILLING_AIRWALLEX_IDEMPOTENCY_WINDOW_HOURS` | `0` = **unknown** | The `request_id` retention this deployment asserts. Airwallex does not document one (plan §10 Q1); unknown means a crashed create is **parked**, never re-driven (MP-10). |

What differs between the two adapters, and why it is not a code path in the
service but a **capability** the adapter declares (MP-13):

| Capability | Stripe | Airwallex | Consequence in billing |
|---|---|---|---|
| hosted sessions / server-minted checkout URL | yes | no | every Airwallex purchase anchors on a PaymentIntent. A `checkout`-mode purchase mints no URL: the response carries `hosted_launch {intent_id, client_secret}` and the browser launches Airwallex's hosted page itself through the SDK (plan §5.2); the callback credential for its return is plan §10 Q3 (see the redirect-leg note above) |
| provider receipt URL | yes | no | `receipt_url` is empty; the Tokamak receipt is always published (MP-14) |
| customer-level default card | yes | no | `payment_methods.is_default` is Tokamak's, mirrored to Stripe only |
| `livemode` on events | yes | no | Airwallex events are band-checked through our own `tokamak_livemode` metadata |
| separate confirm | no | yes | the confirm request body is persisted before the call (MP-15); a merchant-triggered confirm that comes back `REQUIRES_CUSTOMER_ACTION` is a **decline** |
| dispute listing by time | no | yes | the closed-window **discovery pass** runs for Airwallex only (§2.8) |
| pausable cards | no | yes | a `PAUSED` consent stays attached and is refused `card_unusable` |
| save a card during a payment | yes | no | `save_payment_method: true` on an Airwallex purchase is refused 422 until plan §10 Q4 is answered |

The Airwallex adapter maps every raw status onto the domain's enumerations
(MP-7) and every amount crosses the port as **integer minor units** parsed from
`json.Number` — a decimal that is not a whole number of minor units is refused,
never rounded (MP-9). `payment_intent.payment_failed`, `payment_attempt.*_failed`
and `payment_intent.cancelled` are **re-read requests** (MP-16): the event says
"look again", the authoritative read says what happened.

Airwallex refund `SUCCEEDED` maps to the terminal refund success state; the
earlier adapter's `SETTLED` spelling remains accepted for replay compatibility.
Dispute `reason` is an object whose `type` supplies the local reason. Dispute
lists return `page_after`; the next request sends that cursor as `page`, and a
null or empty cursor ends the listing. See the provider's
[refund API](https://www.airwallex.com/docs/api/2022-09-09/payments/refunds) and
[dispute API](https://www.airwallex.com/docs/api/2022-09-09/payments/payment_disputes).

Saved-card listing reconciles each bound provider independently and returns an
error if any bound provider is unavailable or unconfigured. A failed provider
read preserves its existing card rows; a successful read of another provider
does not make the overall list complete.

### 2.8 Billing service — the sweeps

| Variable | Default | What it decides |
|---|---|---|
| `TOKAMAK_BILLING_INBOX_DRAIN_SECONDS` | `10` | Inbox drain interval. |
| `TOKAMAK_BILLING_INBOX_LEASE_SECONDS` | `120` | Inbox claim lease. |
| `TOKAMAK_BILLING_INBOX_DRAIN_LIMIT` | `50` | Events per pass. |
| `TOKAMAK_BILLING_SCAN_SHORT_SECONDS` | `60` | The responsive pass. |
| `TOKAMAK_BILLING_SCAN_SHORT_WINDOW_HOURS` | `2` | Its recency window. |
| `TOKAMAK_BILLING_SCAN_SHORT_LIMIT` | `100` | Rows per short scan. |
| `TOKAMAK_BILLING_SWEEP_FULL_SECONDS` | `900` | The correctness pass — every nonterminal deposit. |
| `TOKAMAK_BILLING_SWEEP_FULL_LIMIT` | `500` | Rows per full sweep. |
| `TOKAMAK_BILLING_TERMINAL_GRACE_HOURS` | `72` | Late-settlement revisit window for FAILED/CANCELLED deposits that were never credited. It exists because the monotone rank permits FAILED → SUCCEEDED (a declined card is retried, an expired session settles asynchronously), and before it only a webhook could act on that. Negative disables; `0` takes the default. |
| `TOKAMAK_BILLING_STUCK_ALERT_HOURS` | `6` | The age at which a nonterminal deposit error-logs and moves the stuck gauges. |
| `TOKAMAK_BILLING_AUTOTOPUP_INTERVAL_SECONDS` | `30` | The auto top-up job's cadence, under its own ShedLock lease. It also sizes the idempotency **bucket**: every attempt for one wallet inside one interval presents the same `client_operation_key` (`autotopup:<wallet>:<bucket>`), so a crash or a second replica is a replay, never a second charge. The lease is not renewed, so a pass that outlives it can overlap the next replica's pass in a different bucket; the purchase claim therefore also refuses a second auto top-up while one for the wallet is still in flight, under the wallet row lock every auto top-up claim takes. The job runs only when the store implements the saved-card and auto top-up ports (migrations 000012/000013). |
| `TOKAMAK_BILLING_AUTOTOPUP_MAX_FAILURES` | `2` | Consecutive **declines** after which a wallet's policy is switched off with the provider's decline code as `disabled_reason` (`card_declined`, `authentication_required`, …). A provider outage is not a decline and does not count. Re-enabling resets the count. One refusal bypasses the count: if the fee schedule is tightened after a policy was set so the stored amount is no longer sellable, the job switches the policy off on the first pass with `disabled_reason: amount_not_purchasable` (ours, not the provider's) rather than refusing it every interval forever; the remedy is a new amount. |

**The dispute discovery pass** (multi-provider plan §5.7) has no variable of its
own: it rides the full sweep's lease and runs for every provider whose adapter
declares `DisputeListingByTime` (Airwallex; Stripe has no such listing). It lists
a **closed window** of the provider's disputes by update time — from the
watermark minus a 24 h overlap to `min(now, watermark + window)`, 200 per page,
ten pages per pass — and settles every item through the ordinary idempotent
dispute settlement. Progress is guaranteed by **shrinking**: a pass that spends
its page budget advances nothing and halves the window (floor 1 h); a pass that
completes a window advances the watermark and doubles the window back toward
7 days. A 1 h window that still exceeds ten pages is an incident, not a loop. A
settlement error stops the pass with the watermark unmoved; a dispute that
resolves to no deposit is recorded as a failed, replayable inbox event
(`<provider>:discovery:<id>:<ms>`, reason `dispute_unattributable`). The
watermark's first value is the adapter's boot time. Signals:
`tokamak_billing_dispute_discovery_truncated_total{provider,reason}`,
`tokamak_billing_dispute_discovery_watermark_age_seconds{provider}` (alert when
it exceeds `2 × TOKAMAK_BILLING_SWEEP_FULL_SECONDS + 7 days`), and the
`dispute-discovery` row of `tokamak_billing_job_last_success_timestamp_seconds`.
Cursor completeness is the provider's promise, unverified (plan §10 Q11); the
pass is defence in depth behind the webhook, not a guarantee.

### 2.9 Gateway

| Variable | Default | What it decides |
|---|---|---|
| `TOKAMAK_BILLING_URL` | *(empty)* | **Presence is what mounts `/v1/billing/*`.** Empty ⇒ 404 rather than 502. Gateway readiness does **not** depend on billing being reachable, so a billing outage degrades one route family instead of the public API. |

### 2.9a The local dev stack (no Stripe or Airwallex account)

`infra/docker/tokamak/compose.billing-dev.yml` layers on the preview stack: it
starts `fakestripe` (the Stripe stand-in, with a browser-facing `/pay/<session>`
page) **and** `fakeairwallex` (the Airwallex stand-in, `/pay/<intent>`), gives
billing a syntactically valid `sk_test_` key and the `test` band plus a
dev-only Airwallex credential on the `demo` environment, sets
`TOKAMAK_BILLING_STRIPE_BASE_URL=http://fakestripe:12111` and
`TOKAMAK_BILLING_AIRWALLEX_BASE_URL=http://fakeairwallex:12112`, keeps
`TOKAMAK_BILLING_DEFAULT_PAYMENT_PROVIDER=stripe`, publishes billing's ports,
runs core at `TOKAMAK_BILLING_MODE=AUTHORITY`, and switches the personal-org
provisioning driver on. The two webhook secrets, the binding secret and the
internal token are read from `.env`, where `make -C tokamak-services setup`
generates them. The Go e2e suite runs the **provider matrix** — the same
purchase, saved-card, dispute and refund flows against both fakes. A purchase
cannot name its provider (MP-5), so `make test-e2e-billing` runs the Airwallex
half as its own phase after `make -C infra/docker/tokamak billing-dev-default
PROVIDER=airwallex` recreates billing with the other default, and switches it
back afterwards; the Stripe rows made earlier keep routing to Stripe throughout
(MP-4).

```
make -C infra/docker/tokamak up-billing-dev          # build + start
make -C infra/docker/tokamak billing-dev-provision   # read the balance once => wallet exists
make -C infra/docker/tokamak billing-dev-enroll ORG=org_<16hex> STATE=ENFORCED
make -C tokamak-services test-e2e-billing            # the Go money e2e (TEST_PREVIEW_LOGIN=1)
make -C infra/docker/tokamak billing-dev-reset       # drop tokamak_billing, restart billing + fakes
make -C infra/docker/tokamak billing-dev-default PROVIDER=airwallex   # switch the default provider (and back with =stripe)
```

Under `AUTHORITY` billing is consulted for **every** org, and an org whose wallet
does not exist yet is refused `503 billing_unavailable` on paid models until its
balance is read once or its `org.created` fact arrives. That is the same
fail-closed answer production gives (§4), reached earlier because a dev stack
has orgs billing never heard of.

### 2.10 Web (build-time)

`TOKAMAK_CHECKOUT_ORIGINS` — comma-separated allow-list of origins the browser
may be redirected to for checkout; defaults to Stripe's hosted checkout. It is
a security control, not a display setting: an unrestricted `https` target would
be an open redirect out of an authenticated origin. **A deployment that changes
payment provider must set this or purchases will refuse to open**, deliberately
— a provider change is made on purpose, an open redirect is not.

Each entry is `origin` or `provider=origin`. A prefixed entry applies to that
provider only, so a dual-provider deployment names both hosted origins without
letting a URL produced by one provider open on the other's origin (MP-4):
`stripe=https://checkout.stripe.com,airwallex=https://…`. A bare entry applies
to every provider **except Airwallex**, whose hosted-page origins are plan §10
Q3 and are admitted only when named for it explicitly. The dev stack uses
`stripe=http://localhost:12111,airwallex=http://localhost:12112` for the fakes.

The currency and the purchase bounds are **no longer build-time**: since D2 the
web app reads them from `GET /v1/billing/credits`.

---

## 3. Signals, and what each one means

Core's metrics are on core's registry (`tokamak-core:9091`); billing's are on
its own (`tokamak-billing:9094`). Two registries, so an alert has to name which.

### 3.1 Outbox lag — a resolution the customer's hold is waiting on

| Metric | Service | Page when |
|---|---|---|
| `tokamak_billing_charge_outbox_pending` | core | A rising backlog is a delivery problem. |
| `tokamak_billing_charge_outbox_oldest_seconds` | core | **One** old row is a stuck resolution — a customer's hold standing on the billing side. An alert that can only see the count will not fire on this, which is why the age gauge exists separately. |
| `tokamak_billing_charge_outbox_dead_lettered` | core | Money owed that needs a human. The per-row page fires once on entry; this is the standing depth. |

**What to do:** `GET /v1/admin/billing/settlements/{execution_id}` first — an
operator deciding whether to redrive needs to see *why* the row stopped;
redriving a malformed envelope twelve more times is not a repair. Then
`POST .../repair {"action": "redrive"|"dead_letter"|"requeue_from_dlq", "reason": "..."}`.
The actor comes from the verified principal and never from the body, and the
audit row is written in the same transaction as the change.

**Do not** switch billing off to stop the noise. The dispatcher's gate is "is a
peer configured", not "is billing switched on", precisely so that a rollback to
`DISABLED` during an incident does not strand every outstanding authorization.

### 3.2 Inbox stuck — a payment notification nobody applied

| Metric | Service | Page when |
|---|---|---|
| `tokamak_billing_inbox_stuck_events` | billing | Any event older than `TOKAMAK_BILLING_STUCK_ALERT_HOURS` is unprocessed. |
| `tokamak_billing_deposits_nonterminal` | billing | Standing depth of payments the provider has not had its last word on. |
| `tokamak_billing_deposits_oldest_nonterminal_age_seconds` | billing | The age signal, for the same reason the outbox has one. |
| `tokamak_billing_inbox_events_total{outcome}` | billing | Traffic shape; `outcome` separates applied from deduped from refused. |
| `tokamak_billing_payment_verification_refused_total{field}` | billing | A provider object that did not verify against the deposit. `field` names which fact disagreed. Never expected in steady state. |

**What to do:** `/internal/v1/ops/inbox` lists the stuck set; the ops replay verb
re-runs one. A stuck event is a claim that was never discharged — it does not
mean the money was not taken.

### 3.3 Stranded authorizations — money held with no resolution

| Metric | Service | Page when |
|---|---|---|
| `tokamak_billing_attempts_uncertain` | core | AT-11 makes an UNCERTAIN attempt an **open alert** rather than a queue entry. |

**Known gap.** There is no dedicated gauge for reaper *strands*. The reaper's
per-pass `Stranded` / `StrandsRetried` counts are logged and not exported, and
`tokamak_billing_attempts_uncertain` is the nearest standing signal — but it
also counts UNCERTAIN attempts that arrived by other paths, so it is an
over-approximation. Alert on it; when it moves, read the reaper's log lines to
find out which path produced the rows. Closing this properly is a gauge on the
reaper's sweep result.

**Do not** settle an UNCERTAIN attempt with no evidence inside its window. It is
left alone on purpose: settling it would turn every transient provider outage
into a wave of platform-absorbed releases.

### 3.4 Reconciliation drift, and the pinned watermark

| Metric | Service | Page when |
|---|---|---|
| `tokamak_billing_reconcile_inconsistent` | core | **`-1` until the first pass runs**, so "never ran" is distinguishable from "found nothing". Anything `> 0` is a row whose resolution, envelope, observation and usage row do not agree. |
| `tokamak_billing_reconcile_undelivered` | core | The reconciler's own view of outstanding envelopes — a cross-check on the outbox gauges from the other side. |
| `tokamak_billing_reconcile_sweeps_total{kind,outcome}` | billing | Billing's deposit sweeps. `outcome=skipped_lock` is normal under multiple replicas. |

> **Rule `B2` (added with the settled-rollup repair).** The reconciler also asks,
> for every settled row, whether the row's own five-minute bucket is **short of
> its sealed source rows** — the signature of a settlement whose fold never
> happened, which is every credit-gated request on a database that settled
> before `000087`. A hit pins the watermark like any other finding. The remedy is
> not SQL by hand: run `cmd/repair_settled_usage_rollups` as the
> usage-maintenance owner (activation runbook §2.5), which adds exactly the
> shortfall the rule reports and nothing else.


**The watermark only advances past rows it proved consistent.** One unrepaired
row therefore pins the cursor and the alarm keeps firing. That is the difference
between a reconciler and a report — and it also means a discrepancy **blocks
progress** until it is repaired. A pinned watermark plus a flat
`reconcile_inconsistent` is not "stable", it is "stuck on the same row".

### 3.5 Platform loss and the overage breaker

| Metric | Service | Page when |
|---|---|---|
| `tokamak_billing_breaker_work_pending` | core | AZ-29 trips owed and not yet discharged. The per-row page fires when one trip fails; only the depth says whether the backlog is draining — **and every row is a route that may be mispriced and is still serving.** |
| `tokamak_billing_reversal_platform_loss_exposure_total` | billing | An exposure **bound** — what could be lost. |
| `tokamak_billing_reversal_platform_loss_total` | billing | **Realized** loss. |

**Never sum the last two.** `loss_amount`, `loss_estimate` and `exposure_bound`
are distinct tagged meanings throughout this system, and aggregating an estimate
as realized loss is how a finance number becomes fiction. They are separate
metrics for that reason and not by accident.

### 3.6 Refunds

| Metric | Service | Page when |
|---|---|---|
| `tokamak_billing_refund_orders_in_flight` | billing | Refund sagas that have not reached a terminal state. |
| `tokamak_billing_refund_oldest_in_flight_seconds` | billing | One old saga is a customer waiting on money that left their grant. |
| `tokamak_billing_refund_reserved_usd` | billing | Value reserved against grants pending refund — it is unavailable to spend and not yet returned. |
| `tokamak_billing_refunds_total{outcome}` | billing | Traffic shape. |
| `tokamak_billing_external_refunds_total{outcome}` | billing | Refunds initiated in the Stripe dashboard rather than through us. A non-zero rate means someone is bypassing the saga. |

### 3.7 Disputes and freezes

| Metric | Service | Page when |
|---|---|---|
| `tokamak_billing_disputes_open` | billing | Open chargebacks. |
| `tokamak_billing_disputes_oldest_open_age_seconds` | billing | A dispute has evidence deadlines; age is the signal. |
| `tokamak_billing_wallets_frozen_by_dispute` | billing | Frozen orgs — each is a customer who cannot infer. |
| `tokamak_billing_disputes_total{outcome}` | billing | Won/lost/opened shape. |

### 3.8 The grace-revisit / late-settlement pair

| Metric | Service | Read as |
|---|---|---|
| `tokamak_billing_deposit_grace_revisits_total` | billing | The **cost**: how often the terminal-grace window made us re-ask the provider about a failed payment. |
| `tokamak_billing_deposit_late_settlements_total` | billing | The **yield**: how often that re-ask found money we would otherwise have missed. |

Watch these **as a pair** before touching `TOKAMAK_BILLING_TERMINAL_GRACE_HOURS`.
Revisits with no late settlements is a window that costs provider API calls and
finds nothing; late settlements at the edge of the window is a window that is
too short.

### 3.9 Deposits and checkout

| Metric | Service | Read as |
|---|---|---|
| `tokamak_billing_deposits_credited_total{outcome}` | billing | The success path's counter. |
| `tokamak_billing_metadata_recoveries_total{outcome}` | billing | A deposit resolved through Stripe metadata rather than through our own unique column. Metadata is a cross-check, never the identity index — a rising rate means the authoritative resolution is failing. |
| `tokamak_billing_candidate_sessions_total{outcome}` | billing | Candidate-session resolution during recovery. |
| `tokamak_billing_checkout_redrives_parked_total` | billing | A checkout the machine refused to re-drive and handed to an operator. Every one needs a human; parking takes the row out of the automatic loop, so nobody else will pick it up. |

---

## 4. The error-envelope truth table (support-grade)

One envelope shape across all four dialects (AZ-30):

```json
{
  "error":   "<code>",
  "message": "<a sentence the customer can act on>",
  "billing": {
    "code": "<same code>",
    "retryable": true,
    "retry_after_seconds": 5,
    "balance_url": "/v1/billing/credits",
    "top_up_url":  "/v1/billing/deposits"
  }
}
```

`retry_after_seconds` is present only when `retryable`, and mirrors the
`Retry-After` header. `balance_url` / `top_up_url` are present **only** for
`insufficient_credit` — a 503 carrying "top up here" would be a false statement
about the customer's balance, and a 422 carrying it would misdirect a
request-shape problem.

### 4a. Dialect bodies on the frozen routes (AZ-30 revision, B3)

The flat envelope is not an error shape the agent CLIs parse: Claude Code and
omp read Anthropic's error object, Codex and the OpenAI SDKs read OpenAI's. With
`TOKAMAK_CORE_INFERENCE_DIALECT_REFUSALS` naming a route (`messages`, `chat`,
`responses`, or `all`; empty by default), that route writes the same refusal in
its own dialect. Status, code, retryability, `Retry-After` and the `billing`
object are decided exactly as above; only where the code and message sit
changes, and `billing` stays a top-level sibling.

`POST /v1/messages` (Anthropic):

```json
{
  "type":  "error",
  "error": {"type": "billing_error", "message": "<same sentence>", "code": "<code>"},
  "billing": { "...": "unchanged" }
}
```

`POST /v1/chat/completions` and `/v1/responses` (OpenAI):

```json
{
  "error": {"message": "<same sentence>", "type": "billing_error", "param": null, "code": "<code>"},
  "billing": { "...": "unchanged" }
}
```

`error.type` follows the status: `billing_error` (402), `permission_error`
(403), `invalid_request_error` (422), `rate_limit_error` (429), and `api_error`
(Anthropic) or `server_error` (OpenAI) for 503. A client that switches on the
code reads `billing.code` (or `error.code`) in either shape; one that reads the
top-level `error` as a string must move to `billing.code` before its route is
switched on. The usage-limit 429 (`result` sibling) and traffic-guard's refusals
(`retryable` / `retry_after_seconds` siblings) follow the same rule. Images and
System One keep the flat envelope.

Every body, flat and dialect, is pinned as a golden file under
`services/core/internal/testhelpers/refusalgolden/testdata/`.

| Code | HTTP | Retryable | What actually happened | What support tells the customer |
|---|---|---|---|---|
| `insufficient_credit` | **402** | no | Confirmed insufficient available credit **or** `outstanding_debt > 0`. Debt is not a separate code: a wallet in debt refuses free models too (plan §4.7). | "Add funds." If they insist they have a balance, check `reserved` — `available = ledger_balance − reserved`, and a large in-flight hold can make a funded wallet refuse. |
| `billing_frozen` | **403** | no | The wallet is frozen pending review of a payment dispute. | "A payment on this account is disputed; inference is refused until it is resolved. Your balance is still visible and you can still deposit — deposits repay debt first." |
| `billing_unavailable` | **503** | **yes** | Billing is unreachable, the activation state is unknown, a status lease expired, an authorize hit a cancellation tombstone (AZ-8), **or the AZ-29 overage breaker is tripped for this route/provider/pricing-version.** | "This is **not** a statement about your balance. Retry shortly." Never suggest topping up. |
| `not_safely_billable` | **422** | no | The request shape cannot be given a bounded charged ceiling — an unclampable `n` on passthrough, an unbounded image count, a model with no usable price line. | The **one** code whose `Detail` is shown to the caller, because it describes the caller's fixable request rather than our infrastructure. Read the message; it names the parameter. |
| `principal_provisioning` | **503** | **yes** | The credential is not bound to a billing subject (A0 PP-2). Two causes, and they need different answers — see below. | "Retry shortly." If it persists, either the org exists in one view and not the other (an operator problem, not the customer's) **or** this credential is no longer an admissible payer for the organization it names. |

**`principal_provisioning` has two causes, and only one of them resolves by
waiting.** The refusal is raised whenever the delegation token carries no
`tokamak.billing.subject_id` claim, and auth omits that claim in two situations:

1. **Provisioning is genuinely in flight** — the org exists in one view and not
   the other. This clears by itself, which is why the code is retryable.
2. **The caller is no longer an admissible payer for the organization they
   name.** Auth resolves the subject through an admissibility subquery that
   requires a live `ACTIVE` membership in a non-archived org, so a user who was
   removed from the organization they were last active in keeps
   `organization_id` (it is the RBAC/analytics scope, PB-8) and loses the
   subject. This does **not** clear by waiting; either the membership is
   restored or the caller switches to an org they belong to.

The two are told apart from core's logs, not from the response: the gate emits
`billing.payer_claim_absent` at WARN with the principal, the numeric
organization, and the subject the pre-C1 fallback would have charged. **A 503
with that log line beside it is cause 2.** The same credential on
`GET /v1/billing/credits` gets the same code from billing's own resolver, so the
two services agree — before C1 they did not, and core charged a wallet billing
refused to name.

Under a **SHADOW** activation ceiling, and for **free** models under any
ceiling, an unbound credential is served *unbilled* rather than refused — PB-3
makes an unbound principal free-models-only rather than unusable, and no wallet
is debited in either arm. So "it works for one model and 503s for another" is
the expected shape here, not a bug.

**Anything unrecognized fails closed to `503 billing_unavailable, retryable`.**
Two independent lookup tables (in `billingadmission` and in `creditgate`) both
default that way, deliberately: an unknown refusal must never become a `200` or
a `402`.

**A tripped breaker looks like a 503 and is not one.** It is not 402 (nothing is
wrong with the balance) and not 422 (nothing is wrong with the request); it is
"we are refusing to price this route until a human has looked". If
`billing_unavailable` is being returned for one route/model only, check
`tokamak_billing_breaker_work_pending` and the breaker table before chasing
connectivity.

---

## 5. Reading a customer's state

```
GET /v1/billing/credits          # ledger_balance, available, reserved,
                                 # outstanding_debt, purchased_principal,
                                 # lifetime_settled_spend, activation_state,
                                 # frozen/frozen_at/frozen_reason, currency,
                                 # purchase (the active fee schedule's bounds)
GET /v1/billing/deposits         # the purchase history, newest first, keyset-paged
GET /v1/billing/deposits/{id}    # one purchase, support-grade
GET /v1/generation?id={exec_id}  # one generation's charge and its settlement
GET /v1/generations?client_request_id=...   # correlation search (returns a list)
```

`available = max(0, ledger_balance − reserved)` and is **computed on read**, never
stored — a stored `available` is two writers on one number.

A deposit row publishes four **orthogonal** aggregates side by side rather than
one status: `credited_principal`, `refunded_total`, `reversed_total` (a
chargeback is **not** a refund — the customer did not ask for it) and
`reversal_compensated_total`, plus `debt_repaid_amount`, which is the usual
reason a purchase is refund-ineligible. "The provider says this expired, we
credited nothing, and a human closed it" is three facts, and a consumer that can
only see one cannot tell a stuck payment from an abandoned one.

---

## 6. Things that will bite you

- **A `503 principal_provisioning` on `/v1/billing/*` means the caller has no
  billing subject — not that the claim is unminted.** The gateway mints
  `tokamak.billing.subject_id` from auth's `organizations.public_id`
  (`sessionBillingSubject` for sessions, the key's immutable binding for API
  keys), and `GET /v1/billing/credits` answers 200 on a live stack; the earlier
  "nothing mints the claim" launch blocker is closed — see
  [the runbook §1.1](./billing-activation-runbook.md#11-closed-tokamakbillingsubject_id-is-minted-the-ratification-question-is-recorded).
  So a 503 here is one of three real states: a session whose active org the
  caller is no longer an ACTIVE member of (auth deliberately returns no subject —
  a former member must not keep charging an org they left); a zero-org user whose
  personal org is still `pending` (`POST /v1/me/bootstrap` reports it, and the
  driver needs `ORG_PROVISIONING_ENABLED=true` on BOTH core and auth to advance
  it); or an API key parked on a provisioning intent. Billing still refuses to
  guess a payer from the numeric org id (PB-8/BS-3), so the fix is always on the
  identity side, never a fallback here. The subject the gateway mints is AUTH's
  copy of core's `public_id`, kept equal by the `org.upsert` outbox mirror; the
  runbook records what diverging copies would do and the SQL that checks them.
- **No provider in this build is queryable.** None of core's provider clients
  exposes a "what did interaction X cost" surface, so the finalizer's
  authoritative source answers "not queryable" every time and the child record is
  used, recorded as `PARTIAL` evidence (AT-26). The seam exists for the first
  provider that has one.
- **A failed provider's own cost does not reach the ledger** (known limitation).
  It does reach the breaker: if a failed interaction alone exceeded the hold, its
  `(route, provider, pricing_version)` triple owes a trip. The cost stays
  queryable on `billing_attempt_providers`.
- **`corrected` is not a status core can emit.** Plan §4.6 lists
  pending/final/corrected; a correction is a linked effect on the **billing**
  side, which core holds no record of. The vocabulary is closed so that adding it
  is a visible change.
- **The correlation search sees only billing attempts.** A fully `DISABLED`
  deployment creates no attempts, so `GET /v1/generations` is empty there.
  `SHADOW` orgs do get attempt rows, so the §9 rollout is unaffected.
- **The usage-maintenance role boundary is a deployment step.** The schema
  ships the `SECURITY DEFINER` merge procedure and the owner-context guard, but a
  migration running as the application role cannot create a role it may not
  become. Until a DBA runs the installer,
  `llm_api.usage_maintenance_boundary_installed('<runtime role>')` is `false` and
  `tokamak.usage_maintenance` is still effectively a bearer flag. See the
  [runbook](./billing-activation-runbook.md#2-the-usage-maintenance-role-boundary).

For precision failures and unsettled-request admission limits, see the
[settlement recovery runbook](billing-settlement-recovery.md).
