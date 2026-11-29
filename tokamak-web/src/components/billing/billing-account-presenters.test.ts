import { describe, expect, it } from "vitest";

import {
  autoTopupActionNeedsValidFigures,
  autoTopupState,
  autoTopupUpdate,
  billingCopy,
  cardBrandName,
  cardLabel,
  cardRow,
  costString,
  dailySpendRow,
  editableAmount,
  estimateGross,
  explainAutoTopupRefusal,
  explainCardAction,
  explainCardDefault,
  explainCardRemoval,
  isPersonalOrganization,
  paymentProviderName,
  receiptLink,
  settlementOf,
  spendRow,
  sumDecimal,
  validateAutoTopup,
} from "./billing-account-presenters";
import type { PurchaseBounds } from "./billing-presenters";

const bounds: PurchaseBounds = {
  currency: "USD",
  minAmount: "5",
  maxAmount: "25000",
  minFee: "0.80",
  minorUnitScale: 2,
  feeRateNumerator: 55000,
  feeRateDenominator: 1000000,
  roundingMode: "half_up",
  collectsTax: false,
  feeScheduleId: "fs_1",
  feeScheduleVersion: 1,
};

const card = (over: Partial<BillingPaymentMethod> = {}): BillingPaymentMethod => ({
  payment_method_id: "bpm_1",
  provider: "stripe",
  provider_payment_method_id: "pm_1",
  stripe_payment_method_id: "pm_1",
  brand: "visa",
  last4: "4242",
  exp_month: 12,
  exp_year: 2030,
  is_default: false,
  attached_at: "2026-09-01T00:00:00Z",
  ...over,
});

describe("billingCopy", () => {
  it("says 'your account' for a personal organization and 'your organization' otherwise", () => {
    const personal = billingCopy(true);
    const org = billingCopy(false);
    expect(personal.owner).toBe("your account");
    expect(personal.addCreditHint).not.toMatch(/organization/i);
    expect(personal.pageDescription).not.toMatch(/organization/i);
    expect(org.owner).toBe("your organization");
    expect(org.addCreditHint).toMatch(/organization/);
  });

  it("treats an ABSENT flag as an organization", () => {
    // A gateway that predates personal accounts never sends `is_personal`,
    // and every existing organization must keep the copy it had.
    expect(isPersonalOrganization({})).toBe(false);
    expect(isPersonalOrganization(undefined)).toBe(false);
    expect(isPersonalOrganization({ is_personal: false })).toBe(false);
    expect(isPersonalOrganization({ is_personal: true })).toBe(true);
  });
});

describe("cards", () => {
  it("labels a card by brand and last four", () => {
    expect(cardLabel({ brand: "visa", last4: "4242" })).toBe("Visa ending 4242");
    expect(cardLabel({ brand: "amex", last4: "" })).toBe("American Express");
    expect(cardLabel({ brand: "somebrand", last4: "1" })).toBe("somebrand ending 1");
    expect(cardLabel(null)).toBe("No card");
  });

  it("spells Airwallex's upper-case and spelled-out brands the same as Stripe's codes", () => {
    expect(cardBrandName("VISA")).toBe("Visa");
    expect(cardBrandName("MASTERCARD")).toBe("Mastercard");
    expect(cardBrandName("American Express")).toBe("American Express");
    expect(cardBrandName("Diners Club")).toBe("Diners Club");
    expect(cardBrandName("UnionPay")).toBe("UnionPay");
    expect(cardBrandName("union_pay")).toBe("UnionPay");
    expect(cardBrandName("JCB")).toBe("JCB");
    expect(cardBrandName("")).toBe("Card");
    expect(cardBrandName("Zorkcard")).toBe("Zorkcard");
  });

  it("names a card's provider for the row, and nothing for a row without one", () => {
    expect(paymentProviderName("stripe")).toBe("Stripe");
    expect(paymentProviderName("airwallex")).toBe("Airwallex");
    expect(paymentProviderName(undefined)).toBe("");
    expect(cardRow(card({ provider: "airwallex" })).provider).toBe("airwallex");
  });

  it("flags an expired card but still lists it", () => {
    const row = cardRow(card({ exp_month: 1, exp_year: 2026 }), new Date("2026-09-01"));
    expect(row.expired).toBe(true);
    expect(row.expiry).toBe("Expired 01/2026");
    const live = cardRow(card(), new Date("2026-09-01"));
    expect(live.expired).toBe(false);
    expect(live.expiry).toBe("Expires 12/2030");
    // Valid THROUGH the expiry month.
    expect(cardRow(card({ exp_month: 9, exp_year: 2026 }), new Date("2026-09-15")).expired).toBe(false);
  });

  it("explains the last-card 409 as a choice, not a retry", () => {
    const err = Object.assign(new Error("payment method is the last one"), { status: 409 });
    const explained = explainCardRemoval(err, true);
    expect(explained?.code).toBe("last_card_auto_topup");
    expect(explained?.detail).toMatch(/Turn auto top-up off, or add another card/);
    expect(explainCardRemoval(null, true)).toBeNull();
    expect(explainCardRemoval(new Error("boom"), false)?.code).toBe("other");
  });
});

