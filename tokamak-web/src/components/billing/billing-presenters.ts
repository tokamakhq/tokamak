// The truth-y states of the billing screen, as pure functions.
//
// Everything a customer is told about their money is decided here rather than
// inside JSX, for two reasons. It is testable without a DOM — which is the
// house idiom (see nav-visibility.ts, organization-switcher-utils.ts) — and,
// more importantly, "you have no credit", "your wallet is frozen" and "billing
// was unreachable" are three different answers with three different remedies,
// and the way a UI gets that wrong is by deriving them inline from a truthy
// check on one field.

// ── The unit money is denominated in ────────────────────────────────────────
//
// IT COMES OFF THE RESPONSE, NEVER OFF THIS BUILD.
//
// Until D2 it could not: `GET /v1/billing/credits` published no currency, so
// every amount on it was denominated in the billing service's single configured
// unit IMPLICITLY and this app took the unit — and the purchase bounds — from
// three Vite defines with hard-coded fallbacks. A build made for one currency
// pointed at a deployment selling in another rendered the right digits under the
// wrong symbol, which is not a rendering bug but a false statement about money;
// and a fee-schedule change became a web release rather than a database row,
// with the intervening window validating amounts the service would then refuse.
//
// `credits.currency` and `credits.purchase` replaced all three. What did NOT
// come back as a default is a fallback: when the response does not say, this
// file renders the digits without a symbol and the purchase form refuses to
// quote. A guessed unit is the failure being removed, in a smaller font.

// ── Money formatting ────────────────────────────────────────────────────────

/**
 * formatAmount renders a decimal STRING exactly, without ever going through a
 * float and WITHOUT ROUNDING.
 *
 * `Number("12.500000000001")` is a double, and a double cannot hold twelve
 * fraction digits at that magnitude. The backend renders money as a string for
 * exactly that reason, and parsing it here would throw the precision away —
 * silently, and only on the values large enough to matter.
 *
 * IT DOES NOT ROUND EITHER, and that is the second half. An earlier version
 * rounded to two digits and only revealed more when the whole value would
 * otherwise show as `$0.00`. So a balance of `10.004` displayed as `$10.00` and
 * `10.006` as `$10.01` — two false spendable figures, and the second one claims
 * money the customer does not have. A ledger figure is shown as it is: trailing
 * zeros are dropped, at least `minFractionDigits` are kept, and every remaining
 * digit the backend sent survives.
 *
 * `currency` HAS NO DEFAULT, deliberately. It used to default to a build-time
 * constant, which meant every call site that had not thought about the unit
 * silently asserted one. Now the parameter is required and nullable: a caller
 * that knows the unit passes it, and a caller that does not gets the digits with
 * no symbol — an amount whose unit this app cannot name is better shown
 * unlabelled than labelled wrongly, for the same reason `currencySymbol` names
 * an unrecognised ISO code instead of inventing a glyph for it.
 *
 * The only transformation is presentational: thousands grouping and the
 * currency symbol.
 */
export function formatAmount(
  raw: string | null | undefined,
  currency: string | null | undefined,
  minFractionDigits = 2,
): string {
  const parsed = parseDecimal(raw);
  if (!parsed) return `—`;

  const { negative, intPart } = parsed;
  // Trailing zeros carry no information — `140.000000000000` is $140.00 — but
  // every significant digit does.
  let fracPart = parsed.fracPart.replace(/0+$/, "");
  if (fracPart.length < minFractionDigits) {
    fracPart = fracPart.padEnd(minFractionDigits, "0");
  }

  const symbol = currencySymbol(currency);
  const grouped = groupThousands(stripLeadingZeros(intPart));
  const fraction = fracPart ? `.${fracPart}` : "";
  return `${negative ? "-" : ""}${symbol}${grouped}${fraction}`;
}

/** isPositiveAmount reports whether a decimal string is strictly above zero. */
export function isPositiveAmount(raw: string | null | undefined): boolean {
  const parsed = parseDecimal(raw);
  if (!parsed || parsed.negative) return false;
  return !isExactZero(parsed.intPart, parsed.fracPart);
}

/**
 * amountState is the THREE answers a money field can give: a figure above zero,
 * a figure at or below it, or NO FIGURE AT ALL.
 *
 * The two-valued version collapsed the third into the second, so a balance the
 * backend sent as null, or as something this build could not parse, was reported
 * to the customer as "No credit available" complete with an HTTP 402 warning.
 * That is a statement about their money made from the absence of one.
 */
export type AmountState = "positive" | "zero_or_below" | "unreadable";

export function amountState(raw: string | null | undefined): AmountState {
  const parsed = parseDecimal(raw);
  if (!parsed) return "unreadable";
  if (parsed.negative && !isExactZero(parsed.intPart, parsed.fracPart)) {
    return "zero_or_below";
  }
  return isExactZero(parsed.intPart, parsed.fracPart) ? "zero_or_below" : "positive";
}

/**
 * isZeroOrBelow reports whether a decimal string is at or below zero.
 *
 * AN UNREADABLE FIGURE IS NOT ZERO — callers that need to tell those apart use
 * `amountState`. This keeps the conservative answer for the places where the
 * distinction genuinely does not matter (a reduction note that is simply not
 * shown).
 */
export function isZeroOrBelow(raw: string | null | undefined): boolean {
  return amountState(raw) !== "positive";
}

interface ParsedDecimal {
  negative: boolean;
  intPart: string;
  fracPart: string;
}

function parseDecimal(raw: string | null | undefined): ParsedDecimal | null {
  if (raw === null || raw === undefined) return null;
  const trimmed = String(raw).trim();
  if (!/^-?\d+(\.\d+)?$/.test(trimmed)) return null;
  const negative = trimmed.startsWith("-");
  const body = negative ? trimmed.slice(1) : trimmed;
  const [intPart, fracPart = ""] = body.split(".");
  return { negative, intPart, fracPart };
}

function isExactZero(intPart: string, fracPart: string): boolean {
  return /^0*$/.test(intPart) && /^0*$/.test(fracPart);
}

function stripLeadingZeros(s: string): string {
  const stripped = s.replace(/^0+/, "");
  return stripped === "" ? "0" : stripped;
}

