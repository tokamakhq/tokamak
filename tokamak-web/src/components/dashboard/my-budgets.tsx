import { useEffect, useState } from "react";
import { RefreshCw } from "lucide-react";
import { Button, Skeleton } from "@tokamak/ui";
import { getMyBudgets, type MyBudget } from "@/services/usage-limits-service";
import { useOrganizationStore } from "@/stores/organization-store";
import { useAuth } from "@/stores/auth-store";
import { UsageBar } from "@/components/admin/usage-limits/budget-table";
import { periodRatio } from "@/components/admin/usage-limits/budget-math";
import {
  amountNumber,
  formatCount,
  formatCurrency,
  formatInZone,
  formatPeriod,
  modelSetLabel,
} from "@/components/admin/usage-limits/shared";

// Your budgets (mockup 05, without the picker that arrives with spend
// accounts): every budget that can apply to your requests, what it has left and
// when it frees up, and your own share of it — never another member's.

function title(b: MyBudget, organizationName?: string): string {
  if (b.policy.name) return b.policy.name;
  if (b.applies_via === "team") return b.team?.name ?? "Team budget";
  if (b.applies_via === "member") return "Your budget";
  if (b.applies_via === "platform") return "Platform limit";
  return organizationName ?? "Organization budget";
}

function left(b: MyBudget): { value: string; of: string } {
  const p = b.policy;
  if (p.limit_usd != null)
    return { value: formatCurrency(b.remaining.cost_usd, 2), of: formatCurrency(p.limit_usd, 2) };
  if (p.limit_requests != null) return { value: `${formatCount(b.remaining.requests)} req`, of: `${formatCount(p.limit_requests)} req` };
  return { value: `${formatCount(b.remaining.total_tokens)} tok`, of: `${formatCount(p.limit_total_tokens ?? 0)} tok` };
}

function BudgetCard({ b, organizationName }: { b: MyBudget; organizationName?: string }) {
  const { value, of } = left(b);
  const ratio = periodRatio(b.policy, b);
  const badge =
    b.applies_via === "team" ? b.team?.name : b.applies_via === "member" ? "you" : b.applies_via === "platform" ? "inherited" : "always";
  return (
    <article className="rounded-lg border bg-card p-4" data-testid={`my-budget-${b.policy.id}`}>
      <div className="flex items-start justify-between gap-2">
        <h3 className="font-semibold">
          {title(b, organizationName)}{" "}
          <span className="ml-1 rounded-full border px-2 py-0.5 align-middle text-xs font-normal text-muted-foreground">{badge}</span>
        </h3>
        <span className={`rounded-full px-2 py-0.5 text-xs ${ratio >= 1 ? "bg-destructive text-destructive-foreground" : ratio >= 0.8 ? "bg-amber-100 text-amber-900" : "bg-muted"}`}>
          {ratio >= 1 ? "Over" : `${Math.round(ratio * 100)}% used`}
        </span>
      </div>
      <p className="mt-3 flex items-baseline justify-between">
        <span className="text-2xl font-semibold tabular-nums">{value}</span>
        <span className="text-sm text-muted-foreground">left of {of}</span>
      </p>
      <div className="mt-2">
        <UsageBar ratio={ratio} showOver={false} />
      </div>
      <dl className="mt-3 space-y-1 text-sm">
        <div className="flex justify-between gap-3">
          <dt className="text-muted-foreground">{formatPeriod(b.policy)}</dt>
          <dd className="text-right">
            {b.policy.window_kind === "rolling"
              ? amountNumber(b.next_release_usd) > 0
                ? `${formatCurrency(b.next_release_usd, 2)} frees ${formatInZone(b.period_end, b.policy.time_zone)}`
                : `oldest day drops ${formatInZone(b.period_end, b.policy.time_zone)}`
              : b.period_end
                ? `resets ${formatInZone(b.period_end, b.policy.time_zone)}`
                : ""}
          </dd>
        </div>
        <div className="flex justify-between gap-3">
          <dt className="text-muted-foreground">Models</dt>
          <dd className="break-words text-right">{modelSetLabel(b.policy)}</dd>
        </div>
      </dl>
      <p className="mt-3 border-t pt-3 text-sm text-muted-foreground">
        {b.subject_key !== "shared"
          ? "Your own allowance."
          : `You spent ${formatCurrency(b.your_spend_usd, 2)} of it this period.`}{" "}
        {b.applies_via === "team" && "It applies to requests from keys attributed to this team."}
        {b.policy.enforcement_mode === "block" ? " Requests stop at the limit." : " Track only — requests continue."}
      </p>
    </article>
  );
}

