import { useCallback, useLayoutEffect, useMemo } from "react";
import { Link, useLocation, useNavigate } from "@tanstack/react-router";
import { Bot, Building2, KeyRound, Plus, UserCircle } from "lucide-react";
import { Badge, Button, PageHeader, ToggleGroup, ToggleGroupItem } from "@tokamak/ui";
import {
  type AnalyticsQuery,
  type AnalyticsSource,
  EmptyState,
  ErrorBanner,
  KpiGrid,
  KpiTile,
  formatCompact,
  formatCurrency,
  formatCount,
  formatInt,
  formatPercent,
  formatRelative,
  invalidateAnalytics,
  parseNumber,
  queryKey,
  reliabilityAvailable,
  useAnalyticsQuery,
} from "@tokamak/analytics";
import { AdvancedUsageCells, HEADER_CELL, TableShell, UsageCell } from "@/components/people/people-cells";
import { PeriodBar, periodSearch, periodWindow, readPeriod } from "@/components/people/period-bar";
import { shareOf, useLoaded } from "@/components/people/people-data";
import { agentTypeLabel } from "@/components/profile/agent-labels";
import { searchAsStrings, tidySearch, type SearchRecord } from "@/lib/search-record";
import { useOrgUsageAuthority } from "@/lib/usage-authority";
import { agentService } from "@/services/agent-service";
import { meAnalyticsSource, orgAnalyticsSource } from "@/services/analytics-service";
import { useAuth } from "@/stores/auth-store";
import { resolveActiveOrganization, useOrganizationStore } from "@/stores/organization-store";
import { useAdvanced } from "@/stores/ui-preferences-store";
import { DetailModeToggle } from "@/components/workspace/detail-mode-toggle";
import { CreateAgentSheet } from "./create-agent-sheet";
import { ManagedAgents } from "./managed-agents";
import { agentAccess } from "./managed-agents-model";
import { agentLabelFrom, buildAgentRows, inactiveKeyCount, inactiveKeySummary, sumRows, useAgentAssignments } from "./agents-data";

// Agents has two views:
//
//   ?tab=managed (default)  the organization's own agents: service accounts
//                           with their own keys, kept when their creator
//                           leaves. Organization agents are created by org
//                           owners/admins; a team's agents also by that
//                           team's owners/admins;
//   ?tab=personal           API usage grouped by the agent each key owner
//                           assigned to a PERSONAL key (the view this page
//                           used to be, unchanged).
//
// ?new=1 opens the New agent sheet. Everything remounts on a user or
// organization change, so no state crosses accounts.

type Scope = "me" | "org";
type Tab = "managed" | "personal";

export function AgentsPage() {
  const userId = useAuth((s) => s.user?.id);
  const orgId = useOrganizationStore((s) => s.activeOrganizationId);
  return <AgentsShell key={`${userId}:${orgId}`} />;
}

function AgentsShell() {
  const location = useLocation();
  const navigate = useNavigate();
  const search = useMemo(() => searchAsStrings(location.search as SearchRecord), [location.search]);
  const organizations = useOrganizationStore((s) => s.organizations);
  const activeOrganizationId = useOrganizationStore((s) => s.activeOrganizationId);
  const org = resolveActiveOrganization(organizations, activeOrganizationId);
  // The list carries what the caller may do with agents (authority follows
  // each agent's owner), so the button, the form and the rows all follow the
  // server. A response for another organization (a switch raced the request)
  // is never used under this one.
  const agents = useLoaded(() => agentService.list(), [org?.id], Boolean(org?.id));
  const listed = agents.data && agents.data.organization_id === org?.id ? agents.data : null;
  const access = agentAccess(listed);
  const tab: Tab = search.tab === "personal" ? "personal" : "managed";
  const setSearch = useCallback((patch: Record<string, string | undefined>) => {
    const next: Record<string, string> = { ...search };
    for (const [k, v] of Object.entries(patch)) {
      if (v === undefined || v === "") delete next[k];
      else next[k] = v;
    }
    void navigate({ to: "/agents", search: tidySearch(next), replace: true });
  }, [navigate, search]);
  const tabs: { id: Tab; label: string }[] = [
    { id: "managed", label: "Managed agents" },
    { id: "personal", label: "Agents on personal keys" },
  ];

  return (
    <div className="min-w-0 space-y-6">
      <PageHeader
        as="h1"
        title="Agents"
        description="Agents are service accounts your organization owns. Each has its own API keys, owner and usage, and keeps working when the person who created it leaves."
        actions={
          <div className="flex flex-wrap items-center gap-2">
            {tab === "personal" ? <DetailModeToggle /> : null}
            <Button variant="outline" asChild>
              <Link to="/account/api-keys"><KeyRound className="size-4" aria-hidden />My API keys</Link>
            </Button>
            {access.canCreate ? (
              <Button onClick={() => setSearch({ new: "1", tab: undefined })}>
                <Plus className="size-4" aria-hidden />New agent
              </Button>
            ) : null}
          </div>
        }
      />
      <nav aria-label="Agent views" className="flex flex-wrap gap-2 border-b pb-3">
        {tabs.map((t) => (
          <Link
            key={t.id}
            to="/agents"
            search={tidySearch({ ...periodOnly(search), ...(t.id === "managed" ? {} : { tab: t.id }) })}
            aria-current={tab === t.id ? "page" : undefined}
            className={`rounded-md px-3 py-1.5 text-sm ${tab === t.id ? "bg-muted font-medium" : "text-muted-foreground hover:text-foreground"}`}
          >
            {t.label}
          </Link>
        ))}
      </nav>
      {tab === "managed" ? (
        <ManagedAgents agents={agents} listed={listed} access={access} />
      ) : (
        <PersonalAgents />
      )}
      {access.canCreate ? (
        <CreateAgentSheet
          access={access}
          open={search.new === "1"}
          onOpenChange={(open) => { if (!open) setSearch({ new: undefined }); }}
          onCreated={agents.reload}
        />
      ) : null}
    </div>
  );
}

