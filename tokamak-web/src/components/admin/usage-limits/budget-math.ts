import type { BudgetPeriod, BudgetWorkspace } from "@/services/usage-limits-service";
import { amountNumber } from "./shared";

// Period arithmetic shared by the budget table, detail page, member cards and
// team panel.

/** Whether this budget's windows accept an administrator extension: a USD
 * limit on any period but rolling (server: usagelimits.CanExtend). */
export function canExtend(policy: UsageLimitPolicy): boolean {
  return policy.limit_usd != null && policy.window_kind !== "rolling";
}

/** The period's USD limit: the budget's, plus any administrator extension on
 * this window (extend applies to one window only). */
export function periodLimitUSD(policy: UsageLimitPolicy, period?: Pick<BudgetPeriod, "extra_usd">): number {
  return amountNumber(policy.limit_usd) + amountNumber(period?.extra_usd);
}

/** USD left in the period after settled spend and in-flight reservations. */
export function periodRemainingUSD(policy: UsageLimitPolicy, period?: Pick<BudgetPeriod, "used" | "reserved" | "extra_usd">): number {
  return Math.max(0, periodLimitUSD(policy, period) - amountNumber(period?.used.cost_usd) - amountNumber(period?.reserved.cost_usd));
}

/** used / limit in the budget's furthest-along dimension, 0..∞. */
export function periodRatio(policy: UsageLimitPolicy, period?: Pick<BudgetPeriod, "used" | "reserved" | "extra_usd">): number {
  if (!period) return 0;
  const ratios: number[] = [];
  const usd = periodLimitUSD(policy, period);
  if (policy.limit_usd != null && usd > 0)
    ratios.push((amountNumber(period.used.cost_usd) + amountNumber(period.reserved.cost_usd)) / usd);
  if (policy.limit_requests)
    ratios.push(((period.used.requests ?? 0) + (period.reserved.requests ?? 0)) / policy.limit_requests);
  if (policy.limit_total_tokens)
    ratios.push(((period.used.total_tokens ?? 0) + (period.reserved.total_tokens ?? 0)) / policy.limit_total_tokens);
  return ratios.length ? Math.max(...ratios) : 0;
}

export function periodsFor(data: BudgetWorkspace, policyId: number): BudgetPeriod[] {
  if (data.periods) return data.periods.filter((p) => p.policy_id === policyId);
  return data.windows
    .filter((w) => w.policy_id === policyId)
    .map((w) => ({
      policy_id: w.policy_id,
      subject_key: w.subject_key,
      window_id: w.id,
      period_start: w.window_start,
      period_end: w.window_end,
      used: { requests: w.used_requests, total_tokens: w.used_total_tokens, cost_usd: w.used_cost_usd },
      reserved: { requests: w.reserved_requests, total_tokens: w.reserved_total_tokens, cost_usd: w.reserved_cost_usd },
      extra_usd: w.extra_cost_usd,
    }));
}