function groupThousands(intPart: string): string {
  return intPart.replace(/\B(?=(\d{3})+(?!\d))/g, ",");
}

/**
 * currencySymbol names the unit. EXPORTED because the purchase form needs the
 * same answer for its input adornment: a hard-coded "$" beside a field whose
 * value is submitted in the service's currency described a euro charge as
 * dollars.
 *
 * A MISSING unit produces nothing at all — no symbol, no placeholder. The
 * caller renders bare digits, which is honest, where "$" would not be.
 */
export function currencySymbol(currency: string | null | undefined): string {
  switch ((currency ?? "").toUpperCase()) {
    case "":
      return "";
    case "USD":
      return "$";
    case "EUR":
      return "€";
    case "GBP":
      return "£";
    default:
      // An unknown unit is NAMED rather than given a plausible symbol. A wrong
      // symbol is a wrong claim about what the customer holds.
      return `${(currency ?? "").toUpperCase()} `;
  }
}

// ── The wallet's state ──────────────────────────────────────────────────────

export type WalletTone = "ok" | "warning" | "blocked";

export interface WalletState {
  /** A stable id, so a test names the state rather than matching prose. */
  kind:
    | "stale"
    | "frozen"
    | "in_debt"
    | "empty"
    | "unenrolled"
    | "unknown"
    | "unreadable"
    | "ok";
  tone: WalletTone;
  title: string;
  detail: string;
  /** Whether the purchase flow is offered. */
  canDeposit: boolean;
}

/**
 * walletState is the plan §4.7 admission truth table as the customer sees it.
 *
 * THE ORDER OF THE BRANCHES IS THE RULE, and each one rules out a plausible
 * misreading:
 *
 *  1. FROZEN outranks everything, including debt. A frozen wallet refuses
 *     inference whatever its balance is, and telling a customer with $500 of
 *     credit that everything is fine while every request 403s is the worst of
 *     the available answers. Deposits stay allowed (§4.7) and the balance stays
 *     visible.
 *  2. DEBT outranks an empty balance, because the remedy differs in kind: debt
 *     blocks FREE models too, and a deposit repays the debt before it becomes
 *     spendable credit.
 *  3. EMPTY is only then, and only for an ENFORCED org.
 *  4. UNENROLLED is not a problem to report. An org billing has not been
 *     switched on for is served normally, so a "no credit" banner would be
 *     alarming and false.
 */
export function walletState(
  credits: BillingCredits | null,
  /**
   * True when the LAST READ FAILED and these figures are simply the last ones
   * that arrived. Every branch below is a statement in the present tense —
   * "billing is active", "no credit available" — and a figure nobody could
   * re-read does not support one.
   */
  stale = false,
): WalletState | null {
  if (!credits) return null;

  if (stale) {
    return {
      kind: "stale",
      tone: "warning",
      title: "Showing your last known balance",
      detail:
        "The balance could not be re-read just now, so the figures below are " +
        `as they stood at ${credits.as_of || "the last successful read"} and ` +
        "may be out of date. Nothing about the current state of this " +
        "organization's billing can be told from them.",
      canDeposit: true,
    };
  }

  if (credits.frozen) {
    return {
      kind: "frozen",
      tone: "blocked",
      title: "Billing is frozen",
      detail:
        credits.frozen_reason?.trim() ||
        "This organization's billing is frozen pending review of a payment dispute. " +
          "Your balance stays visible and deposits are still accepted; inference is " +
          "refused until the freeze is lifted.",
      canDeposit: true,
    };
  }

  // A DEBT FIGURE NOBODY COULD READ IS NOT ZERO DEBT. Only `available` used the
  // tri-valued check, so a malformed or absent `outstanding_debt` fell through
  // to "Billing is active" — or to "free models continue to work", which debt
  // is precisely what stops.
  if (amountState(credits.outstanding_debt) === "unreadable") {
    return {
      kind: "unreadable",
      tone: "warning",
      title: "Balance could not be read",
      detail:
        "The billing service answered without a usable figure for money owed. " +
        "Whether anything is outstanding is not something this screen can tell " +
        "you — contact support rather than assuming either way.",
      canDeposit: true,
    };
  }

  if (isPositiveAmount(credits.outstanding_debt)) {
    return {
      kind: "in_debt",
      tone: "blocked",
      title: "Outstanding balance owed",
      detail:
        `A reversed payment left ${formatAmount(credits.outstanding_debt, credits.currency)} owed. ` +
        "Paid and free models are both refused until it is cleared. Your next deposit " +
        "repays the debt first; whatever remains becomes spendable credit.",
      canDeposit: true,
    };
  }

  const activation = activationOf(credits);

  if (activation === "unenforced") {
    return {
      kind: "unenrolled",
      tone: "ok",
      title: "Billing is not enforced for this organization",
      detail:
        "Requests are served and recorded, but nothing is charged. You can add " +
        "credit ahead of enforcement.",
      canDeposit: true,
    };
  }

  // A STATE THIS BUILD HAS NOT LEARNED IS NOT "ENFORCED". Treating it as
  // enforced told a zero-balance org that paid requests would answer 402 and
  // pushed them to buy credit — an enforcement claim the backend never made.
  if (activation === "unknown") {
    return {
      kind: "unknown",
      tone: "warning",
      title: "Billing state unclear",
      detail:
        `The billing service reported an activation state this app does not ` +
        `recognise${credits.activation_state ? ` (“${credits.activation_state}”)` : ""}. ` +
        "The balance below is what the service reports; whether requests are " +
        "charged against it is not something this screen can tell you. Nor is " +
        "what a purchase would do here — contact support before adding credit.",
      // The purchase control stays REACHABLE, because refusing to sell to an
      // organization on the strength of a state we do not understand is its own
      // wrong answer. What is removed is the reassurance: an earlier version
      // said "adding credit is safe either way", which is a guarantee about a
      // state this build has, by its own admission, never seen.
      canDeposit: true,
    };
  }

  // A BALANCE NOBODY COULD READ IS NOT AN EMPTY ONE. Collapsing the two told a
  // customer their paid requests would 402 on the strength of a field the
  // backend sent as null, or in a shape this build could not parse.
  if (amountState(credits.available) === "unreadable") {
    return {
      kind: "unreadable",
      tone: "warning",
      title: "Balance could not be read",
      detail:
        "The billing service answered without a usable balance figure. That " +
        "says nothing about whether you have credit — contact support rather " +
        "than assuming either way.",
      canDeposit: true,
    };
  }

  if (isZeroOrBelow(credits.available)) {
    return {
      kind: "empty",
      tone: "warning",
      title: "No credit available",
      detail:
        "Paid models are refused with HTTP 402 until you add funds. Free models " +
        "continue to work while the balance is not negative.",
      canDeposit: true,
    };
  }

  return {
    kind: "ok",
    tone: "ok",
    title: "Billing is active",
    detail: `${formatAmount(credits.available, credits.currency)} available to spend.`,
    canDeposit: true,
  };
}

