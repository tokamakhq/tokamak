import { describe, expect, it } from "vitest";
import {
  budgetMeters,
  dailyBurn,
  daysUntil,
  formatHours,
  greeting,
  homeNotice,
  needsYou,
  resetText,
  runwayDays,
  setupSteps,
  unattributedShare,
  type HomeMeter,
} from "./home-v2-model";

const now = new Date("2026-09-23T07:00:00Z");

function decision({ policy: policyOver, ...over }: Partial<Omit<UsageLimitDecision, "policy">> & { policy?: Partial<UsageLimitPolicy> }): UsageLimitDecision {
  const policy: UsageLimitPolicy = {
    id: 1,
    scope_kind: "user",
    allocation: "shared",
    window_seconds: 0,
    enabled: true,
    enforcement_mode: "block",
    ...policyOver,
  } as UsageLimitPolicy;
  return {
    policy,
    window: { id: 1, policy_id: policy.id, subject_key: "u", window_start: "2026-09-01T00:00:00Z", window_end: "2026-10-01T00:00:00Z", used_requests: 0, used_total_tokens: 0, used_cost_usd: "0", reserved_requests: 0, reserved_total_tokens: 0, reserved_cost_usd: "0", status: "open" },
    subject_key: "u",
    would_exceed: false,
    remaining: {},
    used: {},
    reserved: {},
    limit: {},
    ...over,
  };
}

describe("budgetMeters", () => {
  it("keeps only USD limits, names each scope and sorts the tightest first", () => {
    const status: UsageLimitStatus = {
      allowed: true,
      decisions: [
        decision({ policy: { id: 1, scope_kind: "user" }, limit: { cost_usd: "600" }, used: { cost_usd: "412.6" }, remaining: { cost_usd: "187.4" } }),
        decision({ policy: { id: 2, scope_kind: "team", scope_id: 9 }, limit: { cost_usd: 2500 }, used: { cost_usd: 2100 }, reserved: { cost_usd: 40.15 } }),
        decision({ policy: { id: 3, scope_kind: "organization", scope_id: 4 }, limit: { requests: 1000 } }),
      ],
    };
    const meters = budgetMeters(status, { you: "Your budget", organization: "Acme", teams: { 9: "Platform" } });
    expect(meters.map((m) => m.label)).toEqual(["Platform", "Your budget"]);
    expect(meters[0]).toMatchObject({ scope: "team", scopeId: 9, pct: 86, used: 2140.15, remaining: 359.85, blocking: true });
    expect(meters[1]).toMatchObject({ pct: 69, remaining: 187.4 });
  });
  it("is empty without a status", () => {
    expect(budgetMeters(null, { you: "", organization: "", teams: {} })).toEqual([]);
  });
});

describe("needsYou", () => {
  const meter = (pct: number, blocking = true): HomeMeter => ({ key: `team:9:${pct}`, label: "Platform", scope: "team", scopeId: 9, used: pct, limit: 100, remaining: 100 - pct, pct, windowEnd: "2026-10-01T00:00:00Z", blocking });
  it("warns from 85%, is critical from 95% only when the policy blocks, and ignores the rest", () => {
    const out = needsYou({ meters: [meter(50), meter(86), meter(97), meter(97, false)], canManageLimits: false, now });
    expect(out.map((a) => a.severity)).toEqual(["crit", "warn", "warn"]);
    expect(out[0].title).toBe("Platform budget is at 97%");
    expect(out[0].detail).toContain("until it resets in 8 days");
    expect(out[0].detail).toContain("Requests stop at the cap.");
    expect(out[0]).toMatchObject({ to: "/settings/usage", label: "See budget" });
  });
  it("sends a limits manager to the org limits page", () => {
    expect(needsYou({ meters: [meter(90)], canManageLimits: true, now })[0]).toMatchObject({ to: "/admin/organization/limits", label: "Review limit" });
  });
  it("adds the wallet runway and the unattributed share, ranks by severity and caps at four", () => {
    const out = needsYou({
      meters: [meter(86), meter(87), meter(88)],
      wallet: { available: "1840.22", burnPerDay: 96.4 },
      unattributedShare: 0.97,
      canManageLimits: true,
      now,
    });
    expect(out).toHaveLength(4);
    // Three budget warnings first (insertion order within a severity), then the wallet; the info item falls off the cap.
    expect(out[3]).toMatchObject({ key: "wallet:runway", severity: "warn", title: "Wallet runway is 19 days", to: "/settings/billing" });
    expect(out.some((a) => a.key === "agents:unattributed")).toBe(false);
    const few = needsYou({ meters: [], wallet: { available: 100, burnPerDay: 10 }, unattributedShare: 0.5, canManageLimits: false, now });
    expect(few.map((a) => [a.key, a.severity])).toEqual([["wallet:runway", "crit"], ["agents:unattributed", "info"]]);
    expect(few[1].title).toBe("50% of your usage has no agent");
  });
  it("says nothing about a healthy wallet or a well-attributed member", () => {
    expect(needsYou({ meters: [], wallet: { available: 5000, burnPerDay: 10 }, unattributedShare: 0.2, canManageLimits: false, now })).toEqual([]);
    expect(needsYou({ meters: [], wallet: { available: 0, burnPerDay: 0 }, canManageLimits: false, now })).toEqual([]);
  });
});

