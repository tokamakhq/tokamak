import { useEffect, useMemo, useState } from "react";
import { Link } from "@tanstack/react-router";
import { ArrowLeft, Plus, RefreshCw, RotateCcw } from "lucide-react";
import { Button, PageHeader } from "@tokamak/ui";
import { AgentBadge } from "@tokamak/analytics";
import {
  organizationBudgetService,
  type BudgetAdjustment,
  type BudgetBreakdown,
  type BudgetEventsResponse,
  type BudgetWorkspace,
} from "@/services/usage-limits-service";
import { useOrganizationStore } from "@/stores/organization-store";
import { UsageBar } from "./budget-table";
import { canExtend, periodLimitUSD, periodRatio, periodRemainingUSD, periodsFor } from "./budget-math";
import { AdjustmentLog, MemberAllowances, WindowActionDialog, type WindowAction } from "./member-allowances";
import {
  amountNumber,
  formatCount,
  formatCurrency,
  formatInZone,
  formatPeriod,
  formatReset,
  limitLabel,
  modelSetLabel,
  policyScope,
  subjectLabel,
  tagRuleLabel,
  targetLabels,
} from "./shared";

// One budget (mockup 03): current-period stats, spend by member and by model,
// and the alert log with every delivery attempt.

function Stat({ label, value, note }: { label: string; value: string; note?: string }) {
  return (
    <div className="rounded-lg border bg-card p-4">
      <p className="text-xs font-medium uppercase tracking-wide text-muted-foreground">{label}</p>
      <p className="mt-1 text-2xl font-semibold tabular-nums">{value}</p>
      {note && <p className="mt-1 text-xs text-muted-foreground">{note}</p>}
    </div>
  );
}

const statusTone: Record<string, string> = {
  sent: "bg-emerald-100 text-emerald-800",
  failed: "bg-destructive/10 text-destructive",
  skipped: "bg-muted text-muted-foreground",
};

