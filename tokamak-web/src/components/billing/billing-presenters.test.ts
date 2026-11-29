import { describe, expect, it } from "vitest";

import {
  CANNOT_QUOTE,
  checkoutLanding,
  depositRow,
  explainRefusal,
  feeNote,
  formatAmount,
  isPositiveAmount,
  isZeroOrBelow,
  landingMessage,
  purchaseBounds,
  reservedNote,
  validateAmount,
  waitingLabel,
  walletState,
  type PurchaseBounds,
} from "./billing-presenters";

// The truth-y states of the billing screen. These are the assertions a
// component test would make about rendered text, made against the functions
// that decide it — which is the house idiom (nav-visibility.test.ts,
// organization-switcher-utils.test.ts) and, here, the more useful place for
// them: what matters is WHICH answer a wallet state produces, not that React
// put it in a div.

function credits(over: Partial<BillingCredits> = {}): BillingCredits {
  return {
    ledger_balance: "100.000000000000",
    available: "90.000000000000",
    reserved: "10.000000000000",
    outstanding_debt: "0.000000000000",
    purchased_principal: "150.000000000000",
    lifetime_settled_spend: "50.000000000000",
    version: 7,
    as_of: "2026-08-29T10:00:00Z",
    activation_state: "ENFORCED",
    frozen: false,
    // The unit comes off the RESPONSE now (D2). It is in the fixture rather
    // than in a build-time default because that is where it lives on the wire:
    // a test whose figures were labelled by a constant would keep passing after
    // the field went missing.
    currency: "USD",
    ...over,
  };
}

/** purchase is the ACTIVE fee schedule as `GET /v1/billing/credits` sends it. */
function purchase(
  over: Partial<BillingPurchaseBounds> = {},
): BillingPurchaseBounds {
  return {
    fee_schedule_id: "fs_1",
    fee_schedule_version: 3,
    currency: "USD",
    min_amount: "5.000000000000",
    max_amount: "25000.000000000000",
    min_fee: "0.800000000000",
    min_amount_minor: 500,
    max_amount_minor: 2500000,
    min_fee_minor: 80,
    minor_unit_scale: 2,
    // 5.5% held as the exact rational the service publishes.
    fee_rate_numerator: 55000,
    fee_rate_denominator: 1000000,
    rounding_mode: "half_up",
    collects_tax: false,
    ...over,
  };
}

/** bounds is what the form validates against, i.e. the parsed schedule. */
function bounds(over: Partial<BillingPurchaseBounds> = {}): PurchaseBounds {
  const parsed = purchaseBounds(credits({ purchase: purchase(over) }));
  if (!parsed) throw new Error("fixture produced no usable bounds");
  return parsed;
}

// ── Money formatting ────────────────────────────────────────────────────────

describe("formatAmount", () => {
  it("renders the backend's digits exactly, without a float and without rounding", () => {
    // 12.500000000001 is not representable as a double at this magnitude; the
    // digits must survive because the backend preserved them on purpose.
    expect(formatAmount("12.500000000001", "USD")).toBe("$12.500000000001");
    expect(formatAmount("1234567.891", "USD")).toBe("$1,234,567.891");
    expect(formatAmount("0.001234567891", "USD")).toBe("$0.001234567891");
  });

  it("NEVER rounds a ledger figure", () => {
    // Rounding to two digits showed a balance of 10.004 as "$10.00" and 10.006
    // as "$10.01": two false spendable figures, and the second claims money the
    // customer does not have.
    expect(formatAmount("10.004", "USD")).toBe("$10.004");
    expect(formatAmount("10.006", "USD")).toBe("$10.006");
    expect(formatAmount("0.005", "USD")).toBe("$0.005");
    expect(formatAmount("0.000012", "USD")).toBe("$0.000012");
  });

  it("drops trailing zeros but keeps two fraction digits", () => {
    // A trailing zero carries no information; a significant digit does.
    expect(formatAmount("140.000000000000", "USD")).toBe("$140.00");
    expect(formatAmount("12.5", "USD")).toBe("$12.50");
    expect(formatAmount("0", "USD")).toBe("$0.00");
    expect(formatAmount("0.000000000000", "USD")).toBe("$0.00");
    expect(formatAmount("25", "USD", 0)).toBe("$25");
  });

  it("groups thousands on a value wider than a double can hold", () => {
    expect(formatAmount("9999999999999999.999", "USD")).toBe(
      "$9,999,999,999,999,999.999",
    );
  });

  it("names an unknown currency rather than inventing a symbol", () => {
    expect(formatAmount("5", "JPY")).toBe("JPY 5.00");
    expect(formatAmount("5", "eur")).toBe("€5.00");
  });

  it("renders digits UNLABELLED when nothing named the unit", () => {
    // The unit used to default to a build-time constant, so a call site that
    // had not thought about it asserted one anyway — which is how a euro
    // deployment rendered dollars. A "$" this app cannot justify is a false
    // statement about money; bare digits are not.
    expect(formatAmount("12.5", undefined)).toBe("12.50");
    expect(formatAmount("12.5", null)).toBe("12.50");
    expect(formatAmount("12.5", "")).toBe("12.50");
  });

  it("renders an unreadable amount as a dash, never as zero", () => {
    // "$0.00" for a figure we could not read is a claim; a dash is not.
    expect(formatAmount(null, "USD")).toBe("—");
    expect(formatAmount(undefined, "USD")).toBe("—");
    expect(formatAmount("", "USD")).toBe("—");
    expect(formatAmount("not a number", "USD")).toBe("—");
    expect(formatAmount("1e5", "USD")).toBe("—");
  });

  it("keeps the sign on a negative", () => {
    expect(formatAmount("-12.5", "USD")).toBe("-$12.50");
  });
});

