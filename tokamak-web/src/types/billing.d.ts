// Billing Types
//
// The gateway-facing money surface: the wallet read (plan §5 row B2), the
// deposit flow (B3) and the refusal envelope core writes when it will not admit
// a request (C1).
//
// EVERY AMOUNT IS A DECIMAL STRING, never a number. The backend stores money as
// `numeric(24,12)` and renders it as a string for exactly one reason: a JSON
// number is an IEEE-754 double in every mainstream parser, so `12.500000000001`
// survives the encoder and not the decoder. Nothing in this file may be typed
// `number` unless it is a count, a version or a minor-unit integer.

// ── GET /v1/billing/credits ─────────────────────────────────────────────────

interface BillingCredits {
  // The plan §4.6 field list. `available` is COMPUTED on read
  // (available = max(0, ledger_balance - reserved)) and has no column — a
  // stored copy would be two writers on one number.
  ledger_balance: string;
  available: string;
  reserved: string;
  outstanding_debt: string;
  purchased_principal: string;
  lifetime_settled_spend: string;
  version: number;
  as_of: string;

  // Not in the parity list, but the two facts a caller needs to interpret a
  // zero `available`: "you have no credit" and "your wallet is frozen" are
  // different answers with different remedies.
  activation_state?: string;
  frozen?: boolean;
  // B4a: why, and since when. A frozen wallet keeps its balance visible and
  // still accepts deposits (plan §4.7), which only makes sense if the customer
  // can be told the reason.
  frozen_at?: string;
  frozen_reason?: string;

  // D2: the unit every amount above is denominated in.
  //
  // It used to be absent, and its absence was the whole of stack note 7: the
  // figures are all in the deployment's single configured currency IMPLICITLY,
  // so this app had to take the unit from its own build-time configuration. A
  // build made for one currency pointed at a deployment selling in another
  // rendered the right digits under the wrong symbol — not a rendering bug but
  // a false statement about money.
  //
  // It is OPTIONAL here rather than required because a gateway that predates
  // D2 will not send it, and this app has to keep working against one. What it
  // must not do is invent a substitute; see `formatAmount`.
  currency?: string;
  // The ACTIVE fee schedule's bounds, ABSENT when no schedule covers this
  // deployment's currency.
  //
  // Absent means "this deployment cannot sell credit right now", which is a
  // different thing from a balance being unreadable — the service omits it
  // rather than failing the balance read, so a purchasing outage does not
  // become a billing-page outage. A client that cannot quote must REFUSE to
  // quote; validating an amount against numbers this build carries would admit
  // exactly the purchases the service will then reject.
  purchase?: BillingPurchaseBounds;
}

/**
 * BillingPurchaseBounds is the fee schedule as the purchase form needs it: what
 * may be bought, and what it will cost on top.
 *
 * THE RATE IS A RATIONAL, not a decimal. 5.5% is carried as 55000/1000000
 * because neither a float nor basis points can express every rate finance might
 * ratify, and the service deliberately does not render it to a string on the way
 * out. A client reconstructs the percentage exactly from the two integers;
 * round-tripping it through a decimal would put the lossiness back in at the
 * last possible step, in the UI, where nobody would look for it.
 */
interface BillingPurchaseBounds {
  fee_schedule_id: string;
  fee_schedule_version: number;
  currency: string;
  // Decimal strings in MAJOR units, like every other amount on this surface.
  min_amount: string;
  max_amount: string;
  min_fee: string;
  // The same three figures as minor-unit integers.
  //
  // TYPED AS NUMBERS AND USED BY NOTHING, which is the honest state of them: the
  // wire type is int64, and a schedule whose maximum exceeds 2^53 minor units
  // would lose digits crossing into JavaScript exactly as an amount would. The
  // decimal strings above are the ones this app validates and compares against,
  // and they are exact. If a future caller needs the integers — reconciling
  // against a provider receipt, say — it must read them off the string rather
  // than trust these, or carry them as BigInt.
  min_amount_minor: number;
  max_amount_minor: number;
  min_fee_minor: number;
  minor_unit_scale: number;
  fee_rate_numerator: number;
  fee_rate_denominator: number;
  // "half_up" | "ceil" | "floor". Published so a client can REPRODUCE
  // max(round(C * num/den, mode), min_fee) rather than approximate it.
  rounding_mode: string;
  collects_tax: boolean;
}

