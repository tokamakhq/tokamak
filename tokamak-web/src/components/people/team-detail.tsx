import { useLayoutEffect, useMemo, useState } from "react";
import { activeMembersOnly } from "@/components/admin/people-model";
import { Link, useLocation, useNavigate, useParams } from "@tanstack/react-router";
import { ArrowLeft, Plus, Settings } from "lucide-react";
import { Button, PageHeader, ToggleGroup, ToggleGroupItem } from "@tokamak/ui";
import { type AnalyticsQuery, type AnalyticsSource, EmptyState, ErrorBanner, formatCurrency, formatInt, invalidateAnalytics, queryKey, useAnalyticsQuery } from "@tokamak/analytics";
import { organizationRoleLabels } from "@/components/admin/people-model";
import { UrlAnalyticsWorkspace } from "@/components/workspace/url-analytics-workspace";
import { searchAsStrings, tidySearch, type SearchRecord } from "@/lib/search-record";
import { type UsageRoll, buildTeamTree, childrenOf, descendantsOf, kindOf, pathOf, rollUpUsage } from "@/lib/team-tree";
import { useOrgUsageAuthority } from "@/lib/usage-authority";
import type { OrgTeam, OrgTeamMember } from "@/services/admin-service";
import { orgAnalyticsSource, teamAnalyticsSource } from "@/services/analytics-service";
import { teamInsightsSource } from "@/services/insights-service";
import { useAuth } from "@/stores/auth-store";
import { resolveActiveOrganization, useOrganizationStore } from "@/stores/organization-store";
import { useUIPreferences } from "@/stores/ui-preferences-store";
import { DetailModeToggle } from "@/components/workspace/detail-mode-toggle";
import { ProgressCell } from "./people-cells";
import { figuresFrom, indexBreakdown, shareOf, useMyTeams, useOrgMembers, useTeamKinds, useTeamRoster, useTeamsDirectory } from "./people-data";
import { TeamInsightsPanel } from "./insights-panels";
import { ORG_FEATURE_INSIGHTS, orgFeatureOn, useOrgFeatures } from "@/stores/org-features-store";
import { MoveTeamDialog, NewTeamDialog, TeamKindBadge, TeamPath, teamCountsLine } from "./team-structure";
import { periodWindow, readPeriod } from "./period-bar";
import { ROSTER_PAGE } from "./teams-table";
import { TeamBudgetsPanel } from "./team-budgets-panel";

// One team: where it sits, its sub-teams, its roster and the usage attributed
// to it. The analytics view state lives in this URL, and the People keys
// (expanded teams, period) are carried back so "Back to teams" restores the
// table.
//
// Scope: "Include sub-teams" widens every figure to the team
// and everything beneath it (include_descendants on the pinned surface);
// "Direct only" is the team's own attribution. The default follows the shape
// of the team — a node with sub-teams opens on the subtree, a leaf on itself —
// and the URL (?scope=) remembers a choice.
export function TeamDetailPage() {
  const userId = useAuth((s) => s.user?.id);
  const orgId = useOrganizationStore((s) => s.activeOrganizationId);
  return <ScopedTeamDetail key={`${userId}:${orgId}`} />;
}

type RosterView = "subtree" | "direct";

