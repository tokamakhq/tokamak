import { useCallback, useEffect, useMemo, useState, type ReactNode } from "react";
import { Radio } from "lucide-react";
import { ToggleGroup, ToggleGroupItem } from "@tokamak/ui";
import type { DateWindow, FilterKey, RangePreset } from "../types";
import { insightsFilterKeys } from "./source";
import { cn } from "../lib/cn";
import { computeDelta, formatCurrency, formatInt, formatPercent } from "../lib/format";
import { useAnalyticsQuery } from "../lib/query";
import { defaultGranularity, granularitiesFor } from "../lib/ranges";
import { EmptyState, ErrorBanner, Panel } from "../components/states";
import { KpiGrid, KpiTile } from "../components/kpi-tiles";
import { RangeToolbar } from "../components/toolbar";
import { DayCalendar, HourWeekdayHeatmap, MemberHourHeatmap } from "./heatmap";
import { DigestPanel } from "./digest-panel";
import { ReconciliationPanel } from "./reconciliation";
import { cacheHitRate, formatActive, formatLines } from "./format";
import { ByMemberPanel, ByTeamPanel } from "./insights-panels";
import { InsightsFilterBar, matchesPerson, modelOptionLabel, type InsightsFilterOption } from "./filter-bar";
import { PeopleSortControl, PeopleTable, PeopleTabs, type PeopleTab, type SilentMember } from "./people-table";
import { PersonSheet } from "./person-sheet";
import { SessionSheet } from "./session-sheet";
import { LivePill, SessionsTable, clientLabel, initials, sessionDisplayName } from "./sessions-table";
import { localTZOffset } from "./source";
import { TrendChart } from "./trend-chart";
import type { InsightsGrain, InsightsMemberRow, InsightsMembersSort, InsightsQuery, InsightsSession, InsightsSource, InsightsTeamStat } from "./types";

// Live sessions refresh on this cadence while the tab is visible; the server
// treats five minutes of silence as "gone", so fifteen seconds is well inside.
export const LIVE_REFRESH_MS = 15_000;

export type InsightsDepth = "simple" | "advanced";

export interface InsightsViewState {
  range: RangePreset;
  start?: string;
  end?: string;
  filters: Partial<Record<FilterKey, string | undefined>>;
  grain: InsightsGrain;
  /** Selected session row id; the detail opens for it. */
  session?: string;
  /** People table order. */
  sort?: InsightsMembersSort;
  /** Name/email search over the People and Sessions tables (client-side). */
  search?: string;
  /** Theme label narrowing the People table to members whose summaries carry it (client-side). */
  theme?: string;
}

export interface InsightsWorkspaceProps {
  source: InsightsSource;
  window: DateWindow;
  state: InsightsViewState;
  onStateChange: (patch: Partial<InsightsViewState>) => void;
  /**
   * Information depth (the navbar's Simple / Advanced). Simple is the summary:
   * who is here, the digest, the People table with the essentials. Advanced
   * adds comparisons, the trend, the counters, cost, rhythm and reliability.
   * It grants nothing: a figure that is unavailable stays unavailable.
   */
  depth?: InsightsDepth;
  /** The member × hour grain needs a member dimension; the platform level has none. */
  allowMemberGrain?: boolean;
  /** Where a member's name should lead (the Insights person page). */
  onMemberClick?: (member: { user_id: number; name: string; email: string }) => void;
  /** Where a team's bar should lead (the team scope). */
  onTeamClick?: (team: { team_id: number; team_name: string }) => void;
  /** Hide the member column when the source is one person. */
  singleMember?: boolean;
  /**
   * Roster members (from the directory, when the caller can read it) so the
   * People table can name who sent nothing. Never passed at the platform level.
   */
  roster?: { user_id: number; name: string; email: string; team_name?: string }[];
  /** The organization's teams, for the Team filter (organization scope). */
  teams?: { id: number; name: string; path?: string[] }[];
  /** Whether the organization switched prompt summaries on; drives the digest panels. */
  summaries?: boolean;
  /**
   * Which page this is. `overview` (Insights) is the figures, digest, charts
   * and people; `activities` is the sessions list alone, with the same range,
   * filters and search, each session opening in the side panel.
   */
  view?: "overview" | "activities";
  header?: ReactNode;
  className?: string;
}

function usePageVisible(): boolean {
  const [visible, setVisible] = useState(() => typeof document === "undefined" || document.visibilityState !== "hidden");
  useEffect(() => {
    if (typeof document === "undefined") return;
    const onChange = () => setVisible(document.visibilityState !== "hidden");
    document.addEventListener("visibilitychange", onChange);
    return () => document.removeEventListener("visibilitychange", onChange);
  }, []);
  return visible;
}

