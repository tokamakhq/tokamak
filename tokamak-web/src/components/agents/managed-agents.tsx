import { useCallback, useLayoutEffect, useMemo, useState } from "react";
import { Link, useLocation, useNavigate } from "@tanstack/react-router";
import { Bot, Building2, MoreHorizontal, Users } from "lucide-react";
import {
  Badge,
  Button,
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
  Input,
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
  toast,
} from "@tokamak/ui";
import {
  type AnalyticsQuery,
  type AnalyticsSource,
  type BreakdownRow,
  EmptyState,
  ErrorBanner,
  KpiGrid,
  KpiTile,
  formatCompact,
  formatCurrency,
  formatInt,
  formatRelative,
  invalidateAnalytics,
  queryKey,
  useAnalyticsQuery,
} from "@tokamak/analytics";
import { HEADER_CELL, TableShell } from "@/components/people/people-cells";
import { PeriodBar, periodWindow, readPeriod } from "@/components/people/period-bar";
import { useTeamsDirectory, type Loaded } from "@/components/people/people-data";
import { searchAsStrings, tidySearch, type SearchRecord } from "@/lib/search-record";
import { useOrgUsageAuthority } from "@/lib/usage-authority";
import { agentService, type ListAgentsResponse, type ManagedAgent } from "@/services/agent-service";
import { orgAnalyticsSource, teamAnalyticsSource, type AnalyticsIdentity } from "@/services/analytics-service";
import { useAuth } from "@/stores/auth-store";
import { resolveActiveOrganization, useOrganizationStore } from "@/stores/organization-store";
import { AgentCapturePill } from "./agent-capture";
import { ConfirmDialog, CreateAgentKeyDialog } from "./agent-dialogs";
import { agentUsageSource } from "./agent-usage";
import { agentCaptureMode, clientsSeen, filterAgents, ownerLabel, sumFigures, usageByAgent, usageReach, type AgentAccess } from "./managed-agents-model";

// Agents appear in a user breakdown under their backing principal. Pages are
// capped at 200 rows server-side, so read on until every principal is covered
// (bounded, for very large organizations).
async function allUserRows(source: AnalyticsSource, query: AnalyticsQuery, signal: AbortSignal): Promise<BreakdownRow[]> {
  const pageSize = 200;
  const first = await source.breakdown(query, "user", { sort: "cost", limit: pageSize, offset: 0 }, signal);
  const rows = [...first.rows];
  for (let offset = pageSize; offset < Math.min(first.total, 2000); offset += pageSize) {
    const next = await source.breakdown(query, "user", { sort: "cost", limit: pageSize, offset }, signal);
    rows.push(...next.rows);
    if (next.rows.length < pageSize) break;
  }
  return rows;
}

/**
 * The organization's agents (service accounts). Every member sees the list;
 * row actions follow each agent's can_manage. Figures: org usage
 * administrators see every agent's; a team's owner/admin sees their teams'
 * agents', read from those teams' surfaces.
 */