/**
 * activationOf reads the wallet's activation state, with THREE answers.
 *
 * The vocabulary (plan §4.7) is DISABLED · SHADOW · ENFORCED. An earlier version
 * collapsed anything else onto "enforced" on the reasoning that a funding prompt
 * shown unnecessarily is only an annoyance. That is a claim about money, and it
 * is wrong in the same way every other guess on this screen was: an org whose
 * state is absent or unrecognised was told its requests would answer 402 and
 * pushed to buy credit, on the strength of a default rather than anything the
 * backend said.
 */
type Activation = "enforced" | "unenforced" | "unknown";

function activationOf(credits: BillingCredits): Activation {
  switch ((credits.activation_state ?? "").toUpperCase()) {
    case "ENFORCED":
      return "enforced";
    case "DISABLED":
    case "SHADOW":
      return "unenforced";
    default:
      return "unknown";
  }
}

/**
 * reservedNote explains the gap between the ledger balance and what is
 * spendable, and says nothing when there is no gap.
 *
 * The three figures are DIFFERENT MEANINGS and the card shows all three: a
 * customer who sees `available` alone cannot tell a hold from a spend, and one
 * who sees `ledger_balance` alone thinks they can spend money that is reserved.
 */
export function reservedNote(credits: BillingCredits | null): string | null {
  if (!credits || !isPositiveAmount(credits.reserved)) return null;
  return (
    `${formatAmount(credits.reserved, credits.currency)} is reserved for pending requests or refunds. ` +
    "Holds are released or captured when those operations settle."
  );
}

// ── The refusal a caller was handed ─────────────────────────────────────────

/**
 * The remedy a refusal points at, as an IN-APP ACTION rather than a URL.
 *
 * The envelope's pointers are API paths — `/v1/billing/deposits` is POST-only,
 * and `/v1/billing/credits` is a JSON read. Rendering either as an anchor sent
 * the customer's browser on a GET to an endpoint that does not answer one, on
 * the SPA's own origin, and called it "Add credit". The pointer's VALUE here is
 * that the backend said which remedy applies; which control that maps to is
 * this app's business.
 */
export type RefusalAction = "top_up" | "view_balance";

export interface RefusalExplanation {
  /** The stable code, so a test names the case rather than matching prose. */
  code: string;
  title: string;
  /** The backend's own message, verbatim. */
  detail: string;
  /** The remedy the envelope pointed at, mapped to a control on this screen. */
  action?: RefusalAction;
  actionLabel?: string;
  retryable: boolean;
  retryAfterSeconds?: number;
}

/**
 * explainRefusal turns a billing refusal into something a customer can act on.
 *
 * IT SURFACES THE BACKEND'S MESSAGE VERBATIM. C1 writes distinct, deliberately
 * worded text per code — including the one 422 case where the detail is the
 * only thing that makes the answer actionable — and paraphrasing it here would
 * mean two places disagreeing about what a customer is told. The title is ours;
 * the explanation is theirs.
 *
 * THE TOP-UP POINTER COMES FROM THE ENVELOPE, never from a constant here.
 * Core attaches it only to the code a customer can fix by adding funds, and
 * inventing one for a 503 would put a "buy more credits" link on a billing
 * outage — the exact accuracy failure the differentiated codes exist to prevent.
 */
export function explainRefusal(error: unknown): RefusalExplanation | null {
  if (!error || typeof error !== "object") return null;
  const e = error as {
    status?: number;
    code?: string;
    message?: string;
    billing?: BillingRefusalDetail;
  };
  if (typeof e.status !== "number") return null;

  const code = e.billing?.code || e.code || "";
  const detail = e.message || "";
  const retryable = e.billing?.retryable ?? false;
  const retryAfterSeconds = e.billing?.retry_after_seconds;

  const base: RefusalExplanation = {
    code,
    title: titleForRefusal(e.status, code),
    detail,
    retryable,
    retryAfterSeconds,
  };

  // The POINTER'S PRESENCE is the signal; its value is an API path, not a page.
  if (e.billing?.top_up_url) {
    base.action = "top_up";
    base.actionLabel = "Add credit";
  } else if (e.billing?.balance_url) {
    base.action = "view_balance";
    base.actionLabel = "View balance";
  }
  return base;
}

function titleForRefusal(status: number, code: string): string {
  switch (code) {
    case "insufficient_credit":
      return "Not enough credit";
    case "billing_frozen":
      return "Billing is frozen";
    case "not_safely_billable":
      return "This request cannot be priced";
    case "billing_unavailable":
      return "Billing is temporarily unavailable";
    case "principal_provisioning":
    case "org_provisioning_pending":
      return "Your organization is still being set up";
    default:
      // Status-derived, and deliberately NOT "insufficient credit": a refusal
      // whose code this build has not learned says nothing about the balance,
      // and guessing that it does is how a funded customer gets told to pay.
      if (status === 402) return "Payment required";
      if (status === 403) return "Refused";
      if (status === 503) return "Temporarily unavailable";
      return "Request refused";
  }
}

// ── Deposits ────────────────────────────────────────────────────────────────