function ScopedTeamDetail() {
  const params = useParams({ strict: false }) as { teamId?: string };
  const teamId = Number(params.teamId);
  const location = useLocation();
  const navigate = useNavigate();
  const search = useMemo(() => searchAsStrings(location.search as SearchRecord), [location.search]);
  const organizations = useOrganizationStore((s) => s.organizations);
  const activeOrganizationId = useOrganizationStore((s) => s.activeOrganizationId);
  const org = resolveActiveOrganization(organizations, activeOrganizationId);
  const user = useAuth((s) => s.user);
  const depth = useUIPreferences((s) => s.detailMode);
  const authority = useOrgUsageAuthority(org?.id);
  const canManage = authority.rbacReady && authority.canAdminister;
  const identity = useMemo(() => ({ userId: user?.id ?? "anonymous", organizationId: org?.id ?? null }), [user?.id, org?.id]);
  useLayoutEffect(() => {
    invalidateAnalytics();
  }, [identity]);

  const teams = useTeamsDirectory(org?.id);
  const kinds = useTeamKinds(org?.id);
  const myTeams = useMyTeams(org?.id);
  const tree = useMemo(() => buildTeamTree(teams.data ?? []), [teams.data]);
  const team = useMemo(() => teams.data?.find((t) => t.internal_id === teamId), [teams.data, teamId]);
  const children = useMemo(() => (team ? childrenOf(tree, team.internal_id) : []), [tree, team]);
  const hasChildren = children.length > 0;
  const budgetTeamIds = useMemo(
    () => (team ? [team.internal_id, ...descendantsOf(tree, team.internal_id).map((t) => t.internal_id)] : []),
    [tree, team],
  );
  const teamNames = useMemo(() => new Map((teams.data ?? []).map((t) => [t.internal_id, t.name])), [teams.data]);
  const scope: RosterView = search.scope === "direct" ? "direct" : search.scope === "subtree" ? "subtree" : hasChildren ? "subtree" : "direct";
  const subtree = scope === "subtree" && hasChildren;
  const validId = Number.isFinite(teamId) && teamId > 0;
  const roster = useTeamRoster(validId ? teamId : null, org?.id, subtree);
  const [shown, setShown] = useState(ROSTER_PAGE);
  const backSearch = tidySearch({ ...(search.range ? { range: search.range } : {}), ...(search.start ? { start: search.start } : {}), ...(search.end ? { end: search.end } : {}), ...(search.expanded ? { expanded: search.expanded } : {}) });
  const setSearch = (patch: Record<string, string | undefined>) => {
    const next: Record<string, string> = { ...search };
    for (const [k, v] of Object.entries(patch)) {
      if (v === undefined || v === "") delete next[k];
      else next[k] = v;
    }
    void navigate({ to: location.pathname, search: tidySearch(next), replace: true });
  };

  const onTeam = myTeams.data?.some((t) => t.id === teamId) ?? false;
  const source: AnalyticsSource | null = useMemo(() => {
    if (!team || !authority.rbacReady) return null;
    if (authority.canViewOrgUsage) return teamAnalyticsSource(identity, { id: team.internal_id, name: team.name }, { admin: true, includeDescendants: subtree });
    if (onTeam) return teamAnalyticsSource(identity, { id: team.internal_id, name: team.name }, { admin: false, includeDescendants: subtree });
    return null;
  }, [team, authority.rbacReady, authority.canViewOrgUsage, onTeam, identity, subtree]);

  // Sub-team shares: one org breakdown by team for the current period, folded
  // up the tree client-side — the same fold the Teams table uses.
  const period = readPeriod(search);
  const window = periodWindow(period);
  const orgSource = useMemo(() => (authority.rbacReady && authority.canViewOrgUsage && org ? orgAnalyticsSource(identity, { admin: true, orgName: org.name }) : null), [authority.rbacReady, authority.canViewOrgUsage, org, identity]);
  const query: AnalyticsQuery = useMemo(() => ({ window, filters: {} }), [window]);
  const teamUsage = useAnalyticsQuery(orgSource && hasChildren ? queryKey(orgSource.key, "people-teams", query) : null, (signal) => {
    if (!orgSource) throw new Error("restricted");
    return orgSource.breakdown(query, "team", { sort: "cost", limit: 200 }, signal);
  }, { enabled: orgSource !== null && hasChildren });
  const usageByTeam = useMemo(() => indexBreakdown(teamUsage.data), [teamUsage.data]);
  const totals = useMemo<Map<number, UsageRoll>>(() => rollUpUsage(tree, (id) => figuresFrom(usageByTeam.get(String(id)))), [tree, usageByTeam]);

  // Transitive roster rows arrive once per team a person is on; collapse by
  // user and keep the teams they came through.
  const members = useMemo(() => {
    const byUser = new Map<number, OrgTeamMember & { via: OrgTeam[]; direct: boolean }>();
    for (const m of roster.data ?? []) {
      const viaTeam = tree.byId.get(m.team_id);
      const direct = m.team_id === teamId;
      const cur = byUser.get(m.user_id);
      if (!cur) byUser.set(m.user_id, { ...m, via: !direct && viaTeam ? [viaTeam] : [], direct });
      else {
        if (!direct && viaTeam) cur.via.push(viaTeam);
        if (direct) {
          cur.direct = true;
          cur.role = m.role;
        }
      }
    }
    return [...byUser.values()].sort((a, b) => Number(b.direct) - Number(a.direct) || (a.name || a.email || "").localeCompare(b.name || b.email || ""));
  }, [roster.data, tree, teamId]);
  const directCount = team?.member_count ?? 0;
  const totalCount = team?.descendant_member_count ?? directCount;

  // Insights is an administrator view the organization has to switch on: the
  // org surface pinned to the team, for usage administrators, when the
  // organization's insights feature resolves on.
  const orgFeatures = useOrgFeatures(org?.id);
  const insights = useMemo(() => {
    if (!team || !authority.rbacReady || !authority.canViewInsights) return null;
    if (!orgFeatureOn(orgFeatures.features, ORG_FEATURE_INSIGHTS)) return null;
    return teamInsightsSource(identity, { id: team.internal_id, name: team.name }, { admin: true, includeDescendants: subtree });
  }, [team, authority.rbacReady, authority.canViewInsights, orgFeatures.features, identity, subtree]);

  const orgMembers = useOrgMembers(org?.id, canManage);
  const [adding, setAdding] = useState(false);
  const [moving, setMoving] = useState(false);
  const kind = team ? kindOf(team, kinds.data ?? []) : null;
  const path = team ? pathOf(tree, team.internal_id) : [];

  return (
    <div className="min-w-0 space-y-6">
      <Button variant="link" size="sm" asChild className="px-0">
        <Link to="/people/teams" search={backSearch}><ArrowLeft className="size-4" aria-hidden />Back to teams</Link>
      </Button>
      {teams.error ? <ErrorBanner message="Teams could not be loaded." onRetry={teams.reload} /> : null}
      {teams.data && !team ? <EmptyState title="Team unavailable" description="This team is not in the active organization, or it was removed." /> : null}
      {team ? (
        <>
          <div className="space-y-1">
            <TeamPath names={path} orgName={org?.name} />
            <PageHeader
              as="h1"
              title={(
                <span className="inline-flex flex-wrap items-center gap-2">
                  {team.name}
                  <TeamKindBadge kind={kind} className="text-xs" />
                </span>
              )}
              description={`${org?.name ?? "Organization"} · ${teamCountsLine(team)} · usage below is attributed to this team${hasChildren ? " and, when Include sub-teams is on, to everything under it" : ""}, not each member's organization-wide total.`}
              actions={
                <div className="flex flex-wrap items-center gap-2">
                  <DetailModeToggle />
                  {canManage ? (
                    <>
                      <Button variant="outline" size="sm" onClick={() => setAdding(true)}><Plus className="size-4" aria-hidden />Add sub-team</Button>
                      <Button variant="outline" size="sm" onClick={() => setMoving(true)}>Move…</Button>
                      <Button variant="outline" size="sm" asChild>
                        <Link to="/people/teams/$teamId/settings" params={{ teamId: String(team.internal_id) }} search={backSearch}><Settings className="size-4" aria-hidden />Settings</Link>
                      </Button>
                    </>
                  ) : null}
                </div>
              }
            />
          </div>
          {canManage && org && adding ? (
            <NewTeamDialog open onOpenChange={(o) => { if (!o) setAdding(false); }} tree={tree} kinds={kinds.data ?? []} orgName={org.name} initialParentId={team.internal_id} members={activeMembersOnly(orgMembers.data ?? [])} currentUserId={user?.id ? Number(user.id) : undefined} onCreated={() => teams.reload()} />
          ) : null}
          {canManage && org && moving ? (
            <MoveTeamDialog open onOpenChange={(o) => { if (!o) setMoving(false); }} tree={tree} kinds={kinds.data ?? []} team={team} orgName={org.name} onMoved={() => teams.reload()} />
          ) : null}
          {authority.rbacUnavailable ? <ErrorBanner message="Could not load your permissions, so usage is unavailable until they are." onRetry={authority.retry} /> : null}
          {hasChildren ? (
            <div className="flex flex-wrap items-center justify-end gap-2">
              <span className="text-xs text-muted-foreground">Scope</span>
              <ToggleGroup type="single" variant="segmented" size="sm" value={scope} onValueChange={(v) => { if (v) setSearch({ scope: v }); }} aria-label="Scope">
                <ToggleGroupItem value="subtree">Include sub-teams</ToggleGroupItem>
                <ToggleGroupItem value="direct">Direct only</ToggleGroupItem>
              </ToggleGroup>
            </div>
          ) : null}
          <div className={depth === "advanced" ? "grid gap-6 2xl:grid-cols-[22rem_minmax(0,1fr)]" : "space-y-6"}>
            <div className="min-w-0 space-y-6">
              {hasChildren ? (
                <section aria-label={`${team.name} sub-teams`} className="min-w-0 space-y-3 rounded-xl border border-border bg-card p-4">
                  <div className="flex flex-wrap items-baseline justify-between gap-2">
                    <h2 className="font-semibold">Sub-teams</h2>
                    <span className="text-xs text-muted-foreground">{authority.canViewOrgUsage ? "Ordered by total usage in the selected period" : `${children.length} ${children.length === 1 ? "sub-team" : "sub-teams"}`}</span>
                  </div>
                  <ul className="divide-y divide-border">
                    {[...children].sort((a, b) => (totals.get(b.internal_id)?.cost ?? 0) - (totals.get(a.internal_id)?.cost ?? 0) || a.name.localeCompare(b.name)).map((c) => {
                      const t = totals.get(c.internal_id);
                      const mine = totals.get(team.internal_id);
                      const share = t && mine ? shareOf(t.cost, mine.cost) : null;
                      return (
                        <li key={c.id} className="flex flex-wrap items-center justify-between gap-2 py-2">
                          <div className="min-w-0">
                            <div className="flex flex-wrap items-center gap-2">
                              <Link to="/people/teams/$teamId" params={{ teamId: String(c.internal_id) }} search={backSearch} className="text-sm font-medium underline-offset-2 hover:underline">{c.name}</Link>
                              <TeamKindBadge kind={kindOf(c, kinds.data ?? [])} />
                            </div>
                            <div className="text-xs text-muted-foreground">{teamCountsLine(c)}</div>
                          </div>
                          {authority.canViewOrgUsage ? (
                            <div className="text-right text-sm tabular-nums">
                              <div>{t ? formatCurrency(t.cost) : teamUsage.isLoading ? "…" : formatCurrency(0)}</div>
                              <div className="text-xs text-muted-foreground">{share === null ? "—" : `${(share * 100).toFixed(0)}% of ${team.name}`}</div>
                            </div>
                          ) : null}
                        </li>
                      );
                    })}
                  </ul>
                  {authority.canViewOrgUsage ? (
                    <p className="text-xs text-muted-foreground">
                      {team.name} itself · direct attribution {formatCurrency(figuresFrom(usageByTeam.get(String(team.internal_id)))?.cost ?? 0)} · totals are read-time sums; nothing is rewritten when the structure changes.
                    </p>
                  ) : null}
                </section>
              ) : null}
              <section aria-label={`${team.name} roster`} className="min-w-0 space-y-3 rounded-xl border border-border bg-card p-4">
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <h2 className="font-semibold">Members</h2>
                  {hasChildren ? (
                    <ToggleGroup type="single" variant="segmented" size="sm" value={scope} onValueChange={(v) => { if (v) setSearch({ scope: v }); }} aria-label="Roster scope">
                      <ToggleGroupItem value="subtree">Including sub-teams · {formatInt(totalCount)}</ToggleGroupItem>
                      <ToggleGroupItem value="direct">Direct · {formatInt(directCount)}</ToggleGroupItem>
                    </ToggleGroup>
                  ) : (
                    <span className="text-xs text-muted-foreground">
                      {roster.data ? `Showing ${formatInt(Math.min(shown, members.length))} of ${formatInt(members.length)}` : roster.error ? "Roster unavailable" : "Loading…"}
                    </span>
                  )}
                </div>
                {roster.error ? <ErrorBanner message="The roster could not be loaded." onRetry={roster.reload} /> : null}
                {roster.data && members.length === 0 ? <p className="text-sm text-muted-foreground">{subtree ? "Nobody is on this team or its sub-teams." : "This team has no direct members."}</p> : null}
                <ul className="divide-y divide-border">
                  {members.slice(0, shown).map((m) => (
                    <li key={m.user_id} className="flex flex-wrap items-center justify-between gap-2 py-2">
                      <div className="min-w-0">
                        <Link to="/people/members/$userId" params={{ userId: String(m.user_id) }} search={{ ...backSearch, team: m.direct ? team.internal_id : m.team_id }} className="text-sm font-medium underline-offset-2 hover:underline">
                          {m.name || m.email || `User ${m.user_id}`}
                        </Link>
                        <div className="truncate text-xs text-muted-foreground">
                          {m.name && m.email ? `${m.email} · ` : ""}
                          {m.direct ? `${organizationRoleLabels[m.role] ?? m.role} · direct` : `via ${m.via.map((v) => v.name).join(", ")} · ${organizationRoleLabels[m.role] ?? m.role}`}
                        </div>
                      </div>
                      <ProgressCell compact />
                    </li>
                  ))}
                </ul>
                {shown < members.length ? (
                  <Button variant="outline" size="sm" onClick={() => setShown((n) => n + ROSTER_PAGE)}>Load more · {formatInt(members.length - shown)} remaining</Button>
                ) : null}
                <p className="text-xs text-muted-foreground">
                  {hasChildren ? "Members of sub-teams are not direct members of this team; add someone directly to give them a role here. " : ""}
                  Membership is current; it does not move past usage into this team. Work progress is Not reported until a reporting source exists.
                </p>
              </section>
              {org && authority.rbacReady ? (
                <TeamBudgetsPanel organizationId={org.id} teamIds={budgetTeamIds} teamNames={teamNames} canManage={authority.canViewOrgUsage} />
              ) : null}
            </div>
            <div className="min-w-0 space-y-6">
              {insights && team ? <TeamInsightsPanel source={insights} teamId={team.internal_id} /> : null}
              {source ? (
                <UrlAnalyticsWorkspace source={source} preserve={["expanded", "team", "scope"]} depth={depth} />
              ) : authority.rbacReady ? (
                <EmptyState title="Team usage is restricted" description="Team usage is available to organization usage administrators and to the team's own members." />
              ) : (
                <p role="status" className="text-sm text-muted-foreground">Checking access…</p>
              )}
            </div>
          </div>
        </>
      ) : null}
    </div>
  );
}