describe("amount predicates", () => {
  it("isPositiveAmount is strict", () => {
    expect(isPositiveAmount("0.000000000001")).toBe(true);
    expect(isPositiveAmount("0")).toBe(false);
    expect(isPositiveAmount("0.000000000000")).toBe(false);
    expect(isPositiveAmount("-1")).toBe(false);
    expect(isPositiveAmount(undefined)).toBe(false);
  });

  it("isZeroOrBelow treats an unreadable figure as not spendable", () => {
    expect(isZeroOrBelow("0")).toBe(true);
    expect(isZeroOrBelow("-0.5")).toBe(true);
    expect(isZeroOrBelow("0.01")).toBe(false);
    expect(isZeroOrBelow("garbage")).toBe(true);
  });
});

// ── The wallet's state ──────────────────────────────────────────────────────

describe("walletState", () => {
  it("reports a healthy enforced wallet", () => {
    const state = walletState(credits());
    expect(state?.kind).toBe("ok");
    expect(state?.tone).toBe("ok");
    expect(state?.detail).toContain("$90.00");
  });

  it("puts FROZEN above everything, including a healthy balance", () => {
    // A frozen wallet refuses inference whatever its balance is. Telling a
    // customer with $90 of credit that everything is fine while every request
    // 403s is the worst available answer.
    const state = walletState(
      credits({ frozen: true, frozen_reason: "Chargeback under review." }),
    );
    expect(state?.kind).toBe("frozen");
    expect(state?.tone).toBe("blocked");
    expect(state?.detail).toBe("Chargeback under review.");
    expect(state?.canDeposit).toBe(true);
  });

  it("explains a freeze even when no reason was given", () => {
    const state = walletState(credits({ frozen: true }));
    expect(state?.kind).toBe("frozen");
    expect(state?.detail).toContain("deposits are still accepted");
  });

  it("puts DEBT above an empty balance, because the remedy differs in kind", () => {
    // Debt blocks free models too, and a deposit repays it before any of it
    // becomes spendable.
    const state = walletState(
      credits({ outstanding_debt: "12.500000000000", available: "0" }),
    );
    expect(state?.kind).toBe("in_debt");
    expect(state?.tone).toBe("blocked");
    expect(state?.detail).toContain("$12.50");
    expect(state?.detail).toContain("free models");
  });

  it("reports an empty ENFORCED wallet as a warning with the 402 explanation", () => {
    const state = walletState(credits({ available: "0.000000000000" }));
    expect(state?.kind).toBe("empty");
    expect(state?.tone).toBe("warning");
    expect(state?.detail).toContain("402");
  });

  it("does not alarm an org billing is not enforced for", () => {
    // An unenrolled org is served normally, so a "no credit" banner would be
    // false as well as alarming.
    for (const activation_state of ["DISABLED", "SHADOW", "shadow"]) {
      const state = walletState(credits({ activation_state, available: "0" }));
      expect(state?.kind).toBe("unenrolled");
      expect(state?.tone).toBe("ok");
    }
  });

  it("makes NO enforcement claim about a state it does not recognise", () => {
    // Defaulting an unknown state to "enforced" told a zero-balance org that
    // paid requests would answer 402 and pushed them to buy credit — an
    // enforcement claim the backend never made.
    for (const activation_state of ["SOMETHING_NEW", "", undefined]) {
      const state = walletState(credits({ activation_state, available: "0" }));
      expect(state?.kind).toBe("unknown");
      expect(state?.detail).not.toContain("402");
      expect(state?.canDeposit).toBe(true);
    }
  });

  it("names the unrecognised state so support can act on it", () => {
    const state = walletState(
      credits({ activation_state: "SOMETHING_NEW", available: "0" }),
    );
    expect(state?.detail).toContain("SOMETHING_NEW");
  });

  it("does not promise that buying credit is SAFE in a state it cannot read", () => {
    // "Adding credit is safe either way" is a guarantee about a state this
    // build has, by its own admission, never seen. The control stays reachable
    // — refusing to sell on the strength of an unknown is its own wrong answer
    // — but the reassurance goes.
    const state = walletState(credits({ activation_state: "SOMETHING_NEW" }));
    expect(state?.detail).not.toMatch(/safe/i);
    expect(state?.canDeposit).toBe(true);
  });

  it("makes NO present-tense claim about a balance nobody could re-read", () => {
    // Keeping the last figures on a failed refresh is right — a stale balance
    // beats none — but "Billing is active" and "No credit available" are
    // statements about now, and a read that failed does not support either.
    const state = walletState(credits(), true);
    expect(state?.kind).toBe("stale");
    expect(state?.tone).toBe("warning");
    expect(state?.detail).toContain("2026-08-29T10:00:00Z");
    expect(state?.detail).not.toContain("402");
    expect(state?.canDeposit).toBe(true);
  });

  it("does not report an UNREADABLE balance as no credit", () => {
    // `isZeroOrBelow("garbage")` was true, so a field the backend sent as null
    // — or in a shape this build could not parse — produced "No credit
    // available" and an HTTP 402 warning. That is a claim about money made from
    // the absence of one.
    for (const available of ["garbage", "", null, undefined, "1e5"]) {
      const state = walletState(
        credits({ available: available as unknown as string }),
      );
      expect(state?.kind).toBe("unreadable");
      expect(state?.detail).not.toContain("402");
      expect(state?.canDeposit).toBe(true);
    }
  });

  it("does not report an UNREADABLE debt as no debt", () => {
    // Only `available` used the tri-valued check, so a malformed or absent
    // `outstanding_debt` fell through to "Billing is active" — or to "free
    // models continue to work", which debt is precisely what stops.
    for (const outstanding_debt of ["garbage", null, undefined]) {
      const state = walletState(
        credits({ outstanding_debt: outstanding_debt as unknown as string }),
      );
      expect(state?.kind).toBe("unreadable");
      expect(state?.detail).not.toContain("free models");
    }
  });

  it("has nothing to say without a wallet", () => {
    expect(walletState(null)).toBeNull();
  });
});

