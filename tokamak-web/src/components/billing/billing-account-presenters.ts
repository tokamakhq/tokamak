// The truth-y states of the self-serve half of the billing screen — saved
// cards, auto top-up, receipts, the Spend tab and the personal-account copy —
// as pure functions, in the same idiom as billing-presenters.ts: decided here,
// tested without a DOM, and never derived inline from a truthy check.

import {
  explainRefusal,
  formatAmount,
  isPositiveAmount,
  validateAmount,
  type PurchaseBounds,
  type RefusalExplanation,
  type WalletTone,
} from "./billing-presenters";
import { apiOrigin } from "@/lib/api-origin";

// ── Whose money is it ───────────────────────────────────────────────────────

/**
 * BillingCopy is the handful of nouns that change when the active organization
 * is a PERSONAL account. A self-serve user has no colleagues and no
 * "organization" they would recognise by that name; telling them credit is
 * "shared by everyone in the organization" describes a thing that does not
 * exist. The org-shaped copy is the default because a gateway that predates
 * `is_personal` never sends it.
 */
export interface BillingCopy {
  /** "your account" | "your organization" */
  owner: string;
  /** "Your account's" | "Your organization's" */
  ownerPossessive: string;
  /** "this account" | "this organization" */
  thisOwner: string;
  pageDescription: string;
  addCreditHint: string;
  historyHint: string;
  cannotViewTitle: string;
}

export function billingCopy(isPersonal: boolean): BillingCopy {
  if (isPersonal) {
    return {
      owner: "your account",
      ownerPossessive: "Your account's",
      thisOwner: "this account",
      pageDescription:
        "Prepaid credit for your account.",
      addCreditHint: "Credit is prepaid and spent by your own API keys.",
      historyHint: "Your purchases, newest first, wherever they were made.",
      cannotViewTitle: "You cannot view billing for this account",
    };
  }
  return {
    owner: "your organization",
    ownerPossessive: "Your organization's",
    thisOwner: "this organization",
    pageDescription:
      "Prepaid credit for your organization.",
    addCreditHint: "Credit is prepaid and shared by everyone in the organization.",
    historyHint: "Purchases for this organization, newest first, wherever they were made.",
    cannotViewTitle: "You cannot view this organization's billing",
  };
}

/**
 * isPersonalOrganization reads the flag off the active organization. It is
 * `=== true` on purpose: absent (an older gateway) and false both mean the
 * org-shaped copy.
 */
export function isPersonalOrganization(
  org: { is_personal?: boolean } | null | undefined,
): boolean {
  return org?.is_personal === true;
}

// ── Saved cards ─────────────────────────────────────────────────────────────

export interface CardRow {
  id: string;
  /** The card's handle at its provider (Stripe `pm_…`, Airwallex consent `cst_…`). */
  providerId: string;
  provider: string;
  /** "Visa ending 4242" */
  label: string;
  /** "Expires 12/2030", or a warning when the card has expired. */
  expiry: string;
  expired: boolean;
  isDefault: boolean;
}

const BRAND_NAMES: Record<string, string> = {
  visa: "Visa",
  mastercard: "Mastercard",
  master: "Mastercard",
  amex: "American Express",
  americanexpress: "American Express",
  discover: "Discover",
  diners: "Diners Club",
  dinersclub: "Diners Club",
  jcb: "JCB",
  unionpay: "UnionPay",
  cup: "UnionPay",
  maestro: "Maestro",
};

/**
 * cardBrandName spells a provider's brand code the way a customer reads it.
 * Stripe's codes are lowercase (`visa`, `amex`); Airwallex's arrive upper- or
 * mixed-case and sometimes spelled out (`VISA`, `MASTERCARD`, `American Express`,
 * `Diners Club`, `UnionPay`) — plan §10 Q8 — so the lookup is case-insensitive
 * and knows the spelled-out forms too. An unknown code is shown as-is.
 */
export function cardBrandName(brand: string | null | undefined): string {
  const raw = (brand ?? "").trim();
  if (!raw) return "Card";
  const key = raw.toLowerCase().replace(/[\s_-]+/g, "");
  return BRAND_NAMES[key] ?? raw;
}