export function MyBudgets() {
  const organizationId = useOrganizationStore((s) => s.activeOrganizationId);
  const organizationLoading = useOrganizationStore((s) => s.isLoading);
  const organizationsLoaded = useOrganizationStore((s) => s.organizationsLoaded);
  const organizationError = useOrganizationStore((s) => s.lastError);
  const userId = useAuth((s) => s.user?.id);
  const [revision, setRevision] = useState(0);
  const scope = `${userId ?? ""}:${organizationId ?? ""}:${revision}`;
  const organizationName = useOrganizationStore(
    (s) => s.organizations.find((o) => o.id === s.activeOrganizationId)?.name,
  );
  const [result, setResult] = useState<{ scope: string; budgets: MyBudget[] | null; error: string | null } | null>(null);
  const budgets = result?.scope === scope ? result.budgets : null;
  const scopeError = !userId
    ? "Budgets are unavailable without a signed-in account."
    : !organizationId && !organizationLoading && (organizationsLoaded || organizationError)
      ? "Budgets are unavailable without an active organization."
      : null;
  const error = scopeError ?? (result?.scope === scope ? result.error : null);
  useEffect(() => {
    let cancelled = false;
    if (!organizationId || !userId) return;
    getMyBudgets(organizationId)
      .then((r) => {
        if (cancelled) return;
        if (r.organization_id !== organizationId) throw new Error("The budget response did not match the active organization and was not displayed. Contact support if this persists.");
        setResult({ scope, budgets: r.budgets, error: null });
      })
      .catch((e) => !cancelled && setResult({ scope, budgets: null, error: e instanceof Error ? e.message : "Budgets could not be loaded" }));
    return () => {
      cancelled = true;
    };
  }, [organizationId, userId, scope, revision]);
  const mine = (budgets ?? []).filter((b) => b.applies_via === "member" || b.applies_via === "team");
  const always = (budgets ?? []).filter((b) => b.applies_via === "organization" || b.applies_via === "platform");
  const tightest = (budgets ?? [])
    .filter((b) => b.policy.enforcement_mode === "block" && b.policy.limit_usd != null)
    .sort((a, b) => amountNumber(a.remaining.cost_usd) - amountNumber(b.remaining.cost_usd))[0];
  return (
    <div className="space-y-6" data-testid="my-budgets">
      <Button type="button" variant="outline" onClick={() => setRevision((v) => v + 1)}>
        <RefreshCw aria-hidden="true" /> Refresh
      </Button>
      {error && <p role="alert" className="text-destructive">{error}</p>}
      {!budgets && !error && <Skeleton className="h-40 w-full" />}
      {budgets && budgets.length === 0 && (
        <p className="rounded-lg border p-6 text-sm text-muted-foreground">No budget applies to your requests in this organization. Wallet credit is checked separately.</p>
      )}
      {mine.length > 0 && (
        <section className="space-y-3">
          <h2 className="font-semibold">Budgets on your requests</h2>
          <div className="grid gap-4 md:grid-cols-2 xl:grid-cols-3">
            {mine.map((b) => (
              <BudgetCard key={`${b.policy.id}/${b.subject_key}`} b={b} organizationName={organizationName} />
            ))}
          </div>
        </section>
      )}
      {always.length > 0 && (
        <section className="space-y-3">
          <h2 className="font-semibold">Always applied to your requests</h2>
          <div className="grid gap-4 md:grid-cols-2 xl:grid-cols-3">
            {always.map((b) => (
              <BudgetCard key={`${b.policy.id}/${b.subject_key}`} b={b} organizationName={organizationName} />
            ))}
          </div>
        </section>
      )}
      {tightest && (
        <p className="rounded-md border border-primary/20 bg-primary/5 p-3 text-sm">
          Responses carry <code>X-Tokamak-Budget-Remaining: {amountNumber(tightest.remaining.cost_usd).toFixed(2)}</code> for the tightest budget that stops requests, so your agents can show it too. A request to a model outside a budget's set is not counted by it.
        </p>
      )}
    </div>
  );
}