export interface DepositRow {
  id: string;
  status: string;
  tone: WalletTone;
  /** True when the last attempt to re-read this purchase failed. */
  stale: boolean;
  /**
   * True when the billing service parked this purchase — it stopped trying and
   * handed it to a human. Rendered as its own badge rather than folded into
   * `status`, because the backend's status vocabulary is closed and a customer
   * still needs to know which of two identical-looking "pending" rows is the
   * one nobody is working on automatically.
   */
  needsAttention: boolean;
  /** What this purchase is worth to the customer right now. */
  creditedLabel: string;
  /** A one-line explanation of anything that reduced it, or null. */
  reductionNote: string | null;
  createdAt: string;
}

/**
 * depositRow flattens one purchase into a support-grade row.
 *
 * THE FOUR AGGREGATES ARE NOT ADDED TOGETHER. `credited_principal`,
 * `refunded_total`, `reversed_total` and `debt_repaid_amount` are four
 * orthogonal facts — what we credited, what the customer asked back, what the
 * bank took, and what went to debt instead of credit — and collapsing them into
 * one "net" figure loses the reason a balance moved, which is the only thing
 * this row exists to explain.
 */
export function depositRow(
  deposit: BillingDeposit,
  /** True when the last attempt to re-read THIS purchase failed. */
  stale = false,
  /**
   * INJECTED, so "how long has this been parked" is a pure function of its
   * inputs. A presenter that reads the clock itself cannot be tested for the
   * boundary it is most likely to get wrong.
   */
  now: Date = new Date(),
): DepositRow {
  // ONE UNIT FOR THE WHOLE ROW, AND IT IS THE PURCHASE'S OWN. `credited_principal`
  // used the quote's currency while every reduction used build configuration, so
  // a purchase quoted in another currency rendered "€100.00 credited · $10.00
  // refunded" — two units in one sentence about one purchase.
  //
  // The quote is the right source even now that credits publishes a currency:
  // the quote is what this purchase was actually priced in, and a deployment
  // whose configured currency changed must not relabel the purchases made before
  // it. A row with no quote renders unlabelled digits rather than borrowing a
  // unit from elsewhere on the screen.
  const currency = deposit.quote?.currency;

  const notes: string[] = [];
  if (isPositiveAmount(deposit.debt_repaid_amount)) {
    notes.push(
      `${formatAmount(deposit.debt_repaid_amount, currency)} repaid outstanding debt`,
    );
  }
  if (isPositiveAmount(deposit.refunded_total)) {
    notes.push(`${formatAmount(deposit.refunded_total, currency)} refunded`);
  }
  if (isPositiveAmount(deposit.reversed_total)) {
    notes.push(
      `${formatAmount(deposit.reversed_total, currency)} reversed by a chargeback`,
    );
  }
  if (deposit.failure_message) notes.push(deposit.failure_message);
  if (deposit.manual_close_reason) {
    notes.push(`closed by support: ${deposit.manual_close_reason}`);
  }
  // A PARKED PURCHASE SAYS SO, AND SAYS HOW LONG. The service stopped retrying
  // this one; without the note it is one more "pending" row, and the customer's
  // only remaining move — contacting support — is the one the row hides.
  //
  // BUT ONLY WHILE IT IS STILL UNFINISHED, which is the same gate
  // `landingMessage` applies to its stalled banner. A purchase that reached an
  // outcome — credited, refunded, reversed, closed by support — has been dealt
  // with, and the outcome is the more important fact; "support has been
  // notified" appended to a resolved row is a second, contradictory status. The
  // service now withholds the flag once a deposit is manually closed, and this
  // gate covers the rest of the terminal vocabulary, and an older service that
  // does not.
  const needsAttention =
    deposit.needs_attention === true && UNFINISHED_STATUSES.has(deposit.status);
  if (needsAttention) {
    const waiting = waitingLabel(deposit.needs_attention_since, now);
    notes.push(
      waiting
        ? `not progressing automatically for ${waiting} — support has been notified`
        : "not progressing automatically — support has been notified",
    );
  }
  if (stale) {
    notes.push("could not be re-read — this row may be out of date");
  }

  return {
    id: deposit.deposit_id,
    status: deposit.status,
    stale,
    needsAttention,
    // A ROW NOBODY COULD RE-READ IS NOT GREEN. A purchase that has since been
    // refunded or charged back would otherwise keep the "ok" badge it was last
    // seen with, indistinguishable from one just confirmed.
    tone: stale ? demote(depositTone(deposit)) : depositTone(deposit),
    creditedLabel: formatAmount(deposit.credited_principal, currency),
    reductionNote: notes.length ? notes.join(" · ") : null,
    createdAt: deposit.created_at,
  };
}

/**
 * UNFINISHED_STATUSES are the two derived statuses in which a purchase has not
 * yet reached an outcome — the only ones in which "needs attention" is worth
 * saying.
 *
 * ONE SET, READ TWICE. The park gate was originally written twice — once in
 * `landingMessage` and once, empty, in `depositRow` — so a purchase parked and
 * then closed by support rendered "support has been notified" alongside
 * "closed by support" in the same row, indefinitely. Two copies of a rule is
 * how that happens; naming it once is the fix.
 */
const UNFINISHED_STATUSES: ReadonlySet<string> = new Set(["pending", "paid_pending_credit"]);

/**
 * waitingLabel says how long a purchase has been waiting, coarsely, or null
 * when the backend gave no timestamp or gave one this build cannot read.
 *
 * COARSE ON PURPOSE. "3 days" is actionable and cannot be wrong by enough to
 * matter; "3 days 4 hours 12 minutes" invites the reader to treat a sweep
 * interval as a promise. A timestamp in the future — clock skew between this
 * browser and the service — reads as absent rather than as a negative age.
 */
export function waitingLabel(
  sinceIso: string | null | undefined,
  now: Date = new Date(),
): string | null {
  if (!sinceIso) return null;
  const since = new Date(sinceIso).getTime();
  if (!Number.isFinite(since)) return null;
  const seconds = Math.floor((now.getTime() - since) / 1000);
  if (seconds < 0) return null;
  const days = Math.floor(seconds / 86400);
  if (days >= 1) return days === 1 ? "1 day" : `${days} days`;
  const hours = Math.floor(seconds / 3600);
  if (hours >= 1) return hours === 1 ? "1 hour" : `${hours} hours`;
  const minutes = Math.floor(seconds / 60);
  if (minutes >= 1) return minutes === 1 ? "1 minute" : `${minutes} minutes`;
  return "less than a minute";
}

