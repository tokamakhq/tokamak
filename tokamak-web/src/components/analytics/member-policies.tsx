import { Link } from "@tanstack/react-router";
import { Button, Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@tokamak/ui";
import { ErrorBanner, Panel, queryKey, useAnalyticsQuery } from "@tokamak/analytics";
import { organizationBudgetService } from "@/services/usage-limits-service";

export function MemberPolicies({ organizationId, memberId, userId }: { organizationId: number; memberId: string; userId: string }) {
  const result = useAnalyticsQuery(queryKey("member-policies", userId, organizationId, memberId),
    () => organizationBudgetService(organizationId).getWorkspace!(), { keepPrevious: false });
  const workspace = result.error ? undefined : result.data;
  const policies = workspace ? [...workspace.inherited, ...workspace.policies].filter((policy) => policy.scope_kind === "platform" || policy.scope_kind === "organization" || (policy.scope_kind === "user" && (policy.scope_id == null || String(policy.scope_id) === memberId))) : [];
  const teams = workspace?.policies.filter((policy) => policy.scope_kind === "team") ?? [];
  const render = (items: UsageLimitPolicy[]) => <Table><TableHeader><TableRow><TableHead>Policy</TableHead><TableHead>Scope</TableHead><TableHead>Mode</TableHead><TableHead>Limits</TableHead><TableHead>Window</TableHead><TableHead>Applies to</TableHead></TableRow></TableHeader><TableBody>{items.map((policy) => <TableRow key={policy.id}>
    <TableCell><span className="font-medium">{policy.description || `Policy #${policy.id}`}</span></TableCell>
    <TableCell>{policy.scope_kind}{policy.scope_kind === "team" ? ` · ${workspace?.targets.find((target) => target.scope_kind === "team" && target.id === policy.scope_id)?.name || `#${policy.scope_id}`}` : ""} · {policy.allocation}</TableCell>
    <TableCell>{!policy.enabled ? "Disabled" : policy.enforcement_mode === "observe" ? "Observe only" : "Enforced"}</TableCell>
    <TableCell><div className="space-y-1">{policy.limit_usd != null && <p>{String(policy.limit_usd)} USD</p>}{policy.limit_requests != null && <p>{policy.limit_requests.toLocaleString()} requests</p>}{policy.limit_total_tokens != null && <p>{policy.limit_total_tokens.toLocaleString()} tokens</p>}</div></TableCell>
    <TableCell>{policy.window_kind === "calendar_month" ? "Calendar month" : `${policy.window_seconds.toLocaleString()} seconds`}</TableCell>
    <TableCell>{[policy.provider, policy.model, policy.source].filter(Boolean).join(" · ") || "All providers, models and sources"}</TableCell>
  </TableRow>)}</TableBody></Table>;
  return <div className="space-y-6" data-testid="member-policies">
    <Panel title="Current budgets & policies" description="Current configuration, independent of the analytics period. These policies do not prove which usage-limit decision applied to a past request.">
      {result.error ? <ErrorBanner message="Current policies could not be loaded." onRetry={result.refetch} /> : !workspace ? <p role="status">Loading current policies…</p> : policies.length ? render(policies) : <p>No organization or member-specific policies were returned.</p>}
      <Button asChild variant="outline" className="mt-4"><Link to="/admin/organization/limits">Open budgets & limits</Link></Button>
    </Panel>
    {workspace && teams.length > 0 && <Panel title="Team policies" description="A request's bound team determines whether a team policy applies. This list is organization context, not proof that the member belongs to every team.">{render(teams)}</Panel>}
    <Panel title="Historical execution policy" description="Open a request's recorded attempt and settlement evidence to inspect its frozen billing-policy and pricing versions."><p className="text-sm text-muted-foreground">Historical usage-limit verdicts and intermediate provider retries are not supplied by the current APIs. Wallet credit is organization-wide and is not a member's personal balance.</p></Panel>
  </div>;
}
