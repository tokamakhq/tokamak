import { Link } from "@tanstack/react-router";
import { Button } from "@tokamak/ui";
import type { BudgetPeriod, BudgetWorkspace } from "@/services/usage-limits-service";
import { periodRatio, periodRemainingUSD, periodsFor } from "./budget-math";
import type { BudgetSplit } from "@/services/byok-service";
import {
  formatCurrency,
  formatCount,
  formatPeriod,
  formatInZone,
  formatReset,
  limitLabel,
  modelSetLabel,
  policyScope,
  type ScopeLabelMap,
} from "./shared";

// Settings › Budgets as one table grouped by owner (mockup 01): period, limit,
// used this period, remaining, models, what happens at the limit. The period
// figures come from the workspace's server-summed `periods`, so a rolling
// budget shows its whole trailing range, not today's bucket.

const groups: { kind: UsageLimitScopeKind; title: string }[] = [
  { kind: "organization", title: "Organization" },
  { kind: "team", title: "Teams" },
  { kind: "user", title: "Members" },
  { kind: "agent", title: "Agents" },
];

export function UsageBar({ ratio, showOver = true }: { ratio: number; showOver?: boolean }) {
  const pct = Math.round(ratio * 100);
  const tone = ratio >= 1 ? "bg-destructive" : ratio >= 0.8 ? "bg-amber-500" : "bg-primary";
  return (
    <div className="flex items-center gap-2">
      <div className="h-1.5 w-28 overflow-hidden rounded-full bg-muted" aria-hidden="true">
        <div className={`h-full ${tone}`} style={{ width: `${Math.min(100, pct)}%` }} />
      </div>
      <span className="text-xs tabular-nums text-muted-foreground">{pct}%</span>
      {showOver && ratio >= 1 && <span className="rounded-full bg-destructive px-1.5 text-xs text-destructive-foreground">Over</span>}
    </div>
  );
}

function remainingLabel(policy: UsageLimitPolicy, period?: BudgetPeriod): string {
  if (policy.limit_usd != null) return formatCurrency(periodRemainingUSD(policy, period), 2);
  if (policy.limit_requests != null)
    return `${formatCount(Math.max(0, policy.limit_requests - (period?.used.requests ?? 0) - (period?.reserved.requests ?? 0)))} req`;
  if (policy.limit_total_tokens != null)
    return `${formatCount(Math.max(0, policy.limit_total_tokens - (period?.used.total_tokens ?? 0) - (period?.reserved.total_tokens ?? 0)))} tok`;
  return "—";
}

function ended(policy: UsageLimitPolicy): "upcoming" | "ended" | null {
  if (policy.window_kind !== "date_range") return null;
  const now = Date.now();
  if (policy.starts_at && new Date(policy.starts_at).getTime() > now) return "upcoming";
  if (policy.ends_at && new Date(policy.ends_at).getTime() <= now) return "ended";
  return null;
}

