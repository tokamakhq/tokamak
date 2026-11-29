# Multi-provider billing: a second acquirer beside Stripe, Airwallex first

> **Status, source-reviewed 2026-10-05 at `4fe1d0a4`: implemented in source**. Billing has a provider registry, Airwallex
> adapter and provider-qualified recovery paths; activation remains configuration-
> dependent. This is not a new production/payment observation. The numbered
> questions below are historical design inputs, not proof of operational sign-off.
> Original plan baseline: `070a2905`, with migrations `000018`–`000021`.
> Read current migrations and [billing reference](../reference/billing.md) before
> using this plan operationally. Airwallex facts were read from Airwallex's public
> documentation on 2026-09-05 and are marked **[doc]** where confirmed; every
> fact the plan could not confirm is a numbered question in §10, and no money
> behaviour in this plan is enabled on an unconfirmed fact.

## 1. Why, and what "multi-provider" has to mean here

Tokamak sells prepaid credit through one payment provider, Stripe. The request
is to add a second one, Airwallex first, without weakening any of the money
rules in [`tokamak-services/AGENTS.md`](../../AGENTS.md) (R12, B3, B4a, B4b) or
the three ADRs. The scan in §2 shows the service was built with a provider port
from day one, and it also shows where "Stripe" leaked past that port: into the
domain's field names and predicates, into the app layer's imports, into the
inbox drain, into the schema's column names and keys, into the HTTP contract
the web app reads, and into the dev tooling.

Three readings of "support multiple providers" lead to different designs, so
this plan fixes one:

| Reading | What it needs | Verdict |
|---|---|---|
| A. **Switch** — a deployment picks Stripe *or* Airwallex | a provider-neutral adapter behind the existing port | Not enough. A deployment that switches still holds Stripe deposits that can be **disputed for months, refunded, and late-settled** (`TOKAMAK_BILLING_TERMINAL_GRACE_HOURS`). Every one of those paths calls `s.provider`, so a switched deployment would ask Airwallex about Stripe objects. |
| B. **Several configured, one default for new purchases** — every provider row knows its provider, old rows keep routing to theirs, new purchases go to one deployment-chosen provider unless a saved card decides otherwise | A + a registry keyed by provider name + a `provider` discriminator on every provider-identity row + provider-qualified keys where an id feeds the ledger, a hold or the inbox | **This plan.** It is the smallest design under which a migration from Stripe to Airwallex is *safe*, and it is a strict prerequisite for C. |
| C. **Customer- or region-chosen provider per purchase** | B + a selection rule + a UI choice + per-provider fee schedules | Deferred. Named as a follow-up in §9; nothing in B has to be undone to reach it. |

The rest of the plan therefore says: *N configured providers alive in one
process, one of them designated for new purchases, and every deposit, saved
card, dispute, refund and inbox event carries which provider it belongs to.*

## 2. What the scan found

Numbers below are line references at `070a2905`; they will drift.

### 2.1 The port exists and is already provider-neutral in its types

`billing.PaymentProvider`
([providerport.go:25](../../services/billing/internal/domain/billing/providerport.go))
is the seam. Its doc comment records a deliberate decision *not* to port the
a provider registry "for a deployment that has exactly one provider" — the
decision this plan revisits. Its methods take and return domain structs
(`CreateCheckoutInput`, `ProviderPaymentFacts`, `ProviderDisputeFacts`,
`ProviderChargeFacts`, `ProviderRefund`, `PaymentIntent`, `SetupIntent`,
`ProviderPaymentMethod`), amounts are `int64` minor units, and the domain never
sees an SDK type. That part of the design holds and is reused as is.

The port has **eighteen methods** in three groups: the B3 checkout group
(`Livemode`, `CreateCustomer`, `CreateCheckoutSession`, `ReadPayment`), the B4
reversal group (`ReadDispute`, `ReadCharge`, `ListChargeDisputes`, `ReadRefund`,
`RefundPayment`) and the P2 saved-card group (`CreatePaymentIntent`,
`ReadPaymentIntent`, `CancelPaymentIntent`, `CreateSetupIntent`,
`ReadSetupIntent`, `ListPaymentMethods`, `ReadPaymentMethod`,
`DetachPaymentMethod`, `SetCustomerDefaultPaymentMethod`). An Airwallex adapter
has to implement all of them or declare which it cannot (§5.9).

### 2.2 Where Stripe leaked past the port

