import { useCallback, useLayoutEffect, useMemo, useState } from "react";
import { Link, useLocation, useNavigate } from "@tanstack/react-router";
import { Plus } from "lucide-react";
import { Button, PageHeader, Select, SelectContent, SelectItem, SelectTrigger, SelectValue, ToggleGroup, ToggleGroupItem, toast } from "@tokamak/ui";
import {
  type AnalyticsQuery,
  type AnalyticsSource,
  type BreakdownDimension,
  BreakdownDonut,
  type BreakdownRow,
  EmptyState,
  ErrorBanner,
  SeriesChart,
  defaultGranularity,
  formatCount,
  formatCurrency,
  formatInt,
  invalidateAnalytics,
  parseNumber,
  queryKey,
  useAnalyticsQuery,
} from "@tokamak/analytics";
import { OrganizationMembers } from "@/components/admin/organization-members";
import { activeMembersOnly } from "@/components/admin/people-model";
import { PEOPLE_SETTINGS_HREF } from "@/components/workspace/nav-model";
import { formatIdList, parseIdList, searchAsStrings, tidySearch, type SearchRecord } from "@/lib/search-record";
import { useOrgUsageAuthority } from "@/lib/usage-authority";
import { organizationTeamsService, type OrgTeam } from "@/services/admin-service";
import { type UsageRoll, buildTeamTree, descendantsOf, flattenTree, pathOf, rollUpUsage, subtreeIds } from "@/lib/team-tree";
import { errorText } from "./team-membership";
import { MoveTeamDialog, NewTeamDialog } from "./team-structure";
import { orgAnalyticsSource, pinnedOrgAnalyticsSource, teamAnalyticsSource } from "@/services/analytics-service";
import { useAuth } from "@/stores/auth-store";
import { resolveActiveOrganization, useOrganizationStore } from "@/stores/organization-store";
import { useAdvanced } from "@/stores/ui-preferences-store";
import { DetailModeToggle } from "@/components/workspace/detail-mode-toggle";
import { MembersTable } from "./members-table";
import { PeriodBar, periodSearch, periodWindow, readPeriod } from "./period-bar";
import { figuresFrom, formatUnitCost, indexBreakdown, noUsageAttributedToAnyTeam, shareOf, useMyTeams, useOrgAgentDirectory, useOrgMembers, useTeamKinds, useTeamRosters, useTeamsDirectory } from "./people-data";
import { useTeamMembership } from "./team-membership";
import { type TeamSortKey, effectiveSort, nextSort, readSort, sortSearch, sortTeams } from "./teams-sort";
import { ROSTER_PAGE, type TeamRowAction, TeamsTable } from "./teams-table";

// People — Teams first, Members second, Invitations for administrators.
//
// Every control lives in the URL (period, expanded teams, Top 10, the
// Advanced selection), so back navigation from a detail page restores the
// exact table, and a Simple/Advanced switch changes depth without losing it.
// Directory reads need org.members.view (the route guard); usage columns need
// organization usage authority, checked here against the active organization
// and never inferred from directory visibility.

type Tab = "teams" | "members" | "invitations";

// The series groups the top teams and folds the rest into one "Other" band, so
// this is a legend budget, not a row limit.
const TEAM_SERIES_TOP = 8;
// One more slice than the series has groups, so "No team" still has a place of
// its own on an organization with eight busy teams.
const TEAM_DONUT_TOP = TEAM_SERIES_TOP + 2;
// Both the donut's height and the width of the box it is measured in.
const TEAM_DONUT_SIZE = 200;

export function PeopleWorkspace({ tab }: { tab: Tab }) {
  const userId = useAuth((s) => s.user?.id);
  const orgId = useOrganizationStore((s) => s.activeOrganizationId);
  // Remount on identity/organization change so no scoped state survives.
  return <ScopedPeople key={`${userId}:${orgId}:${tab}`} tab={tab} />;
}