// ── POST /v1/billing/deposits ───────────────────────────────────────────────

interface BillingDepositRequest {
  reviewed_quote_id?: string;
  // REQUIRED. Without it a retried request is indistinguishable from a second
  // purchase, so the backend refuses the call rather than guessing.
  client_operation_key: string;
  amount: string;
  currency: string;
  // D2 card entry. `mode` names WHICH leg the client intends to pay through;
  // absent means whatever the deployment's `card_entry` says. In `elements`
  // mode a saved card travels as `payment_method_id` and the service confirms
  // server-side; a new card is confirmed in the browser against the returned
  // `client_secret`, and `save_payment_method` asks the service to attach it to
  // the customer for later purchases and auto top-up.
  mode?: BillingCardEntry;
  payment_method_id?: string;
  save_payment_method?: boolean;
}

/**
 * BillingCardEntry is how a deployment takes a card: Stripe's hosted Checkout
 * page (a top-level navigation away and back) or the Payment Element embedded
 * in this app. It comes off `GET /v1/billing/config`, never off this build.
 */
type BillingCardEntry = "elements" | "checkout";

/**
 * BillingReceiptMode says whose receipt the purchase history links to.
 * `provider` is the current spelling; `stripe` is the alias the service still
 * answers with until the contract release (multi-provider plan §7).
 */
type BillingReceiptMode = "provider" | "stripe" | "tokamak" | "both";

/** BillingPaymentProvider is the service's `provider` vocabulary (MP-2). */
type BillingPaymentProvider = "stripe" | "airwallex";

/** BillingDepositKind is which leg created a purchase. */
type BillingDepositKind = "checkout" | "elements" | "auto_topup";

// ── GET /v1/billing/config ──────────────────────────────────────────────────

/**
 * BillingConfig is the deployment's card-entry configuration.
 *
 * It is DEPLOYMENT-WIDE rather than per organization — the same publishable
 * key and the same entry mode serve every tenant — which is why the store keeps
 * it outside the organization-keyed slices. The publishable key is exactly
 * that: publishable. It is not a credential and it is fine in a bundle; it is
 * read at runtime anyway so a key rotation is not a web release.
 */
interface BillingConfig {
  card_entry: BillingCardEntry;
  // The historical Stripe field, kept beside `providers.stripe.publishable_key`
  // until the contract release. Empty when Stripe is not configured.
  publishable_key: string;
  currency: string;
  receipt_mode: BillingReceiptMode;
  // Multi-provider (MP-5, MP-11): where NEW purchases and card setups go, and
  // each configured provider's CLIENT configuration — Stripe's publishable key,
  // Airwallex's environment. Nothing in the map is secret. The browser picks the
  // adapter for a purchase from the deposit RESPONSE's provider and reads that
  // adapter's configuration here.
  default_provider: BillingPaymentProvider | "";
  providers: Record<string, Record<string, unknown>>;
  // Derived by the client, not a wire field. False when the service published
  // an EMPTY providers map: no payment credential is configured, and billing
  // then mounts no purchase surface (GET /v1/billing/deposits answers 404).
  // Absent when the service predates the map and so cannot say.
  takes_payments?: boolean;
}

// ── Payment methods: /v1/billing/payment-methods ────────────────────────────

interface BillingPaymentMethod {
  // The billing service's own id, which every write below is keyed on.
  payment_method_id: string;
  // The provider the card lives at, and its chargeable handle there (Stripe's
  // `pm_…`, Airwallex's consent `cst_…`). The adapter hands the handle back
  // after a setup confirms, and it is how the cards screen recognises the row
  // it is waiting for. `stripe_payment_method_id` is the historical alias.
  provider: BillingPaymentProvider;
  provider_payment_method_id: string;
  stripe_payment_method_id: string;
  brand: string;
  last4: string;
  exp_month: number;
  exp_year: number;
  is_default: boolean;
  attached_at: string;
}

interface BillingPaymentMethodList {
  payment_methods: BillingPaymentMethod[];
}

/** POST /v1/billing/payment-methods/setup-intents */
interface BillingSetupIntentRequest {
  // Minted by the caller, like a purchase's. A retried "Add a card" must not
  // leave two setup intents open for one click.
  client_operation_key: string;
}

