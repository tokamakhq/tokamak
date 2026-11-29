import { type ReactNode, useCallback, useMemo, useRef, useState } from "react";
import { Wrench, Activity, Coins, Gauge, Hash, KeyRound, Layers, List, Route, Target, Users, X } from "lucide-react";
import {
  Button,
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
  Tabs,
  TabsContent,
  TabsList,
  TabsTrigger,
  ToggleGroup,
  ToggleGroupItem,
} from "@tokamak/ui";
import type {
  AnalyticsQuery,
  AnalyticsSource,
  AnalyticsViewState,
  BreakdownDimension,
  BreakdownRow,
  BreakdownSort,
  FilterKey,
  Generation,
  Metric,
  OutcomeFilter,
  PrincipalKind,
  WorkspaceTab,
} from "../types";
import { cn } from "../lib/cn";
import { SERIES_COLOR } from "../lib/colors";
import { agentIdentityLabel, formatCompact, formatCurrency, formatDuration, formatInt, formatPercent, parseNumber, shortId, shortModelName } from "../lib/format";
import { invalidateAnalytics, queryKey, useAnalyticsQuery } from "../lib/query";
import { MAX_RELIABILITY_DAYS, effectiveGranularity, fillSeries, granularitiesFor, reliabilityAvailable, resolveWindow } from "../lib/ranges";
import { DIMENSION_FILTER, DIMENSION_LABELS, conformViewState } from "../lib/state";
import { BreakdownDonut, BreakdownTable, type BreakdownWhole, SORT_FOR_METRIC } from "./breakdown-panel";
import { FilterChips } from "./filter-chips";
import { KpiGrid, KpiTile, deltaOf } from "./kpi-tiles";
import { CostToServePanel } from "./cost-to-serve-panel";
import { CostsPanel } from "./costs-panel";
import { ReliabilityPanel } from "./reliability-panel";
import { ValuePanel } from "./value-panel";
import { ToolPanel } from "./tool-panel";
import { RoutingPanel } from "./routing-panel";
import { routeReasonLabel } from "../lib/routing";
import { RequestsTable, useRequestsFeed } from "./requests-table";
import { SeriesChart } from "./series-chart";
import { EmptyState, ErrorBanner, Panel } from "./states";
import { TagFilter } from "./tag-filter";
import { RangeToolbar } from "./toolbar";
import { ExportFocusButton } from "./export-focus-button";
import { LeaderboardPanel } from "./leaderboard-panel";
import { EfficiencyPanel } from "./efficiency-panel";

export interface AnalyticsWorkspaceProps {
  source: AnalyticsSource;
  state: AnalyticsViewState;
  onStateChange: (patch: Partial<AnalyticsViewState>) => void;
  /** Rendered above the toolbar: the app's scope switcher / entity picker. */
  header?: ReactNode;
  /** App-provided investigation tools; reads keep the app's identity boundary. */
  requestTools?: ReactNode;
  renderRequestEvidence?: (row: Generation) => ReactNode;
  onInspectExecution?: (id: string) => void;
  /** Opens a member; kind is "agent" when the principal is one of the organization's agents. */
  onOpenMember?: (id: string, kind?: PrincipalKind) => void;
  leaderboardMembers?: { id: number; name: string }[];
  memberDetail?: boolean;
  policyContent?: ReactNode;
  enableEfficiency?: boolean;
  /** Platform view: show which organization a raw request belongs to. */
  showOrganizationColumn?: boolean;
  /**
   * Information depth. "simple" is the summary: four tiles, the activity
   * chart and the Overview / Costs / Reliability / Requests tabs. "advanced"
   * (the default, for compatibility) adds previous-period comparison, the
   * active-entity and p95 tiles, provider pricing, the split-by control and
   * the Breakdown and Value tabs. Depth never changes what the surface
   * authorises — an unavailable figure stays unavailable in either.
   */
  depth?: "simple" | "advanced";
  /** Injectable clock for deterministic windows in tests. */
  now?: () => Date;
  className?: string;
}

const METRICS: { value: Metric; label: string }[] = [
  { value: "requests", label: "Requests" },
  { value: "tokens", label: "Tokens" },
  { value: "cost", label: "Usage cost" },
];

const OUTCOMES: { value: OutcomeFilter; label: string }[] = [
  { value: "all", label: "All" },
  { value: "success", label: "Succeeded" },
  { value: "error", label: "Failed" },
];

// A stable default clock. A `now = () => new Date()` default PARAMETER is a
// new function on every render, which would make the window memo recompute,
// re-key every query and refetch the whole page in a loop.
const DEFAULT_NOW = () => new Date();

const BREAKDOWN_PAGE = 25;
const OVERVIEW_TOP = 5;
const GROUP_TOP = 8;
const NONE_SPLIT = "__none__";

function unattributedLabel(dimension: BreakdownDimension): string {
  switch (dimension) {
    case "api_key":
      return "Unattributed (no key)";
    case "team":
      return "No team";
    case "organization":
      return "No organization";
    case "workload_class":
      return "No workload class";
    case "agent":
      return "Unassigned";
    case "tag":
      return "Untagged";
    default:
      return "Unattributed";
  }
}