function ScopedPeople({ tab }: { tab: Tab }) {
  const location = useLocation();
  const navigate = useNavigate();
  const search = useMemo(() => searchAsStrings(location.search as SearchRecord), [location.search]);
  const organizations = useOrganizationStore((s) => s.organizations);
  const activeOrganizationId = useOrganizationStore((s) => s.activeOrganizationId);
  const isSwitching = useOrganizationStore((s) => s.isSwitching);
  const org = resolveActiveOrganization(organizations, activeOrganizationId);
  const user = useAuth((s) => s.user);
  const advanced = useAdvanced();
  const authority = useOrgUsageAuthority(org?.id);
  const canViewUsage = authority.rbacReady && authority.canViewOrgUsage;
  // Editing authority is org.admin at the ACTIVE organization, the same check
  // the gateway makes on the write routes. Read separately from usage
  // authority: seeing figures and changing a roster are different grants.
  const canManage = authority.rbacReady && authority.canAdminister;

  const period = readPeriod(search);
  const window = periodWindow(period);
  const expanded = useMemo(() => new Set(parseIdList(search.expanded)), [search.expanded]);
  // The ranked view needs usage figures; without usage authority the URL flag
  // is inert, so the caption, the Other row and the row set stay consistent.
  const top10 = search.view === "top10" && canViewUsage;
  // Structure is the default: teams nested under their parents. Flat is the
  // previous one-level table with Type and Path columns.
  const teamView: "structure" | "flat" = search.view === "flat" ? "flat" : "structure";
  // Flat view only: narrow to one node and everything beneath it.
  const under = search.under ? Number(search.under) : null;
  const selected = advanced ? search.selected : undefined;
  const linkSearch: SearchRecord = useMemo(() => tidySearch({ ...periodSearch(period), ...(search.expanded ? { expanded: search.expanded } : {}) }), [period.range, period.start, period.end, search.expanded]);

  const setSearch = useCallback((patch: Record<string, string | undefined>) => {
    const next: Record<string, string> = { ...search };
    for (const [k, v] of Object.entries(patch)) {
      if (v === undefined || v === "") delete next[k];
      else next[k] = v;
    }
    void navigate({ to: location.pathname, search: tidySearch(next), replace: true });
  }, [navigate, location.pathname, search]);

  const identity = useMemo(() => ({ userId: user?.id ?? "anonymous", organizationId: org?.id ?? null }), [user?.id, org?.id]);
  useLayoutEffect(() => {
    invalidateAnalytics();
  }, [identity]);

  const teams = useTeamsDirectory(org?.id);
  const kinds = useTeamKinds(org?.id);
  const tree = useMemo(() => buildTeamTree(teams.data ?? []), [teams.data]);
  // Structure dialogs: New team (optionally under a parent), Move.
  const [newTeamParent, setNewTeamParent] = useState<number | null | undefined>(undefined);
  const [moving, setMoving] = useState<OrgTeam | null>(null);
  // ?new=1 — the palette's "Create team" lands here with the dialog open;
  // closing it clears the flag so a reload does not reopen it.
  const newTeamOpen = newTeamParent !== undefined || (Boolean(search.new) && canManage && tab === "teams");
  const closeNewTeam = () => {
    setNewTeamParent(undefined);
    if (search.new) setSearch({ new: undefined });
  };
  // The org roster is the pool "Add member" draws from, so an administrator on
  // the Teams tab needs it too — team membership is a SUBSET of organization
  // membership and the backend refuses anyone outside it.
  const members = useOrgMembers(org?.id, tab === "members" || (tab === "teams" && canManage));
  const agentDirectory = useOrgAgentDirectory(org?.id, tab === "members");
  const myTeams = useMyTeams(org?.id);
  const rosters = useTeamRosters([...expanded], org?.id);
  const [visible, setVisible] = useState<Record<number, number>>({});

  // Both of these are dependencies of every mutation callback, so both have to
  // hold their identity: `rosters.invalidate` is stable by construction, and
  // `?? []` would otherwise mint a new array on every render while the roster
  // is still loading.
  // The pool new team places draw from: a member disabled in this
  // organization is not offered.
  const orgMembers = useMemo(() => activeMembersOnly(members.data ?? []), [members.data]);
  const membership = useTeamMembership({
    canManage,
    orgMembers,
    reloadRoster: rosters.invalidate,
    reloadTeams: teams.reload,
  });

  const orgSource: AnalyticsSource | null = useMemo(
    () => (canViewUsage && org ? orgAnalyticsSource(identity, { admin: true, orgName: org.name }) : null),
    [canViewUsage, org, identity],
  );
  const query: AnalyticsQuery = useMemo(() => ({ window, filters: {} }), [window]);

  const summary = useAnalyticsQuery(orgSource ? queryKey(orgSource.key, "people-summary", query) : null, (signal) => {
    if (!orgSource) throw new Error("restricted");
    return orgSource.summary(query, signal);
  }, { enabled: orgSource !== null });
  const teamUsage = useAnalyticsQuery(orgSource ? queryKey(orgSource.key, "people-teams", query) : null, (signal) => {
    if (!orgSource) throw new Error("restricted");
    return orgSource.breakdown(query, "team", { sort: "cost", limit: 200 }, signal);
  }, { enabled: orgSource !== null && tab === "teams" });
  // Buckets follow the window rather than a fixed day: "Today" and "24h" at day
  // granularity are one or two points, which is neither a sparkline nor a
  // chart. The same value goes to the request and to the chart that reads it.
  const granularity = useMemo(() => defaultGranularity(window), [window]);
  const teamSeries = useAnalyticsQuery(orgSource ? queryKey(orgSource.key, "people-team-series", query, granularity) : null, (signal) => {
    if (!orgSource) throw new Error("restricted");
    return orgSource.series(query, granularity, "team", TEAM_SERIES_TOP, signal);
  }, { enabled: orgSource !== null && tab === "teams" });
  const memberUsage = useAnalyticsQuery(orgSource ? queryKey(orgSource.key, "people-members", query) : null, (signal) => {
    if (!orgSource) throw new Error("restricted");
    return orgSource.breakdown(query, "user", { sort: "cost", limit: 200 }, signal);
  }, { enabled: orgSource !== null && tab === "members" });

  const usageByTeam = useMemo(() => indexBreakdown(teamUsage.data), [teamUsage.data]);
  const usageByUser = useMemo(() => indexBreakdown(memberUsage.data), [memberUsage.data]);

  // Ordering lives in the URL like every other control here, so a sorted view
  // survives a period change and can be shared. effectiveSort downgrades a sort
  // the caller cannot actually see — a usage column without usage authority, or
  // an Advanced-only column in Simple — rather than ordering rows by a value
  // that is not on screen.
  // Memoised on the URL strings rather than recomputed each render, so `sort`
  // is one stable object the sorted list and the click handler can both depend
  // on.
  const sortParam = search.sort;
  const dirParam = search.dir;
  const sort = useMemo(
    () => effectiveSort(readSort({ sort: sortParam, dir: dirParam }), { canViewUsage, advanced }),
    [sortParam, dirParam, canViewUsage, advanced],
  );
  // The fold: each team's own row plus every descendant's. Read-time only —
  // attribution stays on the leaf a key named.
  const totals = useMemo<Map<number, UsageRoll>>(() => rollUpUsage(tree, (id) => figuresFrom(usageByTeam.get(String(id)))), [tree, usageByTeam]);
  // Structure sorts SIBLINGS by the rolled-up total (so a department ranks by
  // everything beneath it); flat sorts every team by its own row.
  const totalsAsRows = useMemo(() => {
    const out = new Map<string, BreakdownRow>();
    for (const [id, t] of totals) {
      const own = usageByTeam.get(String(id));
      out.set(String(id), { ...(own ?? { key: String(id), label: "" }), key: String(id), request_count: t.requests, total_tokens: t.tokens, estimated_cost_usd: String(t.cost) } as BreakdownRow);
    }
    return out;
  }, [totals, usageByTeam]);
  const sortedTeams = useMemo(() => {
    const all = teams.data ?? [];
    const scoped = under !== null && tree.byId.has(under) ? new Set(subtreeIds(tree, under)) : null;
    return sortTeams(scoped ? all.filter((t) => scoped.has(t.internal_id)) : all, sort, usageByTeam);
  }, [teams.data, sort, usageByTeam, under, tree]);
  const rows = useMemo(() => {
    if (teamView === "flat") return sortedTeams.map((team) => ({ team, depth: 0, hasChildren: false }));
    return flattenTree(tree, (id) => expanded.has(id), (siblings) => sortTeams(siblings, sort, totalsAsRows));
  }, [teamView, sortedTeams, tree, expanded, sort, totalsAsRows]);
  const expandAll = useCallback(() => {
    const withKids = (teams.data ?? []).filter((t) => t.children_count > 0).map((t) => t.internal_id);
    setSearch({ expanded: withKids.length ? formatIdList(new Set([...expanded, ...withKids])) : undefined });
  }, [teams.data, expanded, setSearch]);
  const onRowAction = useCallback((team: OrgTeam, action: TeamRowAction) => {
    switch (action) {
      case "add-child":
        setNewTeamParent(team.internal_id);
        return;
      case "settings":
        void navigate({ to: "/people/teams/$teamId/settings", params: { teamId: String(team.internal_id) }, search: linkSearch });
        return;
      case "move":
        setMoving(team);
        return;
      case "archive": {
        const kids = descendantsOf(tree, team.internal_id);
        if (kids.length > 0) {
          toast.error(`Move or archive ${team.name}'s ${kids.length === 1 ? "sub-team" : "sub-teams"} first.`);
          return;
        }
        if (!globalThis.confirm(`Archive ${team.name}? It is hidden and its name is released; keys attributed to it keep working. You can unarchive it later.`)) return;
        organizationTeamsService.archive(team.internal_id).then(() => { toast.success(`${team.name} archived`); teams.reload(); }).catch((e: unknown) => toast.error(errorText(e)));
        return;
      }
      case "delete":
        organizationTeamsService.deleteImpact(team.internal_id).then((impact) => {
          if (impact.blocked) {
            toast.error(`${team.name} still has sub-teams (${impact.children.map((c) => c.name).join(", ")}). Move or delete them first.`);
            return;
          }
          const people = impact.direct_members === 1 ? "1 member" : `${impact.direct_members} members`;
          if (!globalThis.confirm(`Delete ${team.name} (${people})? Its roster and team roles are removed. API keys attributed to this team stop working until they are reissued. Usage history keeps the team id. This cannot be undone.`)) return;
          organizationTeamsService.remove(team.internal_id).then(() => { toast.success(`${team.name} deleted`); teams.reload(); }).catch((e: unknown) => toast.error(errorText(e)));
        }).catch((e: unknown) => toast.error(errorText(e)));
        return;
    }
  }, [navigate, linkSearch, tree, teams]);
  const onSortChange = useCallback((key: TeamSortKey) => setSearch(sortSearch(nextSort(sort, key))), [sort, setSearch]);
  const sparkByTeam = useMemo(() => {
    const out = new Map<string, number[]>();
    const buckets = new Map<string, Map<string, number>>();
    const times = new Set<string>();
    for (const p of teamSeries.data?.groups ?? []) {
      times.add(p.bucket_time);
      const m = buckets.get(p.key) ?? new Map<string, number>();
      m.set(p.bucket_time, (m.get(p.bucket_time) ?? 0) + parseNumber(p.estimated_cost_usd));
      buckets.set(p.key, m);
    }
    const ordered = [...times].sort();
    for (const [key, m] of buckets) out.set(key, ordered.map((t) => m.get(t) ?? 0));
    return out;
  }, [teamSeries.data]);
  const orgCost = summary.data ? parseNumber(summary.data.current.estimated_cost_usd) : null;

  // Names for the chart legends. The breakdown and the series both key teams by
  // internal id and both carry a "none" bucket for usage from keys with no
  // team; that bucket is a real part of the organization total, so it is
  // labelled rather than dropped.
  const teamLabelFor = useCallback((_dimension: BreakdownDimension, key: string) => {
    if (key === "none") return "No team";
    const team = (teams.data ?? []).find((t) => String(t.internal_id) === key);
    if (!team) return `Team #${key}`;
    const path = pathOf(tree, team.internal_id);
    return path.length > 1 ? path.join(" / ") : team.name;
  }, [teams.data, tree]);
  // The denominator the donut puts in the middle: the organization's own total
  // for the period, not the sum of the slices. They agree here — the breakdown
  // includes "none" — and a disagreement would be a real one worth seeing.
  const orgWhole = useMemo(() => (summary.data ? {
    requests: summary.data.current.request_count,
    tokens: summary.data.current.total_tokens,
    cost: parseNumber(summary.data.current.estimated_cost_usd),
  } : undefined), [summary.data]);

  // "Usage attributed to this team": the organization surface pinned to the
  // team for usage authority; the member team surface when the caller is on
  // the team; nothing otherwise.
  const rosterSourceFor = useCallback((team: OrgTeam): AnalyticsSource | null => {
    if (canViewUsage) return pinnedOrgAnalyticsSource(identity, { teamId: String(team.internal_id) }, { admin: true, title: team.name });
    if (myTeams.data?.some((t) => t.id === team.internal_id)) return teamAnalyticsSource(identity, { id: team.internal_id, name: team.name }, { admin: false });
    return null;
  }, [canViewUsage, identity, myTeams.data]);

  const toggleTeam = useCallback((teamId: number) => {
    const next = new Set(expanded);
    if (next.has(teamId)) next.delete(teamId);
    else next.add(teamId);
    setSearch({ expanded: next.size ? formatIdList(next) : undefined });
    // Keep the keyboard where it was: on the disclosure that was pressed.
    requestAnimationFrame(() => document.getElementById(`people-toggle-${teamId}`)?.focus({ preventScroll: true }));
  }, [expanded, setSearch]);

  // Team paths for the Members tab from rosters already in memory (expanded
  // teams). No extra requests: a member whose teams are not loaded shows none.
  const teamPathsByUser = useMemo(() => {
    const out = new Map<number, string[]>();
    for (const [idRaw, roster] of Object.entries(rosters.byTeam)) {
      const id = Number(idRaw);
      const path = pathOf(tree, id).join(" / ");
      for (const m of roster.data ?? []) out.set(m.user_id, [...(out.get(m.user_id) ?? []), path]);
    }
    return out;
  }, [rosters.byTeam, tree]);

  const unassignedTeamUsage = figuresFrom(usageByTeam.get("none"));
  // Every team at zero while the organization has traffic is not eight teams
  // that did no work — it is an organization where no key attributes to a
  // team. The footnote below the table already carries the number, but a
  // reader meets eight $0.00 rows first and concludes the page is broken. So
  // the state gets said before the table, with the one fact that changes it:
  // attribution is stamped from the API key at admission and fixed when the
  // key is created.
  const noTeamAttributed = noUsageAttributedToAnyTeam({
    canViewUsage,
    loading: teamUsage.isLoading,
    failed: Boolean(teamUsage.error),
    teamRequestCounts: (teams.data ?? []).map(
      (team) => figuresFrom(usageByTeam.get(String(team.internal_id)))?.requests ?? 0,
    ),
    unattributedRequests: unassignedTeamUsage?.requests ?? 0,
    breakdownRows: teamUsage.data?.rows.length ?? 0,
    breakdownTotal: teamUsage.data?.total ?? 0,
  });
  const tabs: { id: Tab; label: string; to: string }[] = [
    { id: "teams", label: "Teams", to: "/people/teams" },
    { id: "members", label: "Members", to: "/people/members" },
    ...(canManage ? [{ id: "invitations" as Tab, label: "Invitations", to: "/people/invitations" }] : []),
  ];

  const panel = advanced && selected ? (
    <SelectionPanel
      selected={selected}
      teams={teams.data ?? []}
      members={members.data ?? []}
      usageByTeam={usageByTeam}
      usageByUser={usageByUser}
      orgCost={orgCost}
      canViewUsage={canViewUsage}
      linkSearch={linkSearch}
      onClose={() => setSearch({ selected: undefined })}
    />
  ) : null;

  return (
    <div className="min-w-0 space-y-6">
      <PageHeader
        as="h1"
        title="People"
        description={`${org?.name ?? "This organization"} · Teams are organized as a structure: departments contain sub-departments and teams. Expand a node to see its sub-teams and members. Usage follows the selected period; progress is a current snapshot.`}
        actions={
          <div className="flex flex-wrap items-center gap-2">
            <DetailModeToggle />
            {canManage && tab === "teams" ? (
              <Button size="sm" onClick={() => setNewTeamParent(null)}>
                <Plus className="size-4" aria-hidden />New team
              </Button>
            ) : null}
          </div>
        }
      />
      {canManage && org && newTeamOpen ? (
        <NewTeamDialog
          open
          onOpenChange={(o) => { if (!o) closeNewTeam(); }}
          tree={tree}
          kinds={kinds.data ?? []}
          orgName={org.name}
          initialParentId={newTeamParent ?? null}
          members={orgMembers}
          currentUserId={user?.id ? Number(user.id) : undefined}
          onCreated={(created) => {
            teams.reload();
            if (created.parent_id) setSearch({ expanded: formatIdList(new Set([...expanded, created.parent_id])) });
          }}
        />
      ) : null}
      {canManage && org && moving ? (
        <MoveTeamDialog
          open
          onOpenChange={(o) => { if (!o) setMoving(null); }}
          tree={tree}
          kinds={kinds.data ?? []}
          team={moving}
          orgName={org.name}
          onMoved={() => teams.reload()}
        />
      ) : null}
      <nav aria-label="People sections" className="flex flex-wrap gap-2 border-b pb-3">
        {tabs.map((t) => (
          <Link key={t.id} to={t.to} search={linkSearch} aria-current={tab === t.id ? "page" : undefined} className={`rounded-md px-3 py-2 text-sm ${tab === t.id ? "bg-muted font-medium" : "hover:bg-muted"}`}>
            {t.label}
          </Link>
        ))}
      </nav>
      {tab !== "invitations" ? (
        <div className="flex flex-wrap items-center justify-between gap-3">
          <PeriodBar period={period} onChange={(next) => setSearch({ range: next.range === "7d" ? undefined : next.range, start: next.range === "custom" ? next.start : undefined, end: next.range === "custom" ? next.end : undefined })} />
          <div className="flex flex-wrap items-center gap-3">
            {canViewUsage && summary.data ? (
              <p className="text-sm text-muted-foreground">
                Organization usage cost {formatCurrency(summary.data.current.estimated_cost_usd)} · {formatCount(summary.data.current.request_count, "request")} · not wallet debits
                {teamView === "structure" ? <> · <span className="font-medium text-foreground">Totals include sub-teams</span></> : null}
              </p>
            ) : null}
            {tab === "teams" && teams.data && teams.data.length > 0 ? (
              <div className="flex items-center gap-2">
                <span className="text-xs text-muted-foreground">View</span>
                <ToggleGroup type="single" variant="segmented" size="sm" value={teamView} onValueChange={(v) => { if (v) setSearch({ view: v === "structure" ? undefined : v, under: v === "structure" ? undefined : search.under }); }} aria-label="Teams view">
                  <ToggleGroupItem value="structure">Structure</ToggleGroupItem>
                  <ToggleGroupItem value="flat">Flat list</ToggleGroupItem>
                </ToggleGroup>
                {teamView === "structure" ? (
                  <Button variant="outline" size="sm" onClick={expandAll} disabled={!(teams.data ?? []).some((t) => t.children_count > 0)}>Expand all</Button>
                ) : (
                  <Select value={under !== null ? String(under) : "all"} onValueChange={(v) => setSearch({ under: v === "all" ? undefined : v })}>
                    <SelectTrigger size="sm" aria-label="Under" className="min-w-40"><SelectValue placeholder="Under: everything" /></SelectTrigger>
                    <SelectContent className="max-h-72">
                      <SelectItem value="all">Under: everything</SelectItem>
                      {(teams.data ?? []).filter((t) => t.children_count > 0).map((t) => (
                        <SelectItem key={t.internal_id} value={String(t.internal_id)}>Under: {pathOf(tree, t.internal_id).join(" / ")}</SelectItem>
                      ))}
                    </SelectContent>
                  </Select>
                )}
              </div>
            ) : null}
          </div>
        </div>
      ) : null}
      {authority.rbacUnavailable ? <ErrorBanner message="Could not load your permissions, so usage columns are unavailable until they are." onRetry={authority.retry} /> : null}
      {tab !== "invitations" && authority.rbacReady && !canViewUsage ? (
        <p className="text-sm text-muted-foreground" role="status">
          You can see the directory. Usage figures need organization usage access; your own usage is on <Link to="/analytics" search={{ scope: "me" }} className="underline">Analytics</Link>.
        </p>
      ) : null}
      {isSwitching ? <p role="status" className="text-sm text-muted-foreground">Switching organization…</p> : null}

      {tab === "teams" ? (
        <div className={panel ? "grid gap-6 2xl:grid-cols-[minmax(0,1fr)_22rem]" : ""}>
          <div className="min-w-0 space-y-3">
            {teams.error ? <ErrorBanner message="Teams could not be loaded." onRetry={teams.reload} /> : null}
            {teams.loading && !teams.data ? <p role="status" className="text-sm text-muted-foreground">Loading teams…</p> : null}
            {teams.data && teams.data.length === 0 ? (
              <EmptyState title="No teams yet" description={canManage ? "Create a department or a team with New team to group members and attribute usage." : "An organization administrator can create teams."} />
            ) : null}
            {noTeamAttributed ? (
              <div role="status" className="rounded-md border border-border bg-muted/40 p-3 text-sm">
                <p className="font-medium">No usage is attributed to a team in this period</p>
                <p className="mt-1 text-muted-foreground">
                  All {formatCount(unassignedTeamUsage?.requests ?? 0, "request")} in this period ({formatCurrency(unassignedTeamUsage?.cost ?? 0)}) came from keys with no team, so every team below reads zero. A request is attributed from the API key that made it, not from who belongs to which team, and a key's team is chosen when the key is created and fixed afterwards.{" "}
                  <Link to="/account/api-keys" className="underline">Create a key with a team</Link> to attribute future requests; requests already recorded keep the attribution they had.
                </p>
              </div>
            ) : null}
            {canViewUsage && teams.data && teams.data.length > 0 ? (
              // The same period, twice: the split on the left, its shape over
              // time on the right. Both read queries the table already makes,
              // so this row costs no extra requests. The donut is fed the
              // breakdown WHOLE — including its "none" row — so the slices add
              // up to the organization total in the header line rather than
              // renormalising the teams to 100% and disagreeing with the Share
              // column.
              <div className="grid gap-4 rounded-md border p-4 lg:grid-cols-[auto_minmax(0,1fr)]">
                <div className="flex flex-col items-center gap-2">
                  <h2 className="text-sm font-medium">Share of organization cost</h2>
                  {/* `size` sets the donut's height; its WIDTH comes from this
                      box, because the chart measures its parent. A flex column
                      shrink-wraps to its content, which for a chart that has no
                      intrinsic width is nothing — the ring would collapse and
                      only the centre total would paint. */}
                  <div style={{ width: TEAM_DONUT_SIZE }}>
                    <BreakdownDonut
                      page={teamUsage.data}
                      metric="cost"
                      dimension="team"
                      labelFor={teamLabelFor}
                      whole={orgWhole}
                      top={TEAM_DONUT_TOP}
                      size={TEAM_DONUT_SIZE}
                      onSliceClick={advanced ? (key) => setSearch({ selected: `team:${key}` }) : undefined}
                    />
                  </div>
                </div>
                <div className="min-w-0 space-y-2">
                  <h2 className="text-sm font-medium">Cost per team over time</h2>
                  <SeriesChart
                    series={teamSeries.data}
                    window={window}
                    granularity={granularity}
                    metric="cost"
                    groupBy="team"
                    labelFor={teamLabelFor}
                    loading={teamSeries.isLoading}
                    height={220}
                  />
                </div>
              </div>
            ) : null}
            {teams.data && teams.data.length > 0 ? (
              <TeamsTable
                rows={rows}
                view={teamView}
                tree={tree}
                kinds={kinds.data ?? []}
                totals={totals}
                canViewUsage={canViewUsage}
                usageByTeam={usageByTeam}
                usageLoading={teamUsage.isLoading}
                usageError={Boolean(teamUsage.error)}
                orgCost={orgCost}
                sparkByTeam={sparkByTeam}
                expanded={expanded}
                onToggle={toggleTeam}
                rosters={rosters.byTeam}
                rosterSourceFor={rosterSourceFor}
                query={query}
                visible={visible}
                onLoadMore={(teamId) => setVisible((v) => ({ ...v, [teamId]: (v[teamId] ?? ROSTER_PAGE) + ROSTER_PAGE }))}
                advanced={advanced}
                linkSearch={linkSearch}
                selected={selected}
                onSelect={advanced ? (key) => setSearch({ selected: key }) : undefined}
                membership={membership}
                sort={sort}
                onSortChange={onSortChange}
                onAction={canManage ? onRowAction : undefined}
              />
            ) : null}
            {canViewUsage && teams.data && teams.data.length > 0 ? (
              <p className="text-xs text-muted-foreground">
                Team usage is the usage recorded under a team-bound key.{teamView === "structure" ? " A total includes every sub-team's usage; attribution itself never moves — a key still bills exactly one team." : ""} Usage with no team attribution in this period: {unassignedTeamUsage ? `${formatCurrency(unassignedTeamUsage.cost)} · ${formatCount(unassignedTeamUsage.requests, "request")}` : teamUsage.isLoading ? "loading…" : formatCurrency(0)}. It stays in the organization total. Members may belong to several teams; each team shows only its own attributed usage.
              </p>
            ) : null}
          </div>
          {panel}
        </div>
      ) : null}

      {tab === "members" ? (
        <div className={panel ? "grid gap-6 2xl:grid-cols-[minmax(0,1fr)_22rem]" : ""}>
          <div className="min-w-0 space-y-3">
            {members.error ? <ErrorBanner message="Members could not be loaded." onRetry={members.reload} /> : null}
            {canManage ? (
              <p className="text-sm text-muted-foreground">
                Roles, disabling and removing members are in Organization settings.{" "}
                <Link to={PEOPLE_SETTINGS_HREF} className="font-medium text-foreground underline underline-offset-4">Manage access</Link>
              </p>
            ) : null}
            {members.loading && !members.data ? <p role="status" className="text-sm text-muted-foreground">Loading members…</p> : null}
            {members.data ? (
              <MembersTable
                members={activeMembersOnly(members.data)}
                canViewUsage={canViewUsage}
                usageByUser={usageByUser}
                usageLoading={memberUsage.isLoading}
                usageError={Boolean(memberUsage.error)}
                totals={summary.data?.current}
                top10={top10}
                onToggleTop10={(next) => setSearch({ view: next ? "top10" : undefined })}
                advanced={advanced}
                linkSearch={linkSearch}
                selected={selected}
                onSelect={advanced ? (key) => setSearch({ selected: key }) : undefined}
                teamPathsByUser={teamPathsByUser}
                agents={agentDirectory}
              />
            ) : null}
          </div>
          {panel}
        </div>
      ) : null}

      {tab === "invitations" ? (
        canManage ? <OrganizationMembers /> : <p role="alert" className="text-sm">An organization administrator can manage invitations.</p>
      ) : null}

      {tab !== "invitations" ? (
        <p className="text-xs text-muted-foreground">
          Work progress, current sessions and blockers are Not reported: no work-reporting source is connected to this organization. Usage cost is the reported cost of requests, separate from wallet charges.
        </p>
      ) : null}
    </div>
  );
}