export function BudgetDetailPage({ policyId }: { policyId: number }) {
  const organizationId = useOrganizationStore((s) => s.activeOrganizationId);
  const service = useMemo(
    () => (organizationId ? organizationBudgetService(organizationId) : null),
    [organizationId],
  );
  const [data, setData] = useState<BudgetWorkspace | null>(null);
  const [events, setEvents] = useState<BudgetEventsResponse | null>(null);
  const [breakdown, setBreakdown] = useState<BudgetBreakdown | null>(null);
  const [adjustments, setAdjustments] = useState<BudgetAdjustment[]>([]);
  const [action, setAction] = useState<WindowAction | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [revision, setRevision] = useState(0);
  useEffect(() => {
    if (!service) return;
    let cancelled = false;
    Promise.all([
      service.getWorkspace!(),
      service.getEvents!(policyId),
      service.getBreakdown!(policyId),
      // The log is an addition: an older server without it still shows the page.
      service.getAdjustments ? service.getAdjustments(policyId).catch(() => []) : Promise.resolve([]),
    ])
      .then(([ws, ev, bd, adj]) => {
        if (cancelled) return;
        setError(null);
        setData(ws);
        setEvents(ev);
        setBreakdown(bd);
        setAdjustments(adj);
      })
      .catch((e) => !cancelled && setError(e instanceof Error ? e.message : "The budget could not be loaded"));
    return () => {
      cancelled = true;
    };
  }, [service, policyId, revision]);

  const policy = data?.policies.find((p) => p.id === policyId);
  const labels = targetLabels(data?.targets ?? []);
  const back = (
    <Link to="/admin/organization/limits" className="inline-flex items-center gap-1 text-sm text-primary hover:underline">
      <ArrowLeft className="size-4" aria-hidden="true" /> Back to budgets
    </Link>
  );
  if (error)
    return (
      <div className="space-y-4">
        {back}
        <p role="alert" className="text-destructive">{error}</p>
      </div>
    );
  if (!data || !events || !breakdown) return <p role="status">Loading budget…</p>;
  if (!policy)
    return (
      <div className="space-y-4">
        {back}
        <p>This budget no longer exists.</p>
      </div>
    );

  const owner = policyScope(policy, labels);
  const periods = periodsFor(data, policy.id);
  const shared = periods.find((p) => p.subject_key === "shared");
  const used = amountNumber(shared?.used.cost_usd);
  const reserved = amountNumber(shared?.reserved.cost_usd);
  const limit = periodLimitUSD(policy, shared);
  const sharedExtra = amountNumber(shared?.extra_usd);
  const rolling = policy.window_kind === "rolling";
  // Targets list every current member; someone who has since left the
  // organization still has a period row, labelled by id.
  const memberName = (key: string) => subjectLabel(key, labels);
  const perTag = policy.allocation === "per_tag";
  const tagRule = tagRuleLabel(policy);

  return (
    <div className="space-y-6" data-testid="budget-detail">
      {back}
      <PageHeader
        as="h1"
        title={policy.name || owner}
        description={`${limitLabel(policy)} per ${formatPeriod(policy)} · ${modelSetLabel(policy)} · ${owner}${
          policy.allocation === "per_user" ? " · each member's own allowance" : ""
        }${tagRule ? ` · ${tagRule}` : ""} · ${policy.enforcement_mode === "block" ? "stops requests" : "track only"}`}
      />
      <div className="flex flex-wrap gap-2">
        <Button type="button" variant="outline" onClick={() => setRevision((v) => v + 1)}>
          <RefreshCw aria-hidden="true" /> Refresh
        </Button>
      </div>
      {policy.allocation !== "per_user" && !perTag && (
        <div className="grid gap-3 sm:grid-cols-2 lg:grid-cols-4">
          <Stat
            label={rolling ? `Used · last ${policy.rolling_days} days` : "Used this period"}
            value={policy.limit_usd != null ? formatCurrency(used, 2) : formatCount(shared?.used.requests ?? 0) + " req"}
            note={
              policy.limit_usd != null
                ? `${Math.round(periodRatio(policy, shared) * 100)}% of ${formatCurrency(limit, 2)}${
                    sharedExtra > 0 ? ` (incl. +${formatCurrency(sharedExtra, 2)} extended)` : ""
                  } · settled figures`
                : undefined
            }
          />
          <Stat label="Reserved · in flight" value={formatCurrency(reserved, 4)} note="Requests holding a ceiling until they settle" />
          <Stat
            label="Remaining"
            value={policy.limit_usd != null ? formatCurrency(periodRemainingUSD(policy, shared), 2) : "—"}
            note="After reservations · the X-Tokamak-Budget-Remaining header"
          />
          <Stat
            label={rolling ? "Next release" : "Resets"}
            value={rolling ? formatCurrency(shared?.next_release_usd ?? 0, 2) : formatInZone(shared?.period_end, policy.time_zone)}
            note={rolling ? `The oldest day leaves the range ${formatInZone(shared?.period_end, policy.time_zone)}` : undefined}
          />
        </div>
      )}
      {policy.allocation !== "per_user" && !perTag && shared && (
        <div className="flex flex-wrap gap-2" data-testid="shared-window-actions">
          {canExtend(policy) && (
            <Button
              type="button"
              variant="outline"
              onClick={() => setAction({ kind: "extend", windowId: shared.window_id, subject: owner, period: shared })}
            >
              <Plus aria-hidden="true" /> Extend this period
            </Button>
          )}
          <Button
            type="button"
            variant="ghost"
            onClick={() => setAction({ kind: "reset", windowId: shared.window_id, subject: owner, period: shared })}
          >
            <RotateCcw aria-hidden="true" /> Reset this period
          </Button>
        </div>
      )}
      {policy.allocation === "per_user" && (
        <MemberAllowances
          policy={policy}
          periods={periods}
          targets={data.targets}
          labels={labels}
          onAction={setAction}
        />
      )}
      {perTag && (
        <section className="rounded-lg border p-4" data-testid="budget-allowances">
          <h2 className="font-semibold">{`Allowances by ${policy.tag_key}: tag`}</h2>
          {(
            <p className="mt-1 text-sm text-muted-foreground">
              Each value of the agent's <code>{policy.tag_key}:</code> tag has its own allowance. The {Math.min(periods.length, 100)} heaviest this period are shown; a request without exactly one such tag is refused with 400.
            </p>
          )}
          {periods.length === 0 ? (
            <p className="mt-2 text-sm text-muted-foreground">No tag value has used this budget in the current period.</p>
          ) : (
            <ul className="mt-3 space-y-2 text-sm">
              {periods.map((p) => (
                <li key={p.subject_key} className="flex flex-wrap items-center justify-between gap-3">
                  <span>{memberName(p.subject_key)}</span>
                  <UsageBar ratio={periodRatio(policy, p)} />
                </li>
              ))}
            </ul>
          )}
        </section>
      )}
      <div className="grid gap-6 lg:grid-cols-3">
        <div className="space-y-6 lg:col-span-2">
          <section className="rounded-lg border">
            <h2 className="border-b px-4 py-3 font-semibold">Spend by member</h2>
            {breakdown.by_member.length === 0 ? (
              <p className="p-4 text-sm text-muted-foreground">Nothing has been counted in this period yet.</p>
            ) : (
              <table className="w-full text-sm">
                <thead className="text-left text-xs uppercase text-muted-foreground">
                  <tr>
                    <th className="px-4 py-2 font-medium">Member</th>
                    <th className="px-4 py-2 text-right font-medium">Requests</th>
                    <th className="px-4 py-2 text-right font-medium">Spend</th>
                  </tr>
                </thead>
                <tbody>
                  {breakdown.by_member.map((m) => (
                    <tr key={m.user_id} className="border-t">
                      <td className="px-4 py-2">
                        <span className="inline-flex items-center gap-1.5">{m.name}{m.principal_kind === "agent" ? <AgentBadge /> : null}</span>
                      </td>
                      <td className="px-4 py-2 text-right tabular-nums">{formatCount(m.requests)}</td>
                      <td className="px-4 py-2 text-right tabular-nums">{formatCurrency(m.spend_usd, 4)}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            )}
          </section>
          <section className="rounded-lg border">
            <h2 className="border-b px-4 py-3 font-semibold">Spend by model</h2>
            {breakdown.by_model.length === 0 ? (
              <p className="p-4 text-sm text-muted-foreground">Nothing has been counted in this period yet.</p>
            ) : (
              <table className="w-full text-sm">
                <thead className="text-left text-xs uppercase text-muted-foreground">
                  <tr>
                    <th className="px-4 py-2 font-medium">Model</th>
                    <th className="px-4 py-2 text-right font-medium">Requests</th>
                    <th className="px-4 py-2 text-right font-medium">Spend</th>
                  </tr>
                </thead>
                <tbody>
                  {breakdown.by_model.map((m) => (
                    <tr key={m.model} className="border-t">
                      <td className="px-4 py-2 font-mono text-xs">{m.model}</td>
                      <td className="px-4 py-2 text-right tabular-nums">{formatCount(m.requests)}</td>
                      <td className="px-4 py-2 text-right tabular-nums">{formatCurrency(m.spend_usd, 4)}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            )}
            <p className="border-t px-4 py-2 text-xs text-muted-foreground">
              Only what this budget counted. Requests to models outside its set fell through to the other budgets that apply.
            </p>
          </section>
        </div>
        <div className="space-y-6">
          <section className="rounded-lg border p-4 text-sm">
            <h2 className="mb-3 font-semibold">About</h2>
            <dl className="grid grid-cols-[auto_1fr] gap-x-4 gap-y-2">
              <dt className="text-muted-foreground">Owner</dt>
              <dd>{owner}</dd>
              <dt className="text-muted-foreground">Period</dt>
              <dd>{formatPeriod(policy)}</dd>
              <dt className="text-muted-foreground">Models</dt>
              <dd className="break-words">{modelSetLabel(policy)}</dd>
              <dt className="text-muted-foreground">Alerts</dt>
              <dd>{policy.alert_thresholds?.length ? policy.alert_thresholds.map((t) => `${t}%`).join(", ") : "none"}</dd>
              <dt className="text-muted-foreground">Own keys</dt>
              <dd>{policy.exclude_org_key ? "not counted" : "counted"}</dd>
            </dl>
          </section>
          <AdjustmentLog adjustments={adjustments} labels={labels} />
          <section className="rounded-lg border p-4 text-sm" data-testid="budget-events">
            <h2 className="mb-1 font-semibold">Alerts</h2>
            {!events.email_configured && (
              <p className="mb-2 text-xs text-muted-foreground">Email is not configured on this deployment; alerts are recorded and shown here.</p>
            )}
            {events.events.length === 0 ? (
              <p className="text-muted-foreground">No threshold crossed yet.</p>
            ) : (
              <ul className="space-y-3">
                {events.events.map((e) => (
                  <li key={e.id} className="border-t pt-3 first:border-t-0 first:pt-0">
                    <p>
                      <span className="rounded-full border px-2 text-xs">{e.threshold}%</span>{" "}
                      crossed · {e.dimension === "usd" ? formatCurrency(e.used, 2) : formatCount(amountNumber(e.used))} used
                      <span className="block text-xs text-muted-foreground">{formatReset(e.occurred_at)}</span>
                    </p>
                    <ul className="mt-1 space-y-0.5">
                      {e.deliveries.map((d, i) => (
                        <li key={i} className="flex items-center justify-between gap-2 text-xs">
                          <span className="truncate">{d.channel === "webhook" ? "Webhook · " : "Email · "}{d.recipient}</span>
                          <span className={`rounded px-1.5 ${statusTone[d.status] ?? ""}`} title={d.error}>
                            {d.status}
                          </span>
                        </li>
                      ))}
                      {e.deliveries.length === 0 && <li className="text-xs text-muted-foreground">Delivery pending</li>}
                    </ul>
                  </li>
                ))}
              </ul>
            )}
          </section>
        </div>
      </div>
      {service && (
        <WindowActionDialog
          action={action}
          policy={policy}
          service={service}
          onClose={() => setAction(null)}
          onDone={() => {
            setAction(null);
            setRevision((v) => v + 1);
          }}
        />
      )}
    </div>
  );
}