/**
 * paymentProviderName spells a provider for a customer. Shown beside a saved
 * card so that, in a deployment with two providers, two "Visa ending 4242"
 * rows can be told apart — and a support request naming "my Airwallex card"
 * is actionable from the screen.
 */
export function paymentProviderName(provider: string | null | undefined): string {
  switch ((provider ?? "").trim().toLowerCase()) {
    case "stripe":
      return "Stripe";
    case "airwallex":
      return "Airwallex";
    case "":
      return "";
    default:
      return provider!.trim();
  }
}

/** cardLabel is "Visa ending 4242" — or just the brand when last4 is missing. */
export function cardLabel(
  card: { brand?: string | null; last4?: string | null } | null | undefined,
): string {
  if (!card) return "No card";
  const brand = cardBrandName(card.brand);
  const last4 = (card.last4 ?? "").trim();
  return last4 ? `${brand} ending ${last4}` : brand;
}

/**
 * cardRow flattens one saved card. `now` is a parameter so the expiry check is
 * testable; an expired card is still LISTED — it is the customer's to remove —
 * but is labelled, because an auto top-up that will charge it is going to fail.
 */
export function cardRow(card: BillingPaymentMethod, now: Date = new Date()): CardRow {
  const month = Number.isInteger(card.exp_month) ? card.exp_month : 0;
  const year = Number.isInteger(card.exp_year) ? card.exp_year : 0;
  const hasExpiry = month >= 1 && month <= 12 && year > 0;
  // A card is valid THROUGH its expiry month, so it expires at the start of
  // the following month.
  const expired = hasExpiry && new Date(year, month, 1).getTime() <= now.getTime();
  const mm = String(month).padStart(2, "0");
  return {
    id: card.payment_method_id,
    providerId: card.provider_payment_method_id || card.stripe_payment_method_id,
    provider: card.provider || "stripe",
    label: cardLabel(card),
    expiry: !hasExpiry
      ? "Expiry unknown"
      : expired
        ? `Expired ${mm}/${year}`
        : `Expires ${mm}/${year}`,
    expired,
    isDefault: card.is_default === true,
  };
}

/**
 * explainCardRemoval turns the DELETE refusal into words.
 *
 * The 409 is the one case with a specific meaning — auto top-up is on and this
 * is the last card — and the remedy is a choice, not a retry: turn auto top-up
 * off, or add another card first. Anything else is reported as itself.
 */
/**
 * explainCardDefault explains a failed "make this the default" click. It is a
 * separate function from explainCardRemoval on purpose: both actions used to
 * write the same error slot and the screen ran everything through the removal
 * copy, so a customer whose default-change failed was told the card "could not
 * be removed" — false, and confusing about what they had just tried to do.
 */
export function explainCardDefault(error: unknown): { title: string; detail: string } | null {
  if (error == null) return null;
  const refusal = explainRefusal(error);
  const status = (error as { status?: number }).status;
  if (status === 409) {
    return {
      title: "This card cannot be made the default",
      detail:
        refusal?.detail ||
        "The billing service refused: the card may have been removed, or it is not attached to this account any more.",
    };
  }
  return {
    title: "The default card could not be changed",
    detail:
      refusal?.detail ||
      (error instanceof Error ? error.message : "The billing service could not be reached."),
  };
}

/**
 * explainCardAction routes a card action's error to the explanation for the
 * action that failed. `kind` comes from the store, which records which verb it
 * was running when the error arrived.
 */
export function explainCardAction(
  error: unknown,
  kind: "remove" | "default" | null,
  autoTopupEnabled: boolean,
): { title: string; detail: string } | null {
  if (error == null) return null;
  if (kind === "default") return explainCardDefault(error);
  return explainCardRemoval(error, autoTopupEnabled);
}

export function explainCardRemoval(
  error: unknown,
  autoTopupEnabled: boolean,
): { title: string; detail: string; code: "last_card_auto_topup" | "other" } | null {
  if (error == null) return null;
  const status = (error as { status?: number }).status;
  const refusal = explainRefusal(error);
  if (status === 409) {
    return {
      code: "last_card_auto_topup",
      title: "This card cannot be removed yet",
      detail:
        (autoTopupEnabled
          ? "Auto top-up is on and this is the only card it could charge. "
          : "The billing service refused because auto top-up still depends on it. ") +
        "Turn auto top-up off, or add another card and make it the default, " +
        "then remove this one." +
        (refusal?.detail ? ` (${refusal.detail})` : ""),
    };
  }
  return {
    code: "other",
    title: "The card could not be removed",
    detail:
      refusal?.detail ||
      (error instanceof Error
        ? error.message
        : "The billing service could not be reached."),
  };
}

