import { describe, expect, it } from "vitest";

import { age, minor, money, reconcileCandidateFor } from "./shared";
import { ratePercent } from "./billing-fee-schedules";

describe("billing formatters", () => {
  it("renders ledger decimals and minor units as the same currency", () => {
    expect(money("20.000000000000")).toBe(minor(2000));
    expect(money("16.500000000000")).toContain("16.50");
    expect(money(undefined)).toBe("—");
    expect(money("not a number")).toBe("not a number");
  });

  it("renders a stored rate as a percentage", () => {
    expect(ratePercent("0.055000")).toBe("5.5%");
    expect(ratePercent("garbage")).toBe("garbage");
  });

  it("anchors a reconcile on the recorded object, session first", () => {
    // A Stripe checkout deposit records both ids and stays session-anchored.
    expect(reconcileCandidateFor({ deposit_kind: "checkout", checkout_session_id: "cs_1", payment_intent_id: "pi_1" }))
      .toEqual({ kind: "session", id: "cs_1" });
    // An Airwallex checkout deposit has no session: the intent is the anchor.
    expect(reconcileCandidateFor({ deposit_kind: "checkout", payment_intent_id: "int_1" }))
      .toEqual({ kind: "intent", id: "int_1" });
    // A saved-card charge is intent-anchored.
    expect(reconcileCandidateFor({ deposit_kind: "saved_card", payment_intent_id: "pi_2" }))
      .toEqual({ kind: "intent", id: "pi_2" });
    // Nothing recorded yet: the kind AND the provider choose the field the
    // operator fills in — a parked Airwallex checkout has no session to name.
    expect(reconcileCandidateFor({ deposit_kind: "checkout" })).toEqual({ kind: "session", id: "" });
    expect(reconcileCandidateFor({ deposit_kind: "checkout", provider: "stripe" })).toEqual({ kind: "session", id: "" });
    expect(reconcileCandidateFor({ deposit_kind: "checkout", provider: "airwallex" })).toEqual({ kind: "intent", id: "" });
    expect(reconcileCandidateFor({ deposit_kind: "saved_card" })).toEqual({ kind: "intent", id: "" });
  });

  it("summarises an age in the largest whole unit", () => {
    expect(age(30)).toBe("30s");
    expect(age(600)).toBe("10m");
    expect(age(7200)).toBe("2h");
    expect(age(172800)).toBe("2d");
  });
});