/**
 * The live strip: one card per session seen in the last five minutes. The
 * card names the person and opens their page when the caller can; the
 * session's own timeline is behind the Details button, never the card.
 */
export function LiveNowStrip({ sessions, onSelect, onMemberSelect, singleMember, className }: {
  sessions: InsightsSession[];
  /** Opens the session's timeline (the Details button). */
  onSelect?: (s: InsightsSession) => void;
  /** Opens the person's page (the card). */
  onMemberSelect?: (s: InsightsSession) => void;
  singleMember?: boolean;
  className?: string;
}) {
  if (sessions.length === 0) {
    return <p className={cn("text-sm text-muted-foreground", className)} role="status">Nobody is coding through Tokamak right now.</p>;
  }
  return (
    <ul className={cn("grid gap-2.5 sm:grid-cols-2 xl:grid-cols-4", className)} data-testid="insights-live-now">
      {sessions.map((s) => {
        const name = sessionDisplayName(s);
        const body = (
          <>
            <span className="relative grid size-8 place-items-center rounded-full bg-muted font-mono text-[11px] font-semibold" aria-hidden>
              {initials(name)}
              <span className="absolute -bottom-px -right-px size-2.5 rounded-full border-2 border-card bg-[var(--palette-green)]" />
            </span>
            <span className="min-w-0">
              {!singleMember && <span className="block truncate text-sm font-medium leading-tight">{name}</span>}
              <span className="block truncate text-xs text-muted-foreground">
                <b className="font-medium text-foreground">{clientLabel(s.client)}</b>
                {s.models[0] ? ` · ${s.models[0]}` : ""}{s.repository ? ` · ${s.repository}` : ""}
              </span>
            </span>
            <span className="text-right font-mono text-xs text-muted-foreground">
              {formatActive(s.duration_seconds)}
              {s.team_name ? <small className="block font-sans text-[11px]">{s.team_name}</small> : null}
            </span>
          </>
        );
        const cardClass = "grid min-w-0 flex-1 grid-cols-[auto_1fr_auto] items-center gap-3 px-3 py-2.5 text-left";
        return (
          <li key={s.id} className="flex items-stretch rounded-lg border border-border bg-card" data-testid="insights-live-card">
            {onMemberSelect ? (
              <button type="button" onClick={() => onMemberSelect(s)} title={`Open ${name}'s page`} className={cn(cardClass, "rounded-l-lg hover:bg-muted/60 focus-visible:outline focus-visible:outline-2 focus-visible:outline-foreground")}>{body}</button>
            ) : (
              <div className={cardClass}>{body}</div>
            )}
            {onSelect ? (
              <button type="button" onClick={() => onSelect(s)} data-testid="insights-session-details" className="shrink-0 self-center rounded-md border border-border px-2 py-1 mr-2.5 text-xs font-medium hover:bg-muted/60 focus-visible:outline focus-visible:outline-2 focus-visible:outline-foreground">Details</button>
            ) : null}
          </li>
        );
      })}
    </ul>
  );
}

/**
 * Hooks the workspace and the member page share: summary, live list,
 * sessions page, timeline and (when a session is selected) its summary.
 */