describe("reservedNote", () => {
  it("explains the gap between the ledger and what is spendable", () => {
    expect(reservedNote(credits())).toContain("$10.00");
  });

  it("says nothing when there is no gap", () => {
    expect(reservedNote(credits({ reserved: "0" }))).toBeNull();
    expect(reservedNote(null)).toBeNull();
  });
});

// ── Refusals ────────────────────────────────────────────────────────────────

describe("explainRefusal", () => {
  it("surfaces the backend's own message and its top-up pointer", () => {
    const out = explainRefusal({
      status: 402,
      message:
        "Insufficient credit for this request. Add funds and retry; see " +
        "/v1/billing/credits for the current balance.",
      billing: {
        code: "insufficient_credit",
        retryable: false,
        balance_url: "/v1/billing/credits",
        top_up_url: "/v1/billing/deposits",
      },
    });
    expect(out?.code).toBe("insufficient_credit");
    expect(out?.title).toBe("Not enough credit");
    // VERBATIM. C1 writes distinct, deliberately worded text per code, and
    // paraphrasing it here would mean two places disagreeing about what a
    // customer is told.
    expect(out?.detail).toContain("Add funds and retry");
    // THE REMEDY IS AN IN-APP ACTION, not the pointer's URL. The envelope names
    // `/v1/billing/deposits`, which is POST-only — rendering it as an anchor
    // sent the browser on a GET to an endpoint that does not answer one, on this
    // app's own origin, labelled "Add credit".
    expect(out?.action).toBe("top_up");
    expect(out?.actionLabel).toBe("Add credit");
    expect(out).not.toHaveProperty("actionHref");
    expect(out?.retryable).toBe(false);
  });

  it("never invents a top-up link for an outage", () => {
    // A "buy more credits" link on a billing outage is the accuracy failure the
    // differentiated codes exist to prevent.
    const out = explainRefusal({
      status: 503,
      message: "billing admission could not be completed",
      billing: { code: "billing_unavailable", retryable: true, retry_after_seconds: 5 },
    });
    expect(out?.title).toBe("Billing is temporarily unavailable");
    expect(out?.action).toBeUndefined();
    expect(out?.retryable).toBe(true);
    expect(out?.retryAfterSeconds).toBe(5);
  });

  it("explains a freeze as a freeze", () => {
    const out = explainRefusal({
      status: 403,
      message: "This organization's billing is frozen pending review.",
      billing: { code: "billing_frozen", retryable: false },
    });
    expect(out?.title).toBe("Billing is frozen");
  });

  it("does not guess that an unknown code is about the balance", () => {
    // Telling a funded customer to pay because a code this build never learned
    // came back would be the worst kind of wrong.
    const out = explainRefusal({ status: 402, message: "something new", billing: undefined });
    expect(out?.title).toBe("Payment required");
    expect(out?.action).toBeUndefined();
  });

  it("ignores anything that is not a refusal", () => {
    expect(explainRefusal(null)).toBeNull();
    expect(explainRefusal(new Error("boom"))).toBeNull();
    expect(explainRefusal({ message: "no status" })).toBeNull();
  });
});

// ── Deposits ────────────────────────────────────────────────────────────────

function deposit(over: Partial<BillingDeposit> = {}): BillingDeposit {
  return {
    deposit_id: "dep_1",
    status: "credited",
    payment_status: "paid",
    credited_principal: "100.000000000000",
    debt_repaid_amount: "0.000000000000",
    refunded_total: "0.000000000000",
    reversed_total: "0.000000000000",
    reversal_compensated_total: "0.000000000000",
    reversible_exposure: "0.000000000000",
    quote: {
      fee_schedule_id: "fs_1",
      currency: "USD",
      principal: "100.000000000000",
      fee: "5.50",
      tax: "0",
      gross: "105.50",
      principal_minor: 10000,
      fee_minor: 550,
      tax_minor: 0,
      gross_minor: 10550,
    },
    livemode: true,
    credited_at: "2026-08-29T10:00:00Z",
    created_at: "2026-08-29T09:59:00Z",
    updated_at: "2026-08-29T10:00:00Z",
    ...over,
  };
}