describe("auto top-up", () => {
  const rule = (over: Partial<BillingAutoTopup> = {}): BillingAutoTopup => ({
    enabled: false,
    threshold: "10",
    amount: "50",
    failures: 0,
    ...over,
  });

  it("names the service's own disabling ahead of a plain 'off'", () => {
    const state = autoTopupState(
      rule({ enabled: false, disabled_reason: "The card was declined", failures: 3 }),
      true,
      "USD",
    );
    expect(state?.kind).toBe("disabled_by_service");
    expect(state?.detail).toMatch(/declined/);
    expect(state?.detail).toMatch(/3 failed attempts/);
  });

  it("sends the customer to the amount, not the card, when pricing refused the amount", () => {
    const state = autoTopupState(
      rule({ enabled: false, disabled_reason: "amount_not_purchasable", failures: 1, amount: "20" }),
      true,
      "USD",
    );
    expect(state?.kind).toBe("disabled_by_service");
    expect(state?.detail).toMatch(/\$20\.00/);
    expect(state?.detail).toMatch(/Choose a new amount/);
    expect(state?.detail).not.toMatch(/card/);
    expect(state?.detail).not.toMatch(/amount_not_purchasable/);
  });

  it("says a card is needed before the switch is thrown", () => {
    expect(autoTopupState(rule(), false, "USD")?.kind).toBe("no_card");
    expect(autoTopupState(rule(), true, "USD")?.kind).toBe("off");
  });

  it("describes an enabled rule with its amounts and card", () => {
    const state = autoTopupState(
      rule({ enabled: true, default_payment_method: { brand: "visa", last4: "4242" } }),
      true,
      "USD",
    );
    expect(state?.kind).toBe("on");
    expect(state?.detail).toContain("$10.00");
    expect(state?.detail).toContain("$50.00");
    expect(state?.detail).toContain("Visa ending 4242");
  });

  it("validates both amounts against the schedule on the string", () => {
    expect(validateAutoTopup("10", "50", bounds)).toEqual({ threshold: null, amount: null });
    expect(validateAutoTopup("10", "1", bounds).amount).toMatch(/minimum/);
    expect(validateAutoTopup("", "50", bounds).threshold).toBe("Enter a threshold.");
    expect(validateAutoTopup("1.234", "50", bounds).threshold).toMatch(/decimal places/);
    // Zero can never fire — the available balance is never below zero.
    expect(validateAutoTopup("0", "50", bounds).threshold).toMatch(/above zero/);
    expect(validateAutoTopup("0.00", "50", bounds).threshold).toMatch(/above zero/);
    expect(validateAutoTopup("0.01", "50", bounds).threshold).toBeNull();
    expect(validateAutoTopup("10", "50", null).amount).not.toBeNull();
  });

  it("reproduces the gross the card is charged from the schedule's rational", () => {
    // 5.5% of $50 is $2.75, above the $0.80 minimum → $52.75.
    expect(estimateGross("50", bounds)).toEqual({ fee: "2.75", gross: "52.75" });
    // 5.5% of $10 is $0.55, below the minimum → the minimum applies.
    expect(estimateGross("10", bounds)).toEqual({ fee: "0.80", gross: "10.80" });
    // half_up: 5.5% of $25.55 = 1.40525 → 1.41
    expect(estimateGross("25.55", bounds)?.fee).toBe("1.41");
    expect(estimateGross("25.55", { ...bounds, roundingMode: "floor" })?.fee).toBe("1.40");
    expect(estimateGross("25.55", { ...bounds, roundingMode: "ceil" })?.fee).toBe("1.41");
    // An amount the service would refuse gets no quote, nor does a schedule
    // whose rate was zeroed as unusable.
    expect(estimateGross("1", bounds)).toBeNull();
    expect(estimateGross("50", { ...bounds, feeRateDenominator: 0 })).toBeNull();
    expect(estimateGross("50", null)).toBeNull();
  });

  it("explains a 422 while enabling as 'add a card first', with the deep link", () => {
    const err = Object.assign(new Error("no default payment method"), {
      status: 422,
      code: "no_default_payment_method",
    });
    const explained = explainAutoTopupRefusal(err, true);
    expect(explained?.action).toBe("add_card");
    expect(explained?.title).toMatch(/Add a card/);
    expect(explained?.detail).toBe("no default payment method");
    // The same 422 while DISABLING is not about cards.
    expect(explainAutoTopupRefusal(err, false)?.action).toBeUndefined();
    expect(explainAutoTopupRefusal(null, true)).toBeNull();
    expect(explainAutoTopupRefusal(new Error("offline"), true)?.detail).toBe("offline");
  });
});