// ── Auto top-up ─────────────────────────────────────────────────────────────

export interface AutoTopupState {
  kind: "off" | "on" | "disabled_by_service" | "no_card";
  tone: WalletTone;
  title: string;
  detail: string;
}

/**
 * AUTO_TOPUP_AMOUNT_NOT_PURCHASABLE is the `disabled_reason` the billing job
 * writes when it switched a rule off because the stored amount is one the fee
 * schedule now refuses (billing's AutoTopupDisabledAmountNotPurchasable). Every
 * other reason is a provider decline code.
 */
export const AUTO_TOPUP_AMOUNT_NOT_PURCHASABLE = "amount_not_purchasable";

/**
 * autoTopupState is what the rule is doing right now.
 *
 * THE SERVICE'S OWN DISABLING OUTRANKS THE FLAG. A rule the service switched off
 * after repeated failures reports `enabled: false` AND a `disabled_reason`, and
 * rendering that as a plain "off" hides the one fact the customer needs — that
 * it WAS on and stopped working. "No card" is the other state worth naming: the
 * switch is going to be refused, so the screen says why before the click.
 */
export function autoTopupState(
  rule: BillingAutoTopup | null,
  hasDefaultCard: boolean,
  currency: string | null | undefined,
): AutoTopupState | null {
  if (!rule) return null;
  const reason = rule.disabled_reason?.trim();
  if (!rule.enabled && reason) {
    // TWO KINDS OF REASON, TWO REMEDIES. A decline code is the provider's word
    // about the card. `amount_not_purchasable` is ours: the fee schedule was
    // tightened after the rule was set and the stored amount can no longer be
    // sold, so telling this customer to fix their card sends them to the wrong
    // place — the amount is what has to change.
    if (reason === AUTO_TOPUP_AMOUNT_NOT_PURCHASABLE) {
      return {
        kind: "disabled_by_service",
        tone: "blocked",
        title: "Auto top-up was turned off",
        detail:
          `The amount ${formatAmount(rule.amount, currency)} can no longer be bought under the ` +
          "current pricing. Choose a new amount, then turn it back on.",
      };
    }
    const failures = Number.isInteger(rule.failures) ? rule.failures : 0;
    return {
      kind: "disabled_by_service",
      tone: "blocked",
      title: "Auto top-up was turned off",
      detail:
        reason +
        (failures > 0
          ? ` (${failures} failed ${failures === 1 ? "attempt" : "attempts"}).`
          : ".") +
        " Fix the card, then turn it back on.",
    };
  }
  if (rule.enabled) {
    return {
      kind: "on",
      tone: "ok",
      title: "Auto top-up is on",
      detail:
        `When your available credit falls below ${formatAmount(rule.threshold, currency)}, ` +
        `${formatAmount(rule.amount, currency)} of credit is bought automatically` +
        (rule.default_payment_method
          ? ` and charged to ${cardLabel(rule.default_payment_method)}.`
          : "."),
    };
  }
  if (!hasDefaultCard) {
    return {
      kind: "no_card",
      tone: "warning",
      title: "Auto top-up needs a saved card",
      detail:
        "Add a default card to use auto top-up.",
    };
  }
  return {
    kind: "off",
    tone: "warning",
    title: "Auto top-up is off",
    detail:
      "Your balance is not refilled automatically. Paid requests are refused " +
      "with HTTP 402 once it runs out.",
  };
}

/**
 * validateAutoTopup checks both amounts against the schedule, ON THE STRING.
 *
 * The purchase amount follows the same rule as a manual purchase — it IS one.
 * The threshold has no schedule to be checked against beyond being a plain
 * POSITIVE decimal at the currency's scale — zero is refused because the rule
 * fires on "available balance below threshold" and a balance is never below
 * zero; a threshold above the top-up amount is still allowed (top up $50
 * whenever below $100 is a legitimate rule), so nothing compares the two.
 */