| Leak | Where | Why it matters for a second provider |
|---|---|---|
| **The app layer imports the Stripe bridge.** `Ingest` takes a `stripe.Event` ([inbox.go:43](../../services/billing/internal/app/deposits/inbox.go)); the drain calls `stripegw.Classify` and switches on `stripegw.EventKind*` ([inbox.go:147–176](../../services/billing/internal/app/deposits/inbox.go)); `handleDisputeEvent`, `handleRefundEvent`, `handlePaymentMethodEvent` and `refundChargeID` take a `stripegw.Classification`; `handlePaymentMethodEvent` switches on the raw Stripe event name to tell attach from detach ([paymentmethods.go:276](../../services/billing/internal/app/deposits/paymentmethods.go)); the Elements path calls `stripegw.PaymentIntentStatusToPayment` ([elements.go:273](../../services/billing/internal/app/deposits/elements.go)). | A second provider cannot deliver events into this drain at all. Classification is provider work; the drain's routing is domain work. They have to be separated, and the classification has to carry an explicit action, not a provider event name. |
| **Provider vocabulary inside the domain and the schema.** `PaymentIntent.RequiresAction()` compares to the literal `"requires_action"` and `Succeeded()` to `"succeeded"` ([providerport_selfserve.go:538–542](../../services/billing/internal/domain/billing/providerport_selfserve.go)); `ProviderRefund.SucceededStatus`/`TerminalStatus` compare to Stripe's refund words ([providerport.go:284–301](../../services/billing/internal/domain/billing/providerport.go)); the database itself permits a `SUCCEEDED` refund order only when `lower(btrim(provider_refund_status)) = 'succeeded'` (000009:103), and settlement writes the raw provider word into that column ([refundorders.go:484](../../services/billing/internal/app/deposits/refundorders.go)). | Airwallex says `SETTLED` where Stripe says `succeeded`. Mapping in the adapter alone would leave the SQL CHECK refusing a settled Airwallex refund — money gone from the provider, settlement failing locally. The mapped state has to be a column of its own. |
| **Field and function names.** `Deposit.StripeCustomerID`, `StripeCheckoutSessionID`, `StripePaymentIntentID`, `StripeChargeID`, `StripeBalanceTransactionID`, `StripeReceiptURL` ([deposit.go:167–174](../../services/billing/internal/domain/billing/deposit.go)); `StripeCheckoutIdempotencyKey`, `StripeCustomerIdempotencyKey` ([purchase.go:74, 98](../../services/billing/internal/domain/billing/purchase.go)); `StripePaymentIntentIdempotencyKey`, `StripeSetupIntentIdempotencyKey`; `DepositStore.EnsureStripeCustomer`, `ReadSubjectByStripeCustomer`; `PaymentMethod.StripePaymentMethodID`; `CreatePurchaseCommand.StripeIdempotencyKey`. | Go names are cheap to change and expensive to leave. Column names are **not** cheap to change on a service that migrates on boot under rolling replicas (§6), so Go names and column names are handled differently. |
| **Schema keys assume one provider.** `wallets.stripe_customer_id UNIQUE` (000002:199); `deposits.stripe_checkout_session_id / stripe_payment_intent_id / stripe_charge_id / stripe_balance_transaction_id` all globally `UNIQUE` (000004:255–261); `payment_events.provider_event_id` is the bare PRIMARY KEY although a `provider` column exists beside it (000004:549–550); `deposit_disputes.dispute_id` is the bare PRIMARY KEY (000007:166) and is also the ledger source id, the allocation id, the debt source id and the compensation lookup ([reversals.go:73, 158, 169](../../services/billing/internal/infrastructure/ledger/reversals.go), [compensation.go:107](../../services/billing/internal/infrastructure/ledger/compensation.go)) and the freeze `hold_key`; `external_refund_settlements.provider_refund_id` is the bare PRIMARY KEY (000010:46) and `InternalRefundExists` searches ledger payloads by the bare refund id ([externalrefunds.go:37](../../services/billing/internal/infrastructure/ledger/externalrefunds.go)); `payment_methods.stripe_payment_method_id UNIQUE` (000012:30). | Two providers' id spaces share one namespace. AGENTS.md's own rule — "a hold key is global only when the provider's id is" — is stated for one provider; with two it is only true per provider. An id that is a *key* (event, dispute, refund) and an id that is an *object handle we hand back to the provider* (session, intent, attempt, customer, card) need different treatment (§3.1 MP-2/MP-3). |
| **One customer per wallet.** `wallets.stripe_customer_id` is a single column. | A wallet that has bought through Stripe and later saves a card with Airwallex needs one customer **per provider**. |
| **Configuration and boot.** `stripeConfig` ([server.go:120](../../services/billing/internal/http/server.go)), `loadStripeConfig` (`:183`), band verification by key prefix (`:349–366`), one gateway built at `:773` before the server starts, one webhook route `/v1/billing/webhooks/stripe` mounted at `:685`, a `WebhookAPI` that holds a `stripegw.Band` and calls `stripegw.VerifyEvent` ([webhook.go:77](../../services/billing/internal/http/webhook.go)). The gateway publishes exactly that path as public ([route_policies.go:214](../../services/gateway/internal/server/route_policies.go)). | Every one of these is per-provider. |
| **Livemode is assumed to be a payload fact.** `WebhookBandMatches(band, ev.Livemode)`; the drain refuses `ev.Livemode != s.provider.Livemode()` ([inbox.go:134](../../services/billing/internal/app/deposits/inbox.go)); `verify()` compares two livemode flags ([settle.go:84–87](../../services/billing/internal/app/deposits/settle.go)). | Airwallex events carry **no livemode field** (§4). The band guard has to be re-founded on something a provider without the flag can still satisfy. |
| **Create-and-confirm is one provider call.** `CreatePaymentIntent` with a saved card is created *confirmed*, and the intent id is stamped on the deposit only after the call returns ([elements.go:247–261](../../services/billing/internal/app/deposits/elements.go)). | Airwallex confirms in a **second** call. A crash between create and confirm would leave an unbound intent. The port needs a stamp point between the two. |
| **Not every provider request is persisted.** The deposit paths persist the request body and replay it verbatim; customer creation happens inside the wallet-locked bind with no persisted operation ([customers.go:119](../../services/billing/internal/infrastructure/ledger/customers.go)), and a setup claim stores only a key and, later, the setup id ([selfserve.go:204](../../services/billing/internal/domain/billing/selfserve.go)); an unbound setup retry calls create again ([paymentmethods.go:89](../../services/billing/internal/app/deposits/paymentmethods.go)). | Stripe tolerates this because a customer or SetupIntent created twice costs nothing. With an undocumented idempotency window (Airwallex, §4) the recovery rule has to be explicit. |
| **The client contract.** `GET /v1/billing/config` answers `card_entry`, `publishable_key`, `currency`, `receipt_mode` ([selfserve.go:26–38](../../services/billing/internal/http/selfserve.go)); the web client **refuses** a config it cannot act on — a `receipt_mode` outside `both|stripe|tokamak`, or `elements` without a publishable key ([billing-service.ts:594–608](../../../tokamak-web/src/services/billing-service.ts)); `CreateResponse` answers `checkout_url`, `checkout_session_id`, `payment_intent_id`, `client_secret`, `requires_action` ([service.go:307–330](../../services/billing/internal/app/deposits/service.go)) and a replayed purchase answers the **stored** response ([service.go:704](../../services/billing/internal/app/deposits/service.go)); the saved-card DTO exposes `stripe_payment_method_id`; the ops DTO exposes `stripe_charge_id`. | An old web build must keep working against a new billing until the new web build is out (§9's activation gate). |
| **The web app.** `StripeAdapter` ([stripe-adapter.ts:85](https://github.com/tokamakhq/tokamak/blob/070a2905/tokamak-web/src/lib/stripe-adapter.ts)) is the card-entry seam with `real` and `stub` implementations selected at build time; `CardFormProps` carries only `clientSecret`, `intent` and `onReady`; `intentIdFromClientSecret` parses `pi_…_secret_…`; `DEFAULT_CHECKOUT_ORIGINS = ["https://checkout.stripe.com"]` ([billing-service.ts:740](../../../tokamak-web/src/services/billing-service.ts)); `deposit-form.tsx:230` submits a *selected saved card* with a new purchase and `:255–298` branches on `checkout_url` vs `client_secret`; `receiptLink` labels the provider receipt `"stripe"`; the admin console renders "Stripe customer" and Stripe copy on four pages. | The seam is the right shape and is one adapter short, and its props are one provider short. |
| **Dev and CI tooling.** `scripts/dev/fakestripe` (3.1k lines, nineteen Stripe routes plus control endpoints, [main.go:287–319](../../scripts/dev/fakestripe/main.go)), `compose.billing-dev.yml`, the Go e2e suite `tests/e2e/billing`, the web e2e, and the `tokamak-dev.yml` job that drives them. | Every provider that can move money in dev needs a stand-in that can be told what happened. |
| **Two hygiene defects found in passing.** `go.mod` marks `github.com/stripe/stripe-go/v84` as `// indirect` ([go.mod:54](../../services/billing/go.mod)) although `stripegw` imports it directly; and the "exactly one Stripe SDK major, imported only by `stripegw`" rule in AGENTS.md is **not** enforced by `depguard` — `.golangci.yml` fences gateway/core only ([.golangci.yml:22](../../.golangci.yml)). | Fix both while touching the area; add the fence for the new adapter too. |

### 2.3 What is already right and is kept

- **Money never crosses the port as anything but `int64` minor units**, bridged
  once in [`money/minor.go`](../../services/billing/internal/domain/money/minor.go)
  (`FromMinor` exact, `ToMinorExact` refuses, `RoundToMinor` only for the fee).
  Airwallex speaks decimals; that is the adapter's problem, not the domain's (§5.4).
- **Verification is exact-equality on facts, tolerant of absence**
  ([settle.go:59](../../services/billing/internal/app/deposits/settle.go)): an
  absent field is skipped, a present disagreeing field refuses. A provider that
  has no balance-transaction id or no session id passes without weakening
  anything.
- **Attribution prefers our own UNIQUE columns over metadata**
  (`resolveDeposit`, `ProvenanceConflict`). Airwallex disputes and refunds name
  the `payment_intent_id` and `payment_attempt_id`, which are ids we bind
  write-once, so the strong path works unchanged.
- **The inbox is store-then-drain**, keyed on the provider's own event id, with
  a fenced lease. Airwallex retries "with exponential back-off over about three
  days" and keeps the event `id` stable across retries **[doc]** — the same
  contract.
- **The deposit and refund-order request bodies are persisted before the call
  and replayed verbatim**, and their idempotency keys are derived from the row.
  Airwallex's `request_id` is the same idea in a body field (§5.5). Customer and
  setup creation are *not* covered by that today; §5.5 says what changes.
- **Presence gates mounting.** Extended per provider, unchanged in spirit.
- **The deposit payment-status machine and the dispute state machine are
  provider-neutral** (`CanTransition`, `CanTransitionDispute`, both mirrored in
  SQL). Airwallex's vocabulary is mapped *into* them (§5.3, §5.7); neither
  machine changes.

## 3. Design

### 3.1 Rules (normative)

Rule ids are `MP-n` so tests and reviews can cite them.

- **MP-1 One port, N adapters, one registry.** `billing.PaymentProvider` stays the
  single port. Each adapter lives in its own infrastructure package
  (`stripegw`, `airwallexgw`), is the only importer of its SDK or HTTP client,
  and is fenced by `depguard`. A `ProviderRegistry` maps a provider *name* to a
  built adapter; the deposit service holds the registry, not one provider.
- **MP-2 Object handles are raw ids beside a `provider` column.** An id that we
  hand back to the provider — customer, session, payment intent, attempt/charge,
  settlement, saved card, setup/consent — is stored verbatim in its existing
  column, with `provider TEXT NOT NULL` beside it, and is **looked up as
  `(provider, id)`**, never by id alone. Uniqueness is `(provider, id)`.
- **MP-3 Keys are provider-qualified strings, with Stripe's history unchanged.**
  An id that *is a key* — an inbox event id, a dispute id, a provider refund id
  — is stored through `billing.ProviderKey(provider, id)`, which is `id` for
  `stripe` (so every existing row, ledger source, hold key and audit line stays
  byte-identical) and `<provider>:<id>` for every other provider. The qualified
  string is used **everywhere the bare id is used today**: the `deposit_disputes`
  primary key, the ledger `source_id` for the reversal *and* its allocations and
  debt source, the compensation provenance lookup, the freeze `hold_key`, the
  `external_refund_settlements` primary key, `refund_orders.provider_refund_id`,
  the `payload ->> 'provider_refund_id'` exclusion search, and the
  `payment_events` primary key with its claim, finish, fail and replay
  predicates. Adapters receive and return the **bare** id; the qualification
  happens once, in the domain, at the boundary where an id becomes a key.
  Consequence: one economic effect keeps one identity across the ledger, the
  holds and the inbox, and two providers cannot collide on any of them.
- **MP-4 Old rows route to their own provider.** Every code path that today
  calls `s.provider.X(dep…)` resolves the adapter from the row's `provider`
  (the deposit's, the dispute's, the refund order's, the payment method's, the
  inbox event's). A row whose provider is not in the registry is a **recorded
  refusal** with its own alert, never a fallback to the default provider.
- **MP-5 Provider selection for a new purchase.** A purchase that names a saved
  card is created on **that card's provider** (the card belongs to a customer,
  and the customer belongs to a provider). Every other new purchase goes to
  `TOKAMAK_BILLING_DEFAULT_PAYMENT_PROVIDER`, which MUST name a configured
  provider or boot is refused. Auto top-up charges through the provider of the
  wallet's default card. The purchase's provider is persisted on the deposit at
  claim time and every later step — the browser's adapter choice, the sweep, the
  callback, the replay — reads it from the row.
- **MP-6 Classification is provider work; routing is domain work.**
  `billing.EventClassification`, `billing.EventKind` and
  `billing.PaymentMethodAction` (`attach` \| `detach`) live in the domain; each
  adapter implements `VerifyWebhook(WebhookEnvelope) (ProviderEvent, error)` and
  `Classify(ProviderEvent) (EventClassification, error)`; the drain imports no
  adapter package and switches on **domain** fields only. `WebhookEnvelope` is a
  domain struct (`Headers map[string][]string`, `Body []byte`, `ReceivedAt`)
  built by the transport layer, so the domain imports no HTTP package
  (AGENTS.md R1). A stored event is re-parsed by the adapter named in its
  `provider` column.
- **MP-7 The domain compares only its own enums, and so does the database.**
  `PaymentIntent`, `SetupIntent` and `ProviderRefund` carry a mapped domain state
  beside the verbatim provider word, and every domain predicate reads the mapped
  field. The three enums are distinct because they answer different questions:
  `PaymentIntentState ∈ requires_payment_method | requires_action | processing |
  succeeded | canceled | failed` (so `RequiresAction()` and `Succeeded()` keep
  their meaning — `requires_action` is what the browser has to finish,
  `processing` is what it has to wait for); `SetupState ∈ requires_action |
  processing | succeeded | canceled | failed`; `RefundState ∈ pending |
  succeeded | failed | canceled`. `refund_orders` gains a `refund_state` column
  holding the mapped value, the 000009 CHECK moves onto it (§6 says how an old
  replica's write stays legal), and every application comparison of
  `provider_refund_status` moves to it. The raw word stays for operators and is
  never compared.
- **MP-8 Livemode is a property of the configured credential, asserted by the
  adapter.** `deposits.livemode` keeps meaning "test or live money". An adapter
  whose provider carries the flag on objects and events (Stripe) keeps comparing
  it; an adapter whose provider does not (Airwallex) derives it from its
  configured environment and MUST refuse to boot when that environment disagrees
  with `TOKAMAK_BILLING_DEPLOYMENT_BAND`. `verify()`'s two livemode checks stay
  and are satisfied by construction for such an adapter; §5.3 states exactly
  what is lost and what replaces it.
- **MP-9 Amounts cross the port as integer minor units, in every direction.**
  An adapter for a decimal-amount provider converts with the currency's ISO 4217
  exponent, encodes without floating point, decodes with `json.Number` into
  `money.Amount` and `ToMinorExact`, and **refuses** any amount that is not
  minor-aligned. No `float64` may touch a money field in any adapter.
- **MP-10 Provider idempotency stays body-bound and window-bounded, per
  provider, and every provider mutation has a persisted request and a recovery
  rule.** Each adapter declares its key-length limit and retention window
  (`IdempotencyPolicy`); where the limit is shorter than our key the adapter
  derives a fixed-length key **from the persisted key** (never from the body)
  and the derived value is persisted too. Customer creation and consent/setup
  creation gain persisted request material and an explicit recovery path
  (§5.5). An undocumented window means **no automatic re-drive of a
  money-moving create** (a payment intent, a confirm, a refund) for that
  provider — park on the first ambiguous failure — until confirmed. A create
  that moves no money (a customer, an unverified consent) MAY be retried a
  bounded number of times after an authoritative lookup finds nothing, because
  its worst outcome is an orphan object at the provider, not a charge; §5.5
  states the bound and what happens when it is spent.
- **MP-11 The client is told which providers exist, which is the default, and
  how to drive each.** `GET /v1/billing/config` answers `default_provider` and a
  `providers` map keyed by name with a per-provider client config; every deposit
  and card response carries `provider`, and the browser picks its adapter from
  the **response's** provider, not from the config's default. The stub adapter
  stays build-time and dev-only.
- **MP-12 Presence gates mounting, per provider, and configuration errors are
  distinguished from provider outages.** No credential ⇒ not in the registry,
  no webhook mounted; credential without webhook secret ⇒ webhook not mounted;
  default provider not configured ⇒ refused boot; live band with a demo/sandbox
  environment or an overridden base URL ⇒ refused boot; a credential the
  provider **rejects** (401/403) at boot ⇒ refused boot; a provider that is
  **unreachable** at boot ⇒ registered as `unavailable`, retried in the
  background, its purchase surface answering 503 while every other provider and
  the money API keep serving.
- **MP-13 Capabilities are declared, not discovered by 501.** An adapter
  reports `Capabilities()`; the service consults it before offering a surface
  (a provider receipt link, a provider default card, a hosted session) so a
  missing capability is an absent field or a fallback, not a runtime error.
  Nothing in the service branches on `Name()`.
- **MP-14 A receipt always exists for a SUCCEEDED deposit.** `receipt_mode`
  chooses which receipt a deposit *prefers* to publish; when the deposit's
  provider has no receipt URL (`Capabilities().ProviderReceiptURL == false`) the
  Tokamak receipt is published **regardless of mode**. Today the Tokamak receipt
  is published only for `tokamak`/`both` ([selfserve.go:109](../../services/billing/internal/domain/billing/selfserve.go)); this rule is the change.
- **MP-15 Every provider object is stamped on the row before the next provider
  call that depends on it.** Where a provider needs a *create* and a *confirm*
  (Airwallex saved-card charges), the port exposes them as two verbs; the
  service persists the confirm request (including the created intent id), stamps
  the intent id, and only then sends the confirm. An interrupted anchor leaves
  the intent id in the durable request for recovery. Once anchored, a lost
  confirm outcome can be re-read and is parked outside a documented idempotency
  window rather than silently waiting for checkout expiry.
- **MP-16 A provider event never terminalises a deposit on its own for a
  provider whose payment object can outlive a failed attempt.** For such a
  provider the adapter classifies failure events as a **re-read request**; the
  drain runs the ordinary reconcile, and `FAILED`/`CANCELLED` are written only
  from the authoritative read (intent `CANCELLED`), from a saved-card confirm
  the provider declined, or from the service's own abandonment cancel.

### 3.2 The shape after the change

```mermaid
flowchart LR
    Web[tokamak-web<br/>PaymentAdapter per response.provider:<br/>stripe | airwallex | stub] -->|/v1/billing/*| GW[gateway]
    GW --> B
    subgraph B[billing]
      HTTP[http: /deposits, /config,<br/>POST /webhooks/stripe, POST /webhooks/airwallex]
      APP[app/deposits<br/>Service holds ProviderRegistry]
      DOM[domain/billing<br/>PaymentProvider port, WebhookEnvelope,<br/>EventClassification, mapped enums, ProviderKey]
      REG{{registry: name → adapter}}
      SGW[infrastructure/stripegw<br/>stripe-go v84]
      AGW[infrastructure/airwallexgw<br/>net/http + json.Number]
      LED[infrastructure/ledger<br/>provider column, qualified keys]
      HTTP --> APP --> REG
      REG --> SGW
      REG --> AGW
      APP --> LED
      DOM -.declares.-> SGW
      DOM -.declares.-> AGW
    end
    SGW --> Stripe[(Stripe)]
    AGW --> AWX[(Airwallex)]
    Stripe -->|Stripe-Signature| GW
    AWX -->|x-timestamp + x-signature| GW
```

### 3.3 Port changes

```go
type PaymentProvider interface {
    Name() ProviderName                        // "stripe" | "airwallex"
    Capabilities() ProviderCapabilities         // MP-13
    Livemode() bool                             // unchanged, MP-8
    IdempotencyPolicy() IdempotencyPolicy       // MaxKeyLen, RetentionWindow (0 = unknown), MP-10

    // Inbound events (MP-6). WebhookEnvelope is a domain type; no net/http here.
    VerifyWebhook(env WebhookEnvelope) (ProviderEvent, error)
    Classify(ev ProviderEvent) (EventClassification, error)

    // The eighteen existing verbs keep their signatures, with these changes:
    CreateHostedPayment(ctx, CreateCheckoutInput) (HostedPayment, error)   // was CreateCheckoutSession
    ConfirmPaymentIntent(ctx, ConfirmPaymentIntentInput) (PaymentIntent, error) // new, MP-15; Stripe: no-op
    ListChargeDisputes(ctx, chargeID string) (DisputeListing, error)       // gains Complete bool
    // ReadCharge / ReadRefund / ReadDispute / ListPaymentMethods etc. unchanged
}

type EventClassification struct {
    Kind                EventKind            // payment | dispute | refund | payment_method
    PaymentMethodAction PaymentMethodAction  // attach | detach, for Kind == payment_method
    ReReadRequested     bool                 // MP-16: run reconcile instead of writing StatusHint
    // … the existing fields (SettlementCommand, DepositID, SessionID, PaymentIntentID,
    //   ChargeID, DisputeID, RefundID, SetupIntentID, PaymentMethodID, CustomerID,
    //   Binding, StatusHint, PaidClaim, FailureCode, FailureMsg, Actionable)
}
```

`HostedPayment` replaces `CheckoutSession` because Airwallex has no session
object: its hosted page is launched by the browser from a PaymentIntent (§4).
It carries `Launch HostedLaunch` — `{URL}` for Stripe, `{IntentID,
ClientSecret}` for Airwallex — and the ids the adapter created. The deposit
anchors on whichever id came back; `readAuthoritative` already switches on which
id is present ([settle.go:332](../../services/billing/internal/app/deposits/settle.go)).
**`DepositKind` stays as the immutable operation type** (it chooses the request
shape before any provider object exists and the decoder on a re-drive,
[service.go:413](../../services/billing/internal/app/deposits/service.go),
[recover.go:194](../../services/billing/internal/app/deposits/recover.go)); what
changes is that the *read-side* helpers stop consulting the kind and consult the
row's bound ids (`Deposit.Anchor()`), so an Airwallex `checkout`-kind deposit
that is anchored on an intent is read through the intent.

### 3.4 What a deployment configures

| Variable | Meaning |
|---|---|
| `TOKAMAK_BILLING_DEFAULT_PAYMENT_PROVIDER` | `stripe` \| `airwallex`. Required when any provider is configured (MP-5). Switching it is the activation step and is gated on the web release (§9). |
| `TOKAMAK_BILLING_DEPLOYMENT_BAND` | unchanged, `test` \| `live`; every configured provider is checked against it |
| `TOKAMAK_BILLING_STRIPE_*` | unchanged |
| `TOKAMAK_BILLING_AIRWALLEX_CLIENT_ID`, `_API_KEY` | presence ⇒ Airwallex in the registry |
| `TOKAMAK_BILLING_AIRWALLEX_ENV` | `demo` \| `prod`; **required with a key**; `prod` ⇔ band `live` or boot is refused (MP-8, MP-12) |
| `TOKAMAK_BILLING_AIRWALLEX_WEBHOOK_SECRET` | presence ⇒ `POST /v1/billing/webhooks/airwallex` mounted |
| `TOKAMAK_BILLING_AIRWALLEX_BASE_URL` | dev override to `fakeairwallex`; refused on the live band like Stripe's |
| `TOKAMAK_BILLING_AIRWALLEX_IDEMPOTENCY_WINDOW_HOURS` | default `0` = park, never re-drive (MP-10, §10 Q1) |
| `TOKAMAK_BILLING_RECEIPT_MODE` | values become `both` \| `provider` \| `tokamak`; `stripe` accepted as an alias of `provider` for one release; MP-14 applies in every mode |

Everything else (`CHECKOUT_RETURN_BASE_URL`, `CALLBACK_TTL`, `SESSION_TTL`,
`BINDING_SECRETS`, `CARD_ENTRY`, sweeps, grace) stays deployment-wide.

## 4. Airwallex, as its documentation describes it

Read on 2026-09-05. **[doc]** marks a fact confirmed from Airwallex's API
reference or guides; anything else is a question in §10.

| Concern | Stripe (today) | Airwallex |
|---|---|---|
| Auth | bearer secret key, band in the key prefix | `POST /api/v1/authentication/login` with `x-client-id` + `x-api-key` → bearer token valid ~30 min with `expires_at` **[doc]**; **keys carry no band**; sandbox `https://api-demo.airwallex.com`, prod `https://api.airwallex.com` **[doc]** |
| Idempotency | `Idempotency-Key` header, bound to body, 24h | `request_id` **body field, max 64 chars**, "retried API calls with the same ID are only processed once" **[doc]**; retention and same-id-different-body behaviour **undocumented** (Q1) |
| Amounts | integer minor units | **decimal major units** — "$9.99 is represented as `9.99`" **[doc]** |
| Payment object | Checkout Session → PaymentIntent → Charge → BalanceTransaction | **PaymentIntent** (`REQUIRES_PAYMENT_METHOD`, `REQUIRES_CUSTOMER_ACTION`, `REQUIRES_CAPTURE`, `PENDING`, `PENDING_REVIEW`, `SUCCEEDED`, `CANCELLED`; only the last two terminal) **[doc]** → one or more **PaymentAttempts**; `GET /api/v1/pa/payment_attempts/{id}` returns `payment_intent_id`, `status`, `amount`, `captured_amount`, `refunded_amount`, `payment_method`, `settle_via`, `authorization_code`, `acquirer_reference_number` **[doc]**; `GET /api/v1/pa/payment_attempts?payment_intent_id=` lists them **[doc]**. An intent stays `REQUIRES_PAYMENT_METHOD` after a failed attempt and can be attempted again. |
| Required create fields | amount, currency, line items | `request_id`, `amount`, `currency`, **`merchant_order_id` (≤ 64)**; optional `customer_id`, `descriptor` (≤ 32), `metadata` (≤ 50 keys), `return_url`, `payment_method`, `payment_method_options` **[doc]** |
| Hosted page | server mints a `checkout.stripe.com` URL | **browser-launched**: `@airwallex/components-sdk` `init({env})` then `payments.redirectToCheckout({intent_id, client_secret, currency, mode, customer_id?, successUrl, cancelUrl})` **[doc]**; "the PaymentIntent id is appended to the URL" on return **[doc]**; no server-side URL API found |
| In-page card form | Payment Element + publishable key | Drop-in element `createElement('dropIn', {intent_id, client_secret, currency, mode})` emitting `ready`/`success`/`error`/`cancel` **[doc]**; **no publishable key**; the intent's `client_secret` is the credential |
| Customer | `POST /v1/customers` | `POST /api/v1/pa/customers/create` with `request_id`, **`merchant_customer_id` (required, ≤ 64)**, `email`, `metadata`; returns `id` and a 60-minute `client_secret` **[doc]**; `GET /api/v1/pa/customers?merchant_customer_id=` lists by our id **[doc]**; `GET /api/v1/pa/customers/{id}/generate_client_secret` mints a fresh 60-minute secret **[doc]** |
| Saved cards | SetupIntent → PaymentMethod attached to Customer; customer default | **PaymentConsent** (`POST /api/v1/pa/payment_consents/create`: `request_id`, `customer_id`, `next_triggered_by: customer|merchant`, `merchant_trigger_reason: scheduled|unscheduled|installments`, `metadata`; status `REQUIRES_PAYMENT_METHOD`, `REQUIRES_CUSTOMER_ACTION`, `PENDING`, `PAUSED`, `VERIFIED`, `DISABLED`; returns a 60-minute `client_secret`) **[doc]**; `GET /api/v1/pa/payment_consents?customer_id=&status=` and `GET …/{id}` **[doc]**; `POST …/{id}/disable` **[doc]**. **No customer-level default card.** Saving a card *during* a payment and the exact confirm shape for a customer-present saved-card charge: Q4. |
| Off-session charge | one confirmed PaymentIntent create | create intent, then `POST …/payment_intents/{id}/confirm` with `request_id`, `payment_consent_id`, `payment_method_options.card.triggered_by` **[doc]**; two calls |
| Refunds | `POST /v1/refunds` on charge or intent | `POST /api/v1/pa/refunds/create` with `request_id`, `payment_intent_id` **or** `payment_attempt_id`, decimal `amount` (omitted = remaining), `reason` (free text ≤ 128), `metadata` echoed; status `RECEIVED` → `ACCEPTED` → `SETTLED` \| `FAILED`; multiple partials allowed; `GET /api/v1/pa/refunds?payment_attempt_id=&payment_intent_id=&status=` with `has_more` paging; `GET /api/v1/pa/refunds/{id}` **[doc]** |
| Disputes | `charge.dispute.*` with `funds_withdrawn` / `funds_reinstated` | `GET /api/v1/pa/payment_disputes/{id}`; `GET /api/v1/pa/payment_disputes?payment_intent_id=&merchant_order_id=&stage=&status=&from_updated_at=&to_updated_at=` with cursor paging (`page`, `size` ≤ 1000, `page_after`) **[doc]**; stages `RFI`, `PRE-CHARGEBACK`, `CHARGEBACK`, `PRE-ARBITRATION`, `ARBITRATION`; statuses `REQUIRES_RESPONSE`, `CHALLENGED`, `ACCEPTED`, `REVERSED`, `WON`, `LOST`, `PENDING_CLOSURE`, `EXPIRED`, `PENDING_DECISION` **[doc]**; object carries `payment_intent_id`, `payment_attempt_id`, decimal `amount`, `due_at` **[doc]**. **No funds-withdrawn event; when the merchant balance is debited is undocumented (Q2).** Sandbox has create/escalate/resolve simulation APIs **[doc]**. |
| Webhooks | `Stripe-Signature`, livemode on every event | headers `x-timestamp` (ms) + `x-signature` = hex HMAC-SHA256(secret, timestamp ‖ raw body) **[doc]**; one secret **per subscription** **[doc]**; payload `{id, name, account_id, data:{object}, created_at, version}` **[doc]**; **no livemode**; retries ~3 days; `id` stable across retries; no ordering guarantee **[doc]** |
| Event names we need | `checkout.session.*`, `payment_intent.*`, `charge.dispute.*`, `charge.refunded`, `charge.refund.updated`, `setup_intent.succeeded`, `payment_method.detached` | `payment_intent.succeeded` / `.cancelled` / `.payment_failed` / `.requires_customer_action` / `.pending` / `.pending_review`; `payment_attempt.*`; `refund.received` / `.accepted` / `.settled` / `.failed`; `payment_dispute.requires_response` / `.challenged` / `.accepted` / `.expired` / `.pending_closure` / `.pending_decision` / `.won` / `.lost` / `.reversed`; `payment_consent.verified` / `.disabled`; `payment_method.detached` **[doc]** |
| Receipts | `charge.receipt_url` | none found; Airwallex emails an authorization confirmation on the merchant's behalf |
| Server SDK | `stripe-go/v84` | **no official Go SDK**; Node only. The adapter is hand-written over `net/http`. |

## 5. The Airwallex adapter, verb by verb

Package `services/billing/internal/infrastructure/airwallexgw`. No third-party
dependency; `net/http`, `encoding/json` with `Decoder.UseNumber()`, and the
domain. Roughly the size of `stripegw` plus a token client.

### 5.1 Boot, credential and availability (MP-12)

- `New(cfg)` validates configuration locally first (`ENV` present and agreeing
  with the band; no `BASE_URL` override on the live band) and refuses boot on
  any disagreement. It then performs **one** login with a bounded timeout:
  `401`/`403` is a *configuration* error and refuses boot (the only way to
  prove an Airwallex key belongs to the declared environment); a network error
  or `5xx` registers the adapter as **unavailable** — the registry keeps its
  entry, a background goroutine retries with backoff, and until it succeeds the
  Airwallex purchase surface answers 503 with `billing.CodeBillingUnavailable`
  while Stripe rows, the money API and the inbox for other providers keep
  serving. The token is cached and refreshed single-flight before
  `expires_at`; a `401` mid-call re-logs-in once and retries once.
- `Livemode()` returns `env == prod`. `WebhookBandMatches` for this adapter is
  the identity: an event's livemode **is** the configured environment's.

### 5.2 Customer and hosted payment (B3)

- `CreateCustomer`: `POST /api/v1/pa/customers/create` with `request_id`
  derived from `wallet:<id>:customer:v1` (§5.5), **`merchant_customer_id` =
  wallet id**, `email`, `metadata` for humans. Bound into
  `wallet_provider_customers (wallet_id, 'airwallex', customer_id)`.
- `CreateHostedPayment`: `POST /api/v1/pa/payment_intents/create` with
  `request_id` (derived from `deposit-checkout:<id>`), `amount` = decimal of
  `GrossMinor`, `currency`, **`merchant_order_id` = deposit id**, `customer_id`,
  `descriptor` = "Tokamak API credit" (≤ 32), `return_url` = the **tokenless**
  success callback exactly as Stripe's is today
  ([service.go:791](../../services/billing/internal/app/deposits/service.go)),
  `metadata` = `{tokamak_deposit_id, tokamak_billing_subject_id,
  tokamak_binding, tokamak_livemode, principal_minor, fee_minor}`. Returns
  `HostedPayment{PaymentIntentID, Launch:{IntentID, ClientSecret}}`. The deposit
  anchors on `provider_payment_id`. There is no session id.
- **The redirect leg.** Today the success callback authorises by the one-shot
  capability token **or** by the `session_id` Stripe substitutes into the URL,
  compared constant-time against the bound session
  ([deposits.go:310–325](../../services/billing/internal/http/deposits.go)).
  Airwallex appends the PaymentIntent id to `successUrl` on return **[doc]**;
  the callback gains the same fallback for it — the appended id compared
  constant-time against `provider_payment_id` for `provider = 'airwallex'`, under
  the same expiry bound. The persisted request stays token-free and the stored
  response keeps omitting the token ([service.go:511](../../services/billing/internal/app/deposits/service.go)),
  so nothing about capability persistence changes. The query-parameter **name**
  Airwallex uses is Q3.
- **Abandonment.** Airwallex intents do not expire on a TTL we set. The
  existing Elements abandonment path (`abandonStaleIntent`,
  [elements.go:353](../../services/billing/internal/app/deposits/elements.go))
  is generalised from "intent-anchored *kind*" to "intent-anchored *row*"
  (`Deposit.Anchor()`), so an abandoned hosted page reaches `CANCELLED` the way
  an expired Stripe session does.
- `ReadPayment(sessionID)` is **not supported** (no sessions);
  `Capabilities().HostedSessions = false`, and `ReadPaymentIntent` is the
  authoritative read for every Airwallex deposit. `ProviderPaymentFacts` from an
  intent: `Paid = status == SUCCEEDED && captured_amount == amount`,
  `AmountTotalMinor` from `captured_amount`, `ChargeID` =
  `latest_payment_attempt.id`, `CustomerID`, the metadata cross-check fields,
  `AmountRefundedMinor` from `latest_payment_attempt.refunded_amount`,
  `Disputed` from §5.7's **complete** listing (or a refusal if it cannot be
  completed), `CardBrand`/`CardLast4` from the attempt, `BalanceTransactionID`
  = the attempt's `acquirer_reference_number` once Q5 confirms that is the
  reconciliation handle finance wants (empty until then), `ReceiptURL` empty.

### 5.3 The webhook, the band and event classification

`POST /v1/billing/webhooks/airwallex`, mounted only with a secret. Order of
operations is the Stripe route's, unchanged: bounded raw read → HMAC over
`x-timestamp ‖ body` with a constant-time compare and a timestamp tolerance
window → **band** → store → 200.

What the band step can and cannot do here, stated plainly: with no livemode in
the payload, a demo-environment subscription pointed at a live deployment is
not detectable from the event alone. Three things still hold the line, and a
fourth restores the early refusal: the secret is per subscription (a live
deployment holds only its live secret, so a demo event does not verify); every
effect resolves the object through **our own** bound ids
(`provider_payment_id`, `provider_charge_id`), which a demo object cannot name;
every money effect re-reads the object through the live credential, which
returns nothing for a demo id; and the adapter writes `tokamak_livemode` into
every intent's metadata at creation, so a payment or refund event whose
`data.object` carries metadata disagreeing with the band is refused with the
same 400 the Stripe route uses **before** it is stored. Dispute events carry no
metadata of ours and rely on the first three. Q6 asks the owners to accept
this.

`Classify` maps event `name` to `EventClassification`. The rule for Airwallex
is MP-16: the intent survives a failed attempt, so no attempt-level event and
no `payment_failed` event may terminalise a deposit; they request a re-read.

| Airwallex event | Kind | Effect |
|---|---|---|
| `payment_intent.succeeded` | payment | `deposit:<id>:credit`, `PaidClaim = true`; the authoritative re-read decides, as today |
| `payment_intent.requires_customer_action`, `.pending`, `.pending_review` | payment | `StatusHint` `REQUIRES_ACTION` / `PROCESSING` — non-terminal, monotone-safe |
| `payment_intent.cancelled` | payment | `ReReadRequested`; the re-read maps intent `CANCELLED` → deposit `CANCELLED` |
| `payment_intent.payment_failed`, `payment_attempt.authorization_failed`, `.authentication_failed`, `.risk_declined`, `.failed_to_process`, `.expired`, `.cancelled` | payment | `ReReadRequested`, with the attempt's failure code carried for the log; **no `StatusHint`**. The re-read maps `REQUIRES_PAYMENT_METHOD` → `CHECKOUT_CREATED` (still payable) and `CANCELLED` → `CANCELLED` |
| `payment_attempt.received`, `.authorized`, `.capture_requested`, `.settled`, `.paid`, `.pending_authorization`, `.authentication_redirected` | — | `Actionable = false` (stored, no effect; the intent event carries the fact) |
| `refund.settled`, `.failed`, `.accepted`, `.received` | refund | `refund:<attempt>:external` with `RefundID`; the settlement enumerates the **attempt's** refunds (§5.6) |
| `payment_dispute.*` | dispute | `DisputeID`, status hint; the re-read decides (§5.7) |
| `payment_consent.verified` | payment_method / `attach` | consent id → attach card |
| `payment_consent.disabled`, `payment_method.detached` | payment_method / `detach` | detach |
| everything else | — | `Actionable = false` |

The drain gains one branch: `ReReadRequested` runs `Service.Reconcile(dep)` —
the same routine the sweep and the redirect leg use — and finishes the event
with `status_recorded`.

**Detach events name two different objects.** `payment_consent.disabled`
carries the consent id, which is exactly what `payment_methods` stores as the
chargeable handle, so it resolves directly. `payment_method.detached` /
`.disabled` carry an Airwallex *payment method* id (`mtd_…`), which we do not
store; the adapter's `Classify` marks the action `detach` with
`PaymentMethodID` set to the method id and `CustomerID` set from the payload,
and the handler resolves the affected consents with `GET
/api/v1/pa/payment_consents?customer_id=<id>&payment_method_id=<mtd id>`
**[doc]** after first resolving the customer to **our** wallet through
`wallet_provider_customers (provider, customer_id)` — a customer we do not hold
is an unattributed event, as today. Each resolved consent is then re-read
(`ReadPaymentMethod`) and marked detached only if the authoritative read says
`DISABLED`; the event's own claim is never enough. The deposit is located through `data.object.id`
(intent) or `data.object.payment_intent_id` (attempt, refund, dispute) against
`deposits.provider_payment_id` where `provider = 'airwallex'`; metadata is the
cross-check exactly as today.

### 5.4 Amounts (MP-9)

`airwallexgw/amount.go` is the only place decimals appear:

- **Out:** `minorToDecimal(minor int64, scale int) string` — integer division and
  formatting, no `float64`. The scale comes from an ISO 4217 exponent table in
  the adapter; a currency not in the table refuses at boot for the deployment's
  configured currency and at call time otherwise.
- **In:** decode every money field as `json.Number`, parse with `money.Parse`
  (exact-or-error), convert with `money.ToMinorExact` (refuses fractions of a
  minor unit). A provider answer that is not minor-aligned is a `verification
  refused`, never rounded.

### 5.5 Idempotency keys and recovery (MP-10)

Our persisted keys are `deposit-checkout:<uuid>` (53 chars),
`deposit-payment-intent:<uuid>` (59), `wallet:<uuid>:customer:v1` (55) and
`setup-intent:<uuid>:<32 hex>` (**82** — over Airwallex's 64,
[selfserve.go:268](../../services/billing/internal/domain/billing/selfserve.go)).
The adapter's `request_id` is `awx1-<first 56 hex of SHA-256(persisted key)>`
(61 chars), computed **from the persisted key only**, so a re-drive presents the
identical `request_id` for the identical body. The derived value is written back
onto the operation row (`provider_idempotency_key_sent`) so an operator can
search Airwallex by it.

Because Airwallex's retention is undocumented (Q1), automatic re-drive of an
ambiguous **money-moving** create is **off** for Airwallex; such a deposit
parks on the first ambiguous failure, and the operator's reconcile verb accepts
an intent id found at Airwallex, verified through the metadata binding exactly
as the Stripe candidate-session path does
([recover.go:157](../../services/billing/internal/app/deposits/recover.go)).
One difference from the session path: a candidate **intent** that verifies but
is *unpaid* is **bound** (stamped `provider_payment_id`, park cleared) rather
than refused, because binding is what lets the abandonment path cancel it and
lets a later payment on it be credited; the Stripe path refuses an unpaid
session because a session cannot be cancelled by us and expires on its own.

The two mutations that have **no** persisted operation today get one. Neither
moves money — a duplicate customer or a duplicate unverified consent is an
orphan object at the provider, not a charge — which is why their recovery rule
may retry where the deposit's may not:

| Mutation | Today | With this plan |
|---|---|---|
| Customer create | called inside `EnsureStripeCustomer`'s wallet lock, no operation row, no body persisted ([customers.go:119](../../services/billing/internal/infrastructure/ledger/customers.go)) | the bind writes `wallet_provider_customers` with `state = 'creating'`, the persisted request body, the derived key and `attempts = 0` **before** the call, and `state = 'bound'` with the id after it. An ambiguous result leaves `creating`; the next bind attempt first asks `GET /api/v1/pa/customers?merchant_customer_id=<wallet id>` **[doc]** and adopts a customer whose metadata carries our binding tag; finding none it re-presents the persisted body under the same key (`attempts + 1`). If Airwallex honours the key this is a replay; if it does not, the worst outcome is an orphan customer at Airwallex with no card and no charge, while `UNIQUE (wallet_id, provider)` keeps exactly one bound locally. After **3** attempts the row is parked (`state = 'parked'`), the purchase answers 503 for that provider, and the operator supplies the customer id through the ops surface. Stripe keeps behaving as now (its create is idempotent for 24h) through the same rows. |
| Consent / setup create | claim stores key and, later, the setup id; retry re-creates ([paymentmethods.go:89](../../services/billing/internal/app/deposits/paymentmethods.go)) | `setup_intent_operations` gains `provider_request` (persisted before the call), `provider_idempotency_key_sent` and `attempts`; an unbound claim on retry first lists the customer's consents (`GET /api/v1/pa/payment_consents?customer_id=`) and adopts one whose metadata carries our operation tag, else re-presents the persisted body under the same key. The worst outcome is an orphan unverified consent (nothing is chargeable until the customer verifies it in the browser). After **3** attempts the claim is **closed**, not parked: a setup operation is a browser interaction with a fresh `client_operation_key` each time, so there is nothing to recover — the request answers `409 setup.closed` telling the client to start a new one, a best-effort `disable` is sent for any consent the lookup did find, and the closed row stays for the audit trail. Email is part of the persisted body, as for deposits. |

### 5.6 Refunds (B4b) and external refunds (B4a)

- `RefundPayment`: `POST /api/v1/pa/refunds/create` with `request_id` derived
  from the order's key, **`payment_attempt_id` = the deposit's
  `provider_charge_id`** (never the intent, so a sibling attempt on the same
  intent can never be refunded by mistake), decimal `amount` **always
  explicit** (omitted means "everything remaining", the same trap as Stripe's),
  `reason` text, `metadata.tokamak_refund_order_id`. `RefundState` map:
  `SETTLED → succeeded`, `FAILED → failed`, `RECEIVED`/`ACCEPTED → pending`. A
  create that fails because nothing refundable remains is reported as
  `AlreadyRefunded` **only** after a re-read confirms `refunded_amount ==
  captured_amount` on the attempt; every other error is an error.
- `ReadCharge(attemptID)`: `GET /api/v1/pa/payment_attempts/{id}` for
  `captured_amount`, `refunded_amount`, `payment_intent_id`, `customer_id`; then
  `GET /api/v1/pa/refunds?payment_attempt_id=<id>` paged **until `has_more` is
  false**; `RefundsComplete = true` only then, and a paging failure returns an
  error rather than a partial list. Every refund in the list is checked to name
  this attempt before it is admitted (the membership rule at AGENTS.md's
  "a refund event's own id is checked against the charge we resolved" holds
  unchanged). The domain orders the list by `(created_at, id)` as today.
- `ReadRefund(refundID)`: `GET /api/v1/pa/refunds/{id}` — the refund carries
  both `payment_intent_id` and `payment_attempt_id` **[doc]**, so the thin-event
  problem Stripe has does not arise.

### 5.7 Disputes (B4a)

`ReadDispute(id)`: `GET /api/v1/pa/payment_disputes/{id}`. The mapping into the
existing `DisputeState` machine is decided by **stage × status** and has to
respect three facts about that machine: `WARNING` **is open and holds the
wallet** ([dispute.go:126, 263](../../services/billing/internal/domain/billing/dispute.go));
`FundsWithdrawn()` is true for `NEEDS_RESPONSE`, `UNDER_REVIEW`, `WON`, `LOST`
and false for `WARNING`, `WARNING_CLOSED`, `PREVENTED` ([dispute.go:154](../../services/billing/internal/domain/billing/dispute.go));
and the ranks are `WARNING(0) → WARNING_CLOSED(1) → {NEEDS_RESPONSE,
UNDER_REVIEW}(2) → {WON, LOST, PREVENTED}(3)` with no terminal-to-terminal
edge.

| Stage | Status | `DisputeState` | Money meaning asserted |
|---|---|---|---|
| `RFI` | `REQUIRES_RESPONSE`, `CHALLENGED`, `PENDING_*` | `WARNING` | inquiry; holds the wallet; no debit |
| `RFI` | `EXPIRED`, `REVERSED`, `WON`, `ACCEPTED` | `WARNING_CLOSED` | inquiry over; hold released; may escalate later (rank 1 → 2 is legal) |
| `PRE-CHARGEBACK` | `REQUIRES_RESPONSE`, `CHALLENGED` | `WARNING` | pre-chargeback notice; no debit has been asserted (Q2) |
| `PRE-CHARGEBACK` | `REVERSED`, `WON` | `WARNING_CLOSED` | closed in our favour, no debit |
| `PRE-CHARGEBACK` | `ACCEPTED`, `EXPIRED`, `LOST` | **not mapped — recorded refusal + page** | Airwallex settles an accepted pre-chargeback by returning the money, but whether that arrives as a `refund.*` object (then §5.6 owns the effect and the dispute is `WARNING_CLOSED`) or as a dispute debit (then this is `LOST`) is Q2. Until answered the drain files the event as `failed` with `Alert: page` and the wallet stays held by the `WARNING`. No automatic debit, no double accounting. |
| `CHARGEBACK`, `PRE-ARBITRATION`, `ARBITRATION` | `REQUIRES_RESPONSE` | `NEEDS_RESPONSE` | funds withdrawn (the machine's own reading of that state); debit applies |
| same | `CHALLENGED`, `PENDING_CLOSURE`, `PENDING_DECISION` | `UNDER_REVIEW` | as above; rank-2 swap is legal |
| same | `WON`, `REVERSED` | `WON` | funds reinstated; compensation due |
| same | `LOST`, `ACCEPTED`, `EXPIRED` | `LOST` | funds gone; reversal stands |
| any | unrecognised | refusal, as today | |

Two cases the table cannot decide from the dispute object alone:

- **An unknown dispute arriving already terminal** (first event we see is
  `payment_dispute.lost`) inserts at `LOST` directly, as Stripe's `closed` does
  today; no edge is skipped because there was no prior row.
- **`PREVENTED`** has no Airwallex analogue; the adapter never emits it.

`FundsWithdrawn` is **not** a field the adapter sets — it is derived from the
state ([dispute.go:154](../../services/billing/internal/domain/billing/dispute.go))
and the mapping above is what decides it. The mapping's one financial
assumption — that a chargeback-stage dispute has debited the merchant balance,
the way card networks debit acquirers — is Q2, and the pre-chargeback row that
depends on the *other* half of that answer is parked rather than guessed.

`ListChargeDisputes(attemptID)`: `GET /api/v1/pa/payment_disputes?payment_intent_id=<intent of the attempt>`
**[doc]**, paged by cursor until `page_after` is empty, filtered to
`payment_attempt_id == attemptID`; `DisputeListing.Complete` is true only when
paging finished, and an incomplete listing is an **error**, so `verify()`'s
`Disputed` check refuses rather than guesses. The adapter needs the intent id
for that call, which it reads from the attempt. **Budget:** `size=200`, at most
**5 pages** per call (a thousand disputes against one payment is not a number
that occurs; exceeding it is a refusal with `Alert: page`), and one
`context.WithTimeout` of 20 s around the whole call — the same shape the detach
path already uses (`providerDetachTimeout`,
[paymentmethods.go:215](../../services/billing/internal/app/deposits/paymentmethods.go)),
because the sweep today has no per-item provider bound and this plan adds one
for every adapter call it introduces.

**Discovery of a dispute whose opening webhook never arrived.** Today's dispute
sweep re-reads candidates from our own `deposit_disputes` table, and a
SUCCEEDED deposit is not in the ordinary nonterminal sweep
([depositstore.go:574](../../services/billing/internal/infrastructure/ledger/depositstore.go)),
so a dispute we never heard of has no row to re-read. AGENTS.md names this
failure mode as a review point. Airwallex's list API can answer it with a
**per-provider dispute discovery pass**, run under the existing full-sweep
lease, specified as follows:

- **Query.** A **closed window**: `GET /api/v1/pa/payment_disputes?from_updated_at=<watermark − overlap>&to_updated_at=<window_end>&size=200`,
  followed by `page=<page_after>` until `page_after` is empty or the pass's
  budget (**10 pages**) is spent; the whole pass runs under one 60 s timeout.
  `window_end = min(pass_start, watermark + window)`, where `pass_start` is our
  clock at the start of the pass, `overlap` is 24 h and `window` starts at
  7 days. **Progress is guaranteed by shrinking, not by paging further:** a
  pass that spends its budget before the window is complete advances nothing
  and **halves `window`** for the next pass (floor 1 h); a pass that completes
  a window advances the watermark to `window_end` and doubles `window` back
  toward 7 days. A window of 1 h that still exceeds ten pages of disputes
  against this deployment's payments is an incident, alerted as such, not a
  loop. The design assumes **nothing** about the order Airwallex returns items
  in: every item is processed through an idempotent settlement, so an item
  seen twice (inside the overlap, or on a re-run) is free.
- **What the pass can and cannot promise.** It closes the gap for a dispute
  whose webhook was lost **provided the list API returns every dispute in the
  window**. Cursor completeness is a property of the provider's API that no
  client-side overlap can repair, and it is **UNVERIFIED** for Airwallex
  (Q11) exactly as it is for Stripe's list endpoints today. The pass is
  therefore defence in depth behind the webhook, not a guarantee, and the
  activation runbook (§9, PR 7) requires the third, human backstop Airwallex
  already provides — its dispute e-mail notifications **[doc]** — to be routed
  to the billing operations channel before the default provider is switched.
- **Per item.** Attribute through `(provider, provider_payment_id)` from the
  dispute's `payment_intent_id`. A dispute already in `deposit_disputes` is
  re-read through the ordinary settlement (idempotent). A dispute **not** in our
  table is inserted through the same settlement path as a webhook would have
  taken. A dispute we cannot attribute (no such deposit) is *recorded*: a
  `payment_events` row with qualified id `airwallex:discovery:<dispute id>:<updated_at unix ms>`,
  `state = 'failed'`, reason `unattributable`, so it appears in the ops stuck
  list and is replayable — the same disposition B4a gives an unattributable
  withdrawal. A settlement error on an item is recorded while remaining items are processed;
  the watermark is not advanced, so the next pass re-lists and retries the window,
  and repeated failure surfaces through the watermark-age alert below.
- **Watermark.** `dispute_discovery_watermarks (provider PRIMARY KEY,
  updated_at, window_seconds, advanced_at)` is advanced to `window_end` **once,
  at the end of a pass that listed its whole window**, in its own transaction
  after the last item's settlement committed; `window_seconds` records the
  current window for the halving rule. A crash mid-pass leaves the watermark
  where it was and the next pass re-lists the same window, which is correct
  because every item is idempotent. First run starts from the provider's
  activation timestamp. A pass that exhausted its budget or hit a settlement
  error leaves the watermark unchanged and increments
  `tokamak_billing_dispute_discovery_truncated_total`; a watermark that lags
  `pass_start` by more than `2 × FullSweepInterval + 7 days` is what the stuck
  alert watches, because with the shrinking rule it means discovery could not
  complete even small windows.

`Capabilities().DisputeListingByTime = true` declares the pass; it is a
**precondition of activating Airwallex** in §9, and Stripe gains the same pass
in a follow-up if its list API is judged sufficient.

### 5.8 Saved cards and auto top-up (P2)

| Port verb | Airwallex |
|---|---|
| `CreateSetupIntent` | `POST /api/v1/pa/payment_consents/create` (`next_triggered_by: merchant`, `merchant_trigger_reason: unscheduled`, `request_id` derived, `metadata.tokamak_setup_operation`) → `SetupIntent{ID: consent id, ClientSecret: the **customer's** client secret}`. The browser verifies with the drop-in in `mode: 'recurring'`. |
| `ReadSetupIntent` | `GET /api/v1/pa/payment_consents/{id}` for status and card facts, **plus** `GET /api/v1/pa/customers/{id}/generate_client_secret` **[doc]** for a fresh 60-minute customer secret, so a replayed setup request (which today answers `ReadSetupIntent(...).ClientSecret` directly, [paymentmethods.go:78](../../services/billing/internal/app/deposits/paymentmethods.go)) hands the browser a usable credential. `SetupState`: `VERIFIED → succeeded`, `REQUIRES_*`/`PENDING → in progress`, `DISABLED`/`verification_failed → failed`; `PaymentMethodID` = **consent id** (the chargeable handle). |
| `ListPaymentMethods(customer)` | `GET /api/v1/pa/payment_consents?customer_id=` **without a status filter**, paged to completion; brand/last4/expiry from `payment_method.card`. Every consent is returned with `ProviderPaymentMethod.Usable` (new field): `VERIFIED → true`; `PAUSED`, `PENDING`, `REQUIRES_*` → **false, still present** (the card stays attached locally, a purchase or top-up naming it is refused with `card_unusable`, and the auto top-up job counts it as a decline); `DISABLED` → omitted from the list, which is what reconciliation reads as detached. Reconciliation therefore detaches only what the provider says is gone, never what is merely paused; whether a `PAUSED` consent can resume is Q10, and until answered the safe default above loses nothing. Stripe reports every card `Usable = true`. |
| `ReadPaymentMethod(id)` | retrieve the consent |
| `DetachPaymentMethod(id)` | `POST /api/v1/pa/payment_consents/{id}/disable` |
| `SetCustomerDefaultPaymentMethod` | **no-op**; `Capabilities().ProviderDefaultCard = false`. Tokamak's own `payment_methods.is_default` is already what the job reads ([autotopup.go:40](../../services/billing/internal/infrastructure/ledger/autotopup.go)). |
| `CreatePaymentIntent` | **create only** (MP-15): the intent is created unconfirmed and returned; the service first persists the confirm request body (including the created intent id) and its derived key in `purchase_operations.provider_confirm_request` / `provider_confirm_idempotency_key_sent` (§6), then stamps `provider_payment_id` (`AdvanceDeposit`, write-once), then calls `ConfirmPaymentIntent`. An anchor cannot be committed without a durable recovery request. Without a saved card the create alone returns the `client_secret` for the drop-in. **Recovery:** a deposit found bound to an intent that is still `REQUIRES_PAYMENT_METHOD` with a persisted confirm request is a *confirm of unknown outcome*; because Q1 is open it is **parked** (`park_reason = confirm_ambiguous`), never re-confirmed automatically, and the auto top-up job records it as an error rather than a decline (no failure counted against the policy). The operator's reconcile verb re-reads the intent: `SUCCEEDED` credits through the ordinary path, `REQUIRES_PAYMENT_METHOD` offers *cancel* (which the abandonment path also does after the checkout TTL), so no second payment is ever minted. |
| `ConfirmPaymentIntent` | `POST …/payment_intents/{id}/confirm` with `request_id` (derived from `deposit-payment-intent:<id>:confirm`), `payment_consent_id`, and `payment_method_options.card.triggered_by` = **`merchant`** when `OffSession` (the job; no customer present) or **`customer`** when the customer is present and picked a saved card (a `REQUIRES_CUSTOMER_ACTION` answer then reaches the browser as `requires_action` and the drop-in completes it). A `REQUIRES_CUSTOMER_ACTION` answer to a **merchant**-triggered confirm is a **decline** with code `authentication_required`, exactly as Stripe's off-session path is treated today. A declined confirm is a **result** (`Declined`, failure code from the attempt), never an error. |
| `SaveForFutureUse` | the confirm carries a `payment_consent` object (`next_triggered_by: merchant`, `merchant_trigger_reason: unscheduled`) so the card is saved during the payment; the exact shape and whether the consent id arrives on the intent or by `payment_consent.verified` is Q4. Until confirmed, `SaveForFutureUse` for Airwallex is refused at request validation with a clear message, and cards are saved through the setup path only. |

`payment_methods.provider_payment_method_id` stores the **consent id** for
Airwallex and the `pm_` id for Stripe; the column is what the job charges with
in both cases.

**Card reconciliation is per `(provider, customer)`.** Today the list verb
snapshots every known card of the subject, asks the one provider, and marks the
absent ones detached ([paymentmethods.go:118–131](../../services/billing/internal/app/deposits/paymentmethods.go)).
With two providers the snapshot is filtered to the provider being asked, each
configured provider that holds a customer for the wallet is asked in turn, and a
provider whose listing fails (or is `unavailable`) leaves **its** cards exactly
as they were while the other provider's listing still reconciles.

### 5.9 Capabilities the adapter declares

`ProviderCapabilities{HostedSessions:false, ServerMintedCheckoutURL:false,
ProviderReceiptURL:false, ProviderDefaultCard:false, LivemodeOnEvents:false,
FundsWithdrawnEvents:false, SettlementID:false (Q5), SeparateConfirm:true,
DisputeListingByTime:true, SaveCardDuringPayment:false (Q4)}`. Stripe declares
the inverse of each. Nothing in the service branches on `Name()`; it branches on
these.

## 6. Schema: migrations `000018`–`000021`, additive only

Constraints the runner imposes: every migration file runs in **one
transaction** ([migrate.go:6](../../services/billing/internal/infrastructure/database/migrate.go)),
so `CREATE INDEX CONCURRENTLY` is unavailable and every lock a statement takes
is **held until the end of its file**; and billing **always migrates on boot**
(R6), so during a rolling deploy the *new* replica runs the migrations while
*old* replicas are still executing the old SQL. Three consequences shape what
follows:

- **Additive only.** Nothing an old replica reads or writes is renamed, dropped
  or given a NOT NULL without a default, and every new invariant has a
  compatibility arm (a default, a trigger, or a disjunction) that makes an old
  replica's write legal.
- **Separate validation transactions.** `000018` adds catalog-only columns and
  checks. `000019` validates those checks, builds plain unique indexes (writers
  wait), backfills refund state, then replaces the refund CHECK `NOT VALID`.
  That final catalog change briefly blocks refund reads and writes until commit.
  `000020` adds customer/discovery state and replaces the audit CHECK `NOT VALID`.
  `000021` validates both replacements after the earlier exclusive locks have
  been released. Validating in the same file would retain those locks across
  the scans. Schedule a maintenance window using target-database measurements;
  the recorded proxy index timing is not the full deployment duration.
- **Bounded execution, not just bounded waiting.** `SET LOCAL lock_timeout = '5s'`
  bounds how long a statement *waits* for a lock. Each file also sets
  `SET LOCAL statement_timeout = '60s'` so no single scan can hold a lock
  indefinitely; a timeout fails the boot, the transaction rolls back, and the
  idempotent file reruns on the next boot. The tables involved are prepaid
  purchase rows, not usage rows: the dev database holds tens of rows and
  production has not activated billing (`ARCHITECT.md`), so the scans are
  sub-second today; the timeout is there for the deployment that has grown.

**`000018_provider_columns`** — catalog-only, `ACCESS EXCLUSIVE` held for
milliseconds:

1. `provider TEXT NOT NULL DEFAULT 'stripe'` on `deposits`,
   `purchase_operations`, `payment_methods`, `setup_intent_operations`,
   `deposit_disputes`, `refund_orders`, `external_refund_settlements`. A
   constant default is a catalog change in Postgres ≥ 11 (no rewrite). The
   `CHECK (provider IN ('stripe','airwallex'))` is added `NOT VALID` here and
   validated in `000019` (validation takes only `SHARE UPDATE EXCLUSIVE`). The
   default **stays** until the contract release: an old replica inserting
   without the column gets `stripe`, which is correct for it.
2. `refund_state TEXT` on `refund_orders` **only**, with its domain CHECK
   (`refund_state IN ('pending','succeeded','failed','canceled')`) added `NOT
   VALID` here and validated in `000019`, so this file scans nothing under
   `ACCESS EXCLUSIVE` — `external_refund_settlements` records a
   settlement that already happened and has no status column
   (000010:39–52);
   it needs `provider` (item 1) and nothing else.
3. `provider_request JSONB`, `provider_idempotency_key_sent TEXT`, `attempts INT
   NOT NULL DEFAULT 0` on `setup_intent_operations`;
   `provider_idempotency_key_sent TEXT`, `provider_confirm_request JSONB`,
   `provider_confirm_idempotency_key_sent TEXT` on `purchase_operations`;
   `provider_idempotency_key_sent TEXT` on `refund_orders` (§5.5, §5.8).

**`000019_provider_indexes_and_state`** — the scans:

4. `VALIDATE CONSTRAINT` for the seven `provider` CHECKs and the `refund_state`
   domain CHECK.
5. Composite unique indexes **beside** the existing global ones: `(provider,
   stripe_checkout_session_id)`, `(provider, stripe_payment_intent_id)`,
   `(provider, stripe_charge_id)`, `(provider, stripe_balance_transaction_id)`
   on `deposits`; `(provider, stripe_payment_method_id)` on `payment_methods`;
   `(provider, provider_refund_id)` on `refund_orders`. Plain `CREATE UNIQUE
   INDEX IF NOT EXISTS`, one scan each under `SHARE`. The **global** uniques
   remain until the contract release; their effect meanwhile is fail-closed — an
   Airwallex id that happened to equal a Stripe id would be refused at insert as
   a duplicate, never attributed to the other provider's row, because every
   lookup is `(provider, id)` from PR 3 onward.
6. `UPDATE refund_orders SET refund_state = lower(btrim(provider_refund_status))
   WHERE refund_state IS NULL AND lower(btrim(provider_refund_status)) IN
   ('pending','succeeded','failed','canceled')` — a backfill of the four Stripe
   words; `'cancelled'` is normalised to `'canceled'`. Rows with no provider
   status stay NULL, which is correct: they never reached the provider.
7. A `BEFORE INSERT OR UPDATE` trigger on `refund_orders`,
   `refund_orders_derive_state`, the compatibility arm for an **old replica**
   that writes only the raw word. It is scoped to **`NEW.provider = 'stripe'`**
   — an old replica knows no other provider and every row it writes carries
   the default — so an Airwallex row's adapter-supplied mapped state is never
   touched, including an update that changes the raw word without changing the
   mapped one (`RECEIVED → ACCEPTED`, both `pending`). Within that scope it
   fires when the caller did **not** set the mapped column itself — on INSERT
   with `NEW.refund_state IS NULL`, and on UPDATE when `NEW.refund_state IS NOT
   DISTINCT FROM OLD.refund_state` **and** `NEW.provider_refund_status IS
   DISTINCT FROM OLD.provider_refund_status` — and then sets `NEW.refund_state`
   to the mapping of the new raw word if it is one of the four Stripe words
   (`cancelled` normalised to `canceled`), or to NULL if it is not recognised.
   A new replica writing a Stripe row writes both columns; when the mapped
   value changes the trigger sees a distinct `refund_state` and does nothing,
   and when it does not change (`pending → pending` on a Stripe raw-word
   change, which Stripe's `pending` vocabulary does not produce) the derived
   value equals the written one. That covers every old-replica write path:
   `BindProviderRefund`'s `provider_refund_status = $3`
   ([refunds.go:442–448](../../services/billing/internal/infrastructure/ledger/refunds.go))
   moves a `pending` row to `succeeded`; `SettleRefund`'s `coalesce(nullif($5,''),
   provider_refund_status)` ([refundsettle.go:188–197](../../services/billing/internal/infrastructure/ledger/refundsettle.go))
   either changes the raw word (derived) or leaves it (mapped state already
   derived by the earlier write).
8. The 000009 CHECK `refund_orders_succeeded_status` is replaced by
   `state <> 'SUCCEEDED' OR coalesce(refund_state, '') = 'succeeded'`. The
   `coalesce` is what makes it strict — a bare `refund_state = 'succeeded'`
   evaluates to NULL on a NULL column and a CHECK **passes** on NULL, which
   would have admitted exactly the row the old CHECK refused. With it, a
   `SUCCEEDED` row whose raw word was not recognised (so the trigger left NULL)
   is refused as before, and an Airwallex `SETTLED` passes only because the
   adapter mapped it.

The refund CHECK is added `NOT VALID`, enforcing new writes immediately.
Its historical scan is deferred until `000021` in a separate transaction.

**`000020_provider_customers_and_discovery`** — new tables and trigger clauses:

9. **`wallet_provider_customers`** `(wallet_id UUID REFERENCES wallets, provider
   TEXT NOT NULL, provider_customer_id TEXT, state TEXT NOT NULL CHECK (state IN
   ('creating','bound','parked')), provider_request JSONB,
   provider_idempotency_key TEXT, provider_idempotency_key_sent TEXT, attempts
   INT NOT NULL DEFAULT 0, created_at, bound_at, UNIQUE (wallet_id, provider),
   UNIQUE (provider, provider_customer_id))` with a write-once trigger on the
   id. Backfilled from `wallets.stripe_customer_id` as `bound`.
   **Compatibility in both directions during the expand release.** Both
   replicas take the wallet's transaction advisory lock before binding (the old one in
   `EnsureStripeCustomer`, [customers.go:53–139](../../services/billing/internal/infrastructure/ledger/customers.go);
   the new one in its successor), so the two representations are only ever
   written under the same serialisation. A **sync trigger** on `wallets`
   (`BEFORE UPDATE OF stripe_customer_id`, when the new value is not NULL)
   reconciles them by case against the `(wallet_id, 'stripe')` row of the new
   table: **absent** → insert it as `bound` with the id; **present and
   unbound** (`creating`/`parked`, `provider_customer_id IS NULL` — a new
   replica crashed after persisting the operation) → `UPDATE … SET
   provider_customer_id = NEW.stripe_customer_id, state = 'bound', bound_at =
   now()`, completing the operation with the old replica's result; **present
   and bound to the same id** → no-op; **present and bound to a different id**
   → `RAISE EXCEPTION`, refusing the old replica's write, because two customers
   for one wallet is the duplicate the UNIQUE exists to prevent — the old
   replica's request fails and its retry reads the mirrored id (next bullet).
   In the other direction a **new** replica binding a *Stripe* customer writes
   **both** `wallet_provider_customers` and `wallets.stripe_customer_id` (the
   trigger sees equal ids and no-ops), and before creating it reads
   `wallets.stripe_customer_id` as well as the new table, so a customer an old
   replica bound is adopted, never duplicated. `wallets.stripe_customer_id`,
   the trigger and the dual write go in the contract release.
10. **`dispute_discovery_watermarks`** `(provider TEXT PRIMARY KEY, updated_at
    TIMESTAMPTZ NOT NULL, window_seconds INT NOT NULL, advanced_at TIMESTAMPTZ)`
    (§5.7).
11. **Guard triggers extended, not rewritten**: each write-once guard gains one
    clause freezing `provider` after insert. The full list, so none is missed:
    the deposit guard (last defined in 000011, 000011:112–141);
    the purchase-operation guard (000006:65–69);
    the payment-method guard and the setup-operation guard (000012:74, 129);
    the dispute guard (000007:346);
    the refund-order guard (000008:281–293).
    Column names inside the trigger bodies are unchanged because no column is
    renamed. The `provider_confirm_request` and `provider_request` columns are
    added to the purchase-operation and setup-operation guards as write-once.

**No renames.** The `stripe_*` column names stay physical for now. The Go store
maps them to provider-neutral Go names in its column constants
(`depositColumns`, `paymentMethodColumns`, `walletColumnTemplate`), and a header
comment in each table's migration records the intended new name. The physical
rename, the removal of the `provider` defaults, the drop of the global uniques,
of `wallets.stripe_customer_id`, of the sync trigger and of the dual write, and
the removal of the `refund_orders_derive_state` trigger are **one contract
migration** in a later release, executed with billing at a single replica (the
deployment's strategy set to `Recreate` for that release), and are **not** on
Airwallex's activation path.

**`000021_validate_provider_checks`** validates `refund_orders_succeeded_status`
and `billing_ops_audit_action_check` under `SHARE UPDATE EXCLUSIVE` in a transaction
that holds no earlier catalog locks. Its down file is a no-op: the preceding
migrations restore the old definitions.

Down migrations: each schema-changing file drops what it added and `000019` restores the 000009
CHECK. Written for the drill in `tokamak-dev.yml`; as always, production never
relies on them.

Keys under MP-3 need **no schema change**: a qualified key is a string in a
column that already exists, and every Stripe row's key is unchanged.

## 7. HTTP contract changes

- `GET /v1/billing/config` → adds `default_provider` and `providers: {stripe:
  {publishable_key}, airwallex: {env}}`. The existing top-level `card_entry`,
  `publishable_key`, `currency`, `receipt_mode` **keep their current values and
  vocabulary** (`receipt_mode` answers `stripe`, never `provider`, until the
  contract release), so an old web build's `parseConfig` keeps passing. While
  `default_provider = stripe` the old client's behaviour is unchanged; switching
  the default to `airwallex` is gated on the new web build being deployed (§9),
  because an old client would otherwise refuse the config or build a Stripe
  Elements form against an Airwallex intent.
- `POST /v1/billing/deposits` response → adds `provider` and, for a hosted
  Airwallex purchase, `hosted_launch: {intent_id, client_secret}` while
  `checkout_url` is empty. `client_secret`, `payment_intent_id` and
  `requires_action` keep their meaning. A **replayed** purchase returns the
  stored response enriched with `provider` from the deposit row
  ([service.go:704](../../services/billing/internal/app/deposits/service.go)),
  since stored responses predate the field.
- Deposit, payment-method and ops DTOs → add `provider`; `stripe_payment_method_id`
  and `stripe_charge_id` stay and are duplicated as `provider_payment_method_id`
  / `provider_charge_id`; the `stripe_*` keys are removed in the contract release.
- Gateway: `gatewayRoutePolicies` gains **one** entry — `{Method: POST,
  ExactPath: "/v1/billing/webhooks/airwallex", Public: true, Service:
  ServiceBilling}` — beside the Stripe one, with the same justification comment.
  No prefix rule: a prefix would make every future path under it public.
- `POST /internal/v1/ops/deposits/:id/reconcile` → accepts
  `provider_payment_id` beside `checkout_session_id` for the operator-found
  candidate; the binding verification is the same.
- `POST /internal/v1/ops/inbox/:providerEventId/replay` → the path value is the
  **qualified key** (`airwallex:<id>`, or the bare id for Stripe), which is what
  the ops listing shows.
- Metrics gain a `provider` label on `tokamak_billing_deposits_credited_total`,
  `..._inbox_events_total`, `..._payment_verification_refused_total`,
  `..._refunds_total`, `..._disputes_total` and the parked/nonterminal gauges.

## 8. The web app and the admin console

- `src/lib/stripe-adapter.ts` becomes `src/lib/payment-adapter.ts`: the
  interface is renamed `PaymentAdapter`, gains `kind: "stripe" | "airwallex" |
  "stub"` and `launchHosted(launch, returnUrls)`; `CardFormProps` gains
  `provider`, `intentId`, `currency` and `mode: "payment" | "setup"` (the
  Airwallex drop-in needs the first three at mount; Stripe ignores them);
  `intentIdFromClientSecret` moves into the Stripe adapter (Airwallex client
  secrets are opaque). The adapter for a purchase is chosen from the **deposit
  response's** `provider`; the adapter for a card setup from the setup
  response's; the config's `providers` map supplies each adapter's client
  configuration. The `stub` remains build-time and dev-only exactly as now.
- New `payment-adapter-airwallex.tsx`: `@airwallex/components-sdk`
  (`init({env, enabledElements:['payments']})`, pinned to an exact version);
  `CardForm` mounts `createElement('dropIn', {intent_id, client_secret,
  currency, mode})`; `confirmPayment` resolves on the element's `success` event
  and navigates to `?deposit=<id>` as today; `confirmSetup` mounts the drop-in
  in `mode: 'recurring'` with the customer's client secret and resolves the
  consent id from `success.consent.id`; `handleNextAction(input:
  NextActionInput)` — the seam's signature changes from a bare client secret to
  `{provider, clientSecret, intentId, currency}`, all four of which the deposit
  response already carries or gains in §7 — re-mounts the drop-in for a
  `requires_action` answer and resolves on its `success` event; `launchHosted` calls
  `payments.redirectToCheckout({intent_id, client_secret, currency,
  successUrl, cancelUrl})`. The SDK's event payload shapes are pinned and
  verified in the adapter's unit tests against recorded fixtures.
- `DEFAULT_CHECKOUT_ORIGINS` becomes per provider; the Airwallex hosted-page
  origins are Q3. `deposit-form.tsx` branches on `hosted_launch` /
  `checkout_url` / `client_secret`, and a purchase that names a saved card sends
  it exactly as today — the **service** decides the provider (MP-5) and the
  form reads it back. `receiptLink`'s `source` becomes `"provider"`;
  `cardBrandName` learns Airwallex's brand codes (Q8).
- `package.json` adds `@airwallex/components-sdk`; the two Stripe packages stay.
- Admin console: "Stripe customer" → "Provider customer" with the provider
  shown; the payment-events page shows `provider` and the qualified key; the
  four Stripe-specific copy strings become provider-neutral;
  `billing-admin-service.ts` reads the new keys and tolerates the old.

## 9. Delivery

| Order | PR | Contents | Migration | Depends on |
|---|---|---|---|---|
| 1 | this plan (docs) | `docs/plans/multi-provider-billing.md`; ADR-0004 *Payment provider port and provider identity* stating MP-1…MP-16 normatively | — | — |
| 2 | **domain decoupling** | `EventClassification`/`EventKind`/`PaymentMethodAction`/`WebhookEnvelope`/`ProviderEvent`/`ProviderKey` in the domain; `VerifyWebhook`/`Classify`/`Name`/`Capabilities`/`IdempotencyPolicy`/`ConfirmPaymentIntent` on the port; mapped enums (MP-7) in Go; `Deposit.Anchor()`; Go-side renames; `ProviderRegistry` with Stripe as its sole member; app/deposits imports no adapter; drain's `ReReadRequested` branch; per-`(provider, customer)` card reconciliation; `go.mod` direct dep; `depguard` fence | — | 1 |
| 3 | **schema** | migrations `000018`–`000021` (§6); store reads/writes `provider`, `(provider, id)` lookups, `refund_state`, `wallet_provider_customers` with the dual write, persisted customer/setup/confirm requests; DTO additions | `000018`, `000019`, `000020`, `000021` | 2 |
| 4 | **airwallexgw** | the adapter (§5), config, boot checks and availability state, webhook route, gateway route policy, `env.md` and `billing.md §2.7` per provider; dispute discovery pass | — | 3 |
| 5 | **fakeairwallex + e2e** | `scripts/dev/fakeairwallex` (login, customers, intents, confirm, consents, refunds, attempts, disputes, signed webhooks, pay page, control endpoints); `compose.billing-dev.yml` service; `tests/e2e/billing` matrix runs both providers; `tokamak-dev.yml` job | — | 4 |
| 6 | **web + admin** | §8 | — | 4 (API), 5 (e2e) |
| 7 | **activation** | `billing-activation-runbook.md` for Airwallex, including routing Airwallex's dispute e-mail notifications to the billing operations channel; set `TOKAMAK_BILLING_DEFAULT_PAYMENT_PROVIDER=airwallex` on dev **only after** 6 is deployed; ARCHITECT.md / INDEX.md wording | — | 6, and §10 Q1–Q2 answered |
| 8 | **contract** (later release) | physical `stripe_* → provider_*` renames, drop `provider` defaults, drop global uniques, drop `wallets.stripe_customer_id`, the sync trigger, the dual write and the `refund_orders_derive_state` trigger, remove deprecated DTO keys and the `stripe` receipt-mode alias | `0000NN` | one release after 3; billing at a single replica |

`000018`–`000021` are the only migrations before activation and ship in one PR
so no other migration can land between them. Repository policy is ascending,
unique numbering (AGENTS.md R6). Billing's own runner is more forgiving than
core's: it applies every file whose **name** is not yet in
`schema_migrations`, in name order, with no highest-applied pointer
([migrate.go:224–262](../../services/billing/internal/infrastructure/database/migrate.go)),
so a lower-numbered file merged later would still run — but it would run
*after* the higher one on an existing database and *before* it on a fresh one,
which is exactly the ordering hazard the policy exists to prevent, so the
policy is followed regardless. PR 2 is a pure refactor and is where most of the review
time goes: it changes every call site the table in §2.2 lists and none of the
money behaviour, so its test diff should be renames and the new drain branch.

**Reading C (customer-chosen provider)**, if wanted later, adds a `provider`
field to the purchase request validated against the registry, a selection UI,
and a per-provider fee schedule — a fee-schedule change that D4's finance
ratification would have to cover. Nothing in 1–8 has to change for it.

### Size

| Piece | Rough size |
|---|---|
| PR 2 refactor | ~130 call sites across app/http/ledger/domain; test diff is renames plus the re-read branch |
| `000018`–`000021` | ~350 lines SQL incl. trigger clauses, the state-derivation trigger and the customer sync trigger |
| `airwallexgw` | ~1.8k lines Go + ~800 lines tests over `httptest` |
| `fakeairwallex` | ~2k lines (fakestripe is 3.1k; Airwallex has fewer object types) |
| web adapter + form changes | ~700 lines TS/TSX |
| admin console | ~80 lines |

## 10. Blocker questions (to Airwallex or to the owners)

Each is scoped so a decision on it changes one paragraph above, not the design.
Questions answered from the API reference on 2026-09-05 (refund list filters,
dispute list filters, customer lookup by merchant id, attempt retrieval) have
been folded into §4 and removed.

1. **`request_id` retention and mismatch.** How long does Airwallex honour a
   `request_id`, and what does it answer when the same id is presented with a
   different body? Until known: no automatic re-drive for Airwallex (MP-10).
2. **Dispute money timing.** At which stage does Airwallex debit the merchant
   balance for a dispute, and is an accepted or expired `PRE-CHARGEBACK`
   settled as a refund object (so it reaches us through `refund.*`) or as a
   dispute debit? §5.7 parks that row until answered and asserts a debit only
   from `CHARGEBACK` onward.
3. **Hosted page: return parameter and origins.** The name of the query
   parameter the hosted page appends to `successUrl` (§5.2's callback fallback
   reads it), and the hosted-page origins for demo and prod (the web app's
   redirect allow-list).
4. **Consent semantics on confirm.** The exact `payment_consent` object shape
   for saving a card during a payment, whether the consent id is returned on
   the intent or only by `payment_consent.verified`, and the `next_action`
   shape for a customer-triggered saved-card confirm that needs authentication.
   Until answered `SaveForFutureUse` is refused for Airwallex and saved-card
   purchases with the customer present go through the drop-in.
5. **Settlement identity.** Confirm that the attempt's
   `acquirer_reference_number` is the handle finance reconciles against, or name
   the settlement-report field that is; `provider_settlement_id` stays empty for
   Airwallex until then.
6. **Accept the band guard** described in §5.3 for Airwallex: per-subscription
   secret, own-id attribution, live-credential re-read, and the
   `tokamak_livemode` metadata check on payment and refund events, with dispute
   events relying on the first three.
7. **Sandbox in CI.** Is an Airwallex demo account with the dispute-simulation
   APIs available to CI, so PR 5's e2e can run against the real sandbox nightly
   in addition to `fakeairwallex`?
8. **Card brand vocabulary and receipts.** Confirm the brand strings the consent
   returns, and confirm there is no hosted receipt so MP-14's Tokamak fallback
   is the receipt for every Airwallex deposit.
9. **Descriptor.** "Tokamak API credit" fits Airwallex's 32-character limit;
   confirm the statement descriptor wording finance wants.
10. **Paused consents.** Can a `PAUSED` PaymentConsent return to `VERIFIED`,
    and what pauses one? §5.8 keeps a paused card attached and unusable rather
    than detaching it; if a pause is permanent the answer turns it into a
    detach, and nothing is lost either way.
11. **Dispute list semantics.** Are `from_updated_at` / `to_updated_at`
    inclusive, is `updated_at` monotone for a dispute, is the cursor stable
    while disputes change underneath it, and — the one that matters — does a
    complete cursor walk return **every** dispute in the window? §5.7's
    discovery pass uses a closed, shrinking window with a 24 h overlap and
    idempotent processing so that the first three answers change only cost;
    the fourth is the promise the pass cannot make on its own, which is why
    §5.7 names the e-mail backstop and the runbook requires it.

## 11. Non-goals

- No per-purchase or per-organization provider choice (reading C).
- No change to fee schedules, the ledger equations, grants, debt,
  authorizations or the admission protocol. Only *who we ask about the provider
  object* and *how its id is keyed* change.
- No Airwallex payouts, issuing, FX or billing products; only Payment
  Acceptance.
- No removal of Stripe.