// The Advanced detail panel: adjacent on a wide display, stacked below the
// table on a laptop (the grid collapses to one column under xl). It adds the
// investigation figures for the selected row and states plainly what is not
// reported rather than inventing it.
function SelectionPanel({ selected, teams, members, usageByTeam, usageByUser, orgCost, canViewUsage, linkSearch, onClose }: {
  selected: string;
  teams: OrgTeam[];
  members: OrganizationMember[];
  usageByTeam: ReturnType<typeof indexBreakdown>;
  usageByUser: ReturnType<typeof indexBreakdown>;
  orgCost: number | null;
  canViewUsage: boolean;
  linkSearch: SearchRecord;
  onClose: () => void;
}) {
  const [kind, id] = selected.split(":");
  const team = kind === "team" ? teams.find((t) => String(t.internal_id) === id) : undefined;
  const member = kind === "member" ? members.find((m) => String(m.user_id) === id) : undefined;
  if (!team && !member) return null;
  const figures = canViewUsage ? figuresFrom(kind === "team" ? usageByTeam.get(id) : usageByUser.get(id)) ?? { requests: 0, tokens: 0, cost: 0 } : null;
  const share = figures && orgCost !== null ? shareOf(figures.cost, orgCost) : null;
  const title = team ? team.name : member?.name || member?.email || `User ${id}`;
  return (
    <aside aria-label={`${title} details`} className="min-w-0 space-y-4 rounded-xl border border-border bg-card p-4">
      <div className="flex items-start justify-between gap-2">
        <div>
          <h2 className="font-semibold">{title}</h2>
          <p className="text-xs text-muted-foreground">{team ? `${formatInt(team.member_count)} members` : member?.email}</p>
        </div>
        <Button variant="ghost" size="sm" onClick={onClose}>Close</Button>
      </div>
      <dl className="grid grid-cols-2 gap-3 text-sm">
        <div><dt className="text-xs text-muted-foreground">Usage cost</dt><dd className="font-medium tabular-nums">{figures ? formatCurrency(figures.cost) : "Restricted"}</dd></div>
        <div><dt className="text-xs text-muted-foreground">Requests</dt><dd className="font-medium tabular-nums">{figures ? formatInt(figures.requests) : "Restricted"}</dd></div>
        <div><dt className="text-xs text-muted-foreground">Cost / request</dt><dd className="font-medium tabular-nums">{figures ? formatUnitCost(figures) : "Restricted"}</dd></div>
        <div><dt className="text-xs text-muted-foreground">Share of org cost</dt><dd className="font-medium tabular-nums">{share === null ? "—" : `${(share * 100).toFixed(1)}%`}</dd></div>
        <div><dt className="text-xs text-muted-foreground">Current sessions</dt><dd className="font-medium">Not reported</dd></div>
        <div><dt className="text-xs text-muted-foreground">Session-hours</dt><dd className="font-medium">Not reported</dd></div>
        <div><dt className="text-xs text-muted-foreground">Reporting coverage</dt><dd className="font-medium">No source connected</dd></div>
        <div><dt className="text-xs text-muted-foreground">Blockers</dt><dd className="font-medium">No source reports</dd></div>
      </dl>
      <p className="text-xs text-muted-foreground">Work reports are Release B: nothing here is inferred from API traffic.</p>
      {team ? (
        <Button variant="outline" size="sm" asChild><Link to="/people/teams/$teamId" params={{ teamId: String(team.internal_id) }} search={linkSearch}>Open team</Link></Button>
      ) : member ? (
        <Button variant="outline" size="sm" asChild><Link to="/people/members/$userId" params={{ userId: String(member.user_id) }} search={linkSearch}>Open member</Link></Button>
      ) : null}
    </aside>
  );
}