export function validateAutoTopup(
  threshold: string,
  amount: string,
  bounds: PurchaseBounds | null,
): { threshold: string | null; amount: string | null } {
  const amountError = validateAmount(amount, bounds);
  let thresholdError: string | null = null;
  const t = threshold.trim();
  if (!bounds) {
    thresholdError = amountError;
  } else if (t === "") {
    thresholdError = "Enter a threshold.";
  } else if (!thresholdRule(bounds.minorUnitScale).test(t)) {
    thresholdError =
      bounds.minorUnitScale <= 0
        ? "Enter a whole amount, with no decimal places."
        : `Enter a plain amount with at most ${bounds.minorUnitScale} decimal places.`;
  } else if (Number(t) === 0) {
    // A rule at zero can never fire: the top-up is bought when the AVAILABLE
    // balance falls below the threshold, and a balance is never below zero.
    // The service refuses it too (400); saying so here spares the round trip.
    thresholdError = "Enter a threshold above zero: the top-up is bought when the balance falls below it.";
  }
  return { threshold: thresholdError, amount: amountError };
}

function thresholdRule(scale: number): RegExp {
  return scale <= 0 ? /^\d+$/ : new RegExp(`^\\d+(\\.\\d{1,${scale}})?$`);
}

/**
 * estimateGross reproduces the service's quote for a PRINCIPAL:
 *
 *   fee   = max(round(principal × num/den, mode), min_fee)
 *   gross = principal + fee            (tax, if collected, is added at charge)
 *
 * IN MINOR UNITS, WITH BigInt, and only for a well-formed amount at the
 * schedule's scale — so nothing here goes through a double. It answers null
 * rather than an approximation when the schedule's rate is unusable (the
 * bounds zero it) or the amount is not one the service would take; the caller
 * then says "the fee is added" without naming a figure it cannot vouch for.
 * Used to tell the customer what an auto top-up will actually charge, which is
 * not the amount they typed.
 */
/**
 * editableAmount renders a ledger amount for a TEXT INPUT.
 *
 * Money crosses the wire as `numeric(24,12)` — "25.000000000000",
 * "0.000000000000" — which is right for arithmetic and wrong for a form field.
 * Seeding an input with it put "$ 0.000000000000" in front of the customer, and
 * typing "5" into that produced "0.000000000005": an amount the validator then
 * refused for having more than two decimals, with a disabled Save button and no
 * explanation the customer could act on.
 *
 * An unset policy (zero, empty, absent) renders EMPTY rather than "0", so the
 * placeholder shows and the field reads as "nothing configured" instead of "you
 * chose zero". Otherwise the trailing zeros go and the significant digits stay —
 * trimming is lossless, so a value carrying real precision beyond the currency's
 * scale is shown as it is rather than silently rounded into something the
 * customer never entered.
 */
export function editableAmount(raw: string | undefined | null): string {
  const s = (raw ?? "").trim();
  if (s === "") return "";
  if (!/^-?\d*(\.\d*)?$/.test(s)) return s;
  let out = s;
  if (out.includes(".")) {
    out = out.replace(/0+$/, "").replace(/\.$/, "");
  }
  if (out === "" || out === "-" || Number(out) === 0) return "";
  return out;
}

export function estimateGross(
  principal: string,
  bounds: PurchaseBounds | null,
): { fee: string; gross: string } | null {
  if (!bounds) return null;
  if (validateAmount(principal, bounds) !== null) return null;
  if (bounds.feeRateDenominator <= 0) return null;
  const scale = bounds.minorUnitScale;
  const principalMinor = toMinor(principal.trim(), scale);
  const minFeeMinor = toMinor(bounds.minFee, scale);
  if (principalMinor === null || minFeeMinor === null) return null;

  const num = BigInt(bounds.feeRateNumerator);
  const den = BigInt(bounds.feeRateDenominator);
  const scaled = principalMinor * num;
  let fee = scaled / den;
  const remainder = scaled % den;
  switch (bounds.roundingMode) {
    case "ceil":
      if (remainder !== 0n) fee += 1n;
      break;
    case "floor":
      break;
    default:
      // half_up, and the service's default: up when the remainder is at least
      // half the denominator.
      if (remainder !== 0n && remainder * 2n >= den) fee += 1n;
      break;
  }
  if (fee < minFeeMinor) fee = minFeeMinor;
  return {
    fee: fromMinor(fee, scale),
    gross: fromMinor(principalMinor + fee, scale),
  };
}