describe("depositRow", () => {
  it("names every reduction instead of netting them off", () => {
    // "You bought $100 and hold $40" is not an explanation; "$60 repaid debt" is.
    const row = depositRow(
      deposit({
        debt_repaid_amount: "60.000000000000",
        refunded_total: "10.000000000000",
      }),
    );
    expect(row.creditedLabel).toBe("$100.00");
    expect(row.reductionNote).toContain("$60.00 repaid outstanding debt");
    expect(row.reductionNote).toContain("$10.00 refunded");
  });

  it("marks a chargeback as blocked, and names it as a chargeback", () => {
    // A chargeback is not a refund: the customer did not ask for it, and it may
    // have left the wallet in debt.
    const row = depositRow(
      deposit({ status: "charged_back", reversed_total: "100.000000000000" }),
    );
    expect(row.tone).toBe("blocked");
    expect(row.reductionNote).toContain("reversed by a chargeback");
  });

  it("takes its severity from the STATUS, not from the aggregates", () => {
    // A refunded purchase still carries `credited_at`, and reading that showed
    // it green. A bare `{"status":"failed"}` carries no failure_code, and
    // reading that showed it as a mere warning. The backend already decided
    // what this purchase is; the aggregates explain it, they do not classify
    // it.
    expect(depositRow(deposit({ status: "refunded" })).tone).toBe("warning");
    expect(depositRow(deposit({ status: "partially_refunded" })).tone).toBe("warning");
    expect(
      depositRow(deposit({ status: "failed", credited_at: undefined })).tone,
    ).toBe("blocked");
    expect(
      depositRow(deposit({ status: "closed", credited_at: undefined })).tone,
    ).toBe("blocked");
    expect(depositRow(deposit({ status: "credited" })).tone).toBe("ok");
    expect(
      depositRow(deposit({ status: "brand_new" as BillingDeposit["status"] })).tone,
    ).toBe("warning");
  });

  it("renders ONE currency per row", () => {
    // `credited_principal` used the quote's currency while every reduction used
    // build configuration, so a purchase quoted in another currency rendered
    // "€100.00 credited · $10.00 refunded" — two units in one sentence about
    // one purchase.
    const base = deposit();
    const row = depositRow(
      deposit({
        status: "partially_refunded",
        refunded_total: "10.000000000000",
        debt_repaid_amount: "5.000000000000",
        quote: { ...base.quote!, currency: "EUR" },
      }),
    );
    expect(row.creditedLabel).toBe("€100.00");
    expect(row.reductionNote).toContain("€10.00");
    expect(row.reductionNote).toContain("€5.00");
    expect(row.reductionNote).not.toContain("$");
  });

  it("marks a row nobody could re-read, and takes its green away", () => {
    // A purchase that has since been refunded or charged back would otherwise
    // keep the badge it was last seen with — indistinguishable from one just
    // confirmed.
    const fresh = depositRow(deposit({ status: "credited" }));
    expect(fresh.tone).toBe("ok");
    expect(fresh.stale).toBe(false);

    const stale = depositRow(deposit({ status: "credited" }), true);
    expect(stale.tone).toBe("warning");
    expect(stale.stale).toBe(true);
    expect(stale.reductionNote).toContain("could not be re-read");
  });

  it("treats an uncredited purchase as pending, not failed", () => {
    const row = depositRow(deposit({ credited_at: undefined, status: "pending" }));
    expect(row.tone).toBe("warning");
    expect(row.reductionNote).toBeNull();
  });

  it("surfaces a failure and a support close", () => {
    const row = depositRow(
      deposit({
        status: "failed",
        credited_at: undefined,
        failure_code: "card_declined",
        failure_message: "Your card was declined.",
        manual_close_reason: "duplicate",
        manually_closed_at: "2026-08-29T11:00:00Z",
      }),
    );
    expect(row.tone).toBe("blocked");
    expect(row.reductionNote).toContain("Your card was declined.");
    expect(row.reductionNote).toContain("closed by support: duplicate");
  });
});

// ── The checkout return leg ─────────────────────────────────────────────────

describe("checkoutLanding", () => {
  it("reads WHICH LEG the browser returned on, and nothing else", () => {
    // The query string is attacker-editable and bookmarkable. An earlier
    // version rendered "Credit added" straight from `status=credited`, so a
    // customer could be shown a credit that never happened.
    const out = checkoutLanding(new URLSearchParams("deposit=dep_1&status=credited"));
    expect(out).toEqual({ kind: "returned", depositId: "dep_1" });
  });

  it("ignores a forged status entirely", () => {
    const out = checkoutLanding(new URLSearchParams("deposit=dep_1&status=anything"));
    expect(out).toEqual({ kind: "returned", depositId: "dep_1" });
  });

  it("reports the cancel leg without an id", () => {
    expect(checkoutLanding(new URLSearchParams("checkout=cancelled"))).toEqual({
      kind: "cancelled",
    });
  });

  it("says nothing on an ordinary visit", () => {
    expect(checkoutLanding(new URLSearchParams(""))).toBeNull();
    expect(checkoutLanding(new URLSearchParams("tab=usage"))).toBeNull();
  });
});

