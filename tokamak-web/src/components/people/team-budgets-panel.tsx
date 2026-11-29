import { useEffect, useState } from "react";
import { Link } from "@tanstack/react-router";
import { getMyBudgets, organizationBudgetService, type BudgetPeriod } from "@/services/usage-limits-service";
import { UsageBar } from "@/components/admin/usage-limits/budget-table";
import { periodRatio, periodsFor } from "@/components/admin/usage-limits/budget-math";
import { formatPeriod, limitLabel, modelSetLabel } from "@/components/admin/usage-limits/shared";

// A team's budgets (mockup 06), read-only here: budget managers edit them under
// Organization › Budgets, and delegated team management waits for Team Authority.
// Managers read the organization workspace (every budget of the team and,
// with sub-teams, beneath it); anyone else sees the team budgets that apply to
// them.
type Row = { policy: UsageLimitPolicy; team: string; period?: Pick<BudgetPeriod, "used" | "reserved"> };

export function TeamBudgetsPanel({
  organizationId,
  teamIds,
  teamNames,
  canManage,
}: {
  organizationId: number;
  teamIds: number[];
  teamNames: Map<number, string>;
  canManage: boolean;
}) {
  const [rows, setRows] = useState<Row[] | null>(null);
  const [failed, setFailed] = useState(false);
  const key = teamIds.join(",");
  useEffect(() => {
    let cancelled = false;
    const ids = new Set(key.split(",").map(Number));
    const load = canManage
      ? organizationBudgetService(organizationId)
          .getWorkspace!()
          .then((ws) =>
            ws.policies
              .filter((p) => p.scope_kind === "team" && ids.has(p.scope_id ?? 0))
              .map((p) => ({ policy: p, team: teamNames.get(p.scope_id ?? 0) ?? "Team", period: periodsFor(ws, p.id).find((x) => x.subject_key === "shared") })),
          )
      : getMyBudgets(organizationId).then((r) =>
          r.budgets
            .filter((b) => b.applies_via === "team" && ids.has(b.team?.id ?? 0))
            .map((b) => ({ policy: b.policy, team: b.team?.name ?? "Team", period: b })),
        );
    load
      .then((r) => {
        if (cancelled) return;
        setFailed(false);
        setRows(r);
      })
      .catch(() => {
        if (cancelled) return;
        setFailed(true);
        setRows(null);
      });
    return () => {
      cancelled = true;
    };
  }, [organizationId, key, canManage, teamNames]);
  return (
    <section aria-label="Team budgets" className="min-w-0 space-y-3 rounded-xl border border-border bg-card p-4" data-testid="team-budgets">
      <div className="flex flex-wrap items-baseline justify-between gap-2">
        <h2 className="font-semibold">Budgets</h2>
        {canManage && (
          <Link to="/admin/organization/limits" className="text-xs text-primary hover:underline">
            Manage budgets
          </Link>
        )}
      </div>
      {failed ? (
        <p role="alert" className="text-sm text-destructive">The team's budgets could not be loaded. Refresh to try again.</p>
      ) : !rows ? (
        <p role="status" className="text-sm text-muted-foreground">Loading…</p>
      ) : rows.length === 0 ? (
        <p className="text-sm text-muted-foreground">No budget is set on this team. Organization budgets still apply.</p>
      ) : (
        <ul className="divide-y divide-border">
          {rows.map((r) => (
            <li key={r.policy.id} className="flex flex-wrap items-center justify-between gap-3 py-2">
              <div className="min-w-0">
                <div className="text-sm font-medium">{r.policy.name || r.team}</div>
                <div className="text-xs text-muted-foreground">
                  {r.team} · {limitLabel(r.policy)} per {formatPeriod(r.policy)} · {modelSetLabel(r.policy)} ·{" "}
                  {r.policy.enforcement_mode === "block" ? "stops requests" : "track only"}
                </div>
              </div>
              {r.policy.allocation === "per_user" ? (
                <span className="text-xs text-muted-foreground">per member</span>
              ) : (
                <UsageBar ratio={periodRatio(r.policy, r.period)} />
              )}
            </li>
          ))}
        </ul>
      )}
      <p className="text-xs text-muted-foreground">A team budget caps requests from keys attributed to the team; membership alone does not attribute a request.</p>
    </section>
  );
}