/** demote turns a reassuring tone into a cautious one, never the reverse. */
function demote(tone: WalletTone): WalletTone {
  return tone === "ok" ? "warning" : tone;
}

/**
 * depositTone is derived from the CLOSED STATUS VOCABULARY, exhaustively.
 *
 * Reading the aggregates instead let a refunded purchase carrying `credited_at`
 * show green, and a bare `{"status":"failed"}` — no failure_code, no
 * manually_closed_at — show as a mere warning. The backend already decided what
 * this purchase is; the aggregates explain it, they do not classify it.
 */
function depositTone(deposit: BillingDeposit): WalletTone {
  switch (deposit.status) {
    case "credited":
      return "ok";
    case "partially_refunded":
    case "refunded":
    case "paid_pending_credit":
    case "pending":
      return "warning";
    case "charged_back":
    case "partially_charged_back":
    case "failed":
    case "cancelled":
    case "closed":
      return "blocked";
    default:
      // A status this build has not learned says nothing reassuring.
      return "warning";
  }
}

// ── The checkout return leg (B3) ────────────────────────────────────────────

export interface CheckoutLanding {
  /** Which leg the browser came back on. NOT a payment outcome. */
  kind: "returned" | "cancelled";
  depositId?: string;
}

/**
 * checkoutLanding reads WHICH LEG the browser came back on, and nothing else.
 *
 * IT IS NOT A SOURCE OF PAYMENT STATE. The query string is attacker-editable
 * and bookmarkable: `?deposit=dep_1&status=credited` can be typed, replayed, or
 * saved and re-opened a week later. An earlier version rendered "Credit added"
 * straight from it, which meant a customer could be shown a credit that never
 * happened and a stale tab could keep showing one that was later reversed.
 *
 * So the id is taken as a POINTER — something to go and read — and the outcome
 * comes from `GET /v1/billing/deposits/:id`, which is scoped, authoritative and
 * cannot be forged. `status` is deliberately not read at all.
 *
 * The cancel leg carries no id and asserts nothing about money: the customer
 * clicked back, the Checkout session is still open and still payable until it
 * expires, and the authoritative cancellation is a provider event nobody has
 * seen yet.
 */
export function checkoutLanding(
  search: URLSearchParams,
): CheckoutLanding | null {
  if (search.get("checkout") === "cancelled") {
    return { kind: "cancelled" };
  }
  const depositId = search.get("deposit");
  if (!depositId) return null;
  return { kind: "returned", depositId };
}

export interface LandingMessage {
  kind:
    | "checking"
    | "credited"
    | "reduced"
    | "reversed"
    | "pending"
    | "stalled"
    | "cancelled"
    | "failed"
    | "unknown";
  tone: WalletTone;
  title: string;
  detail: string;
}

/**
 * landingMessage says what to tell the customer, from the leg they returned on
 * and the deposit AS THE BACKEND REPORTS IT.
 *
 * `deposit` is undefined until the read lands — which is a state of its own
 * ("checking"), not an excuse to believe the query string.
 */