describe("landingMessage", () => {
  it("says it is CHECKING until the deposit has been read", () => {
    const out = landingMessage({ kind: "returned", depositId: "dep_1" }, undefined);
    expect(out?.kind).toBe("checking");
  });

  it("reports a credit only when the DEPOSIT says so", () => {
    const out = landingMessage(
      { kind: "returned", depositId: "dep_1" },
      deposit({ credited_at: "2026-08-29T10:00:00Z", credited_principal: "100" }),
    );
    expect(out?.kind).toBe("credited");
    expect(out?.detail).toContain("$100.00");
  });

  it("does not call a DEBT REPAYMENT spendable credit", () => {
    // `debt_repaid_amount` names the part that went to an outstanding balance
    // instead. Reporting the whole principal as "added to your balance"
    // overstated what the customer can now spend, by exactly what they owed.
    const out = landingMessage(
      { kind: "returned", depositId: "dep_1" },
      deposit({ status: "credited", debt_repaid_amount: "60.000000000000" }),
    );
    expect(out?.kind).toBe("credited");
    expect(out?.detail).toContain("$60.00");
    expect(out?.detail).not.toContain("credited to this organization's balance");
  });

  it("reports an uncredited purchase as pending, not credited", () => {
    const out = landingMessage(
      { kind: "returned", depositId: "dep_1" },
      deposit({ credited_at: undefined, credited_principal: "0", status: "pending" }),
    );
    expect(out?.kind).toBe("pending");
  });

  it("reports a failure the deposit reports", () => {
    const out = landingMessage(
      { kind: "returned", depositId: "dep_1" },
      deposit({
        status: "failed",
        credited_at: undefined,
        credited_principal: "0",
        failure_code: "card_declined",
        failure_message: "Your card was declined.",
      }),
    );
    expect(out?.kind).toBe("failed");
    expect(out?.detail).toContain("Your card was declined.");
  });

  it("classifies on the BACKEND'S status, not on optional fields", () => {
    // A bare `{"status": "failed"}` carries no failure_code and no
    // manually_closed_at. The earlier version read only those, so it announced
    // "Payment received, credit pending" — telling a customer their money had
    // arrived when the provider had declined it.
    const bare = landingMessage(
      { kind: "returned", depositId: "dep_1" },
      deposit({ status: "failed", credited_at: undefined, credited_principal: "0" }),
    );
    expect(bare?.kind).toBe("failed");

    for (const status of ["cancelled", "closed"] as const) {
      expect(
        landingMessage({ kind: "returned", depositId: "dep_1" }, deposit({ status }))?.kind,
      ).toBe("failed");
    }

    expect(
      landingMessage(
        { kind: "returned", depositId: "dep_1" },
        deposit({ status: "credited" }),
      )?.kind,
    ).toBe("credited");

    // MONEY THAT ARRIVED AND WAS THEN TAKEN BACK IS NOT A CREDIT. A return URL
    // is bookmarkable, so this banner is read long after the payment; a green
    // "Credit added" over a refunded or charged-back purchase tells a customer
    // they hold money that has since been removed.
    for (const status of ["partially_refunded", "refunded"] as const) {
      const out = landingMessage(
        { kind: "returned", depositId: "dep_1" },
        deposit({ status, refunded_total: "40.000000000000" }),
      );
      expect(out?.kind).toBe("reduced");
      expect(out?.tone).not.toBe("ok");
      expect(out?.detail).toContain("$40.00");
    }

    for (const status of ["charged_back", "partially_charged_back"] as const) {
      const out = landingMessage(
        { kind: "returned", depositId: "dep_1" },
        deposit({ status, reversed_total: "100.000000000000" }),
      );
      expect(out?.kind).toBe("reversed");
      expect(out?.tone).toBe("blocked");
      expect(out?.detail).toContain("$100.00");
    }

    expect(
      landingMessage(
        { kind: "returned", depositId: "dep_1" },
        deposit({ status: "paid_pending_credit", credited_at: undefined }),
      )?.kind,
    ).toBe("pending");
  });

  it("asserts NOTHING about the money on a status it does not know", () => {
    const out = landingMessage(
      { kind: "returned", depositId: "dep_1" },
      deposit({ status: "some_future_state" as BillingDeposit["status"] }),
    );
    expect(out?.kind).toBe("unknown");
    expect(out?.detail).not.toContain("has been credited");
  });

  it("makes NO claim about money on the cancel leg", () => {
    // The customer clicked back. The session is still open and still payable,
    // and this page cannot see whether they went back and finished it.
    const out = landingMessage({ kind: "cancelled" }, undefined);
    expect(out?.kind).toBe("cancelled");
    expect(out?.detail).not.toContain("Nothing has been charged");
  });

  it("says nothing without a landing", () => {
    expect(landingMessage(null, undefined)).toBeNull();
  });
});

// ── The purchase bounds, as the SERVICE publishes them ──────────────────────