export function useInsightsData(source: InsightsSource, query: InsightsQuery, state: InsightsViewState, tz: number, options: { summaries?: boolean; live?: boolean } = {}) {
  const visible = usePageVisible();
  const listSessions = source.sessions;
  const loadTimeline = source.timeline;
  const loadSummary = source.sessionSummary;
  const canListSessions = Boolean(listSessions);
  const selectedSession = state.session;
  const summary = useAnalyticsQuery(`${source.key}|insights-summary|${JSON.stringify([query, tz])}`, (signal) => source.summary(query, tz, signal), { scope: source.key });
  const live = useAnalyticsQuery(
    listSessions && options.live !== false ? `${source.key}|insights-live|${JSON.stringify([query])}` : null,
    (signal) => (listSessions ? listSessions(query, { live: true, limit: 50 }, signal) : Promise.reject(new Error("sessions unavailable"))),
    { ttlMs: LIVE_REFRESH_MS, scope: source.key },
  );
  const refetchLive = live.refetch;
  const listKey = `${source.key}|${JSON.stringify(query)}`;
  const [offsetState, setOffsetState] = useState({ key: listKey, offset: 0 });
  const offset = offsetState.key === listKey ? offsetState.offset : 0;
  const setOffset = useCallback((next: number) => setOffsetState({ key: listKey, offset: next }), [listKey]);
  const list = useAnalyticsQuery(
    listSessions ? `${source.key}|insights-sessions|${JSON.stringify([query, offset])}` : null,
    (signal) => (listSessions ? listSessions(query, { limit: 50, offset }, signal) : Promise.reject(new Error("sessions unavailable"))),
    { scope: source.key },
  );
  const timeline = useAnalyticsQuery(
    loadTimeline && selectedSession ? `${source.key}|insights-timeline|${selectedSession}` : null,
    (signal) => (loadTimeline && selectedSession ? loadTimeline(selectedSession, signal) : Promise.reject(new Error("timeline unavailable"))),
    { ttlMs: LIVE_REFRESH_MS, scope: source.key },
  );
  const sessionSummary = useAnalyticsQuery(
    loadSummary && options.summaries && selectedSession ? `${source.key}|insights-session-summary|${selectedSession}` : null,
    (signal) => (loadSummary && selectedSession ? loadSummary(selectedSession, signal) : Promise.reject(new Error("summary unavailable"))),
    { keepPrevious: false, scope: source.key },
  );
  useEffect(() => {
    if (!visible || !canListSessions || options.live === false) return;
    const id = setInterval(() => refetchLive(), LIVE_REFRESH_MS);
    return () => clearInterval(id);
  }, [visible, canListSessions, refetchLive, options.live]);
  return { summary, live, list, timeline, sessionSummary, offset, setOffset, canListSessions };
}

/** The digest query plus a regenerate action that swaps the cached answer. */
export function useDigest(source: InsightsSource, query: InsightsQuery, tz: number, enabled: boolean) {
  const load = source.digest;
  const [regen, setRegen] = useState(0);
  const [regenerating, setRegenerating] = useState(false);
  const digest = useAnalyticsQuery(
    load && enabled ? `${source.key}|insights-digest|${JSON.stringify([query, tz, regen])}` : null,
    (signal) => (load ? load(query, tz, regen > 0, signal) : Promise.reject(new Error("digest unavailable"))),
    { ttlMs: 5 * 60_000, keepPrevious: true, scope: source.key },
  );
  useEffect(() => {
    if (!digest.isFetching) setRegenerating(false);
  }, [digest.isFetching]);
  const regenerate = useCallback(() => {
    setRegenerating(true);
    setRegen((n) => n + 1);
  }, []);
  return { ...digest, regenerate, regenerating };
}

