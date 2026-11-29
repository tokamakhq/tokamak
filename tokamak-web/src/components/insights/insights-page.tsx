import { useCallback, useEffect, useLayoutEffect, useMemo } from "react";
import { useNavigate } from "@tanstack/react-router";
import { Building2, UserCircle, UsersRound } from "lucide-react";
import {
  PageHeader,
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
  ToggleGroup,
  ToggleGroupItem,
} from "@tokamak/ui";
import {
  EmptyState,
  ErrorBanner,
  InsightsWorkspace,
  type InsightsGrain,
  type InsightsMembersSort,
  type InsightsSource,
  type InsightsViewState,
  type RangePreset,
  invalidateAnalytics,
  resolveWindow,
} from "@tokamak/analytics";

import { InsightsTabs } from "@/components/capture/capture-ui";
import { ByokInsightsStrip } from "@/components/providers/byok-surfaces";
import { byokDaysForRange } from "@/components/providers/byok-model";
import type { AnalyticsSearch } from "@/components/analytics/analytics-search";
import { useOrgMembers, useTeamsDirectory } from "@/components/people/people-data";
import { searchAsStrings, tidySearch } from "@/lib/search-record";
import { useOrgUsageAuthority } from "@/lib/usage-authority";
import { myInsightsSource, orgInsightsSource, teamInsightsSource } from "@/services/insights-service";
import { useAuth } from "@/stores/auth-store";
import { ORG_FEATURE_DATA_CAPTURE, ORG_FEATURE_INSIGHTS, ORG_FEATURE_INSIGHTS_PROMPT_SUMMARIES, orgFeatureOn, useOrgFeatures } from "@/stores/org-features-store";
import { resolveActiveOrganization, useOrganizationStore } from "@/stores/organization-store";
import { useUIPreferences } from "@/stores/ui-preferences-store";
import { DetailModeToggle } from "@/components/workspace/detail-mode-toggle";

// Insights (formerly Pulse): who is coding through Tokamak right now, and when the organisation,
// a team or one person works. An ADMINISTRATOR view the organisation has to
// switch on: it renders for holders of org.admin (owners and admins — not
// billing administrators) at the active organisation, once the organisation's `insights` feature resolves ON (a
// platform administrator toggles it in the platform console). Every scope is
// the organisation-admin analytics surface narrowed by a pinned filter, and
// the controls live in the URL so a drilled-in view is a link:
//
//   /insights?scope=org
//   /insights?scope=team&team=3&grain=member_hour
//   /insights?scope=org&filter_team=3&model=claude-opus-5&client=claude-code&q=james
//   /insights?scope=me&session=<row id>
//   /insights/members/<user id>          — one person (insights_.members.$userId.tsx)
//   /activities?scope=org&session=<row id> — the sessions list alone (activities.tsx)
//
// Activities is the same page at view="activities": the same scopes, range,
// filters and search in the same URL shape, showing only the Sessions list;
// a session opens in the side panel on either page.
//
// The navbar's Simple / Advanced depth decides how much of each view shows:
// Simple is who is here, the digest and the People table; Advanced adds the
// trend, the counters, cost, rhythm and reliability.

type Scope = "me" | "team" | "org";
const SCOPES: Scope[] = ["me", "team", "org"];
const RANGES: RangePreset[] = ["today", "week", "24h", "7d", "30d", "90d", "custom"];
const GRAINS: InsightsGrain[] = ["hour_weekday", "member_hour", "day"];
const SORTS: InsightsMembersSort[] = ["active", "cost", "prompts", "last_seen", "errors", "sessions"];


function parseState(search: Record<string, string>): InsightsViewState {
  const range = RANGES.includes(search.range as RangePreset) ? (search.range as RangePreset) : "7d";
  const grain = GRAINS.includes(search.grain as InsightsGrain) ? (search.grain as InsightsGrain) : "hour_weekday";
  const sort = SORTS.includes(search.sort as InsightsMembersSort) ? (search.sort as InsightsMembersSort) : undefined;
  return {
    range,
    start: search.start,
    end: search.end,
    grain,
    sort,
    session: search.session,
    search: search.q,
    theme: search.theme,
    filters: {
      ...(search.model ? { model: search.model } : {}),
      ...(search.key ? { apiKeyId: search.key } : {}),
      ...(search.member ? { userId: search.member } : {}),
      ...(search.filter_team ? { teamId: search.filter_team } : {}),
      ...(search.client ? { client: search.client } : {}),
    },
  };
}