describe("purchaseBounds", () => {
  it("reads the schedule off the credits response", () => {
    const parsed = purchaseBounds(credits({ purchase: purchase() }));
    expect(parsed).toMatchObject({
      currency: "USD",
      minAmount: "5.000000000000",
      maxAmount: "25000.000000000000",
      minFee: "0.800000000000",
      feeRateNumerator: 55000,
      feeRateDenominator: 1000000,
      roundingMode: "half_up",
      feeScheduleId: "fs_1",
      feeScheduleVersion: 3,
    });
  });

  it("answers NULL when the service published no schedule", () => {
    // The service omits `purchase` when no active schedule covers its currency:
    // this deployment cannot sell credit right now, which is a different thing
    // from a balance being unreadable. There is deliberately no fallback — the
    // fallback IS the bug, because a form validating against numbers it invented
    // admits purchases the service refuses.
    expect(purchaseBounds(credits())).toBeNull();
    expect(purchaseBounds(null)).toBeNull();
    expect(purchaseBounds(undefined)).toBeNull();
  });

  it("answers NULL for a schedule it cannot use", () => {
    // Bounds that cannot be compared, or a maximum below the minimum, would
    // produce a rule nobody can satisfy. "Between $500 and $5" is worse than
    // "the price list could not be read".
    expect(
      purchaseBounds(credits({ purchase: purchase({ min_amount: "five" }) })),
    ).toBeNull();
    expect(
      purchaseBounds(credits({ purchase: purchase({ max_amount: "1e5" }) })),
    ).toBeNull();
    expect(
      purchaseBounds(
        credits({ purchase: purchase({ min_amount: "500", max_amount: "5" }) }),
      ),
    ).toBeNull();
    expect(
      purchaseBounds(credits({ purchase: purchase({ currency: "DOLLARS" }) })),
    ).toBeNull();
    // The scale decides which amounts are WELL FORMED, so an unusable one is
    // not something to default past.
    for (const scale of [-1, 13, 2.5, Number.NaN]) {
      expect(
        purchaseBounds(
          credits({ purchase: purchase({ minor_unit_scale: scale }) }),
        ),
      ).toBeNull();
    }
  });

  it("refuses an amount that arrived as a NUMBER", () => {
    // A JSON number is an IEEE-754 double, so the digits may have been lost
    // before this code ever ran — and `String(...)` would reconstruct
    // plausible-looking ones from the survivor. The wire contract is a decimal
    // string precisely so this cannot happen; a response that broke it does not
    // get a second chance at looking like it kept it.
    expect(
      purchaseBounds(
        credits({
          purchase: purchase({
            min_amount: 5 as unknown as string,
          }),
        }),
      ),
    ).toBeNull();
    // Even a number a double CAN hold exactly is refused — the rule is the
    // type, not the value, because the values that matter are precisely the
    // ones that cannot be written in a test literal.
    expect(
      purchaseBounds(
        credits({
          purchase: purchase({
            max_amount: 25000.5 as unknown as string,
          }),
        }),
      ),
    ).toBeNull();
  });

  it("keeps the BOUNDS when only the rate is unusable", () => {
    // What may be bought and what it costs are two separate statements. Losing
    // the second is no reason to stop making the first — the schedule still
    // says what the service will accept.
    const parsed = purchaseBounds(
      credits({ purchase: purchase({ fee_rate_denominator: 0 }) }),
    );
    expect(parsed?.minAmount).toBe("5.000000000000");
    expect(parsed?.feeRateDenominator).toBe(0);
    expect(feeNote(parsed)).toContain("minimum $0.80");
  });
});

describe("feeNote", () => {
  it("reconstructs the percentage from the RATIONAL, exactly", () => {
    // 5.5% is 55000/1000000. Round-tripping it through a decimal on the way in
    // would put back the lossiness the rational exists to avoid, at the last
    // step, in the UI, where nobody would look for it.
    expect(feeNote(bounds())).toBe(
      "A processing fee of 5.5% (minimum $0.80) is added to the payment.",
    );
  });

  it("renders a whole-number rate without a spurious decimal", () => {
    expect(
      feeNote(bounds({ fee_rate_numerator: 30000, fee_rate_denominator: 1000000 })),
    ).toContain("3%");
  });

  it("says nothing about a rate it cannot state exactly", () => {
    // "≈33.33%" is a number the service will never charge, and a customer
    // reconciling a receipt against it finds a discrepancy this app invented.
    const third = bounds({
      fee_rate_numerator: 1,
      fee_rate_denominator: 3,
      min_fee: "0.000000000000",
    });
    expect(feeNote(third)).toBeNull();
  });

  it("mentions tax only when the schedule collects it", () => {
    expect(feeNote(bounds({ collects_tax: true }))).toContain("plus tax");
    expect(feeNote(bounds())).not.toContain("tax");
  });

  it("says nothing at all without a schedule", () => {
    expect(feeNote(null)).toBeNull();
  });
});