/** toMinor turns "12.5" at scale 2 into 1250n, or null if it does not fit. */
/**
 * toMinor converts a decimal amount to minor units, exactly or not at all.
 *
 * TRAILING ZEROS ARE NOT PRECISION. Every amount on this wire is a
 * `numeric(24,12)` string, so the fee schedule's own minimum arrives as
 * "0.800000000000" — twelve fractional digits against a currency whose scale is
 * two. Refusing on digit COUNT rejected that, `estimateGross` returned null for
 * every input, and the fee-and-gross line simply never rendered: the customer
 * was asked to choose a top-up amount with no statement of what the card would
 * be charged. Nothing failed; the sentence was just absent.
 *
 * What must still be refused is a value that genuinely does not fit — a
 * NON-ZERO digit past the scale, like "1.005" at scale 2 — because the only
 * ways to proceed there are to round money silently or to invent a unit, and
 * both are worse than declining to quote.
 */
function toMinor(amount: string, scale: number): bigint | null {
  if (!/^\d+(\.\d+)?$/.test(amount)) return null;
  const [intPart, frac = ""] = amount.split(".");
  const keep = frac.slice(0, scale);
  if (/[1-9]/.test(frac.slice(scale))) return null;
  return BigInt(intPart + keep.padEnd(scale, "0"));
}

function fromMinor(minor: bigint, scale: number): string {
  const digits = minor.toString().padStart(scale + 1, "0");
  if (scale === 0) return digits;
  return `${digits.slice(0, -scale)}.${digits.slice(-scale)}`;
}

export type AutoTopupRefusal = Omit<RefusalExplanation, "action"> & {
  action?: "add_card" | "top_up" | "view_balance";
};

/**
 * explainAutoTopupRefusal names the one refusal the PUT can give that a customer
 * can act on: a 422 while ENABLING means "no default card" — the service's rule
 * — and the remedy is a link to the cards section, not a retry. Anything else is
 * the backend's own words under a title that says what was being attempted.
 */
export function explainAutoTopupRefusal(
  error: unknown,
  wasEnabling: boolean,
): AutoTopupRefusal | null {
  if (error == null) return null;
  const base = explainRefusal(error);
  if (!base) {
    return {
      code: "",
      title: "Auto top-up could not be saved",
      detail:
        error instanceof Error
          ? error.message
          : "The billing service could not be reached. Nothing was changed.",
      retryable: true,
    };
  }
  const status = (error as { status?: number }).status;
  if (status === 422 && wasEnabling) {
    return {
      ...base,
      title: "Add a card before turning auto top-up on",
      detail:
        base.detail ||
        "The billing service needs a default card to charge. Save one and make it the default.",
      action: "add_card",
      actionLabel: "Go to saved cards",
    };
  }
  return {
    ...base,
    title:
      base.title === "Request refused" ? "Auto top-up could not be saved" : base.title,
  };
}

// ── Receipts ────────────────────────────────────────────────────────────────

/**
 * receiptLink picks the receipt a purchase row links to: the Tokamak one when
 * the service issued it (it always does for a settled purchase, MP-14), the
 * provider's otherwise, and none when neither exists or the URL is not one this
 * app will open. It opens in a new tab with `rel="noopener noreferrer"`, so the
 * check here is about not rendering a `javascript:` or `data:` link — and an
 * `http:` receipt is still refused off loopback, because a receipt names the
 * card and the amount.
 */
export function receiptLink(
  deposit: Pick<BillingDeposit, "receipt_url" | "tokamak_receipt_url">,
): { href: string; label: string; source: "tokamak" | "provider" } | null {
  const tokamak = safeReceiptUrl(deposit.tokamak_receipt_url);
  if (tokamak) return { href: tokamak, label: "Receipt", source: "tokamak" };
  const provider = safeReceiptUrl(deposit.receipt_url);
  if (provider) return { href: provider, label: "Receipt", source: "provider" };
  return null;
}