export function InsightsWorkspace({ source, window, state, onStateChange, depth = "simple", allowMemberGrain = true, onMemberClick, onTeamClick, singleMember, roster, teams, summaries = false, view = "overview", header, className }: InsightsWorkspaceProps) {
  const activities = view === "activities";
  const tz = useMemo(() => localTZOffset(), []);
  const query = useMemo<InsightsQuery>(() => ({ window, filters: state.filters }), [window, state.filters]);
  // The same window without the model, client and key filters. The digest
  // reads it because the server refuses those filters for digests, and the
  // filter dropdowns read it so a picked model still lists the others.
  const wideQuery = useMemo<InsightsQuery>(() => {
    const { model: _m, client: _c, apiKeyId: _k, ...rest } = state.filters;
    return { window, filters: rest };
  }, [window, state.filters]);
  const narrowed = Boolean(state.filters.model || state.filters.client || state.filters.apiKeyId);
  const advanced = depth === "advanced";
  const grain: InsightsGrain = state.grain === "member_hour" && !(allowMemberGrain && source.sessions) ? "hour_weekday" : state.grain;
  const sort: InsightsMembersSort = state.sort ?? "active";
  const [peopleTab, setPeopleTab] = useState<PeopleTab>("telemetry");
  // The person open in the side panel (a People row's Details). Local, not in
  // the URL: the full page is the shareable view of a person.
  const [personId, setPersonId] = useState<number | undefined>();

  const { summary, live, list, timeline, sessionSummary, offset, setOffset, canListSessions } = useInsightsData(source, query, state, tz, { summaries });
  const members = useAnalyticsQuery(
    source.members ? `${source.key}|insights-members|${JSON.stringify([query, sort, tz])}` : null,
    (signal) => (source.members ? source.members(query, sort, tz, signal) : Promise.reject(new Error("members unavailable"))),
    { scope: source.key },
  );
  const series = useAnalyticsQuery(
    advanced && !activities && source.series ? `${source.key}|insights-series|${JSON.stringify([query, tz])}` : null,
    (signal) => (source.series ? source.series(query, tz, signal) : Promise.reject(new Error("series unavailable"))),
    { scope: source.key },
  );
  const insights = useAnalyticsQuery(
    advanced && !activities && source.insights ? `${source.key}|insights-insights|${JSON.stringify([query])}` : null,
    (signal) => (source.insights ? source.insights(query, signal) : Promise.reject(new Error("insights unavailable"))),
    { scope: source.key },
  );
  const heatmap = useAnalyticsQuery(
    !activities && (advanced || !canListSessions) ? `${source.key}|insights-heatmap|${JSON.stringify([query, grain, tz])}` : null,
    (signal) => source.heatmap(query, grain, tz, signal),
    { scope: source.key },
  );
  // Name the filters that actually narrow the page but not the digest, so
  // the note explains the disagreement a viewer sees rather than a generic one.
  const digestNarrowedBy = ([
    state.filters.model ? "model" : null,
    state.filters.client ? "client" : null,
    state.filters.apiKeyId ? "API key" : null,
  ] as (string | null)[]).filter((x): x is string => x != null);
  const digest = useDigest(source, wideQuery, tz, summaries && !activities && !singleMember && Boolean(source.digest));
  // Option lists for the Model and Client dropdowns. When one of those
  // filters is set, the page's own summary and insights only carry the
  // chosen value, so the lists come from a second, unnarrowed read.
  const optionSummary = useAnalyticsQuery(
    narrowed ? `${source.key}|insights-summary|${JSON.stringify([wideQuery, tz])}` : null,
    (signal) => source.summary(wideQuery, tz, signal),
    { scope: source.key },
  );
  const optionInsights = useAnalyticsQuery(
    narrowed && advanced && !activities && source.insights ? `${source.key}|insights-insights|${JSON.stringify([wideQuery])}` : null,
    (signal) => (source.insights ? source.insights(wideQuery, signal) : Promise.reject(new Error("insights unavailable"))),
    { scope: source.key },
  );
  const optionsSummaryData = narrowed ? optionSummary.data : summary.data;
  const optionsInsightsData = narrowed ? optionInsights.data : insights.data;

  const refresh = useCallback(() => {
    summary.refetch();
    members.refetch();
    live.refetch();
    list.refetch();
    timeline.refetch();
    if (advanced) {
      series.refetch();
      insights.refetch();
      heatmap.refetch();
    }
  }, [summary.refetch, members.refetch, live.refetch, list.refetch, timeline.refetch, series.refetch, insights.refetch, heatmap.refetch, advanced]);
  const select = useCallback((s: InsightsSession) => onStateChange({ session: s.id === state.session ? undefined : s.id }), [onStateChange, state.session]);
  const openMember = useCallback((m: { user_id: number; name: string; email: string }) => onMemberClick?.({ user_id: m.user_id, name: m.name, email: m.email }), [onMemberClick]);
  const openSessionMember = useCallback((s: InsightsSession) => onMemberClick?.({ user_id: s.user_id, name: s.user_name, email: s.user_email }), [onMemberClick]);
  const openSession = useCallback((id: string | undefined) => onStateChange({ session: id }), [onStateChange]);
  const person = personId != null ? members.data?.members.find((m) => m.user_id === personId) : undefined;
  // The panel steps through the list the session was opened from.
  const sessionList = useMemo(() => {
    const id = state.session;
    if (!id) return [];
    for (const l of [list.data?.sessions, live.data?.sessions]) if (l?.some((x) => x.id === id)) return l;
    return [];
  }, [state.session, list.data, live.data]);

  const fetching = summary.isFetching || members.isFetching || list.isFetching || (advanced && (series.isFetching || insights.isFetching));
  const error = summary.error ?? members.error ?? list.error ?? live.error;
  const granularities = granularitiesFor(window);
  const s = summary.data;
  const prev = s?.previous ?? null;
  const missing = s?.members_without_telemetry ?? [];
  // Roster members with no row: the directory minus everyone with telemetry.
  const silent = useMemo<SilentMember[]>(() => {
    const present = new Set((members.data?.members ?? []).map((m) => m.user_id));
    const fromRoster = (roster ?? []).filter((m) => !present.has(m.user_id));
    if (fromRoster.length > 0 || roster) return fromRoster;
    return missing.map((m) => ({ ...m }));
  }, [roster, members.data, missing]);
  const liveNames = (live.data?.sessions ?? []).map((x) => sessionDisplayName(x));
  const uniqueLive = Array.from(new Set(liveNames));
  const cacheHit = cacheHitRate(s?.reported_tokens);
  // The Working on column reads each member's latest session summary and
  // themes off the members response; it only exists once summaries are on.
  const workingOn = summaries && !singleMember;
  const filterKeys = useMemo(() => insightsFilterKeys(source.filterKeys).filter((k) => k !== "userId" && k !== "organizationId" && k !== "apiKeyId"), [source.filterKeys]);
  const setFilter = useCallback(
    (key: FilterKey, value: string | undefined) => {
      const filters = { ...state.filters };
      if (value) filters[key] = value;
      else delete filters[key];
      onStateChange({ filters, session: undefined });
    },
    [state.filters, onStateChange],
  );
  const clearFilters = useCallback(() => {
    const filters = { ...state.filters };
    for (const k of ["model", "teamId", "client"] as FilterKey[]) delete filters[k];
    onStateChange({ filters, session: undefined, theme: undefined });
  }, [state.filters, onStateChange]);
  const setSearch = useCallback((value: string) => onStateChange({ search: value || undefined }), [onStateChange]);
  const search = state.search;
  const theme = state.theme;
  const setTheme = useCallback((value: string | undefined) => onStateChange({ theme: value && value !== state.theme ? value : undefined }), [onStateChange, state.theme]);
  // Options come from the data in range: models and clients from the summary
  // and insights, teams from the directory when the caller has it (else from
  // the members rows), each with a session count where the source has one.
  const modelOptions = useMemo<InsightsFilterOption[]>(() => {
    const fromInsights = optionsInsightsData?.by_model ?? [];
    if (fromInsights.length > 0) return fromInsights.map((m) => ({ value: m.key, label: modelOptionLabel(m.key), count: m.count }));
    // No insights (Simple depth, or still loading): the members rows name the
    // models, but only when they are not themselves narrowed by a model.
    if (narrowed) return [];
    const seen = new Set<string>();
    for (const m of members.data?.members ?? []) for (const x of m.models) seen.add(x);
    return [...seen].sort().map((value) => ({ value, label: modelOptionLabel(value) }));
  }, [optionsInsightsData, members.data, narrowed]);
  const clientOptions = useMemo<InsightsFilterOption[]>(() => (optionsSummaryData?.by_client ?? []).map((c) => ({ value: c.client, label: c.client, count: c.sessions })), [optionsSummaryData]);
  const teamOptions = useMemo<InsightsFilterOption[]>(() => {
    if (teams && teams.length > 0) {
      const counts = new Map<number, number>();
      for (const t of insights.data?.by_team ?? []) if (t.team_id != null) counts.set(t.team_id, t.sessions);
      return teams.map((t) => ({ value: String(t.id), label: t.name, count: counts.get(t.id), path: t.path && t.path.length > 1 ? t.path.slice(0, -1).join(" / ") : undefined }));
    }
    const seen = new Map<string, string>();
    for (const m of members.data?.members ?? []) if (m.team_id != null && m.team_name) seen.set(String(m.team_id), m.team_name);
    return [...seen].map(([value, label]) => ({ value, label })).sort((a, b) => a.label.localeCompare(b.label));
  }, [teams, insights.data, members.data]);
  const heatmapPanel = (
    <Panel
      title={grain === "member_hour" ? "Who works when" : grain === "day" ? "Day by day" : `When ${source.title} works`}
      description={grain === "member_hour" ? "Active minutes per member per local hour. A dashed row sent no telemetry." : grain === "day" ? "Active minutes per local day." : "Active sessions per local hour and weekday, from session spans."}
      actions={
        <ToggleGroup type="single" variant="segmented" size="sm" value={grain} onValueChange={(v) => { if (v) onStateChange({ grain: v as InsightsGrain }); }} aria-label="Heat map shape">
          <ToggleGroupItem value="hour_weekday">Hour × weekday</ToggleGroupItem>
          {allowMemberGrain && canListSessions ? <ToggleGroupItem value="member_hour">By member</ToggleGroupItem> : null}
          <ToggleGroupItem value="day">Calendar</ToggleGroupItem>
        </ToggleGroup>
      }
    >
      {heatmap.data ? (
        grain === "member_hour" ? (
          <MemberHourHeatmap heatmap={heatmap.data} onMemberClick={onMemberClick ? (m: InsightsMemberRow) => onMemberClick({ user_id: m.user_id, name: m.name, email: m.email }) : undefined} />
        ) : grain === "day" ? (
          <DayCalendar heatmap={heatmap.data} />
        ) : (
          <HourWeekdayHeatmap heatmap={heatmap.data} />
        )
      ) : heatmap.isLoading ? (
        <div className="h-40 animate-pulse rounded-md bg-muted" aria-hidden />
      ) : (
        <EmptyState title="No telemetry received" description="Nothing launched through Tokamak reported in this range." />
      )}
    </Panel>
  );
  const filteredSessions = useMemo(() => (list.data?.sessions ?? []).filter((x) => matchesPerson(search, { name: x.user_name, email: x.user_email })).length, [list.data, search]);

  return (
    <div className={cn("min-w-0 space-y-6", className)} data-testid="insights-workspace" data-depth={depth}>
      {header}
      <RangeToolbar
        range={state.range}
        start={state.start}
        end={state.end}
        window={window}
        granularity={defaultGranularity(window)}
        granularities={granularities}
        showGranularity={false}
        isFetching={fetching}
        onRangeChange={(range) => onStateChange({ range, start: undefined, end: undefined })}
        onCustomWindow={(start, end) => onStateChange({ range: "custom", start, end })}
        onGranularityChange={() => undefined}
        onRefresh={refresh}
      />
      {!singleMember && (filterKeys.length > 0 || source.members) ? (
        <InsightsFilterBar
          filters={state.filters}
          keys={filterKeys}
          models={modelOptions}
          teams={teamOptions}
          clients={clientOptions}
          onFilterChange={setFilter}
          onClear={clearFilters}
          search={source.members ? (search ?? "") : undefined}
          onSearchChange={source.members ? setSearch : undefined}
          theme={theme}
          onThemeChange={setTheme}
        />
      ) : null}
      {error ? <ErrorBanner message={error.message || "Session activity could not be loaded."} onRetry={refresh} /> : null}

      {activities ? null : <>
      <KpiGrid className={advanced ? "xl:grid-cols-4 2xl:grid-cols-8" : "xl:grid-cols-4"}>
        <KpiTile label="Live now" value={live.data ? formatInt(live.data.total) : s ? formatInt(s.live_now) : "—"} hint={uniqueLive.length ? uniqueLive.slice(0, 3).join(" · ") + (uniqueLive.length > 3 ? ` +${uniqueLive.length - 3}` : "") : "Seen in the last 5 min"} loading={summary.isLoading && live.isLoading} data-testid="insights-kpi-live" />
        <KpiTile
          label="Active members"
          value={s ? (s.members_in_scope != null ? `${formatInt(s.members_with_telemetry)} / ${formatInt(s.members_in_scope)}` : roster ? `${formatInt(s.members_with_telemetry)} / ${formatInt(roster.length)}` : formatInt(s.members_with_telemetry)) : "—"}
          hint={s ? (silent.length ? `${formatInt(silent.length)} sent no telemetry` : s.telemetry_coverage != null ? `${formatPercent(s.telemetry_coverage, 0)} of the roster sent telemetry` : "members with telemetry") : undefined}
          delta={advanced && s && prev ? computeDelta(s.members_with_telemetry, prev.members_with_telemetry) : undefined}
          polarity="higher-is-good"
          loading={summary.isLoading}
        />
        <KpiTile label="Active time" value={s ? formatActive(s.active_seconds) : "—"} hint={s ? (advanced && prev ? `${formatActive(prev.active_seconds)} previous · ${s.sessions ? formatActive(s.active_seconds / s.sessions) : "—"} per session` : `${formatInt(s.sessions)} sessions · ${formatInt(s.prompts)} prompts`) : undefined} delta={advanced && s && prev ? computeDelta(s.active_seconds, prev.active_seconds) : undefined} polarity="neutral" loading={summary.isLoading} />
        {advanced && <KpiTile label="Prompts" value={s ? formatInt(s.prompts) : "—"} hint={s ? `${formatInt(s.sessions)} sessions · ${s.sessions ? (s.prompts / s.sessions).toFixed(1) : "0"} per session` : undefined} delta={s && prev ? computeDelta(s.prompts, prev.prompts) : undefined} polarity="neutral" loading={summary.isLoading} />}
        {advanced && <KpiTile label="API calls" value={s ? formatInt(s.api_requests) : "—"} hint={s ? `${formatInt(s.api_errors ?? 0)} errors${s.api_requests ? ` (${formatPercent((s.api_errors ?? 0) / s.api_requests, 1)})` : ""}` : undefined} delta={s && prev ? computeDelta(s.api_requests, prev.api_requests) : undefined} polarity="neutral" loading={summary.isLoading} />}
        {advanced && <KpiTile label="Shipped" value={s ? `${formatInt(s.commits)} commits` : "—"} hint={s ? `${formatInt(s.pull_requests)} PRs · ${formatLines(s.lines_added, s.lines_removed)} lines` : undefined} delta={s && prev ? computeDelta(s.commits, prev.commits) : undefined} polarity="higher-is-good" loading={summary.isLoading} />}
        <KpiTile
          label="Metered cost"
          value={s ? formatCurrency(s.attributed_cost_usd ?? "0") : "—"}
          hint={s ? (advanced && prev ? `${formatCurrency(s.reported_cost_usd ?? "0")} client-reported · ${formatCurrency(prev.attributed_cost_usd)} previous` : `${formatCurrency(s.reported_cost_usd ?? "0")} client-reported`) : undefined}
          delta={advanced && s && prev ? computeDelta(Number(s.attributed_cost_usd ?? 0), Number(prev.attributed_cost_usd)) : undefined}
          polarity="lower-is-good"
          loading={summary.isLoading}
        />
        {advanced && <KpiTile label="Cache hit" value={cacheHit != null ? formatPercent(cacheHit, 0) : "—"} hint={s?.reported_tokens ? `${formatInt(s.reported_tokens.input)} in · ${formatInt(s.reported_tokens.cache_read)} cache read · ${formatInt(s.reported_tokens.output)} out` : "client-reported tokens"} loading={summary.isLoading} />}
      </KpiGrid>
      <ReconciliationPanel counts={s?.reconciliation} loading={summary.isLoading} error={!!summary.error} />
      </>}

      {/* Live now shows on both pages, empty or not: an empty strip says
          nobody is coding right now, which is itself the answer. */}
      {canListSessions ? (
        <section aria-labelledby="insights-live-heading" className="space-y-3">
          <div className="flex flex-wrap items-baseline justify-between gap-2">
            <h2 id="insights-live-heading" className="flex items-center gap-2 text-sm font-semibold">
              <Radio className="size-4 text-[var(--palette-green)]" aria-hidden />Live now
              {live.data ? <LivePill label={`${live.data.total} ${live.data.total === 1 ? "session" : "sessions"}`} /> : null}
            </h2>
            <span className="text-xs text-muted-foreground">Seen in the last 5 min · refreshes every 15 s while this tab is open</span>
          </div>
          {live.isLoading && !live.data ? (
            <div className="h-14 animate-pulse rounded-lg bg-muted" aria-hidden />
          ) : (
            <LiveNowStrip sessions={live.data?.sessions ?? []} onSelect={select} onMemberSelect={onMemberClick && !singleMember ? openSessionMember : undefined} singleMember={singleMember} />
          )}
        </section>
      ) : null}

      {activities ? null : <>
      {/* The digest takes two thirds of the row; the trend, the heat map,
          By team and By member stack in the column beside it (Advanced). The column is
          top-aligned: the digest's height depends on the text the model
          wrote, and stretching the charts to match left mostly empty cards. */}
      {!singleMember && (summaries || advanced) ? (
        <div className={cn("grid gap-4", summaries && advanced && "xl:grid-cols-[minmax(0,2fr)_minmax(20rem,1fr)] xl:items-start", !summaries && "xl:grid-cols-2")} data-testid="insights-overview">
          {summaries ? (
            <DigestPanel title={`This period at ${source.title}`} digest={digest.data} loading={digest.isLoading} fetching={digest.isFetching} error={digest.error} onRegenerate={digest.regenerate} regenerating={digest.regenerating} depth={depth} onThemeClick={source.members ? setTheme : undefined} note={digestNarrowedBy.length > 0 ? `The digest covers everyone in scope; the ${digestNarrowedBy.length === 1 ? `${digestNarrowedBy[0]} filter narrows` : `${digestNarrowedBy.slice(0, -1).join(", ")} and ${digestNarrowedBy[digestNarrowedBy.length - 1]} filters narrow`} the figures and tables below it.` : undefined} />
          ) : null}
          {advanced ? (
            <div className={cn("grid gap-4", !summaries && "contents")} data-testid="insights-side-column">
              <Panel title="Active time, daily" description="This period against the previous one · hours" data-testid="insights-trend-panel">
                <TrendChart series={series.data} loading={series.isLoading} />
              </Panel>
              {heatmapPanel}
              <ByTeamPanel teams={insights.data?.by_team} loading={insights.isLoading} depth={depth} onTeamClick={onTeamClick ? (t: InsightsTeamStat) => onTeamClick({ team_id: t.team_id ?? 0, team_name: t.team_name }) : undefined} />
              {source.members ? <ByMemberPanel members={members.data?.members} loading={members.isLoading} depth={depth} onMemberClick={(m) => setPersonId(m.user_id)} /> : null}
            </div>
          ) : null}
        </div>
      ) : null}

      {source.members && !singleMember ? (
        <Panel
          title="People"
          description={
            theme
              ? `Working on “${theme}” in this range · click a person for their page`
              : search?.trim()
              ? `Matching “${search.trim()}” · click a person for their page`
              : peopleTab === "silent"
              ? "On the roster but nothing arrived in this range · click a person for their page"
              : advanced
                ? "Everyone with telemetry in this range, most active first · click a person for their page, Details for a quick look"
                : "Most active first · click a person for their page, Details for a quick look"
          }
          bodyClassName="p-0"
          actions={
            <div className="flex flex-wrap items-center gap-2">
              {silent.length > 0 || roster ? <PeopleTabs tab={peopleTab} onTabChange={setPeopleTab} counts={{ telemetry: members.data?.members.length, silent: silent.length }} /> : null}
              {peopleTab === "telemetry" ? <PeopleSortControl sort={sort} onSortChange={(next) => onStateChange({ sort: next })} depth={depth} /> : null}
            </div>
          }
          data-testid="insights-people"
        >
          <PeopleTable members={members.data?.members} silent={silent} workingOn={workingOn} onThemeClick={workingOn ? setTheme : undefined} search={search} theme={theme} depth={depth} sort={sort} loading={members.isLoading} onSelect={onMemberClick ? openMember : undefined} onDetails={(m) => setPersonId(m.user_id)} tab={silent.length > 0 ? peopleTab : "telemetry"} onTabChange={setPeopleTab} />
        </Panel>
      ) : null}

      {/* Without a sessions list (the platform level) the heat map is the
          page's main figure, so it shows at Simple depth too; one person's
          scope (My sessions) shows it at Advanced below their people-free view. */}
      {(!advanced && !canListSessions) || (advanced && singleMember) ? heatmapPanel : null}
      </>}

      {canListSessions && (activities || singleMember) ? (
        <Panel
          title="Sessions"
          description={list.data ? `${formatInt(list.data.total)} in range${search?.trim() ? ` · ${formatInt(filteredSessions)} on this page match “${search.trim()}”` : ""} · newest activity first · ${singleMember ? "" : "click a person for their page · "}Details opens the session${summaries ? " and its summary" : ""} beside the list` : undefined}
          data-testid="insights-sessions"
          bodyClassName="p-0"
          actions={list.data && (offset > 0 || list.data.next_offset != null) ? (
            <div className="flex items-center gap-2 text-xs">
              <button type="button" className="rounded border border-border px-2 py-1 disabled:opacity-40" disabled={offset === 0} onClick={() => setOffset(Math.max(0, offset - 50))}>Newer</button>
              <button type="button" className="rounded border border-border px-2 py-1 disabled:opacity-40" disabled={list.data.next_offset == null} onClick={() => setOffset(list.data?.next_offset ?? offset)}>Older</button>
            </div>
          ) : undefined}
        >
          <SessionsTable sessions={list.data?.sessions} loading={list.isLoading} selectedId={state.session ?? null} onSelect={select} onMemberSelect={onMemberClick && !singleMember ? openSessionMember : undefined} hideMember={singleMember} search={search} />
        </Panel>
      ) : null}

      {canListSessions ? (
        <SessionSheet sessionId={state.session} sessions={sessionList} timeline={timeline.data} loading={timeline.isLoading} error={timeline.error ? "This session could not be loaded. It may be outside your scope or expired." : null} summary={summaries ? sessionSummary.data : undefined} summaryError={summaries ? sessionSummary.error : undefined} summaryLoading={summaries && sessionSummary.isLoading} depth={depth} hideMember={singleMember} onSelect={openSession} />
      ) : null}
      {source.members && !singleMember && !activities ? (
        <PersonSheet
          member={person}
          source={source}
          query={query}
          onClose={() => setPersonId(undefined)}
          onOpenPage={onMemberClick && person ? () => { setPersonId(undefined); openMember(person); } : undefined}
          onOpenSession={canListSessions ? (x) => { setPersonId(undefined); openSession(x.id); } : undefined}
        />
      ) : null}

      {s?.warnings?.length && advanced && !activities ? (
        <ul className="space-y-1 text-[11px] text-muted-foreground">
          {s.warnings.map((w) => <li key={w}>{w}</li>)}
        </ul>
      ) : null}
    </div>
  );
}