describe("receiptLink", () => {
  it("prefers the Tokamak receipt over the provider's", () => {
    expect(
      receiptLink({
        tokamak_receipt_url: "https://api.example/receipts/1",
        receipt_url: "https://pay.stripe.com/receipts/x",
      }),
    ).toEqual({ href: "https://api.example/receipts/1", label: "Receipt", source: "tokamak" });
  });

  it("falls back to the provider's, and to nothing", () => {
    expect(receiptLink({ receipt_url: "https://pay.stripe.com/receipts/x" })?.source).toBe("provider");
    expect(receiptLink({})).toBeNull();
  });

  it("refuses a receipt URL that is not https (loopback http excepted)", () => {
    expect(receiptLink({ receipt_url: "javascript:alert(1)" })).toBeNull();
    expect(receiptLink({ receipt_url: "http://evil.example/r" })).toBeNull();
    expect(receiptLink({ tokamak_receipt_url: "http://localhost:12111/receipts/ch_1" })?.href).toBe(
      "http://localhost:12111/receipts/ch_1",
    );
  });
});

describe("spend", () => {
  const generation = (over: Partial<GenerationRow> = {}): GenerationRow => ({
    id: 1,
    request_id: "req_1",
    model: "gpt-x",
    provider: "openai",
    prompt_tokens: 10,
    completion_tokens: 20,
    cache_read_tokens: 0,
    cache_creation_tokens: 0,
    total_tokens: 30,
    estimated_cost_usd: "0.001234",
    stream: false,
    source: "api",
    created_at: "2026-09-01T10:00:00Z",
    ...over,
  });

  it("renders the cost from the decimal string, never a Number", () => {
    const row = spendRow(generation());
    expect(row.costLabel).toBe("$0.001234");
    expect(row.tokens).toBe(30);
    // A number that arrived is rendered from its own spelling, not re-parsed.
    expect(costString(0.5)).toBe("0.5");
    expect(costString(1e-7)).toBe("0.000000100000");
    expect(costString("")).toBeNull();
    expect(costString(null)).toBeNull();
  });

  it("classifies settlement and never calls an unknown state settled", () => {
    expect(settlementOf("settled")).toBe("settled");
    expect(settlementOf("reserved")).toBe("reserved");
    expect(settlementOf("released")).toBe("released");
    expect(settlementOf(undefined)).toBe("unbilled");
    expect(settlementOf("weird_new_state")).toBe("unknown");
    const row = spendRow(generation({ billing_status: "weird_new_state" }));
    expect(row.settlementLabel).toBe("weird_new_state");
    expect(row.tone).toBe("warning");
    expect(spendRow(generation({ billing_status: "settled" })).tone).toBe("ok");
  });

  it("sums daily costs exactly", () => {
    expect(sumDecimal(["0.1", "0.2", "0.3"])).toEqual({ total: "0.6", skipped: 0 });
    expect(sumDecimal(["1", "0.005", "garbage"])).toEqual({ total: "1.005", skipped: 1 });
    expect(sumDecimal([])).toEqual({ total: "0", skipped: 0 });
    const day: DailyAggregate = {
      date: "2026-09-01",
      total_prompt_tokens: 1,
      total_completion_tokens: 2,
      total_tokens: 3,
      request_count: 4,
      estimated_cost_usd: "1.50",
    };
    expect(dailySpendRow(day).costLabel).toBe("$1.50");
  });
});