function safeReceiptUrl(raw: string | undefined): string | null {
  if (!raw) return null;
  let parsed: URL;
  try {
    // OUR OWN receipt arrives as an API PATH ("/v1/billing/deposits/…/receipt"),
    // not an absolute URL, because the service does not know the origin a
    // browser reached it on. Parsed bare, that throws and the link silently
    // disappeared — the purchase row simply had no receipt, which reads as "no
    // receipt exists" rather than "the client dropped it". A leading-slash path
    // is resolved against the API base; anything else is still parsed as
    // absolute and still has to clear the scheme check below.
    parsed = raw.startsWith("/") ? new URL(raw, apiOrigin()) : new URL(raw);
  } catch {
    return null;
  }
  if (parsed.protocol === "https:") return parsed.toString();
  if (parsed.protocol === "http:") {
    const h = parsed.hostname.toLowerCase();
    if (h === "localhost" || h === "127.0.0.1" || h === "[::1]") {
      return parsed.toString();
    }
  }
  return null;
}

// ── Spend ───────────────────────────────────────────────────────────────────

export type SettlementState =
  | "settled"
  | "reserved"
  | "released"
  | "unbilled"
  | "failed"
  | "unknown";

export interface SpendRow {
  id: string;
  createdAt: string;
  model: string;
  provider: string;
  tokens: number;
  /** Rendered from the decimal string — never a Number. "—" when unreadable. */
  costLabel: string;
  settlement: SettlementState;
  settlementLabel: string;
  tone: WalletTone;
}

/**
 * costString is the ONE place a usage cost is coerced to a decimal string.
 *
 * `estimated_cost_usd` is typed `string | number` because older rows arrive as
 * JSON numbers. A number is already a double — the digits may be gone — so it
 * is rendered from its own decimal spelling rather than re-parsed, and nothing
 * else in this file ever calls `Number()` on money.
 */
export function costString(raw: string | number | null | undefined): string | null {
  if (typeof raw === "string") return raw.trim() || null;
  if (typeof raw === "number" && Number.isFinite(raw)) {
    // Exponent notation ("1e-7") is not a decimal string formatAmount reads.
    const s = raw.toString();
    return /^-?\d+(\.\d+)?$/.test(s) ? s : raw.toFixed(12);
  }
  return null;
}

/**
 * settlementOf classifies the billing state of one generation. A status this
 * build has not learned is "unknown" — reported as itself, never as settled.
 */
export function settlementOf(raw: string | null | undefined): SettlementState {
  switch ((raw ?? "").trim().toLowerCase()) {
    case "settled":
    case "captured":
      return "settled";
    case "reserved":
    case "held":
    case "pending":
      return "reserved";
    case "released":
    case "voided":
      return "released";
    case "unbilled":
    case "free":
    case "shadow":
    case "":
      return "unbilled";
    case "failed":
    case "refused":
      return "failed";
    default:
      return "unknown";
  }
}

const SETTLEMENT_LABEL: Record<SettlementState, { label: string; tone: WalletTone }> = {
  settled: { label: "Settled", tone: "ok" },
  reserved: { label: "Held", tone: "warning" },
  released: { label: "Released", tone: "ok" },
  unbilled: { label: "Not billed", tone: "ok" },
  failed: { label: "Failed", tone: "blocked" },
  unknown: { label: "Unknown", tone: "warning" },
};

export function spendRow(
  row: GenerationRow,
  currency: string | null | undefined = "USD",
): SpendRow {
  const settlement = settlementOf(row.billing_status);
  const { label, tone } = SETTLEMENT_LABEL[settlement];
  return {
    id: row.request_id || String(row.id),
    createdAt: row.created_at,
    model: row.model || "—",
    provider: row.provider || "",
    tokens: Number.isFinite(row.total_tokens) ? row.total_tokens : 0,
    costLabel: formatAmount(costString(row.estimated_cost_usd), currency, 2),
    settlement,
    settlementLabel:
      settlement === "unknown" && row.billing_status ? row.billing_status : label,
    tone,
  };
}

export interface DailySpendRow {
  date: string;
  requests: number;
  tokens: number;
  costLabel: string;
}