describe("validateAmount", () => {
  it("accepts a plain, cent-aligned amount inside the schedule's bounds", () => {
    for (const ok of ["5", "25", "25.00", "25.5", "25.55", "25000"]) {
      expect(validateAmount(ok, bounds())).toBeNull();
    }
  });

  it("REFUSES TO QUOTE when the service published no schedule", () => {
    // A form that validates against numbers this build carries sends a customer
    // to a payment page to be refused there — or refuses a purchase the service
    // would have taken. Every amount is refused, including well-formed ones:
    // there is no valid amount when nothing has said what valid means.
    for (const anything of ["25", "5", "0", "", "abc"]) {
      expect(validateAmount(anything, null)).toBe(CANNOT_QUOTE);
    }
  });

  it("takes its bounds from the RESPONSE, not from this build", () => {
    // The shipped defaults used to be 5 / 25,000. A deployment whose schedule
    // says otherwise must get its own answer, or a fee-schedule change becomes a
    // web release with a window of wrong validation in the middle.
    const euros = bounds({
      currency: "EUR",
      min_amount: "50.000000000000",
      max_amount: "100.000000000000",
    });
    expect(validateAmount("25", euros)).toContain("minimum");
    expect(validateAmount("25", euros)).toContain("€50");
    expect(validateAmount("500", euros)).toContain("maximum");
    expect(validateAmount("75", euros)).toBeNull();
  });

  it("does not name the unit as dollars", () => {
    // The POST carries the schedule's currency, so "dollars and cents"
    // described a euro charge as dollars — in the one message a customer reads
    // before typing an amount.
    const message = validateAmount("abc", bounds({ currency: "EUR" }));
    expect(message).not.toMatch(/dollar|cent/i);
    expect(message).toContain("€25");
  });

  it("refuses anything that is not a plain decimal", () => {
    // The amount stays a STRING all the way to the wire; a shape the backend
    // would reject is caught here so the customer sees the rule before they are
    // sent to a payment page.
    for (const bad of ["", " ", "abc", "25.555", "1e3", "-5", "$25", "25,00"]) {
      expect(validateAmount(bad, bounds())).not.toBeNull();
    }
  });

  it("takes the PRECISION from the schedule's minor-unit scale, not from two", () => {
    // A hard-coded two accepted `1000.50` on a zero-decimal currency — for the
    // service to refuse after the customer had committed — and refused a
    // perfectly good `1.005` on a three-decimal one.
    const zeroDecimal = bounds({ minor_unit_scale: 0, min_amount: "500" });
    expect(validateAmount("1000", zeroDecimal)).toBeNull();
    expect(validateAmount("1000.50", zeroDecimal)).toContain("no decimal");

    const threeDecimal = bounds({ minor_unit_scale: 3, min_amount: "1" });
    expect(validateAmount("1.005", threeDecimal)).toBeNull();
    expect(validateAmount("1.0005", threeDecimal)).toContain("3 decimal");
  });

  it("refuses amounts outside the fee schedule", () => {
    expect(validateAmount("4.99", bounds())).toContain("minimum");
    expect(validateAmount("0", bounds())).toContain("minimum");
    expect(validateAmount("25000.01", bounds())).toContain("maximum");
    expect(validateAmount("99999", bounds())).toContain("maximum");
  });

  it("accepts the bounds themselves, however they are spelled", () => {
    const b = bounds();
    for (const ok of ["5", "5.00", "25000", "25000.00"]) {
      expect(validateAmount(ok, b)).toBeNull();
    }
  });

  it("compares WITHOUT parsing, so no bound is decided on a rounded value", () => {
    // `Number("25.55")` is not 25.55 — it is the nearest double, and every
    // comparison against it inherits that error. The file's stated invariant
    // ("the amount stays a decimal string all the way to the wire") has to hold
    // in the validator too, or it is not an invariant.
    //
    // These are the values where a double and the decimal disagree, and the
    // ones a long-integer comparison gets wrong if it forgets to align widths.
    const b = bounds();
    for (const ok of ["25.55", "0025.00", "8.20", "1000.10"]) {
      expect(validateAmount(ok, b)).toBeNull();
    }
    // Digit-count ordering, not lexicographic: "9" < "10" numerically and the
    // other way round as strings.
    expect(validateAmount("9", b)).toBeNull();
    expect(validateAmount("100", b)).toBeNull();
    // Fraction widths are aligned before comparing: 5.1 > 5.09, and a naive
    // lexicographic compare of "1" against "09" says otherwise.
    expect(validateAmount("5.1", b)).toBeNull();
    expect(validateAmount("4.9", b)).toContain("minimum");
  });
});

// ── E5's park indicator ─────────────────────────────────────────────────────
//
// The billing service now says when it has STOPPED RETRYING a purchase and
// handed it to a human. Before it did, and before this build read it, a parked
// deposit was byte-identical on screen to one that was thirty seconds old — and
// this page told that customer their balance would update by itself.