describe("homeNotice", () => {
  it("is the first non-informational action", () => {
    const actions = needsYou({ meters: [], unattributedShare: 0.9, wallet: { available: 100, burnPerDay: 5 }, canManageLimits: false, now });
    expect(homeNotice(actions)?.key).toBe("wallet:runway");
    expect(homeNotice(actions.filter((a) => a.severity === "info"))).toBeNull();
  });
});

describe("setupSteps", () => {
  it("treats unknown facts as undone and adds owner steps", () => {
    const member = setupSteps({ requests: null, sessions: 0, budgets: 2, insights: true, owner: false, members: null, orgPolicies: null });
    expect(member.map((s) => [s.key, s.done])).toEqual([["request", false], ["launch", false], ["budget", true]]);
    // Insights unknown keeps the launch step undone; Insights off drops it, since it could never complete.
    expect(setupSteps({ requests: 1, sessions: null, budgets: 1, insights: null, owner: false, members: null, orgPolicies: null }).map((s) => s.key)).toEqual(["request", "launch", "budget"]);
    expect(setupSteps({ requests: 1, sessions: null, budgets: 1, insights: false, owner: false, members: null, orgPolicies: null }).map((s) => s.key)).toEqual(["request", "budget"]);
    const owner = setupSteps({ requests: 12, sessions: 3, budgets: 1, insights: true, owner: true, members: 1, orgPolicies: 0 });
    expect(owner.map((s) => s.key)).toEqual(["request", "launch", "budget", "org-budget", "invite"]);
    expect(owner.filter((s) => s.done)).toHaveLength(3);
  });
});

describe("small helpers", () => {
  it("greets by the first name and the local hour", () => {
    expect(greeting(new Date(2026, 8, 23, 9), "Casey Loc")).toBe("Good morning, Casey");
    expect(greeting(new Date(2026, 8, 23, 14), "")).toBe("Good afternoon");
    expect(greeting(new Date(2026, 8, 23, 21), null)).toBe("Good evening");
    expect(greeting(new Date(2026, 8, 23, 2), "A")).toBe("Good evening, A");
  });
  it("counts whole days, runway and burn", () => {
    expect(daysUntil("2026-10-01T00:00:00Z", now)).toBe(8);
    expect(daysUntil("2026-09-01T00:00:00Z", now)).toBe(0);
    expect(daysUntil("nope", now)).toBe(0);
    expect(runwayDays("1840.22", 96.4)).toBe(19);
    expect(runwayDays(100, 0)).toBeNull();
    expect(dailyBurn([{ estimated_cost_usd: "70" }, { estimated_cost_usd: 0 }, { estimated_cost_usd: "x" }], 7)).toBe(10);
  });
  it("formats hours and the unattributed share", () => {
    expect(formatHours(13_200)).toBe("3h 40m");
    expect(formatHours(720)).toBe("12m");
    expect(formatHours(0)).toBe("0m");
    expect(formatHours(3570)).toBe("1h 00m");
    expect(formatHours(7170)).toBe("2h 00m");
    expect(resetText("2026-10-01T00:00:00Z", now)).toBe("resets in 8 days");
    expect(resetText("2026-09-24T00:00:00Z", now)).toBe("resets in 1 day");
    expect(resetText("2026-09-01T00:00:00Z", now)).toBe("");
    expect(unattributedShare([{ key: "none", estimated_cost_usd: "97" }, { key: "a1", estimated_cost_usd: 3 }])).toBe(0.97);
    expect(unattributedShare([{ key: "a1", estimated_cost_usd: 0 }])).toBeNull();
    expect(unattributedShare(undefined)).toBeNull();
  });
});