export function BudgetTable({
  data,
  labels,
  splits,
  editing,
  onEdit,
  onReset,
  onDelete,
}: {
  data: BudgetWorkspace;
  labels: ScopeLabelMap;
  splits: Map<number, BudgetSplit>;
  editing: boolean;
  onEdit: (policy: UsageLimitPolicy) => void;
  onReset: (windowId: number, name: string) => void;
  onDelete: (policy: UsageLimitPolicy, name: string) => void;
}) {
  return (
    <div className="overflow-x-auto rounded-lg border" data-testid="budget-table">
      <table className="w-full min-w-[900px] text-sm">
        <thead className="bg-muted/40 text-left text-xs uppercase tracking-wide text-muted-foreground">
          <tr>
            <th className="px-3 py-2 font-medium">Budget</th>
            <th className="px-3 py-2 font-medium">Period</th>
            <th className="px-3 py-2 text-right font-medium">Limit</th>
            <th className="px-3 py-2 font-medium">Used this period</th>
            <th className="px-3 py-2 text-right font-medium">Remaining</th>
            <th className="px-3 py-2 font-medium">Models</th>
            <th className="px-3 py-2 font-medium">At the limit</th>
            <th className="px-3 py-2"><span className="sr-only">Actions</span></th>
          </tr>
        </thead>
        {groups.map((group) => {
          const rows = data.policies.filter((p) => p.scope_kind === group.kind);
          if (rows.length === 0) return null;
          return (
            <tbody key={group.kind}>
              <tr>
                <th colSpan={8} className="border-t bg-muted/20 px-3 py-1.5 text-left text-xs font-medium uppercase tracking-wide text-muted-foreground">
                  {group.title}
                </th>
              </tr>
              {rows.map((policy) => {
                const owner = policyScope(policy, labels);
                const name = policy.name || owner;
                const periods = periodsFor(data, policy.id);
                const shared = periods.find((p) => p.subject_key === "shared");
                const perMember = policy.allocation === "per_user" || policy.allocation === "per_tag";
                const perTag = policy.allocation === "per_tag";
                const tagged = policy.scope_kind === "agent" && policy.tag_match?.length ? `tagged ${policy.tag_match.join(" + ")} · ` : "";
                const state = ended(policy);
                const split = splits.get(policy.id);
                return (
                  <tr key={policy.id} className="border-t align-top" data-testid={`usage-limit-policy-${policy.id}`}>
                    <td className="px-3 py-3">
                      <Link
                        to="/admin/organization/limits/$policyId"
                        params={{ policyId: String(policy.id) }}
                        className="font-medium hover:underline"
                      >
                        {name}
                      </Link>
                      <div className="mt-0.5 text-xs text-muted-foreground">
                        {policy.name ? `${owner} · ` : ""}
                        {tagged}
                        {perTag ? `each ${policy.tag_key}: value its own allowance` : perMember ? "each member's own allowance" : "one shared pool"}
                        {!policy.enabled && " · disabled"}
                      </div>
                    </td>
                    <td className="px-3 py-3">
                      <div>{formatPeriod(policy)}</div>
                      <div className="text-xs text-muted-foreground">
                        {state === "upcoming"
                          ? "starts " + formatReset(policy.starts_at ?? undefined)
                          : state === "ended"
                            ? "ended"
                            : shared
                              ? `${policy.window_kind === "rolling" ? "oldest day drops" : "resets"} ${formatInZone(shared.period_end, policy.time_zone)}`
                              : perMember
                                ? `${periods.length} ${perTag ? "tag value" : "member"} window${periods.length === 1 ? "" : "s"} open`
                                : "no usage yet"}
                      </div>
                    </td>
                    <td className="px-3 py-3 text-right tabular-nums">{limitLabel(policy)}</td>
                    <td className="px-3 py-3">
                      {perMember ? (
                        <span className="text-xs text-muted-foreground">{perTag ? "per tag value" : "per member"} — see details</span>
                      ) : (
                        <>
                          <UsageBar ratio={periodRatio(policy, shared)} />
                          {split && (
                            <span className="mt-1 block text-xs text-muted-foreground" data-testid="budget-org-key-split">
                              {formatCurrency(split.tokamak_cost_usd)} Tokamak · {formatCurrency(split.org_key_cost_usd)} your keys
                            </span>
                          )}
                        </>
                      )}
                    </td>
                    <td className="px-3 py-3 text-right tabular-nums">{perMember ? "—" : remainingLabel(policy, shared)}</td>
                    <td className="max-w-48 px-3 py-3">
                      <span className="break-words text-xs">{modelSetLabel(policy)}</span>
                    </td>
                    <td className="px-3 py-3">
                      <span
                        className={`rounded-full border px-2 py-0.5 text-xs ${
                          policy.enforcement_mode === "block" ? "border-destructive/30 bg-destructive/10 text-destructive" : "bg-muted"
                        }`}
                      >
                        {policy.enforcement_mode === "block" ? "Stops requests" : "Track only"}
                      </span>
                    </td>
                    <td className="whitespace-nowrap px-3 py-2 text-right">
                      <Button type="button" variant="ghost" size="sm" disabled={editing} onClick={() => onEdit(policy)} aria-label={`Edit budget for ${name}`}>
                        Edit
                      </Button>
                      {shared && (
                        <Button type="button" variant="ghost" size="sm" onClick={() => onReset(shared.window_id, name)}>
                          Reset
                        </Button>
                      )}
                      <Button type="button" variant="ghost" size="sm" onClick={() => onDelete(policy, name)} aria-label={`Delete budget for ${name}`}>
                        Delete
                      </Button>
                    </td>
                  </tr>
                );
              })}
            </tbody>
          );
        })}
      </table>
    </div>
  );
}