describe("a parked purchase", () => {
  const NOW = new Date("2026-08-29T10:00:00Z");

  it("says so on its row, and says how long", () => {
    const row = depositRow(
      deposit({
        status: "pending",
        credited_at: undefined,
        needs_attention: true,
        needs_attention_since: "2026-08-26T10:00:00Z",
      }),
      false,
      NOW,
    );
    expect(row.needsAttention).toBe(true);
    expect(row.reductionNote).toContain("not progressing automatically");
    expect(row.reductionNote).toContain("3 days");
  });

  it("still says so with no timestamp, rather than saying nothing", () => {
    const row = depositRow(
      deposit({ status: "pending", credited_at: undefined, needs_attention: true }),
      false,
      NOW,
    );
    expect(row.needsAttention).toBe(true);
    expect(row.reductionNote).toContain("not progressing automatically");
    // No invented duration when the service gave no timestamp.
    expect(row.reductionNote).not.toContain("for ");
  });

  it("is not claimed for a purchase the service has not parked", () => {
    const absent = depositRow(deposit({ status: "pending", credited_at: undefined }));
    expect(absent.needsAttention).toBe(false);
    expect(absent.reductionNote ?? "").not.toContain("not progressing");
    // A service that predates the field must read as "not parked", never as
    // undefined reaching a template.
    const older = depositRow(
      deposit({ status: "pending", credited_at: undefined, needs_attention: undefined }),
    );
    expect(older.needsAttention).toBe(false);
  });

  it("replaces the return leg's promise that the balance updates by itself", () => {
    const message = landingMessage(
      { kind: "returned", depositId: "dep_1" },
      deposit({
        status: "paid_pending_credit",
        credited_at: undefined,
        needs_attention: true,
        needs_attention_since: "2026-08-29T08:00:00Z",
      }),
      NOW,
    );
    expect(message?.kind).toBe("stalled");
    expect(message?.tone).toBe("blocked");
    expect(message?.detail).toContain("2 hours");
    expect(message?.detail).toContain("support");
    // The two sentences that are FALSE for a parked deposit.
    expect(message?.detail).not.toContain("in a moment");
    expect(message?.detail).not.toContain("within a minute");
  });

  it("does not override an outcome the purchase already reached", () => {
    // Parked and later credited: the credit is the more important fact, and
    // announcing "needs attention" over money that arrived is its own lie.
    const credited = landingMessage(
      { kind: "returned", depositId: "dep_1" },
      deposit({ needs_attention: true }),
      NOW,
    );
    expect(credited?.kind).toBe("credited");

    const refunded = landingMessage(
      { kind: "returned", depositId: "dep_1" },
      deposit({
        status: "refunded",
        refunded_total: "100.000000000000",
        needs_attention: true,
      }),
      NOW,
    );
    expect(refunded?.kind).toBe("reduced");
  });
});

describe("waitingLabel", () => {
  const NOW = new Date("2026-08-29T10:00:00Z");

  it("is coarse, and singular when it should be", () => {
    expect(waitingLabel("2026-08-28T10:00:00Z", NOW)).toBe("1 day");
    expect(waitingLabel("2026-08-26T10:00:00Z", NOW)).toBe("3 days");
    expect(waitingLabel("2026-08-29T09:00:00Z", NOW)).toBe("1 hour");
    expect(waitingLabel("2026-08-29T07:00:00Z", NOW)).toBe("3 hours");
    expect(waitingLabel("2026-08-29T09:59:00Z", NOW)).toBe("1 minute");
    expect(waitingLabel("2026-08-29T09:59:59Z", NOW)).toBe("less than a minute");
  });

  it("reads an unusable timestamp as absent rather than as an age", () => {
    expect(waitingLabel(undefined, NOW)).toBeNull();
    expect(waitingLabel("", NOW)).toBeNull();
    expect(waitingLabel("not a date", NOW)).toBeNull();
    // Clock skew between this browser and the service. "-4 hours" is worse
    // than saying nothing.
    expect(waitingLabel("2026-08-29T14:00:00Z", NOW)).toBeNull();
  });
});

describe("a parked purchase that has since been resolved", () => {
  const NOW = new Date("2026-08-29T10:00:00Z");

  // The park stamp is never cleared by a manual close — only the credit path
  // clears it — so deriving the row's badge from the flag alone appended
  // "support has been notified" to an already-resolved purchase forever, beside
  // the "closed by support" note in the same row. The gate was written twice
  // (once in landingMessage, once, empty, in depositRow); it is one set now.
  it("stops asking for attention once support has closed it", () => {
    const row = depositRow(
      deposit({
        status: "closed",
        credited_at: undefined,
        manual_close_reason: "confirmed with the customer: the card was never charged",
        needs_attention: true,
        needs_attention_since: "2026-08-26T10:00:00Z",
      }),
      false,
      NOW,
    );
    expect(row.needsAttention).toBe(false);
    expect(row.reductionNote).toContain("closed by support");
    expect(row.reductionNote).not.toContain("not progressing automatically");
  });

  it("stops asking once the money actually arrived", () => {
    const row = depositRow(deposit({ needs_attention: true }), false, NOW);
    expect(row.needsAttention).toBe(false);
    expect(row.reductionNote ?? "").not.toContain("not progressing");
  });

  it("stops asking once it was refunded or reversed", () => {
    for (const status of ["refunded", "partially_refunded", "charged_back", "failed"]) {
      const row = depositRow(
        deposit({ status, credited_at: undefined, needs_attention: true }),
        false,
        NOW,
      );
      expect(row.needsAttention, `status ${status}`).toBe(false);
    }
  });

  it("still asks while the purchase is genuinely unfinished", () => {
    for (const status of ["pending", "paid_pending_credit"]) {
      const row = depositRow(
        deposit({ status, credited_at: undefined, needs_attention: true }),
        false,
        NOW,
      );
      expect(row.needsAttention, `status ${status}`).toBe(true);
    }
  });
});