export function dailySpendRow(
  day: DailyAggregate,
  currency: string | null | undefined = "USD",
): DailySpendRow {
  return {
    date: day.date,
    requests: day.request_count ?? 0,
    tokens: day.total_tokens ?? 0,
    costLabel: formatAmount(costString(day.estimated_cost_usd), currency, 2),
  };
}

/**
 * sumDecimal adds decimal strings EXACTLY, so a period total is the sum of its
 * rows and not the nearest double to it. Anything unreadable is skipped and
 * counted, so the caller can say the total is partial.
 */
export function sumDecimal(values: Array<string | null | undefined>): {
  total: string;
  skipped: number;
} {
  let scale = 0;
  const parsed: Array<[boolean, string, string]> = [];
  let skipped = 0;
  for (const raw of values) {
    const s = (raw ?? "").trim();
    if (!/^-?\d+(\.\d+)?$/.test(s)) {
      if (raw != null && raw !== "") skipped++;
      continue;
    }
    const negative = s.startsWith("-");
    const [i, f = ""] = (negative ? s.slice(1) : s).split(".");
    scale = Math.max(scale, f.length);
    parsed.push([negative, i, f]);
  }
  let total = 0n;
  for (const [negative, i, f] of parsed) {
    const minor = BigInt(i + f.padEnd(scale, "0"));
    total += negative ? -minor : minor;
  }
  const negative = total < 0n;
  const digits = (negative ? -total : total).toString().padStart(scale + 1, "0");
  const body =
    scale === 0 ? digits : `${digits.slice(0, -scale)}.${digits.slice(-scale)}`;
  return { total: `${negative ? "-" : ""}${body}`, skipped };
}

/** hasPositiveCost hides zero rows in summaries. */
export function hasPositiveCost(raw: string | number | null | undefined): boolean {
  return isPositiveAmount(costString(raw));
}

/**
 * AutoTopupAction is what the customer just did on the card. The switch does
 * two of them; the "Save amounts" button does the third. They are three
 * different requests, and collapsing them into a boolean is how "Save amounts"
 * came to discard the figures it was saving (below).
 */
export type AutoTopupAction = "enable" | "disable" | "save_amounts";

/**
 * autoTopupUpdate is the body of the PUT for one action.
 *
 * TURNING SOMETHING OFF MUST NOT BE BLOCKED BY VALIDATION OF THE THING BEING
 * TURNED OFF — the service's own rule (autotopup.go), which this form once
 * broke one layer up: `save()` ran validateAutoTopup for both directions, so
 * with the fee schedule unquotable, the stored figures outside a since-changed
 * schedule, or a half-typed draft in the fields, clicking the visible, enabled
 * "On" switch did nothing at all. A DISABLE therefore sends NO figures: the
 * service keeps the stored ones, and nothing about the draft or the quote can
 * stand between the customer and the off switch.
 *
 * THAT SHORT-CIRCUIT IS FOR THE SWITCH ONLY. The first cut keyed it on the
 * rule's current state, so "Save amounts" while the rule was OFF — the ordinary
 * first-time setup — went down the disable path, sent empty figures, got a 200
 * back with the unchanged rule, and cleared the draft: the customer typed 5 and
 * 20, saw no error, and had saved nothing. Saving amounts sends the trimmed
 * draft WITH the rule's current on/off state, and the caller validates it,
 * because figures being saved are figures being asserted whether or not the
 * rule is armed. An ENABLE sends the trimmed draft too, validated.
 */
export function autoTopupUpdate(
  action: AutoTopupAction,
  draft: { threshold: string; amount: string },
  currentlyEnabled: boolean,
): BillingAutoTopupUpdate {
  switch (action) {
    case "disable":
      return { enabled: false, threshold: "", amount: "" };
    case "enable":
      return { enabled: true, threshold: draft.threshold.trim(), amount: draft.amount.trim() };
    case "save_amounts":
      return {
        enabled: currentlyEnabled,
        threshold: draft.threshold.trim(),
        amount: draft.amount.trim(),
      };
  }
}

/**
 * autoTopupActionNeedsValidFigures says whether an action may proceed with an
 * invalid draft. Only the off switch may: everything else is asserting the
 * figures it carries.
 */
export function autoTopupActionNeedsValidFigures(action: AutoTopupAction): boolean {
  return action !== "disable";
}