interface BillingSetupIntentCreated {
  setup_intent_id: string;
  client_secret: string;
  // The adapter the browser has to drive for this setup (MP-11), and — for a
  // provider whose drop-in mounts against the CUSTOMER — that customer's id.
  provider: BillingPaymentProvider;
  customer_id?: string;
}

// ── Auto top-up: /v1/billing/auto-topup ─────────────────────────────────────

interface BillingAutoTopup {
  enabled: boolean;
  // Decimal strings in major units, like every other amount on this surface.
  // `threshold` is the balance at or below which a top-up fires; `amount` is
  // the PRINCIPAL bought — the card is charged the gross, fee included.
  threshold: string;
  amount: string;
  // Consecutive failed attempts. The service disables auto top-up after
  // enough of them and says why in `disabled_reason`.
  failures: number;
  disabled_reason?: string;
  last_attempt_at?: string;
  last_deposit_id?: string;
  // The card the next attempt will charge, or absent when there is none —
  // which is the one condition under which enabling is refused with a 422.
  default_payment_method?: Pick<BillingPaymentMethod, "brand" | "last4"> & {
    payment_method_id?: string;
  };
}

interface BillingAutoTopupUpdate {
  enabled: boolean;
  threshold: string;
  amount: string;
}

interface BillingQuoteReview {
  quote: BillingQuote;
  review_id: string;
  deposit_id?: string;
  replayed: boolean;
}

interface BillingQuote {
  fee_schedule_id: string;
  currency: string;
  principal: string;
  fee: string;
  tax: string;
  gross: string;
  // The minor-unit integers are what the provider actually charged. They travel
  // beside the decimal strings because a customer reconciling against a Stripe
  // receipt needs the integer rather than a decimal they have to re-round.
  principal_minor: number;
  fee_minor: number;
  tax_minor: number;
  gross_minor: number;
  quoted_at?: string;
}

interface BillingDepositCreated {
  deposit_id: string;
  status: string;
  // The provider that minted this purchase's objects (MP-2); the browser drives
  // THAT provider's adapter, never the deployment's default.
  provider: BillingPaymentProvider;
  checkout_url: string;
  // A hosted purchase on a provider that mints no URL: the browser launches the
  // hosted page itself from the intent id and client secret. `checkout_url` is
  // empty when this is set.
  hosted_launch?: { url?: string; intent_id?: string; client_secret?: string };
  checkout_session_id: string;
  quote: BillingQuote;
  // True when the client operation key matched an existing purchase. The
  // distinction is the whole reason the key is mandatory: it is how a caller
  // tells "my retry was absorbed" from "I just started a second purchase".
  replayed: boolean;
  checkout_expires_at?: string;
  // Returned exactly once, on the FIRST create. A replay cannot return it
  // because only its hash was stored.
  callback_token?: string;

  // D2 Elements leg. Present when the purchase was created in `elements` mode,
  // in which case `checkout_url` is EMPTY: the card is confirmed in place
  // against `client_secret` instead of by navigating away. `requires_action`
  // means the service already confirmed a saved card and the issuer wants a
  // 3DS step, which the adapter's next-action flow handles.
  payment_intent_id?: string;
  client_secret?: string;
  requires_action?: boolean;
  deposit_kind?: BillingDepositKind;
}

// ── GET /v1/billing/deposits/:id ────────────────────────────────────────────

interface BillingDeposit {
  deposit_id: string;
  provider?: BillingPaymentProvider;
  // `status` is the DERIVED display status a UI renders; `payment_status` is
  // the provider aggregate underneath it. Both, because the derived one is what
  // a customer reads and the raw one is what support needs when the derived one
  // is surprising.
  status: string;
  payment_status: string;

  credited_principal: string;
  credited_at?: string;
  // LG-23's snapshot: the part of this purchase that repaid debt rather than
  // becoming spendable credit. Published because it is the reason a purchase
  // may be refund-ineligible, and a customer told "not refundable" with no
  // visible reason files a ticket.
  debt_repaid_amount: string;
  refunded_total: string;
  // B4a's chargeback aggregates. SEPARATE from `refunded_total` because a
  // chargeback is not a refund — the customer did not ask for it, and it may
  // have left the wallet in debt.
  reversed_total: string;
  reversal_compensated_total: string;
  reversible_exposure: string;
  grant_id?: string;