/**
 * Remembers every key→label pair the server has told us about (breakdown rows
 * carry emails and names), so chips, legends and drilled headers can name a
 * member or team without another request.
 */
function useLabelRegistry(source: AnalyticsSource) {
  const registry = useRef(new Map<string, string>());
  const remember = useCallback((dimension: BreakdownDimension, rows: BreakdownRow[]) => {
    for (const r of rows) {
      if (r.label) registry.current.set(`${dimension}:${r.key}`, r.label);
    }
  }, []);
  const known = useCallback(
    (dimension: BreakdownDimension, key: string): boolean =>
      Boolean(source.labelFor?.(dimension, key)) || registry.current.has(`${dimension}:${key}`),
    [source],
  );
  const labelFor = useCallback(
    (dimension: BreakdownDimension, key: string): string => {
      if (key === "none") return unattributedLabel(dimension);
      const own = source.labelFor?.(dimension, key);
      if (own) return own;
      const known = registry.current.get(`${dimension}:${key}`);
      if (known) return known;
      if (dimension === "model") return shortModelName(key, 40);
      if (dimension === "api_key") return shortId(key);
      if (dimension === "agent") return agentIdentityLabel(key);
      if (dimension === "user") return `Member #${key}`;
      if (dimension === "team") return `Team #${key}`;
      if (dimension === "organization") return `Organization #${key}`;
      return key;
    },
    [source],
  );
  return { remember, labelFor, known };
}

// Filters with a breakdown dimension behind them, which is where a chip
// learns its display name. A key absent here (the Insights-only `client`) has
// no breakdown: its chip shows the raw value and nothing is queried for it.
const FILTER_DIMENSION: Partial<Record<FilterKey, BreakdownDimension>> = {
  model: "model",
  provider: "provider",
  apiKeyId: "api_key",
  userId: "user",
  teamId: "team",
  organizationId: "organization",
  agentId: "agent",
  tag: "tag",
};

/** Dimensions the server labels (a member's email, a team's or organization's name). */
const SERVER_LABELLED: FilterKey[] = ["userId", "teamId", "organizationId"];

/**
 * Learns the name behind an active filter the registry has not seen — a
 * deep link straight into `?member=7` arrives before any breakdown row could
 * have named member 7. One row of the filtered breakdown is exactly that
 * entity, so a single tiny request fills the chip. Renders nothing.
 */
function FilterLabelLearner({
  source,
  query,
  dimension,
  value,
  remember,
}: {
  source: AnalyticsSource;
  query: AnalyticsQuery;
  dimension: BreakdownDimension;
  value: string;
  remember: (dimension: BreakdownDimension, rows: BreakdownRow[]) => void;
}) {
  useAnalyticsQuery(
    queryKey(source.key, "label", dimension, value, query.window),
    async (signal) => {
      const page = await source.breakdown(query, dimension, { limit: 1, offset: 0 }, signal);
      remember(dimension, page.rows);
      return page.rows[0]?.label ?? "";
    },
    { ttlMs: 10 * 60_000 },
  );
  return null;
}

/**
 * The whole analytics view for one source: toolbar, filters, KPI tiles, the
 * main series chart, and the overview / breakdown / reliability / requests
 * tabs. State is owned by the app (usually the URL); the workspace only asks
 * for changes.
 */
// The tabs Simple shows; every other tab is investigation detail (Advanced).
const SIMPLE_TABS = new Set<WorkspaceTab>(["overview", "costs", "reliability", "requests"]);

export function AnalyticsWorkspace(props: AnalyticsWorkspaceProps) {
  // Keyed by the source: switching source — another level, another team,
  // and (because the apps fold the principal and active org into the key)
  // another identity — REMOUNTS everything below. No hook state, no
  // keep-previous-data, no request feed, no learned label survives, so a
  // sign-in or an impersonation can never briefly show the last principal's
  // figures while the new ones load. The cache is keyed the same way; the
  // apps clear it on identity change as well.
  return <WorkspaceBody key={props.source.key} {...props} />;
}