export function landingMessage(
  landing: CheckoutLanding | null,
  deposit: BillingDeposit | undefined,
  /** Injected for the same reason `depositRow` takes it. */
  now: Date = new Date(),
): LandingMessage | null {
  if (!landing) return null;

  if (landing.kind === "cancelled") {
    return {
      kind: "cancelled",
      tone: "warning",
      title: "Checkout not completed",
      // NO CLAIM ABOUT MONEY. A session the customer walked away from is still
      // payable until it expires, and this page cannot see whether they went
      // back and finished it.
      detail:
        "You returned without finishing the payment. If you did complete it, " +
        "your balance updates as soon as the provider confirms — this page does " +
        "not need to stay open.",
    };
  }

  if (!deposit) {
    return {
      kind: "checking",
      tone: "warning",
      title: "Checking your payment",
      detail: "Reading the outcome of this purchase from the billing service…",
    };
  }

  // THE BACKEND'S DERIVED STATUS IS THE CLASSIFIER, not a guess assembled from
  // optional fields. `status` is guaranteed and its vocabulary is closed:
  //
  //   credited · partially_refunded · refunded · charged_back ·
  //   partially_charged_back · paid_pending_credit · failed · cancelled ·
  //   closed · pending
  //
  // Reading only `failure_code` / `manually_closed_at` meant a plain
  // `{"status": "failed"}` was announced as "Payment received, credit pending",
  // which tells a customer their money arrived when it did not.
  const currency = deposit.quote?.currency;

  // A PARKED PURCHASE IS NOT A SLOW ONE, AND THE TWO ARE OTHERWISE IDENTICAL
  // ON THIS PAGE. Both "pending" messages below promise the balance updates by
  // itself — "in a moment", "usually within a minute". For a deposit the
  // service has stopped retrying, both sentences are false, and they are said
  // to the one customer whose money has definitely left their account.
  //
  // Only the unfinished statuses are intercepted. A parked purchase that was
  // later credited, refunded or reversed has an outcome, and the outcome is the
  // more important fact.
  if (deposit.needs_attention === true && UNFINISHED_STATUSES.has(deposit.status)) {
    const waiting = waitingLabel(deposit.needs_attention_since, now);
    const paid = deposit.status === "paid_pending_credit";
    return {
      kind: "stalled",
      tone: "blocked",
      title: "This purchase needs attention",
      detail:
        (paid
          ? "The provider confirmed your payment, but applying the credit did not complete automatically. "
          : "This purchase stopped progressing before it could be confirmed. ") +
        (waiting ? `It has been waiting ${waiting}. ` : "") +
        "It is no longer being retried automatically and has been flagged for " +
        "review. Contact support with the purchase id below — nothing further " +
        "is needed from your card.",
    };
  }

  switch (deposit.status) {
    case "credited": {
      // NOT ALL OF IT BECOMES SPENDABLE. `debt_repaid_amount` names the part
      // that went to an outstanding balance instead, and reporting the whole
      // principal as "added to your balance" overstated what the customer can
      // now spend — by exactly the amount they owed.
      const repaid = isPositiveAmount(deposit.debt_repaid_amount);
      return {
        kind: "credited",
        tone: "ok",
        title: "Payment applied",
        detail: repaid
          ? `${formatAmount(deposit.credited_principal, currency)} was applied, of ` +
            `which ${formatAmount(deposit.debt_repaid_amount, currency)} repaid an ` +
            "outstanding balance. The spendable figure is the one shown below."
          : `${formatAmount(deposit.credited_principal, currency)} ` +
            "has been credited to this organization's balance.",
      };
    }

    // MONEY THAT ARRIVED AND WAS THEN TAKEN BACK IS NOT A CREDIT. A return URL
    // is bookmarkable and re-openable, so this banner is read long after the
    // payment — and announcing a green "Credit added" over a refunded or
    // charged-back purchase tells a customer they hold money that has since
    // been removed, sometimes alongside the debt that removal created.
    case "partially_refunded":
    case "refunded":
      return {
        kind: "reduced",
        tone: "warning",
        title:
          deposit.status === "refunded"
            ? "This purchase was refunded"
            : "This purchase was partly refunded",
        detail:
          `${formatAmount(deposit.credited_principal, currency)} was credited and ` +
          `${formatAmount(deposit.refunded_total, currency)} has since been refunded. ` +
          "The balance below is what the billing service last reported.",
      };

    case "charged_back":
    case "partially_charged_back":
      return {
        kind: "reversed",
        tone: "blocked",
        title:
          deposit.status === "charged_back"
            ? "This payment was reversed"
            : "This payment was partly reversed",
        detail:
          `${formatAmount(deposit.credited_principal, currency)} was credited and ` +
          `${formatAmount(deposit.reversed_total, currency)} has since been reversed by ` +
          "the card issuer. A reversal can leave an amount owed and can freeze " +
          "billing for this organization — see the balance and banners below.",
      };

    case "failed":
    case "cancelled":
    case "closed":
      return {
        kind: "failed",
        tone: "blocked",
        title: "Payment did not complete",
        detail:
          (deposit.failure_message ||
            "The provider did not settle this payment. Nothing has been credited.") +
          " If your card was charged, contact support with the purchase id below.",
      };

    case "paid_pending_credit":
      return {
        kind: "pending",
        tone: "warning",
        title: "Payment received, credit pending",
        detail:
          "The provider has confirmed the payment; the credit is being applied " +
          "and appears in a moment. This page does not need to stay open.",
      };

    case "pending":
      return {
        kind: "pending",
        tone: "warning",
        title: "Payment not confirmed yet",
        detail:
          "The provider has not confirmed this payment. If you completed it, " +
          "your balance updates as soon as they do — usually within a minute.",
      };

    default:
      // A status this build has not learned. It asserts NOTHING about the money
      // rather than defaulting to the reassuring answer.
      return {
        kind: "unknown",
        tone: "warning",
        title: "Purchase status unclear",
        detail:
          `The billing service reported a status this app does not recognise ` +
          `(“${deposit.status}”). Contact support with the purchase id if the ` +
          "balance below does not look right.",
      };
  }
}

// ── The purchase amount ─────────────────────────────────────────────────────

const PLAIN_DECIMAL = /^\d+(\.\d+)?$/;

/** stringOr answers a string as itself and anything else as absent. */
function stringOr(value: unknown): string {
  return typeof value === "string" ? value : "";
}

/**
 * PurchaseBounds is the fee schedule this form may quote against, as read off
 * `credits.purchase`.
 *
 * IT IS THE SERVICE'S ROW, NOT THIS BUILD'S GUESS. The bounds used to be two
 * Vite defines with hard-coded 5 / 25,000 fallbacks, which made a fee-schedule
 * change a web release rather than a database row — and, in the window between
 * the two, validated amounts the service would then refuse. Worse in the other
 * direction: it refused amounts the service would have taken.
 *
 * The amounts stay DECIMAL STRINGS because the comparison is a string
 * comparison — see `compareDecimal`. The rate stays a pair of INTEGERS for the
 * same reason the service publishes it that way: 5.5% is 55000/1000000, and
 * rendering it through a decimal on the way in would put back the lossiness the
 * rational exists to avoid.
 */
export interface PurchaseBounds {
  currency: string;
  minAmount: string;
  maxAmount: string;
  minFee: string;
  /**
   * How many fraction digits this currency actually has.
   *
   * IT IS NOT ALWAYS TWO, and assuming it was is a real refusal in both
   * directions: this form hard-coded "at most two decimal places", which lets a
   * customer submit `1000.50` to a zero-decimal deployment for the service to
   * refuse at the last step, and refuses a legitimate `1.005` on a three-decimal
   * one. The scale is on the schedule precisely so a client does not have to
   * know the currency table.
   */
  minorUnitScale: number;
  feeRateNumerator: number;
  feeRateDenominator: number;
  roundingMode: string;
  collectsTax: boolean;
  feeScheduleId: string;
  feeScheduleVersion: number;
}

/**
 * purchaseBounds reads the schedule off a credits response, or answers null.
 *
 * NULL HAS ONE MEANING FOR THE CALLER — "this screen cannot price a purchase
 * right now" — and it is produced by two situations that are worth naming here
 * even though they collapse:
 *
 *   - The service OMITTED `purchase`. No active fee schedule covers this
 *     deployment's currency, so it genuinely cannot sell credit; the balance is
 *     still readable, which is why the omission is not an error on the response.
 *   - The service sent LIMITS this app cannot use — an amount that is not a
 *     plain decimal, a maximum below the minimum, a currency that is not three
 *     letters, or a minor-unit scale that is not a plausible number of fraction
 *     digits. The scale is in that list rather than defaulted because it decides
 *     which amounts are WELL FORMED, so guessing it wrong refuses purchases the
 *     service would take and accepts ones it will not.
 *
 * Both are null rather than "fall back to something plausible", because the
 * fallback IS the bug: a form that validates against numbers it invented admits
 * purchases the service refuses and refuses purchases it would have taken, and
 * the customer is told a rule nobody enforces.
 *
 * AN UNUSABLE RATE IS NOT ONE OF THEM. What may be bought and what it costs on
 * top are two separate statements, and a schedule whose rate this app cannot
 * render still says exactly what the service will accept — so the bounds
 * survive and only the fee note goes quiet. Collapsing the two would stop a
 * deployment selling over a number that appears in one line of help text.
 */
