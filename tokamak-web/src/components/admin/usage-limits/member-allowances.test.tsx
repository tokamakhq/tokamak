import { describe, expect, it } from "vitest";
import { renderToStaticMarkup } from "react-dom/server";
import type { BudgetPeriod, BudgetTarget } from "@/services/usage-limits-service";
import { canExtend, periodLimitUSD, periodRatio, periodRemainingUSD } from "./budget-math";
import { MemberAllowances } from "./member-allowances";
import { agentSubjectKeys, subjectLabel, targetLabels } from "./shared";

const policy = {
  id: 5,
  scope_kind: "organization",
  scope_id: 1,
  allocation: "per_user",
  window_kind: "fixed",
  window_seconds: 18000,
  time_zone: "UTC",
  limit_usd: "150",
  enabled: true,
  enforcement_mode: "block",
} as unknown as UsageLimitPolicy;

const period = (subject: string, used: string, extra?: string): BudgetPeriod => ({
  policy_id: 5,
  subject_key: subject,
  window_id: subject.length,
  period_start: "2026-11-10T06:00:00Z",
  period_end: "2026-11-10T11:00:00Z",
  used: { requests: 3, total_tokens: 10, cost_usd: used },
  reserved: { requests: 0, total_tokens: 0, cost_usd: "0" },
  ...(extra ? { extra_usd: extra } : {}),
});

const targets: BudgetTarget[] = [
  { scope_kind: "organization", id: 1, name: "Acme" },
  { scope_kind: "user", id: 7, name: "ada" },
  { scope_kind: "user", id: 8, name: "linus" },
  { scope_kind: "user", id: 9, name: "grace" },
];
const labels = new Map(targets.map((t) => [`${t.scope_kind}:${t.id}`, t.name]));

describe("window extension math", () => {
  it("raises only the window that carries it", () => {
    expect(periodLimitUSD(policy, period("user:7", "160", "50"))).toBe(200);
    expect(periodRemainingUSD(policy, period("user:7", "160", "50"))).toBe(40);
    expect(periodRatio(policy, period("user:7", "160", "50"))).toBeCloseTo(0.8);
    expect(periodLimitUSD(policy, period("user:8", "10"))).toBe(150);
    expect(periodRemainingUSD(policy, period("user:8", "170"))).toBe(0);
  });

  it("extends USD budgets that are not rolling", () => {
    expect(canExtend(policy)).toBe(true);
    expect(canExtend({ ...policy, window_kind: "rolling", rolling_days: 7 } as UsageLimitPolicy)).toBe(false);
    expect(canExtend({ ...policy, limit_usd: null, limit_requests: 10 } as UsageLimitPolicy)).toBe(false);
  });
});

describe("member allowances", () => {
  const html = renderToStaticMarkup(
    <MemberAllowances
      policy={policy}
      periods={[period("user:7", "150"), period("user:8", "20", "25"), period("user:42", "5")]}
      targets={targets}
      labels={labels}
      onAction={() => undefined}
    />,
  );

  it("lists every member, including one with no window yet and one who left", () => {
    for (const key of ["user:7", "user:8", "user:9", "user:42"]) expect(html).toContain(`allowance-${key}`);
    expect(html).toContain("Former member #42");
    expect(html).toContain("Opens on first request");
    expect(html).toContain("1 at limit · 0 near · 2 open · 1 not started");
  });

  it("puts the member at the limit first and shows the extension", () => {
    expect(html.indexOf("allowance-user:7")).toBeLessThan(html.indexOf("allowance-user:8"));
    expect(html).toContain("At limit");
    expect(html).toContain("incl. +$25.00 extended");
    expect(html).toContain("$175.00");
  });

  it("offers extend and reset on open windows only", () => {
    expect(html.match(/Extend/g)?.length).toBe(3);
    expect(html).toContain("Full allowance");
  });

  it("offers only reset on a rolling budget", () => {
    const rolling = renderToStaticMarkup(
      <MemberAllowances
        policy={{ ...policy, window_kind: "rolling", rolling_days: 7 } as UsageLimitPolicy}
        periods={[period("user:7", "1")]}
        targets={targets}
        labels={labels}
        onAction={() => undefined}
      />,
    );
    expect(rolling).not.toContain(">Extend<");
    expect(rolling).toContain("cannot be extended");
  });
});

describe("agents under a per-member budget", () => {
  // Production: the org's agents (service-account principals) spend under the
  // per-member budget as user:<id> and showed as "Former member #<id>".
  const withAgents: BudgetTarget[] = [
    ...targets,
    { scope_kind: "agent", id: 194279, name: "jan-slack-agent" },
    { scope_kind: "agent", id: 8, name: "should-not-win" },
  ];
  const agentLabels = targetLabels(withAgents);

  it("labels an agent's per-member window by the agent's name", () => {
    expect(subjectLabel("user:194279", agentLabels)).toBe("jan-slack-agent");
    expect(agentLabels.get("agent:194279")).toBe("jan-slack-agent");
    expect(subjectLabel("user:42", agentLabels)).toBe("Former member #42");
  });

  it("never relabels a real member as an agent", () => {
    expect(subjectLabel("user:8", agentLabels)).toBe("linus");
    expect(agentSubjectKeys(withAgents)).toEqual(new Set(["user:194279"]));
  });

  it("badges agent rows in the member table", () => {
    const html = renderToStaticMarkup(
      <MemberAllowances
        policy={policy}
        periods={[period("user:194279", "0.5"), period("user:42", "1")]}
        targets={withAgents}
        labels={agentLabels}
        onAction={() => undefined}
      />,
    );
    expect(html).toContain("jan-slack-agent");
    expect(html).not.toContain("Former member #194279");
    expect(html).toContain("Former member #42");
    expect(html.match(/>Agent</g)?.length).toBe(1);
  });
});