function WorkspaceBody({
  source,
  state,
  onStateChange,
  header,
  showOrganizationColumn,
  requestTools,
  renderRequestEvidence,
  onInspectExecution,
  onOpenMember,
  leaderboardMembers,
  memberDetail,
  policyContent,
  enableEfficiency,
  depth = "advanced",
  now = DEFAULT_NOW,
  className,
}: AnalyticsWorkspaceProps) {
  const simple = depth === "simple";
  const hasMemberNavigation = Boolean(onOpenMember);
  const hasPolicyContent = Boolean(policyContent);
  const view = useMemo(() => {
    const next = conformViewState(state, source);
    if ((next.tab === "leaderboard" && (!hasMemberNavigation || memberDetail)) || (next.tab === "efficiency" && !enableEfficiency) || (next.tab === "policies" && !hasPolicyContent)) next.tab = "overview";
    // Simple keeps Overview, Costs, Reliability and Requests; a URL that names
    // an investigation tab lands on Overview until Advanced is switched on.
    if (simple && !SIMPLE_TABS.has(next.tab)) next.tab = "overview";
    return next;
  }, [state, source, hasMemberNavigation, memberDetail, enableEfficiency, hasPolicyContent, simple]);
  const window = useMemo(() => resolveWindow(view.range, view.start, view.end, now()), [view.range, view.start, view.end, now]);
  const granularities = useMemo(() => granularitiesFor(window), [window]);
  const granularity = effectiveGranularity(window, view.granularity);
  const query: AnalyticsQuery = useMemo(() => ({ window, filters: view.filters }), [window, view.filters]);
  const { remember, labelFor, known } = useLabelRegistry(source);
  const [breakdownOffset, setBreakdownOffset] = useState(0);
  const [panelRefresh, setPanelRefresh] = useState(0);
  // Filters whose display name the page cannot derive locally and has not
  // learned from a breakdown yet.
  const unlabelled = SERVER_LABELLED.filter((key) => {
    const value = view.filters[key];
    const dimension = FILTER_DIMENSION[key];
    return value && value !== "none" && dimension != null && source.dimensions.includes(dimension) && !known(dimension, value);
  });

  // A tag filter is answered from the fact table (no rollup carries tags), so
  // past the reliability bound every figure would be a 400: skip the reads
  // and say why instead.
  const tagBlocked = Boolean(view.filters.tag) && !reliabilityAvailable(window);
  const tagPicker = source.filterKeys.includes("tag") && source.dimensions.includes("tag");

  // ── Data ────────────────────────────────────────────────────────────
  const showOverview = view.tab === "overview" || view.tab === "breakdown" || view.tab === "costs";
  const summary = useAnalyticsQuery(queryKey(source.key, "summary", query), (signal) => source.summary(query, signal), { enabled: showOverview && !tagBlocked });
  const series = useAnalyticsQuery(
    queryKey(source.key, "series", query, granularity, view.groupBy ?? null, GROUP_TOP),
    (signal) => source.series(query, granularity, view.groupBy, view.groupBy ? GROUP_TOP : undefined, signal),
    { enabled: showOverview && !tagBlocked },
  );
  // Reliability reads the raw fact table, so it is bounded to a shorter window
  // than the rollup-backed aggregates; past that the request is skipped and the
  // tiles/panel explain the limit rather than erroring.
  const relAvailable = reliabilityAvailable(window);
  const reliability = useAnalyticsQuery(
    queryKey(source.key, "reliability", query),
    (signal) => source.reliability(query, signal),
    { enabled: relAvailable && (showOverview || view.tab === "reliability") },
  );
  const reliabilitySeries = useAnalyticsQuery(
    queryKey(source.key, "reliability-series", query, granularity),
    (signal) => source.reliabilitySeries(query, granularity, signal),
    { enabled: relAvailable && view.tab === "reliability" },
  );
  // Cost to serve reads the fact table like reliability and shares its window
  // rule; it exists only on surfaces with administrative standing.
  const costToServeFn = source.costToServe;
  const costToServe = useAnalyticsQuery(
    queryKey(source.key, "cost-to-serve", query),
    (signal) => (costToServeFn ? costToServeFn(query, signal) : Promise.reject(new Error("unavailable"))),
    { enabled: relAvailable && costToServeFn != null && view.tab === "overview" },
  );
  const activeBy: BreakdownDimension = view.by ?? source.dimensions[0];
  const sort: BreakdownSort = view.sort;
  const breakdown = useAnalyticsQuery(
    queryKey(source.key, "breakdown", query, activeBy, sort, BREAKDOWN_PAGE, breakdownOffset),
    async (signal) => {
      const page = await source.breakdown(query, activeBy, { sort, limit: BREAKDOWN_PAGE, offset: breakdownOffset }, signal);
      remember(activeBy, page.rows);
      return page;
    },
    { enabled: view.tab === "breakdown" && !tagBlocked },
  );
  const feed = useRequestsFeed(source, query, view.outcome, view.tab === "requests" && source.supportsRequests && !tagBlocked, view.route);
  const value = useAnalyticsQuery(
    source.supportsValue ? queryKey(source.key, "value", query) : null,
    (signal) => {
      if (!source.value) throw new Error("this surface has no value view");
      return source.value(query, signal);
    },
    { enabled: view.tab === "value" && !tagBlocked },
  );

  const tools = useAnalyticsQuery(
    source.tools ? queryKey(source.key, "tools", query) : null,
    (signal) => {
      if (!source.tools) throw new Error("Tool insights are unavailable on this surface");
      return source.tools(query, signal);
    },
    { enabled: view.tab === "tools" && relAvailable, keepPrevious: false },
  );

  // The routing report reads the fact table too, under the same window rule.
  const routingFn = source.routing;
  const routing = useAnalyticsQuery(
    routingFn ? queryKey(source.key, "routing", query) : null,
    (signal) => (routingFn ? routingFn(query, undefined, signal) : Promise.reject(new Error("The routing report is unavailable on this surface"))),
    { enabled: view.tab === "routing" && relAvailable, keepPrevious: false },
  );

  const isFetching = routing.isFetching || tools.isFetching || summary.isFetching || series.isFetching || reliability.isFetching || breakdown.isFetching;
  const refresh = () => {
    invalidateAnalytics(view.tab === "policies" ? undefined : source.key);
    setPanelRefresh((revision) => revision + 1);
    if (view.tab === "leaderboard" || view.tab === "efficiency" || view.tab === "policies") return;
    summary.refetch();
    series.refetch();
    reliability.refetch();
    reliabilitySeries.refetch();
    breakdown.refetch();
    feed.reload();
    if (view.tab === "value") value.refetch();
    if (view.tab === "tools") tools.refetch();
    if (view.tab === "routing") routing.refetch();
  };

  // ── Derived ─────────────────────────────────────────────────────────
  const whole: BreakdownWhole | undefined = summary.data
    ? {
        requests: summary.data.current.request_count,
        tokens: summary.data.current.total_tokens,
        cost: parseNumber(summary.data.current.estimated_cost_usd),
      }
    : undefined;
  const sparks = useMemo(() => {
    if (!series.data) return { requests: [], tokens: [], cost: [] };
    const filled = fillSeries(series.data.points, window, granularity);
    return {
      requests: filled.map((p) => p.requests),
      tokens: filled.map((p) => p.totalTokens),
      cost: filled.map((p) => p.cost),
    };
  }, [series.data, window, granularity]);

  const setFilter = (key: FilterKey, value: string | undefined) => {
    const filters = { ...view.filters };
    if (value) filters[key] = value;
    else delete filters[key];
    setBreakdownOffset(0);
    onStateChange({ filters });
  };
  const drill = (dimension: BreakdownDimension, row: BreakdownRow) => {
    if (dimension === "user" && onOpenMember && row.key !== "none") {
      onOpenMember(row.key, row.principal_kind);
      return;
    }
    remember(dimension, [row]);
    const filterKey = DIMENSION_FILTER[dimension];
    if (filterKey) {
      if (memberDetail) onStateChange({ tab: "requests", filters: { ...view.filters, [filterKey]: row.key } });
      else setFilter(filterKey, row.key);
    }
  };
  const chipLabel = (key: FilterKey, value: string) => {
    const dimension = FILTER_DIMENSION[key];
    return dimension ? labelFor(dimension, value) : value;
  };

  const cur = summary.data?.current;
  const prev = summary.data?.previous;
  // The sixth tile counts the entities the surface can drill into: keys on
  // the personal view, members everywhere else (a distinct count is an
  // aggregate, so the platform level shows it without naming anyone).
  const entityDim: BreakdownDimension | null = source.dimensions.includes("user")
    ? "user"
    : source.dimensions.includes("api_key")
      ? "api_key"
      : null;

  return (
    <div className={cn("space-y-4", className)} data-testid="analytics-workspace">
      {header}

      <RangeToolbar
        showGranularity={showOverview || view.tab === "reliability"}
        range={view.range}
        start={view.start}
        end={view.end}
        window={window}
        granularity={granularity}
        granularities={granularities}
        isFetching={isFetching}
        onRangeChange={(range) => {
          setBreakdownOffset(0);
          onStateChange({ range, granularity: undefined });
        }}
        onCustomWindow={(start, end) => {
          setBreakdownOffset(0);
          onStateChange({ range: "custom", start, end, granularity: undefined });
        }}
        onGranularityChange={(g) => onStateChange({ granularity: g })}
        onRefresh={refresh}
        filters={tagPicker ? <TagFilter source={source} query={query} value={view.filters.tag} onChange={(tag) => setFilter("tag", tag)} /> : undefined}
        trailing={<ExportFocusButton source={source} query={query} />}
      />
      {view.range === "custom" && window.start.includes("T") && <p className="text-xs text-muted-foreground">Exact request window (UTC): {window.start} – {window.end}</p>}

      {unlabelled.map((key) => {
        const dimension = FILTER_DIMENSION[key];
        return dimension ? (
          <FilterLabelLearner
            key={key}
            source={source}
            query={query}
            dimension={dimension}
            value={view.filters[key] as string}
            remember={remember}
          />
        ) : null;
      })}

      <FilterChips
        filters={memberDetail ? { ...view.filters, userId: undefined } : view.filters}
        labelFor={chipLabel}
        onRemove={(key) => setFilter(key, undefined)}
        onClear={() => {
          setBreakdownOffset(0);
          onStateChange({ filters: {} });
        }}
      />

      {tagBlocked ? (
        <div className="flex flex-wrap items-center gap-3 rounded-lg border border-amber-300 bg-amber-50 px-4 py-3 text-sm text-amber-900 dark:border-amber-800 dark:bg-amber-950/40 dark:text-amber-200" role="status" data-testid="analytics-tag-window">
          <p className="min-w-0 flex-[1_1_280px]">
            <span className="font-medium">The tag filter covers windows up to {MAX_RELIABILITY_DAYS} days.</span> Tags are read from each request, which is not
            summarised over longer ranges. Narrow the window, or remove the tag filter to see the whole range.
          </p>
          <Button size="sm" onClick={() => onStateChange({ range: "90d", start: undefined, end: undefined, granularity: undefined })}>
            Use last 90 days
          </Button>
          <Button size="sm" variant="outline" onClick={() => setFilter("tag", undefined)}>
            Remove tag filter
          </Button>
        </div>
      ) : (
      <Tabs className="gap-5 sm:gap-6 [&>[data-slot=tabs-content]]:mt-0" value={view.tab} onValueChange={(v) => onStateChange({ tab: v as WorkspaceTab })}>
        <TabsList aria-label="Analytics sections" className="h-auto max-w-full flex-wrap justify-start gap-1 p-1 [&_[data-slot=tabs-trigger]]:gap-1.5">
          <TabsTrigger value="overview">
            <Gauge className="size-3.5" aria-hidden /> Overview
          </TabsTrigger>
          <TabsTrigger value="costs" data-testid="tab-costs">
            <Coins className="size-3.5" aria-hidden /> Costs
          </TabsTrigger>
          {!simple && onOpenMember && !memberDetail && <TabsTrigger value="leaderboard"><Users className="size-3.5" aria-hidden /> Leaderboard</TabsTrigger>}
          {!simple && (
            <TabsTrigger value="breakdown">
              <Hash className="size-3.5" aria-hidden /> {memberDetail ? "Cost & tokens" : "Breakdown"}
            </TabsTrigger>
          )}
          {!simple && enableEfficiency && <TabsTrigger value="efficiency"><Gauge className="size-3.5" aria-hidden /> Efficiency</TabsTrigger>}
          <TabsTrigger value="reliability">
            <Activity className="size-3.5" aria-hidden /> Reliability
          </TabsTrigger>
          {source.supportsRequests && (
            <TabsTrigger value="requests">
              <List className="size-3.5" aria-hidden /> Requests
            </TabsTrigger>
          )}
          {source.supportsValue && !simple && (
            <TabsTrigger value="value" data-testid="tab-value">
              <Target className="size-3.5" aria-hidden /> {memberDetail ? "Results" : "Value"}
            </TabsTrigger>
          )}
          {!simple && source.tools && <TabsTrigger value="tools" data-testid="tab-tools"><Wrench className="size-3.5" aria-hidden /> {memberDetail ? "Clients" : "Tools"}</TabsTrigger>}
          {!simple && source.routing && <TabsTrigger value="routing" data-testid="tab-routing"><Route className="size-3.5" aria-hidden /> Auto routing</TabsTrigger>}
          {!simple && policyContent && <TabsTrigger value="policies"><Layers className="size-3.5" aria-hidden /> Budgets & policies</TabsTrigger>}
        </TabsList>

        {view.tab === "leaderboard" && onOpenMember && !memberDetail && <TabsContent value="leaderboard"><LeaderboardPanel key={panelRefresh} source={source} query={query} metric={view.metric} dimension={view.by ?? "user"} members={leaderboardMembers} onMetric={(metric) => onStateChange({ metric, sort: metric })} onDimension={(by) => onStateChange({ by })} onDrill={drill} /></TabsContent>}
        {view.tab === "efficiency" && enableEfficiency && <TabsContent value="efficiency"><EfficiencyPanel key={panelRefresh} source={source} query={query} onNavigate={onStateChange} /></TabsContent>}
        {view.tab === "policies" && policyContent && <TabsContent value="policies"><div key={panelRefresh}>{policyContent}</div></TabsContent>}

      {showOverview && <>
      {summary.error && <ErrorBanner message="Could not load usage totals." onRetry={summary.refetch} />}

      <KpiGrid>
        <KpiTile
          label="Requests"
          value={cur ? formatCompact(cur.request_count) : "—"}
          hint={!simple && cur && prev ? `${formatCompact(prev.request_count)} previous` : undefined}
          delta={!simple && cur && prev ? deltaOf(cur.request_count, prev.request_count) : undefined}
          polarity="neutral"
          spark={sparks.requests}
          sparkColor={SERIES_COLOR.requests}
          loading={summary.isLoading}
          data-testid="kpi-requests"
        />
        <KpiTile
          label="Tokens"
          value={cur ? formatCompact(cur.total_tokens) : "—"}
          hint={cur ? `${formatCompact(cur.total_prompt_tokens)} in · ${formatCompact(cur.total_completion_tokens)} out` : undefined}
          delta={!simple && cur && prev ? deltaOf(cur.total_tokens, prev.total_tokens) : undefined}
          polarity="neutral"
          spark={sparks.tokens}
          sparkColor={SERIES_COLOR.completion}
          loading={summary.isLoading}
          data-testid="kpi-tokens"
        />
        <KpiTile
          label="Usage cost"
          value={cur ? formatCurrency(cur.estimated_cost_usd) : "—"}
          hint={!simple && cur && prev ? `${formatCurrency(prev.estimated_cost_usd)} previous` : cur ? "Recorded cost · not wallet debits" : undefined}
          delta={!simple && cur && prev ? deltaOf(parseNumber(cur.estimated_cost_usd), parseNumber(prev.estimated_cost_usd)) : undefined}
          polarity="neutral"
          spark={sparks.cost}
          sparkColor={SERIES_COLOR.cost}
          loading={summary.isLoading}
          data-testid="kpi-spend"
        />
        <KpiTile
          label="Error rate"
          value={
            !relAvailable ? "—" : reliability.data ? formatPercent(reliability.data.request_count > 0 ? reliability.data.error_rate : null, 2) : "—"
          }
          hint={
            !relAvailable
              ? `≤ ${MAX_RELIABILITY_DAYS}-day windows`
              : reliability.data
                ? `${formatInt(reliability.data.error_count)} failed`
                : undefined
          }
          loading={relAvailable && reliability.isLoading}
          data-testid="kpi-error-rate"
        />
        {!simple ? (
          <KpiTile
            label="p95 latency"
            value={!relAvailable ? "—" : reliability.data ? formatDuration(reliability.data.p95_duration_ms) : "—"}
            hint={
              !relAvailable
                ? `≤ ${MAX_RELIABILITY_DAYS}-day windows`
                : reliability.data
                  ? `p50 ${formatDuration(reliability.data.p50_duration_ms)} · TTFT ${formatDuration(reliability.data.avg_ttft_ms)}`
                  : undefined
            }
            loading={relAvailable && reliability.isLoading}
            data-testid="kpi-latency"
          />
        ) : null}
        {!simple ? (
          <KpiTile
            label={entityDim === "api_key" ? "Active keys" : "Active members"}
            value={cur ? formatInt(entityDim === "api_key" ? cur.active_keys : cur.active_users) : "—"}
            hint={cur ? `${entityDim !== "api_key" && cur.active_agents ? `+ ${formatInt(cur.active_agents)} ${cur.active_agents === 1 ? "agent" : "agents"} · ` : ""}${formatInt(cur.active_models)} models · ${formatInt(cur.active_keys)} keys` : undefined}
            delta={
              cur && prev
                ? deltaOf(
                    entityDim === "api_key" ? cur.active_keys : cur.active_users,
                    entityDim === "api_key" ? prev.active_keys : prev.active_users,
                  )
                : undefined
            }
            polarity="neutral"
            loading={summary.isLoading}
            data-testid="kpi-active"
          />
        ) : null}
      </KpiGrid>
      {costToServeFn && !simple ? (
        <details className="min-w-0 rounded-lg border p-4">
          <summary className="cursor-pointer text-sm font-medium">Provider pricing details</summary>
          <div className="mt-4">
        <CostToServePanel
          data={costToServe.data}
          loading={costToServe.isLoading}
          error={Boolean(costToServe.error)}
          onRetry={costToServe.refetch}
          unavailable={!relAvailable}
          unavailableHint={`≤ ${MAX_RELIABILITY_DAYS}-day windows`}
        />
          </div>
        </details>
      ) : null}

      <Panel
        title="Activity"
        description={`${METRICS.find((m) => m.value === view.metric)?.label ?? ""} over time${view.groupBy ? `, split by ${DIMENSION_LABELS[view.groupBy].singular.toLowerCase()}` : ""}`}
        actions={
          <>
            {!simple ? (
              <Select
                value={view.groupBy ?? NONE_SPLIT}
                onValueChange={(v) => onStateChange({ groupBy: v === NONE_SPLIT ? undefined : (v as BreakdownDimension) })}
              >
                <SelectTrigger size="sm" aria-label="Split by" className="min-w-[150px]">
                  <Layers className="size-3.5 text-muted-foreground" aria-hidden />
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value={NONE_SPLIT}>No split</SelectItem>
                  {source.dimensions.map((d) => (
                    <SelectItem key={d} value={d}>
                      By {DIMENSION_LABELS[d].singular.toLowerCase()}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
            ) : null}
            <ToggleGroup
              type="single"
              variant="segmented"
              size="sm"
              value={view.metric}
              onValueChange={(v) => {
                if (v) onStateChange({ metric: v as Metric, sort: SORT_FOR_METRIC[v as Metric] });
              }}
              aria-label="Metric"
            >
              {METRICS.map((m) => (
                <ToggleGroupItem key={m.value} value={m.value}>
                  {m.label}
                </ToggleGroupItem>
              ))}
            </ToggleGroup>
          </>
        }
      >
        {series.error && !series.data ? (
          <ErrorBanner message="Could not load the activity series." onRetry={series.refetch} />
        ) : (
          <SeriesChart
            series={series.data}
            window={window}
            granularity={granularity}
            metric={view.metric}
            groupBy={series.data?.group_by ?? view.groupBy}
            labelFor={labelFor}
            loading={series.isLoading}
            className={cn(series.isStale && "opacity-70 transition-opacity")}
            onBucketSelect={memberDetail ? (start, end) => onStateChange({ range: "custom", start, end, tab: "requests" }) : undefined}
          />
        )}
      </Panel>

      </>}

        {source.tools && <TabsContent value="tools">
          {relAvailable ? <ToolPanel report={tools.data} loading={tools.isLoading} error={tools.error} onRetry={tools.refetch} />
            : <EmptyState title={`Choose a window of ${MAX_RELIABILITY_DAYS} days or fewer`} description="Tool insights use retained inference records and client activity." />}
        </TabsContent>}

        {source.routing && <TabsContent value="routing">
          {relAvailable ? (
            <RoutingPanel
              report={routing.data}
              loading={routing.isLoading}
              error={routing.error}
              onRetry={routing.refetch}
              window={window}
              onOpenRequests={source.supportsRequests ? (route) => onStateChange({ tab: "requests", route: { routed: true, ...route } }) : undefined}
            />
          ) : (
            <EmptyState title={`Choose a window of ${MAX_RELIABILITY_DAYS} days or fewer`} description="The routing report reads each auto-routed request." />
          )}
        </TabsContent>}

        <TabsContent value="costs">
          <CostsPanel
            summary={summary.data}
            reliability={reliability.data}
            reliabilityAvailable={relAvailable}
            depth={depth}
            loading={summary.isLoading}
          />
        </TabsContent>

        <TabsContent value="overview">
          <div className="grid gap-4 lg:grid-cols-2 xl:grid-cols-3">
            {source.dimensions.map((dimension) => (
              <OverviewCard
                key={dimension}
                source={source}
                query={query}
                dimension={dimension}
                metric={view.metric}
                whole={whole}
                labelFor={labelFor}
                remember={remember}
                onDrill={drill}
                onViewAll={() => {
                  setBreakdownOffset(0);
                  onStateChange({ tab: "breakdown", by: dimension });
                }}
              />
            ))}
          </div>
        </TabsContent>

        <TabsContent value="breakdown">
          <Panel
            title={`By ${DIMENSION_LABELS[activeBy].singular.toLowerCase()}`}
            description={
              activeBy === "tag" && view.filters.tag
                ? `The tags on requests ${view.filters.tag === "none" ? "without a tag" : `tagged ${view.filters.tag}`}, ranked by ${sort === "cost" ? "usage cost" : sort}. A request with several tags counts under each. Select a row to filter to that tag instead.`
                : `Every ${DIMENSION_LABELS[activeBy].singular.toLowerCase()} in the window, ranked by ${sort === "cost" ? "usage cost" : sort}.${DIMENSION_FILTER[activeBy] ? " Select a row to filter this workspace." : ""}`
            }
            actions={
              <ToggleGroup
                type="single"
                variant="segmented"
                size="sm"
                value={activeBy}
                onValueChange={(v) => {
                  if (v) {
                    setBreakdownOffset(0);
                    onStateChange({ by: v as BreakdownDimension });
                  }
                }}
                className="max-w-full flex-wrap justify-start"
                aria-label="Breakdown dimension"
              >
                {source.dimensions.map((d) => (
                  <ToggleGroupItem key={d} value={d}>
                    {DIMENSION_LABELS[d].plural}
                  </ToggleGroupItem>
                ))}
              </ToggleGroup>
            }
          >
            <div className="grid grid-cols-[minmax(0,1fr)] gap-6 xl:grid-cols-[minmax(0,1fr)_260px]">
              <BreakdownTable
                dimension={activeBy}
                page={breakdown.data}
                metric={view.metric}
                whole={whole}
                sort={sort}
                onSortChange={(s) => {
                  setBreakdownOffset(0);
                  onStateChange({ sort: s });
                }}
                labelFor={labelFor}
                onDrill={drill}
                onPage={setBreakdownOffset}
                loading={breakdown.isLoading}
                error={breakdown.error}
                onRetry={breakdown.refetch}
                className={cn(breakdown.isStale && "opacity-70 transition-opacity")}
              />
              <div className="hidden xl:block">
                <BreakdownDonut
                  page={breakdown.data}
                  metric={view.metric}
                  dimension={activeBy}
                  labelFor={labelFor}
                  whole={whole}
                  onSliceClick={(key) => {
                    const row = breakdown.data?.rows.find((r) => r.key === key);
                    if (row) drill(activeBy, row);
                  }}
                />
                <p className="mt-2 text-center text-[11px] text-muted-foreground">
                  Share of {view.metric === "cost" ? "usage cost" : view.metric} on this page
                </p>
              </div>
            </div>
          </Panel>
        </TabsContent>

        {source.supportsValue && (
          <TabsContent value="value">
            <ValuePanel
              report={value.data}
              loading={value.isLoading}
              error={value.error}
              onRetry={value.refetch}
              docsHref={source.valueDocsHref}
              onInspectExecution={onInspectExecution}
            />
          </TabsContent>
        )}

        <TabsContent value="reliability">
          {relAvailable ? (
            <ReliabilityPanel
              reliability={reliability.data}
              series={reliabilitySeries.data}
              window={window}
              granularity={granularity}
              loading={reliability.isLoading}
              seriesLoading={reliabilitySeries.isLoading}
              error={reliability.error}
              onRetry={() => {
                reliability.refetch();
                reliabilitySeries.refetch();
              }}
            />
          ) : (
            <Panel title="Reliability">
              <EmptyState
                title={`Choose a window of ${MAX_RELIABILITY_DAYS} days or fewer`}
                description="Outcome and latency figures are read per request, so they cover a shorter window than the spend and token totals, which are available for the full range."
              />
            </Panel>
          )}
        </TabsContent>

        {source.supportsRequests && (
          <TabsContent value="requests">
            <Panel
              title="Requests"
              description="Recorded generations in this window, newest first. Expand a row for its result and settlement evidence. A generation is not a complete workflow."
              actions={
                <ToggleGroup
                  type="single"
                  variant="segmented"
                  size="sm"
                  value={view.outcome}
                  onValueChange={(v) => {
                    if (v) onStateChange({ outcome: v as OutcomeFilter });
                  }}
                  aria-label="Outcome"
                >
                  {OUTCOMES.map((o) => (
                    <ToggleGroupItem key={o.value} value={o.value}>
                      {o.label}
                    </ToggleGroupItem>
                  ))}
                </ToggleGroup>
              }
            >
              {view.route && (
                <div className="mb-3 flex flex-wrap items-center gap-2" data-testid="requests-route-filter">
                  <span className="inline-flex items-center gap-1.5 rounded-full border border-border bg-muted/50 py-0.5 pl-2.5 pr-1 text-xs">
                    <Route className="size-3" aria-hidden />
                    Auto-routed
                    {view.route.tier && <> · tier <span className="font-medium">{view.route.tier}</span></>}
                    {view.route.reason && <> · {routeReasonLabel(view.route.reason)}</>}
                    <button
                      type="button"
                      className="rounded-full p-0.5 hover:bg-muted focus-visible:outline focus-visible:outline-2 focus-visible:outline-foreground"
                      onClick={() => onStateChange({ route: undefined })}
                      aria-label="Show every request"
                    >
                      <X className="size-3" aria-hidden />
                    </button>
                  </span>
                </div>
              )}
              {requestTools}
              <RequestsTable
                feed={feed}
                renderEvidence={renderRequestEvidence}
                keyLabel={(id) => source.labelFor?.("api_key", id)}
                showOrganization={showOrganizationColumn}
              />
            </Panel>
          </TabsContent>
        )}
      </Tabs>
      )}
    </div>
  );
}

function OverviewCard({
  source,
  query,
  dimension,
  metric,
  whole,
  labelFor,
  remember,
  onDrill,
  onViewAll,
}: {
  source: AnalyticsSource;
  query: AnalyticsQuery;
  dimension: BreakdownDimension;
  metric: Metric;
  whole?: BreakdownWhole;
  labelFor: (dimension: BreakdownDimension, key: string) => string;
  remember: (dimension: BreakdownDimension, rows: BreakdownRow[]) => void;
  onDrill: (dimension: BreakdownDimension, row: BreakdownRow) => void;
  onViewAll: () => void;
}) {
  const sort = SORT_FOR_METRIC[metric];
  const page = useAnalyticsQuery(
    queryKey(source.key, "overview", query, dimension, sort, OVERVIEW_TOP),
    async (signal) => {
      const p = await source.breakdown(query, dimension, { sort, limit: OVERVIEW_TOP, offset: 0 }, signal);
      remember(dimension, p.rows);
      return p;
    },
  );
  const labels = DIMENSION_LABELS[dimension];
  const Icon = dimension === "user" ? Users : dimension === "api_key" ? KeyRound : Layers;
  const total = page.data?.total ?? 0;
  return (
    <Panel
      title={
        <span className="inline-flex items-center gap-1.5">
          <Icon className="size-3.5 text-muted-foreground" aria-hidden />
          Top {labels.plural.toLowerCase()}
        </span>
      }
      description={total > 0 ? `${formatInt(total)} ${total === 1 ? labels.singular.toLowerCase() : labels.plural.toLowerCase()} in the window` : undefined}
      actions={
        <button type="button" aria-label={`View all ${labels.plural.toLowerCase()}`} onClick={onViewAll} className="text-xs font-medium text-primary hover:underline">
          View all
        </button>
      }
      bodyClassName="p-2"
    >
      <BreakdownTable
        dimension={dimension}
        page={page.data}
        metric={metric}
        whole={whole}
        sort={sort}
        labelFor={labelFor}
        onDrill={onDrill}
        loading={page.isLoading}
        error={page.error}
        onRetry={page.refetch}
        compact
        className={cn(page.isStale && "opacity-70 transition-opacity")}
      />
    </Panel>
  );
}