export function purchaseBounds(
  credits: BillingCredits | null | undefined,
): PurchaseBounds | null {
  const raw = credits?.purchase;
  if (!raw) return null;

  // A SHAPE CHECK, not a membership test. This app carries no ISO-4217 table
  // and should not: the service names the unit and a three-letter code is all
  // this needs to render a symbol and echo the value back on the wire. `ZZZ`
  // would pass, and would render as "ZZZ 25.00" — the unknown-unit path, which
  // is the correct answer for a code nobody here recognises anyway. `stringOr`
  // guards the `.trim()` because nothing about a response at runtime is
  // guaranteed to match its declared type.
  const currency = (
    stringOr(raw.currency) ||
    stringOr(credits?.currency) ||
    ""
  ).trim();
  if (!/^[A-Za-z]{3}$/.test(currency)) return null;

  // THE SCALE DECIDES WHICH AMOUNTS ARE WELL FORMED, so an unusable one is not
  // something to default past — 0 to 12 is the range the backend's own money
  // type accepts, and anything outside it means this app cannot state the rule
  // the service will enforce.
  const scale = raw.minor_unit_scale;
  if (!Number.isInteger(scale) || scale < 0 || scale > 12) return null;

  // AN AMOUNT THAT ARRIVED AS A NUMBER IS ALREADY DAMAGED, so it is refused
  // rather than stringified. A JSON number is an IEEE-754 double in every
  // mainstream parser — the digits may have been lost BEFORE this code ran, and
  // `String(...)` would reconstruct plausible-looking ones from the survivor.
  // The wire contract is a decimal string precisely so this cannot happen; a
  // response that broke the contract does not get a second chance at looking
  // like it kept it.
  if (
    typeof raw.min_amount !== "string" ||
    typeof raw.max_amount !== "string" ||
    typeof raw.min_fee !== "string"
  ) {
    return null;
  }
  const min = raw.min_amount.trim();
  const max = raw.max_amount.trim();
  const fee = raw.min_fee.trim();
  if (![min, max, fee].every((v) => PLAIN_DECIMAL.test(v))) return null;
  // A schedule whose maximum is below its minimum admits nothing at all, and
  // reporting "between $500 and $5" to a customer is worse than reporting that
  // the price list cannot be read.
  if (compareDecimal(min, max) > 0) return null;

  const numerator = raw.fee_rate_numerator;
  const denominator = raw.fee_rate_denominator;
  const rateUsable =
    Number.isSafeInteger(numerator) &&
    Number.isSafeInteger(denominator) &&
    numerator >= 0 &&
    denominator > 0;

  return {
    currency: currency.toUpperCase(),
    minAmount: min,
    maxAmount: max,
    minFee: fee,
    minorUnitScale: scale,
    // A rate this app cannot use is zeroed rather than guessed, and `feeNote`
    // then says nothing about the fee instead of naming a made-up percentage.
    // The BOUNDS are still honoured: what may be bought and what it costs are
    // two separate statements, and losing the second is no reason to stop
    // making the first.
    feeRateNumerator: rateUsable ? numerator : 0,
    feeRateDenominator: rateUsable ? denominator : 0,
    roundingMode: raw.rounding_mode ?? "",
    collectsTax: raw.collects_tax === true,
    feeScheduleId: raw.fee_schedule_id ?? "",
    feeScheduleVersion: raw.fee_schedule_version ?? 0,
  };
}

/**
 * feeNote publishes the fee the service will actually charge — "5.5% (min
 * $0.80)" — or null when it cannot be stated exactly.
 *
 * THE PERCENTAGE IS RECONSTRUCTED FROM THE RATIONAL, never round-tripped
 * through a decimal string. A rate this app cannot write out EXACTLY — because
 * its decimal does not terminate, or terminates beyond the digits this is
 * willing to print — is refused rather than rounded to something plausible. A
 * fee is the part of a purchase a customer did not ask for; stating it
 * approximately as though it were exact is precisely the kind of small lie this
 * screen exists not to tell.
 *
 * The MINIMUM still gets published when the rate cannot be: "at least $0.80" is
 * a true thing to say about a fee whose rate this app will not name.
 */
export function feeNote(bounds: PurchaseBounds | null): string | null {
  if (!bounds) return null;
  const percent = ratePercent(bounds.feeRateNumerator, bounds.feeRateDenominator);
  const hasMinFee = isPositiveAmount(bounds.minFee);
  if (!percent && !hasMinFee) return null;

  const minFee = `minimum ${formatAmount(bounds.minFee, bounds.currency)}`;
  const tax = bounds.collectsTax ? ", plus tax" : "";
  if (!percent) return `A processing fee of ${minFee} is added to the payment${tax}.`;
  if (!hasMinFee) {
    return `A processing fee of ${percent} is added to the payment${tax}.`;
  }
  return `A processing fee of ${percent} (${minFee}) is added to the payment${tax}.`;
}

/**
 * ratePercent renders `numerator * 100 / denominator` as an exact percentage, or
 * null when it does not terminate within `maxDigits` fraction digits.
 *
 * BigInt rather than a double, for the RANGE rather than for any one rate. The
 * fields are int64 and a schedule is free to use them — a numerator past 2^53
 * loses digits the moment it becomes a `Number`, and the division then answers
 * confidently with a percentage that is not the one finance ratified. (5.5% in
 * particular divides out exactly in binary; the point is that this must not
 * depend on which rate happens to be configured.)
 *
 * Returning null rather than rounding is the other half: "≈33.33%" is a number
 * the service will never charge, and a customer reconciling a receipt against it
 * finds a discrepancy this app invented.
 */