describe("editableAmount", () => {
  it("renders an unset ledger amount as empty, not as zero", () => {
    // The bug this exists for: seeding a form field with the ledger string put
    // "$ 0.000000000000" in the box, and typing "5" made "0.000000000005".
    expect(editableAmount("0.000000000000")).toBe("");
    expect(editableAmount("0")).toBe("");
    expect(editableAmount("0.00")).toBe("");
    expect(editableAmount("")).toBe("");
    expect(editableAmount(undefined)).toBe("");
    expect(editableAmount(null)).toBe("");
  });

  it("trims the ledger's trailing zeros without touching the value", () => {
    expect(editableAmount("25.000000000000")).toBe("25");
    expect(editableAmount("5.500000000000")).toBe("5.5");
    expect(editableAmount("0.800000000000")).toBe("0.8");
    expect(editableAmount("1250.250000000000")).toBe("1250.25");
  });

  it("keeps precision it cannot represent in two decimals rather than rounding", () => {
    // Showing a rounded figure would put an amount in the box that the customer
    // never chose; the validator complaining about a true value is honest.
    expect(editableAmount("0.123456789000")).toBe("0.123456789");
  });

  it("passes anything that is not a plain decimal through untouched", () => {
    expect(editableAmount("abc")).toBe("abc");
    expect(editableAmount("1e5")).toBe("1e5");
  });
});