  quote: BillingQuote;
  credit_expires_at?: string;
  credit_refundable_until?: string;

  livemode: boolean;
  checkout_session_id?: string;
  payment_intent_id?: string;
  balance_transaction_id?: string;

  failure_code?: string;
  failure_message?: string;

  manually_closed_at?: string;
  manual_close_reason?: string;

  // THE MACHINE HAS STOPPED TRYING. `needs_attention` is the billing service's
  // park indicator: the sweep gave up on this payment and handed it to a human,
  // and `needs_attention_since` is when. Published because a parked purchase is
  // otherwise indistinguishable from a merely slow one — it renders as
  // eternally "pending" while being the single purchase guaranteed to need
  // intervention, which is the worst thing to say to someone whose card was
  // charged.
  //
  // OPTIONAL ON PURPOSE, though the service never omits it: this build can be
  // served by a billing service that predates the field, and an absent flag
  // must read as "not parked" rather than as `undefined` reaching a template.
  needs_attention?: boolean;
  needs_attention_since?: string;

  // D2 receipts and provenance. `receipt_url` is Stripe's hosted receipt for
  // the charge; `tokamak_receipt_url` is the billing service's own. Which one
  // the history links to follows `BillingConfig.receipt_mode`, preferring the
  // Tokamak one when both exist. `deposit_kind` says which leg created the
  // purchase, and `payment_method` names the card an Elements or auto top-up
  // purchase charged — a Checkout purchase has neither.
  receipt_url?: string;
  tokamak_receipt_url?: string;
  deposit_kind?: BillingDepositKind;
  payment_method?: Pick<BillingPaymentMethod, "brand" | "last4">;

  created_at: string;
  updated_at: string;
}

// ── GET /v1/billing/deposits ────────────────────────────────────────────────

/**
 * BillingDepositPage is the caller-facing purchase history, one keyset page of
 * it.
 *
 * IT IS A KEYSET, NOT AN OFFSET, and the shape says so. An offset over a table
 * the customer is adding rows to repeats and skips purchases, and "page 2 is
 * missing a payment" is indistinguishable from the failure this endpoint exists
 * to let them rule out. `next` carries BOTH halves of the cursor because
 * `created_at` is not unique; the service refuses half a cursor with a 422
 * rather than interpreting it as "start again from the newest".
 */
interface BillingDepositPage {
  deposits: BillingDeposit[];
  // The page size the service actually applied, after its own clamp. It is the
  // service's number rather than the one this client asked for, because "was
  // this page full, so is there more" must not be decided against a limit that
  // was capped on the way in.
  page_size: number;
  // Present ONLY when the page was full. A short page IS the end of the
  // history, and a cursor there would make a client spend a request learning
  // what the response already knew.
  next?: BillingDepositCursor;
}

interface BillingDepositCursor {
  // RFC3339Nano, the `created_at` of the last row on the page.
  before: string;
  before_id: string;
}

// ── The refusal envelope core writes (C1) ───────────────────────────────────

interface BillingRefusalDetail {
  // The ADR-0001 §9 code — `insufficient_credit`, `billing_frozen`,
  // `billing_unavailable`, `not_safely_billable`, … This is the field a client
  // switches on.
  code: string;
  // A 402 is retryable only AFTER funding, which is a different statement from
  // a 503's "retry the same request" — so this is false for a 402 and the
  // balance/top-up pointers carry the remedy instead.
  retryable: boolean;
  retry_after_seconds?: number;
  // Present ONLY on the code a customer can act on by adding funds. A "top up
  // here" link on a 503 caused by an outage would be an accuracy failure in
  // link form.
  balance_url?: string;
  top_up_url?: string;
}

interface BillingRefusalEnvelope {
  error: string;
  message: string;
  billing?: BillingRefusalDetail;
}

// ── API keys: the A2b org binding ───────────────────────────────────────────

// BindingState is the A2b PB-12 vocabulary. `pending_org` and `legacy_unbound`
// both mean "no payer" but mean OPPOSITE things — "not yet" versus "never, by
// grandfather" — which is why they are distinct values rather than one flag.
type ApiKeyBindingState = "bound" | "pending_org" | "legacy_unbound";