function ratePercent(
  numerator: number,
  denominator: number,
  maxDigits = 6,
): string | null {
  if (!Number.isSafeInteger(numerator) || !Number.isSafeInteger(denominator)) {
    return null;
  }
  if (denominator <= 0 || numerator < 0) return null;

  const den = BigInt(denominator);
  let remainder = BigInt(numerator) * 100n;
  const whole = remainder / den;
  remainder %= den;

  let fraction = "";
  for (let i = 0; i < maxDigits && remainder !== 0n; i++) {
    remainder *= 10n;
    fraction += (remainder / den).toString();
    remainder %= den;
  }
  // Still something left over: the decimal does not terminate at a width this
  // app is willing to print, so it says nothing rather than something rounded.
  if (remainder !== 0n) return null;

  fraction = fraction.replace(/0+$/, "");
  return fraction ? `${whole}.${fraction}%` : `${whole}%`;
}

/**
 * compareDecimal orders two non-negative plain decimal strings WITHOUT parsing.
 *
 * Returns -1, 0 or 1. `Number("25.55")` is not 25.55 — it is the nearest double,
 * and every comparison against it inherits that error. The invariant this file
 * states everywhere else ("the amount stays a decimal string all the way to the
 * wire") has to hold here too, or it is not an invariant: a bound checked on a
 * rounded value admits or refuses amounts the backend would not.
 *
 * Both inputs must already match /^\d+(\.\d+)?$/.
 */
function compareDecimal(a: string, b: string): number {
  const [aInt, aFrac = ""] = a.split(".");
  const [bInt, bFrac = ""] = b.split(".");

  // Integer parts: longer (after stripping leading zeros) is larger; equal
  // length compares lexicographically, which for equal-length digit strings is
  // exactly numeric order.
  const ai = aInt.replace(/^0+(?=\d)/, "");
  const bi = bInt.replace(/^0+(?=\d)/, "");
  if (ai.length !== bi.length) return ai.length < bi.length ? -1 : 1;
  if (ai !== bi) return ai < bi ? -1 : 1;

  // Fractional parts: pad to equal length so the same lexicographic rule holds.
  const width = Math.max(aFrac.length, bFrac.length);
  const af = aFrac.padEnd(width, "0");
  const bf = bFrac.padEnd(width, "0");
  if (af === bf) return 0;
  return af < bf ? -1 : 1;
}

/**
 * CANNOT_QUOTE is what a customer is told when there is no schedule this screen
 * can price against.
 *
 * IT DOES NOT NAME A CAUSE, deliberately. From here "the service published no
 * schedule" and "the service published one this app cannot use" are the same
 * fact — nobody on this screen can tell them apart, and a message that picked
 * one would be guessing at a deployment's state in front of a customer.
 *
 * It is a refusal, not a degraded mode. The alternative — validating against
 * this build's own idea of the limits — produces a form that accepts amounts the
 * service will reject at the last step, after the customer has committed to the
 * purchase, and rejects amounts it would have taken. A screen that says "not
 * right now" is worse to read and better to trust.
 */
export const CANNOT_QUOTE =
  "No usable purchase limits are available, so this screen cannot say what a " +
  "valid amount is or what it would cost. Nothing has been sent. Try again " +
  "shortly, or contact support if it persists.";

/**
 * validateAmount checks the shape a purchase must have, ON THE STRING, against
 * the bounds THE SERVICE PUBLISHED.
 *
 * Returns the reason it is unacceptable, or null. The amount stays a decimal
 * string all the way to the wire — parsing it to a number, even briefly, even
 * only to validate, would round the value the customer is about to be charged.
 *
 * `bounds` is a parameter rather than a module constant because the rule is the
 * billing service's, not this build's: it arrives on the credits response, it
 * can change between two reads, and a validator holding its own copy is one that
 * disagrees with the service the moment finance ratifies a new schedule.
 *
 * A NULL `bounds` REFUSES EVERY AMOUNT, including ones that happen to be well
 * formed. There is no such thing as a valid amount when nothing has said what
 * valid means.
 */
export function validateAmount(
  raw: string,
  bounds: PurchaseBounds | null,
): string | null {
  if (!bounds) return CANNOT_QUOTE;
  const trimmed = raw.trim();
  if (trimmed === "") return "Enter an amount.";
  // THE PRECISION RULE IS THE SCHEDULE'S, not two digits. A hard-coded two
  // accepted `1000.50` on a zero-decimal currency — for the service to refuse it
  // after the customer had committed — and refused a perfectly good `1.005` on a
  // three-decimal one. Built as a string pattern rather than a numeric check,
  // because the amount must not be parsed even to validate it.
  if (!fractionRule(bounds.minorUnitScale).test(trimmed)) {
    // "dollars and cents" was a claim about the unit, and the POST carries the
    // service's own currency — so the example is rendered in it, to the number
    // of digits that currency actually has.
    return (
      `Enter a plain amount ${describeScale(bounds.minorUnitScale)}, for ` +
      `example ${formatAmount("25", bounds.currency, 0)}` +
      (bounds.minorUnitScale > 0
        ? ` or ${formatAmount("25", bounds.currency, Math.min(2, bounds.minorUnitScale))}.`
        : ".")
    );
  }
  if (compareDecimal(trimmed, bounds.minAmount) < 0) {
    return `The minimum purchase is ${formatAmount(bounds.minAmount, bounds.currency, 0)}.`;
  }
  if (compareDecimal(trimmed, bounds.maxAmount) > 0) {
    return `The maximum purchase is ${formatAmount(bounds.maxAmount, bounds.currency, 0)}.`;
  }
  return null;
}

/** fractionRule is the well-formed-amount pattern for one minor-unit scale. */
function fractionRule(scale: number): RegExp {
  return scale <= 0 ? /^\d+$/ : new RegExp(`^\\d+(\\.\\d{1,${scale}})?$`);
}

/**
 * describeScale says the precision rule in words, EXPORTED through
 * `validateAmount` and `amountHelp` so the message a customer reads before
 * typing and the message they read after are the same rule.
 */
export function describeScale(scale: number): string {
  if (scale <= 0) return "with no decimal places";
  if (scale === 1) return "with at most one decimal place";
  if (scale === 2) return "with at most two decimal places";
  return `with at most ${scale} decimal places`;
}