describe("estimateGross against ledger-shaped bounds", () => {
  // Every amount on the wire is numeric(24,12), so the fee schedule's own
  // minimum arrives as "0.800000000000" against a scale of 2. Quoting used to
  // return null for that — for EVERY input — and the fee-and-gross sentence
  // silently never rendered.
  const bounds: PurchaseBounds = {
    currency: "USD",
    minAmount: "5.000000000000",
    maxAmount: "25000.000000000000",
    minFee: "0.800000000000",
    minorUnitScale: 2,
    feeRateNumerator: 55000,
    feeRateDenominator: 1000000,
    roundingMode: "half_up",
    collectsTax: false,
    feeScheduleId: "launch-usd-v1",
    feeScheduleVersion: 1,
  } as PurchaseBounds;

  it("quotes the launch schedule's 5.5% half-up fee on top of the principal", () => {
    expect(estimateGross("20", bounds)).toEqual({ fee: "1.10", gross: "21.10" });
    // 5.5% of 25.00 = 1.375 -> half-up at the minor unit -> 1.38
    expect(estimateGross("25", bounds)).toEqual({ fee: "1.38", gross: "26.38" });
  });

  it("applies the minimum fee where the rate is below it", () => {
    // 5.5% of 5.00 = 0.275, under the 0.80 floor.
    expect(estimateGross("5", bounds)).toEqual({ fee: "0.80", gross: "5.80" });
  });

  it("still refuses an amount outside the schedule's bounds", () => {
    expect(estimateGross("1", bounds)).toBeNull();
    expect(estimateGross("30000", bounds)).toBeNull();
    expect(estimateGross("", bounds)).toBeNull();
    expect(estimateGross("20", null)).toBeNull();
  });

  it("refuses a value that does not fit the currency's scale rather than rounding it", () => {
    // A non-zero digit past the scale is real precision; rounding it would put
    // an amount the customer never chose in front of them.
    expect(estimateGross("20.005", bounds)).toBeNull();
  });
});

describe("autoTopupUpdate", () => {
  it("sends the trimmed draft when enabling", () => {
    expect(autoTopupUpdate("enable", { threshold: " 10 ", amount: "50 " }, false)).toEqual({
      enabled: true,
      threshold: "10",
      amount: "50",
    });
  });

  it("sends no figures when disabling, whatever the draft holds", () => {
    // The off switch must work with an unquotable schedule, a half-typed draft
    // or stored figures a since-changed schedule would refuse; the service
    // keeps the stored rule when none are sent.
    for (const draft of [
      { threshold: "", amount: "" },
      { threshold: "abc", amount: "-1" },
      { threshold: "1.234", amount: "0.01" },
    ]) {
      expect(autoTopupUpdate("disable", draft, true)).toEqual({
        enabled: false,
        threshold: "",
        amount: "",
      });
    }
  });

  it("saving amounts keeps the rule's state and sends the typed figures", () => {
    // THE BUG THIS PINS: with the rule OFF, "Save amounts" used to route through
    // the disable body and send empty figures — a 200, the unchanged rule back,
    // the draft cleared, and nothing saved. Typed figures must reach the service
    // whether or not the rule is armed.
    expect(autoTopupUpdate("save_amounts", { threshold: " 5", amount: "20 " }, false)).toEqual({
      enabled: false,
      threshold: "5",
      amount: "20",
    });
    expect(autoTopupUpdate("save_amounts", { threshold: "5", amount: "20" }, true)).toEqual({
      enabled: true,
      threshold: "5",
      amount: "20",
    });
  });

  it("only the off switch may proceed with invalid figures", () => {
    expect(autoTopupActionNeedsValidFigures("disable")).toBe(false);
    expect(autoTopupActionNeedsValidFigures("enable")).toBe(true);
    expect(autoTopupActionNeedsValidFigures("save_amounts")).toBe(true);
  });
});

describe("explainCardAction", () => {
  it("explains a failed make-default as a default change, never as a removal", () => {
    const err = Object.assign(new Error("payment method is detached"), { status: 409 });
    const asDefault = explainCardAction(err, "default", true);
    expect(asDefault?.title).toBe("This card cannot be made the default");
    expect(asDefault?.title).not.toMatch(/removed/);
    // The same error, arriving from a removal, still gets the removal copy.
    const asRemoval = explainCardAction(err, "remove", true);
    expect(asRemoval?.title).toBe("This card cannot be removed yet");
    expect(explainCardAction(null, "default", true)).toBeNull();
  });

  it("carries the service's detail for a failed default change", () => {
    const err = Object.assign(new Error("boom"), { status: 500 });
    expect(explainCardDefault(err)?.title).toBe("The default card could not be changed");
    expect(explainCardDefault(err)?.detail).toBe("boom");
  });
});