export function ManagedAgents({ agents, listed, access }: { agents: Loaded<ListAgentsResponse>; listed: ListAgentsResponse | null; access: AgentAccess }) {
  const location = useLocation();
  const navigate = useNavigate();
  const search = useMemo(() => searchAsStrings(location.search as SearchRecord), [location.search]);
  const organizations = useOrganizationStore((s) => s.organizations);
  const activeOrganizationId = useOrganizationStore((s) => s.activeOrganizationId);
  const org = resolveActiveOrganization(organizations, activeOrganizationId);
  const user = useAuth((s) => s.user);
  const authority = useOrgUsageAuthority(org?.id);
  const identity = useMemo(() => ({ userId: user?.id ?? "anonymous", organizationId: org?.id ?? null }), [user?.id, org?.id]);
  useLayoutEffect(() => {
    invalidateAnalytics();
  }, [identity]);

  const teams = useTeamsDirectory(org?.id);
  const list = listed?.agents;

  const setSearch = useCallback((patch: Record<string, string | undefined>) => {
    const next: Record<string, string> = { ...search };
    for (const [k, v] of Object.entries(patch)) {
      if (v === undefined || v === "") delete next[k];
      else next[k] = v;
    }
    void navigate({ to: "/agents", search: tidySearch(next), replace: true });
  }, [navigate, search]);

  const period = readPeriod(search);
  const window = periodWindow(period);
  const seesOrgUsage = authority.rbacReady && authority.canViewOrgUsage;
  // Below org usage standing, a team's owner/admin reads their own teams.
  const teamIds = useMemo(() => (seesOrgUsage ? [] : access.teamIds), [seesOrgUsage, access.teamIds]);
  const seesUsage = seesOrgUsage || teamIds.length > 0;
  const teamName = useCallback((id: number) => teams.data?.find((t) => t.internal_id === id)?.name ?? `Team ${id}`, [teams.data]);
  const sources = useMemo(() => {
    if (seesOrgUsage && org) return [orgAnalyticsSource(identity, { admin: true, orgName: org.name })];
    return teamIds.map((id) => teamAnalyticsSource(identity, { id, name: teamName(id) }, { admin: false }));
  }, [seesOrgUsage, org, identity, teamIds, teamName]);
  const query: AnalyticsQuery = useMemo(() => ({ window, filters: {} }), [window]);
  const usage = useAnalyticsQuery(sources.length ? queryKey(sources.map((src) => src.key).join(","), "managed-agents-users", query) : null, async (signal) => {
    const rows: BreakdownRow[] = [];
    for (const src of sources) rows.push(...await allUserRows(src, query, signal));
    return rows;
  }, { enabled: sources.length > 0 });

  const filters = { q: search.q ?? "", owner: search.owner ?? "all", status: search.status ?? "all", capture: search.capture ?? "all" };
  const rows = useMemo(() => filterAgents(list ?? [], filters), [list, filters.q, filters.owner, filters.status, filters.capture]); // eslint-disable-line react-hooks/exhaustive-deps
  // Figures only for the agents whose usage the caller may read.
  const figures = useMemo(
    () => usageByAgent((list ?? []).filter((a) => usageReach(a, seesOrgUsage, teamIds) !== null), usage.data),
    [list, usage.data, seesOrgUsage, teamIds],
  );
  const total = sumFigures(figures.values());
  const active = (list ?? []).filter((a) => a.status === "active");

  const [keyFor, setKeyFor] = useState<ManagedAgent | null>(null);
  const [disableFor, setDisableFor] = useState<ManagedAgent | null>(null);

  async function enable(agent: ManagedAgent) {
    try {
      await agentService.setDisabled(agent.id, false);
      toast.success(`Enabled ${agent.name}`);
      agents.reload();
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not enable the agent");
    }
  }

  return (
    <div className="space-y-6">
      {listed && !access.canCreate ? (
        <p role="status" className="rounded-md bg-muted/60 p-3 text-sm">
          Organization owners and admins create and manage agents. A team's owners and admins can also create and manage that team's agents.
        </p>
      ) : null}
      {listed && access.canCreate && !access.canManageOrg ? (
        <p role="status" className="rounded-md bg-muted/60 p-3 text-sm">
          You can create and manage agents for {access.teamIds.map(teamName).join(", ")}. Organization agents are managed by organization owners and admins.
        </p>
      ) : null}

      <KpiGrid>
        <KpiTile label="Active agents" value={list ? formatInt(active.length) : "—"} hint={list ? `${formatInt(list.length - active.length)} disabled` : undefined} loading={agents.loading} />
        <KpiTile label="Requests" value={seesUsage && usage.data ? formatCompact(total.requests) : "—"} hint={seesOrgUsage ? "Agents only, selected period" : seesUsage ? "Your teams' agents, selected period" : "Needs organization usage access"} loading={usage.isLoading} />
        <KpiTile label="Usage cost" value={seesUsage && usage.data ? formatCurrency(total.cost) : "—"} hint={seesUsage ? `Billed to ${org?.name ?? "the organization"} · not wallet debits` : "Needs organization usage access"} loading={usage.isLoading} />
        <KpiTile label="Active keys" value={list ? formatInt(list.reduce((n, a) => n + a.active_keys, 0)) : "—"} hint="Across all agents" loading={agents.loading} />
        <KpiTile
          label="Capture set per agent"
          value={list ? formatInt(list.filter((a) => agentCaptureMode(a) !== "inherit").length) : "—"}
          hint={list ? `${formatInt(list.filter((a) => agentCaptureMode(a) === "off").length)} off · ${formatInt(list.filter((a) => agentCaptureMode(a) === "metadata_only").length)} metadata only` : undefined}
          loading={agents.loading}
        />
      </KpiGrid>

      <div className="flex flex-wrap items-center justify-between gap-3">
        <div className="flex flex-wrap items-center gap-2">
          <Input aria-label="Search agents" placeholder="Search agents" value={filters.q} onChange={(e) => setSearch({ q: e.target.value || undefined })} className="h-9 w-56 max-w-full" />
          <Select value={filters.owner} onValueChange={(v) => setSearch({ owner: v === "all" ? undefined : v })}>
            <SelectTrigger aria-label="Owner" className="h-9 w-52"><SelectValue /></SelectTrigger>
            <SelectContent>
              <SelectItem value="all">All owners</SelectItem>
              <SelectItem value="org">Organization</SelectItem>
              {(teams.data ?? []).map((t) => <SelectItem key={t.internal_id} value={String(t.internal_id)}>Team · {t.name}</SelectItem>)}
            </SelectContent>
          </Select>
          <Select value={filters.status} onValueChange={(v) => setSearch({ status: v === "all" ? undefined : v })}>
            <SelectTrigger aria-label="Status" className="h-9 w-36"><SelectValue /></SelectTrigger>
            <SelectContent>
              <SelectItem value="all">Any status</SelectItem>
              <SelectItem value="active">Active</SelectItem>
              <SelectItem value="disabled">Disabled</SelectItem>
            </SelectContent>
          </Select>
          <Select value={filters.capture} onValueChange={(v) => setSearch({ capture: v === "all" ? undefined : v })}>
            <SelectTrigger aria-label="Data capture" className="h-9 w-48"><SelectValue /></SelectTrigger>
            <SelectContent>
              <SelectItem value="all">Any data capture</SelectItem>
              <SelectItem value="lowered">Set per agent</SelectItem>
              <SelectItem value="off">Capture off</SelectItem>
              <SelectItem value="metadata_only">Metadata only</SelectItem>
              <SelectItem value="inherit">Follows organization</SelectItem>
            </SelectContent>
          </Select>
        </div>
        {seesUsage ? (
          <PeriodBar period={period} onChange={(next) => setSearch({ range: next.range === "7d" ? undefined : next.range, start: next.range === "custom" ? next.start : undefined, end: next.range === "custom" ? next.end : undefined })} />
        ) : null}
      </div>

      {agents.error ? <ErrorBanner message="Agents could not be loaded." onRetry={agents.reload} /> : null}
      {usage.error ? <ErrorBanner message="Agent usage could not be loaded; agents are listed without figures." onRetry={usage.refetch} /> : null}

      {list && list.length === 0 ? (
        <EmptyState
          icon={<Bot className="size-4" aria-hidden />}
          title="No agents yet"
          description={access.canCreate
            ? "Create an agent to give a bot or CI job its own key, owned by a team or the organization instead of a person."
            : "An organization owner or admin, or a team's owner or admin, can create the first agent."}
        />
      ) : (
        <TableShell caption="The organization's agents with their owner, the clients seen on their keys, and their keys and usage in the selected period">
          <thead className="border-b border-border bg-muted/40">
            <tr>
              <th scope="col" className={HEADER_CELL}>Agent</th>
              <th scope="col" className={HEADER_CELL}>Owner</th>
              <th scope="col" className={HEADER_CELL}>Clients</th>
              <th scope="col" className={`${HEADER_CELL} text-right`}>Keys</th>
              <th scope="col" className={`${HEADER_CELL} text-right`}>Requests</th>
              <th scope="col" className={`${HEADER_CELL} text-right`}>Usage cost</th>
              <th scope="col" className={HEADER_CELL}>Last call</th>
              <th scope="col" className={HEADER_CELL}>Status</th>
              <th scope="col" className={HEADER_CELL}>Data capture</th>
              {access.canCreate ? <th scope="col" className={HEADER_CELL}><span className="sr-only">Actions</span></th> : null}
            </tr>
          </thead>
          <tbody>
            {agents.loading && !list ? (
              <tr><td colSpan={10} className="p-6 text-center text-sm text-muted-foreground">Loading agents…</td></tr>
            ) : rows.length === 0 ? (
              <tr><td colSpan={10} className="p-6 text-center text-sm text-muted-foreground">No agents match these filters.</td></tr>
            ) : rows.map((agent) => {
              const reach = usageReach(agent, seesOrgUsage, teamIds);
              const f = reach ? figures.get(agent.id) : undefined;
              // The key's own last use is exact; the breakdown's is a rollup bucket.
              const lastCall = agent.last_used_at ?? f?.lastActiveAt;
              return (
                <tr key={agent.id} className="border-b border-border last:border-b-0">
                  <td className="p-3">
                    <div className="flex min-w-[14rem] items-center gap-3">
                      <span aria-hidden className="grid size-8 shrink-0 place-items-center rounded-md bg-muted"><Bot className="size-4 text-muted-foreground" /></span>
                      <div className="min-w-0">
                        <Link to="/agents/$agentId" params={{ agentId: agent.id }} className="font-medium underline-offset-2 hover:underline">{agent.name}</Link>
                        {agent.description ? <div className="line-clamp-2 text-xs text-muted-foreground">{agent.description}</div> : null}
                      </div>
                    </div>
                  </td>
                  <td className="p-3 text-sm">
                    <span className="inline-flex items-center gap-1.5 whitespace-nowrap">
                      {agent.team_id ? <Users className="size-3.5 text-muted-foreground" aria-hidden /> : <Building2 className="size-3.5 text-muted-foreground" aria-hidden />}
                      {ownerLabel(agent, teams.data)}
                    </span>
                  </td>
                  <td className="p-3 text-sm">
                    {!reach
                      ? <span className="text-muted-foreground">—</span>
                      : !f
                        ? <span className="text-muted-foreground">…</span>
                        : f.requests === 0
                          ? <span className="text-muted-foreground">No calls</span>
                          : <AgentClients agent={agent} identity={identity} query={query} reach={reach} teamName={agent.team_id ? teamName(agent.team_id) : undefined} />}
                  </td>
                  <td className="p-3 text-right text-sm tabular-nums">{formatInt(agent.active_keys)}</td>
                  <td className="p-3 text-right text-sm tabular-nums">{reach ? (f ? formatInt(f.requests) : "…") : <span className="text-muted-foreground">—</span>}</td>
                  <td className="p-3 text-right text-sm tabular-nums">{reach ? (f ? formatCurrency(f.cost) : "…") : <span className="text-muted-foreground">—</span>}</td>
                  <td className="whitespace-nowrap p-3 text-sm text-muted-foreground">{lastCall ? formatRelative(lastCall) : "Never"}</td>
                  <td className="p-3"><StatusPill agent={agent} /></td>
                  <td className="p-3"><AgentCapturePill agent={agent} /></td>
                  {access.canCreate ? (
                    <td className="p-3 text-right">
                      {agent.can_manage ? (
                      <DropdownMenu>
                        <DropdownMenuTrigger asChild>
                          <Button variant="ghost" size="icon" aria-label={`Actions for ${agent.name}`}><MoreHorizontal className="size-4" /></Button>
                        </DropdownMenuTrigger>
                        <DropdownMenuContent align="end">
                          <DropdownMenuItem asChild><Link to="/agents/$agentId" params={{ agentId: agent.id }}>Open</Link></DropdownMenuItem>
                          {agent.status === "active" ? <DropdownMenuItem onSelect={() => setKeyFor(agent)}>Create key</DropdownMenuItem> : null}
                          <DropdownMenuSeparator />
                          {agent.status === "active"
                            ? <DropdownMenuItem className="text-destructive" onSelect={() => setDisableFor(agent)}>Disable agent</DropdownMenuItem>
                            : <DropdownMenuItem onSelect={() => void enable(agent)}>Enable agent</DropdownMenuItem>}
                        </DropdownMenuContent>
                      </DropdownMenu>
                      ) : null}
                    </td>
                  ) : null}
                </tr>
              );
            })}
          </tbody>
        </TableShell>
      )}
      <p className="text-xs text-muted-foreground">
        Agent usage is billed to the organization like any other usage. Each agent key runs at the per-key rate limit (60 requests a minute, 4 at once, unless your platform sets another). Usage cost is the reported cost of requests, not a wallet debit.
      </p>

      {keyFor ? (
        <CreateAgentKeyDialog agentId={keyFor.id} agentName={keyFor.name} open onOpenChange={(o) => { if (!o) setKeyFor(null); }} onCreated={agents.reload} />
      ) : null}
      {disableFor ? (
        <ConfirmDialog
          open
          onOpenChange={(o) => { if (!o) setDisableFor(null); }}
          title={`Disable ${disableFor.name}?`}
          description="Every key this agent holds stops working right away. You can enable it again later."
          confirmLabel="Disable agent"
          destructive
          onConfirm={async () => {
            await agentService.setDisabled(disableFor.id, true);
            toast.success(`Disabled ${disableFor.name}`);
            agents.reload();
          }}
        />
      ) : null}
    </div>
  );
}