function serializeState(state: InsightsViewState): Record<string, string> {
  const out: Record<string, string> = { range: state.range, grain: state.grain };
  if (state.range === "custom") {
    if (state.start) out.start = state.start;
    if (state.end) out.end = state.end;
  }
  if (state.session) out.session = state.session;
  if (state.sort && state.sort !== "active") out.sort = state.sort;
  if (state.filters.model) out.model = String(state.filters.model);
  if (state.filters.apiKeyId) out.key = String(state.filters.apiKeyId);
  if (state.filters.userId) out.member = String(state.filters.userId);
  // `team` is the Team scope's picker; the organization-scope Team filter
  // travels as `filter_team` so the two never collide in one link.
  if (state.filters.teamId) out.filter_team = String(state.filters.teamId);
  if (state.filters.client) out.client = String(state.filters.client);
  if (state.search?.trim()) out.q = state.search.trim();
  if (state.theme) out.theme = state.theme;
  return out;
}

export function InsightsPage({ rawSearch, view = "overview" }: { rawSearch: AnalyticsSearch; view?: "overview" | "activities" }) {
  const path = view === "activities" ? "/activities" : "/insights";
  const search = useMemo(() => searchAsStrings(rawSearch), [rawSearch]);
  const navigate = useNavigate();
  const organizations = useOrganizationStore((s) => s.organizations);
  const organizationsLoaded = useOrganizationStore((s) => s.organizationsLoaded);
  const activeOrganizationId = useOrganizationStore((s) => s.activeOrganizationId);
  const fetchOrganizations = useOrganizationStore((s) => s.fetchOrganizations);
  useEffect(() => {
    void fetchOrganizations();
  }, [fetchOrganizations]);
  const activeOrg = resolveActiveOrganization(organizations, activeOrganizationId);
  const user = useAuth((s) => s.user);
  const authority = useOrgUsageAuthority(activeOrg?.id);
  const orgFeatures = useOrgFeatures(activeOrg?.id);
  const rosterReady = organizationsLoaded && authority.rbacReady;
  const insightsOn = orgFeatureOn(orgFeatures.features, ORG_FEATURE_INSIGHTS);
  const summariesOn = orgFeatureOn(orgFeatures.features, ORG_FEATURE_INSIGHTS_PROMPT_SUMMARIES);
  // Captured data joins the Insights tabs for administrators once the
  // organization's `data_capture` feature is on (/insights/captures).
  const captureOn = orgFeatureOn(orgFeatures.features, ORG_FEATURE_DATA_CAPTURE) && authority.canViewInsights;
  const depth = useUIPreferences((s) => s.detailMode);
  const featuresKnown = orgFeatures.features !== undefined;

  const identity = useMemo(() => ({ userId: user?.id ?? "anonymous", organizationId: activeOrg?.id ?? null }), [user?.id, activeOrg?.id]);
  useLayoutEffect(() => {
    invalidateAnalytics();
  }, [identity]);

  // Teams for the picker: administrators read the directory.
  const directory = useTeamsDirectory(authority.canViewOrgUsage ? activeOrg?.id : null);
  const teams = useMemo(() => (directory.data ?? []).map((t) => ({ id: t.internal_id, name: t.name, path: t.path_names })), [directory.data]);
  // The roster names who sent nothing; read only where the caller may read
  // the directory (usage authority alone does not open it).
  const orgMembers = useOrgMembers(authority.canViewDirectory ? activeOrg?.id : null, authority.canViewDirectory);
  const roster = useMemo(() => {
    if (!authority.canViewDirectory || !orgMembers.data) return undefined;
    const teamOf = new Map<number, string>();
    return orgMembers.data.map((m) => ({ user_id: m.user_id, name: m.name ?? "", email: m.email ?? "", team_name: teamOf.get(m.user_id) }));
  }, [authority.canViewDirectory, orgMembers.data]);

  const scope: Scope = SCOPES.includes(search.scope as Scope) ? (search.scope as Scope) : "org";
  const teamId = search.team ? Number(search.team) : undefined;
  const team = teams.find((t) => t.id === teamId) ?? (scope === "team" ? teams[0] : undefined);

  const state = useMemo(() => parseState(search), [search]);
  const window = useMemo(() => resolveWindow(state.range, state.start, state.end), [state.range, state.start, state.end]);

  const setSearch = useCallback(
    (next: Record<string, string | undefined>) => {
      const merged: Record<string, string> = {};
      for (const [k, v] of Object.entries({ ...search, ...next })) if (v !== undefined && v !== "") merged[k] = v;
      void navigate({ to: path, search: tidySearch(merged), replace: true });
    },
    [navigate, search, path],
  );
  const onStateChange = useCallback(
    (patch: Partial<InsightsViewState>) => {
      const nextState: InsightsViewState = { ...state, ...patch, filters: patch.filters ?? state.filters };
      const serialised = serializeState(nextState);
      setSearch({ range: undefined, start: undefined, end: undefined, grain: undefined, sort: undefined, session: undefined, model: undefined, key: undefined, member: undefined, filter_team: undefined, client: undefined, q: undefined, theme: undefined, ...serialised });
    },
    [state, setSearch],
  );

  const available = rosterReady && authority.canViewInsights && insightsOn;
  const source: InsightsSource | null = useMemo(() => {
    if (!available) return null;
    if (scope === "me") return myInsightsSource(identity);
    if (scope === "team") return team ? teamInsightsSource(identity, team) : null;
    return orgInsightsSource(identity, { orgName: activeOrg?.name });
  }, [available, scope, team, identity, activeOrg?.name]);

  const onMemberClick = useCallback(
    (m: { user_id: number }) => void navigate({ to: "/insights/members/$userId", params: { userId: String(m.user_id) }, search: tidySearch({ ...(state.range !== "7d" ? { range: state.range } : {}), ...(state.start ? { start: state.start } : {}), ...(state.end ? { end: state.end } : {}) }) }),
    [navigate, state.range, state.start, state.end],
  );
  const onTeamClick = useCallback((t: { team_id: number }) => setSearch({ scope: "team", team: String(t.team_id), session: undefined }), [setSearch]);

  return (
    <div className="min-w-0 space-y-6">
      <PageHeader
        as="h1"
        title={view === "activities" ? "Activities" : "Insights"}
        description={view === "activities" ? `Every coding session in ${activeOrg?.name ?? "your organization"} in this range, newest activity first — who, which tool and model, how long, and what it cost. Open one for its timeline${summariesOn ? " and summary" : ""}.` : summariesOn ? `How ${activeOrg?.name ?? "your organization"} is working through Tokamak — who, when, on what, and at what cost. Built from the telemetry coding tools send when launched with tokamak launch; prompts are summarised and then discarded.` : `How ${activeOrg?.name ?? "your organization"} is working through Tokamak — who, when, and at what cost. Built from the session telemetry coding tools send when launched with tokamak launch. No prompt text is stored.`}
        actions={
          available ? (
            <div className="flex flex-wrap items-center gap-2">
              <DetailModeToggle />
              <ToggleGroup type="single" variant="segmented" size="sm" value={scope} onValueChange={(v) => { if (v) setSearch({ scope: v, session: undefined }); }} aria-label="Scope">
                <ToggleGroupItem value="me"><UserCircle className="size-3.5" aria-hidden />My sessions</ToggleGroupItem>
                <ToggleGroupItem value="team" disabled={teams.length === 0}><UsersRound className="size-3.5" aria-hidden />Team</ToggleGroupItem>
                <ToggleGroupItem value="org"><Building2 className="size-3.5" aria-hidden />Organization</ToggleGroupItem>
              </ToggleGroup>
              {scope === "team" && teams.length > 0 ? (
                <Select value={team ? String(team.id) : undefined} onValueChange={(v) => setSearch({ team: v, session: undefined })}>
                  <SelectTrigger size="sm" className="min-w-40" aria-label="Team"><SelectValue placeholder="Choose a team" /></SelectTrigger>
                  <SelectContent>
                    {teams.map((t) => <SelectItem key={t.id} value={String(t.id)}>{t.path && t.path.length > 1 ? t.path.join(" / ") : t.name}</SelectItem>)}
                  </SelectContent>
                </Select>
              ) : null}
            </div>
          ) : undefined
        }
      />
      {captureOn ? <InsightsTabs active={view} captureOn /> : null}
      {authority.rbacUnavailable ? <ErrorBanner message="Could not load your permissions, so Insights is unavailable until they are." onRetry={authority.retry} /> : null}
      {orgFeatures.error ? <ErrorBanner message="Could not check whether Insights is switched on for this organization." onRetry={orgFeatures.reload} /> : null}
      {source && scope === "org" && view === "overview" ? <ByokInsightsStrip days={byokDaysForRange(state.range)} /> : null}
      {source ? (
        <InsightsWorkspace
          source={source}
          window={window}
          state={state}
          onStateChange={onStateChange}
          depth={depth}
          allowMemberGrain={scope !== "me"}
          singleMember={scope === "me"}
          onMemberClick={scope === "me" ? undefined : onMemberClick}
          onTeamClick={scope === "org" ? onTeamClick : undefined}
          roster={scope === "org" ? roster : undefined}
          teams={scope === "org" ? teams : undefined}
          summaries={summariesOn}
          view={view}
        />
      ) : !rosterReady || (authority.canViewInsights && !featuresKnown && !orgFeatures.error) ? (
        <p role="status" className="text-sm text-muted-foreground">Checking access…</p>
      ) : !authority.canViewInsights ? (
        <EmptyState title={`${view === "activities" ? "Activities" : "Insights"} is an administrator view`} description="Coding-tool sessions, summaries and activity heat maps are available to this organization's owners and administrators." />
      ) : !insightsOn ? (
        <EmptyState title="Insights is switched off for this organization" description="A platform administrator can enable it under the organization's features in the platform console. Nothing is lost while it is off." />
      ) : scope === "team" ? (
        <EmptyState title="No team to show" description="This organization has no teams yet." />
      ) : (
        <p role="status" className="text-sm text-muted-foreground">Checking access…</p>
      )}
    </div>
  );
}