function periodOnly(search: Record<string, string>): Record<string, string> {
  const out: Record<string, string> = {};
  for (const k of ["range", "start", "end"]) if (search[k]) out[k] = search[k];
  return out;
}

function PersonalAgents() {
  const location = useLocation();
  const navigate = useNavigate();
  const search = useMemo(() => searchAsStrings(location.search as SearchRecord), [location.search]);
  const organizations = useOrganizationStore((s) => s.organizations);
  const activeOrganizationId = useOrganizationStore((s) => s.activeOrganizationId);
  const org = resolveActiveOrganization(organizations, activeOrganizationId);
  const user = useAuth((s) => s.user);
  const advanced = useAdvanced();
  const authority = useOrgUsageAuthority(org?.id);
  const identity = useMemo(() => ({ userId: user?.id ?? "anonymous", organizationId: org?.id ?? null }), [user?.id, org?.id]);
  useLayoutEffect(() => {
    invalidateAnalytics();
  }, [identity]);

  const period = readPeriod(search);
  const window = periodWindow(period);
  const requested = search.scope === "me" || search.scope === "org" ? (search.scope as Scope) : undefined;
  const scope: Scope = requested ?? (authority.rbacReady && authority.canViewOrgUsage ? "org" : "me");
  const orgAllowed = authority.rbacReady && authority.canViewOrgUsage;
  const effectiveScope: Scope = scope === "org" && !orgAllowed ? "me" : scope;

  const setSearch = useCallback((patch: Record<string, string | undefined>) => {
    const next: Record<string, string> = { ...search };
    for (const [k, v] of Object.entries(patch)) {
      if (v === undefined || v === "") delete next[k];
      else next[k] = v;
    }
    void navigate({ to: "/agents", search: tidySearch(next), replace: true });
  }, [navigate, search]);

  const assignments = useAgentAssignments(effectiveScope, org?.id, authority.rbacReady);
  const agentLabel = useMemo(() => agentLabelFrom(assignments.data), [assignments.data]);
  const source: AnalyticsSource | null = useMemo(() => {
    if (!authority.rbacReady || !org) return null;
    return effectiveScope === "org"
      ? orgAnalyticsSource(identity, { admin: true, orgName: org.name, agentLabel })
      : meAnalyticsSource(identity, undefined, { agentLabel });
  }, [authority.rbacReady, org, effectiveScope, identity, agentLabel]);
  const query: AnalyticsQuery = useMemo(() => ({ window, filters: {} }), [window]);
  const relOk = reliabilityAvailable(window);

  const summary = useAnalyticsQuery(source ? queryKey(source.key, "agents-summary", query) : null, (signal) => {
    if (!source) throw new Error("unavailable");
    return source.summary(query, signal);
  }, { enabled: source !== null });
  const breakdown = useAnalyticsQuery(source ? queryKey(source.key, "agents-breakdown", query) : null, (signal) => {
    if (!source) throw new Error("unavailable");
    return source.breakdown(query, "agent", { sort: "cost", limit: 200 }, signal);
  }, { enabled: source !== null && relOk });
  const reliability = useAnalyticsQuery(source ? queryKey(source.key, "agents-reliability", query) : null, (signal) => {
    if (!source) throw new Error("unavailable");
    return source.reliability(query, signal);
  }, { enabled: source !== null && relOk && advanced });

  const rows = useMemo(() => buildAgentRows(breakdown.data, assignments.data, breakdown.isLoading), [breakdown.data, assignments.data, breakdown.isLoading]);
  const total = summary.data ? parseNumber(summary.data.current.estimated_cost_usd) : null;
  const grouped = sumRows(rows);
  const unassigned = rows.find((r) => r.agentId === "none");
  const withCalls = rows.filter((r) => r.agentId !== "none" && r.hasCalls).length;
  const linkSearch: SearchRecord = tidySearch({ ...periodSearch(period), scope: effectiveScope, tab: "personal" });

  return (
    <div className="min-w-0 space-y-6">
      <p className="text-sm text-muted-foreground">
        Usage grouped by the agent each person assigned to their own API key. These keys belong to the person and stop working when they leave; give a bot a key the organization owns by creating a managed agent instead.
      </p>
      <div className="flex flex-wrap items-center gap-3">
        <ToggleGroup type="single" variant="segmented" size="sm" value={effectiveScope} onValueChange={(v) => { if (v) setSearch({ scope: v }); }} aria-label="Scope">
          <ToggleGroupItem value="me" aria-label="My agents"><UserCircle className="size-4" aria-hidden />My keys</ToggleGroupItem>
          {orgAllowed ? <ToggleGroupItem value="org" aria-label="Organization agents"><Building2 className="size-4" aria-hidden />{org?.name ?? "Organization"}</ToggleGroupItem> : null}
        </ToggleGroup>
        <PeriodBar period={period} onChange={(next) => setSearch({ range: next.range === "7d" ? undefined : next.range, start: next.range === "custom" ? next.start : undefined, end: next.range === "custom" ? next.end : undefined })} />
      </div>
      {authority.rbacUnavailable ? <ErrorBanner message="Could not load your permissions, so the organization view is unavailable until they are." onRetry={authority.retry} /> : null}
      {requested === "org" && authority.rbacReady && !orgAllowed ? <p role="status" className="text-sm text-muted-foreground">Organization-wide agents need organization usage access; showing your own keys.</p> : null}
      {!relOk ? <ErrorBanner message="Agent attribution is read per request and covers windows up to 92 days. Choose a shorter period." /> : null}

      <KpiGrid>
        <KpiTile label="Agents with calls" value={breakdown.data ? formatInt(withCalls) : "—"} hint="Grouped by assigned agent" loading={breakdown.isLoading} />
        <KpiTile label="API requests" value={summary.data ? formatCompact(summary.data.current.request_count) : "—"} hint="Includes unassigned keys" loading={summary.isLoading} />
        <KpiTile label="Usage cost" value={summary.data ? formatCurrency(summary.data.current.estimated_cost_usd) : "—"} hint="Recorded cost · not wallet debits" loading={summary.isLoading} />
        <KpiTile label="Unassigned share" value={unassigned?.figures && total !== null && total > 0 ? formatPercent(unassigned.figures.cost / total, 1) : total === 0 ? "No spend" : "—"} hint={unassigned?.figures ? `${formatCurrency(unassigned.figures.cost)} without an agent` : undefined} loading={breakdown.isLoading} />
        {advanced ? (
          <KpiTile label="Request success" value={relOk && reliability.data ? formatPercent(reliability.data.request_count > 0 ? 1 - reliability.data.error_rate : null, 1) : "—"} hint={reliability.data ? `${formatInt(reliability.data.error_count)} failed of ${formatInt(reliability.data.request_count)} · not task completion` : "Measured request outcomes"} loading={reliability.isLoading} />
        ) : null}
        {advanced && summary.data ? (
          <KpiTile label="Previous period" value={formatCurrency(summary.data.previous.estimated_cost_usd)} hint={`${formatCompact(summary.data.previous.request_count)} requests · equal-length window`} />
        ) : null}
      </KpiGrid>

      {assignments.error ? (
        <ErrorBanner message={assignments.status === 403 ? "Organization key assignments need organization usage access." : "Key assignments could not be loaded; usage groups are shown without linked-key counts."} onRetry={assignments.reload} />
      ) : null}
      {breakdown.error ? <ErrorBanner message="Agent usage could not be loaded." onRetry={breakdown.refetch} /> : null}

      {rows.length === 1 && !breakdown.isLoading && !assignments.loading && !unassigned?.hasCalls && (unassigned?.linkedKeys ?? 0) === 0 ? (
        <EmptyState icon={<Bot className="size-4" aria-hidden />} title="No agents yet" description="Assign an agent when creating or editing one of your API keys. Requests made after the assignment are grouped here." />
      ) : (
        <TableShell caption="Agents with their current linked keys and the usage recorded under each in the selected period">
          <thead className="border-b border-border bg-muted/40">
            <tr>
              <th scope="col" className={HEADER_CELL}>Agent</th>
              <th scope="col" className={HEADER_CELL}>Active keys · current</th>
              <th scope="col" className={HEADER_CELL}>Requests</th>
              <th scope="col" className={HEADER_CELL}>Tokens</th>
              <th scope="col" className={HEADER_CELL}>Usage cost</th>
              <th scope="col" className={HEADER_CELL}>Last call in period</th>
              {advanced ? (
                <>
                  <th scope="col" className={HEADER_CELL}>Cost / request</th>
                  <th scope="col" className={HEADER_CELL}>Tokens</th>
                  <th scope="col" className={HEADER_CELL}>Share</th>
                  <th scope="col" className={HEADER_CELL}>Last active</th>
                </>
              ) : null}
            </tr>
          </thead>
          <tbody>
            {rows.map((row) => {
              const share = row.figures && total !== null ? shareOf(row.figures.cost, total) : null;
              return (
                <tr key={row.agentId} className="border-b border-border last:border-b-0">
                  <td className="p-3">
                    <div className="min-w-0">
                      <Link to="/agents/$agentId" params={{ agentId: row.agentId }} search={linkSearch} className="font-medium underline-offset-2 hover:underline">{row.label}</Link>
                      <div className="flex flex-wrap items-center gap-1.5 text-xs text-muted-foreground">
                        {row.agentId === "none" ? "Keys with no agent assignment" : `${agentTypeLabel(row.agentType)} · manually assigned`}
                        {row.retired ? <Badge variant="outline">No linked keys</Badge> : null}
                      </div>
                    </div>
                  </td>
                  <td className="p-3 text-sm">
                    {assignments.data ? (
                      <div>
                        <span className="tabular-nums">{formatInt(row.linkedKeys)}</span>
                        <div className="text-xs text-muted-foreground">{formatInt(row.linkedOwners)} {row.linkedOwners === 1 ? "owner" : "owners"}{inactiveKeyCount(row.group) ? ` · ${inactiveKeySummary(row.group, formatInt)}` : ""}</div>
                      </div>
                    ) : <span className="text-muted-foreground">{assignments.loading ? "…" : "Unknown"}</span>}
                  </td>
                  <td className="p-3 text-sm tabular-nums">{row.figures ? formatInt(row.figures.requests) : "…"}</td>
                  <td className="p-3 text-sm tabular-nums">{row.figures ? formatCompact(row.figures.tokens) : "…"}</td>
                  <td className="p-3"><UsageCell figures={row.figures} loading={breakdown.isLoading} error={Boolean(breakdown.error)} emptyText="No calls" /></td>
                  <td className="p-3 text-sm text-muted-foreground">{row.figures?.lastActiveAt && row.hasCalls ? formatRelative(row.figures.lastActiveAt) : "No calls"}</td>
                  {advanced ? <AdvancedUsageCells figures={row.figures} share={share} restricted={Boolean(breakdown.error)} /> : null}
                </tr>
              );
            })}
          </tbody>
          <tfoot className="border-t border-border bg-muted/30 text-sm">
            <tr>
              <td className="p-3 font-medium">All agents + Unassigned</td>
              <td className="p-3" />
              <td className="p-3 tabular-nums">{breakdown.data ? formatInt(grouped.requests) : "—"}</td>
              <td className="p-3 tabular-nums">{breakdown.data ? formatCompact(grouped.tokens) : "—"}</td>
              <td className="p-3 tabular-nums">{breakdown.data ? formatCurrency(grouped.cost) : "—"}</td>
              <td className="p-3 text-xs text-muted-foreground" colSpan={advanced ? 5 : 1}>
                {summary.data && breakdown.data
                  ? Math.abs(grouped.cost - (total ?? 0)) < 0.000001 && grouped.requests === summary.data.current.request_count
                    ? "Reconciles with the period total"
                    : `Period total ${formatCurrency(summary.data.current.estimated_cost_usd)} · ${formatCount(summary.data.current.request_count, "request")}`
                  : ""}
              </td>
            </tr>
          </tfoot>
        </TableShell>
      )}
      <p className="text-xs text-muted-foreground">
        One agent per key. Usage is grouped by the assignment the key carried when each request was admitted: changing a key's agent affects future requests, and rows recorded earlier keep their original agent. A change reaches the next request after it is saved; requests already in flight keep the assignment they were admitted with. Pointing several tools at one key makes their traffic indistinguishable — use one key per agent. Usage cost is the reported cost of requests, not a wallet debit.
      </p>
    </div>
  );
}