/**
 * The clients seen on one agent's keys in the period, from the tools report
 * pinned to its backing principal. Rendered only for an agent that made
 * calls, so an idle agent costs no request.
 */
function AgentClients({ agent, identity, query, reach, teamName }: {
  agent: ManagedAgent;
  identity: AnalyticsIdentity;
  query: AnalyticsQuery;
  reach: "org" | "team";
  teamName?: string;
}) {
  const source = useMemo(() => agentUsageSource(identity, agent, reach, teamName), [identity, agent, reach, teamName]);
  const report = useAnalyticsQuery(source?.tools ? queryKey(source.key, "tools", query) : null, async (signal) => {
    if (!source?.tools) throw new Error("unavailable");
    return source.tools(query, signal);
  }, { keepPrevious: false });
  if (report.error) return <span className="text-muted-foreground" title="Clients could not be loaded">—</span>;
  if (!report.data) return <span className="text-muted-foreground">…</span>;
  const seen = clientsSeen(report.data);
  if (seen.length === 0) return <span className="text-muted-foreground">No calls</span>;
  const shown = seen.slice(0, 2);
  return (
    <div className="flex flex-wrap gap-1">
      {shown.map((c) => <Badge key={c.client} variant="outline" className="whitespace-nowrap">{c.label}</Badge>)}
      {seen.length > shown.length ? <Badge variant="outline" title={seen.slice(shown.length).map((c) => c.label).join(", ")}>+{seen.length - shown.length}</Badge> : null}
    </div>
  );
}

export function StatusPill({ agent }: { agent: Pick<ManagedAgent, "status" | "active_keys"> }) {
  if (agent.status === "disabled") return <Badge variant="secondary">Disabled</Badge>;
  if (agent.active_keys === 0) return <Badge variant="outline" className="border-amber-500/40 text-amber-700 dark:text-amber-300">No active key</Badge>;
  return <Badge variant="outline" className="border-emerald-500/40 text-emerald-700 dark:text-emerald-300">Active</Badge>;
}
