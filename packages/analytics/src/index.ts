export * from "./types";
export {
  createHttpAnalyticsSource,
  analyticsParams,
  narrowFilters,
  type FetchJson,
  type HttpAnalyticsSourceOptions,
} from "./source";
export {
  DEFAULT_VIEW_STATE,
  DIMENSION_FILTER,
  DIMENSION_LABELS,
  FILTER_LABELS,
  FILTER_PARAM,
  conformViewState,
  parseViewState,
  serializeViewState,
} from "./lib/state";
export {
  RANGE_PRESETS,
  GRANULARITY_LABELS,
  MAX_CUSTOM_DAYS,
  MAX_RELIABILITY_DAYS,
  reliabilityAvailable,
  customWindow,
  defaultGranularity,
  describeWindow,
  effectiveGranularity,
  fillSeries,
  granularitiesFor,
  resolveWindow,
  windowForPreset,
} from "./lib/ranges";
export {
  computeDelta,
  formatCompact,
  formatCount,
  formatCurrency,
  formatCurrencyCompact,
  formatDelta,
  formatDuration,
  formatInt,
  formatPercent,
  formatRelative,
  parseNumber,
  shortId,
  shortModelName,
} from "./lib/format";
export {
  invalidateAnalytics,
  queryKey,
  useAnalyticsQuery,
  type QueryResult,
} from "./lib/query";
export { GROUP_COLORS, SERIES_COLOR } from "./lib/colors";
export {
  AnalyticsWorkspace,
  type AnalyticsWorkspaceProps,
} from "./components/workspace";
export { agentIdentityLabel } from "./lib/format";
export { AgentBadge, isAgentRow } from "./components/principal-badge";
export { KpiTile, KpiGrid, deltaOf } from "./components/kpi-tiles";
export { SeriesChart } from "./components/series-chart";
export { BreakdownTable, BreakdownDonut } from "./components/breakdown-panel";
export { ReliabilityPanel } from "./components/reliability-panel";
export { ValuePanel, kindLabel, KIND_LABELS } from "./components/value-panel";
export { CostToServePanel } from "./components/cost-to-serve-panel";
export { RoutingPanel, type RoutingPanelProps } from "./components/routing-panel";
export {
  ROUTE_PICKED_BY_LABEL,
  ROUTE_REASON_LABEL,
  ROUTE_REASON_SHORT,
  ROUTE_REJECTION_LABEL,
  routePickedByLabel,
  routeReasonLabel,
  routeReasonShort,
  routeRejectionLabel,
  taskLabel,
} from "./lib/routing";
export { CostsPanel } from "./components/costs-panel";
export {
  ExportFocusButton,
  focusFilename,
} from "./components/export-focus-button";
export { RequestsTable, useRequestsFeed } from "./components/requests-table";
export { RangeToolbar } from "./components/toolbar";
export { FilterChips } from "./components/filter-chips";
export { Panel, EmptyState, ErrorBanner } from "./components/states";

export {
  WorkloadComparisonPanel,
  type WorkloadComparison,
  type Experiment,
} from "./components/workload-comparison";

// Insights: coding-tool sessions reconstructed from nonbilling client telemetry.
export * from "./insights/types";
export {
  createHttpInsightsSource,
  localTZOffset,
  insightsFilterKeys,
  INSIGHTS_FILTER_KEYS,
  type HttpInsightsSourceOptions,
} from "./insights/source";
export {
  DayCalendar,
  HeatLegend,
  HourWeekdayHeatmap,
  MemberHourHeatmap,
  heatStep,
} from "./insights/heatmap";
export {
  LINK_QUALITY_LABELS,
  LivePill,
  SessionsTable,
  SourceBadge,
  attributionTitle,
  clientLabel,
  costTag,
  linkQualityExplanation,
  linkQualityOf,
  meteredCost,
  meteredTokens,
  sessionDisplayName,
  shortModel,
  type SessionsTableProps,
} from "./insights/sessions-table";
export { SessionTimeline, collapseBuckets } from "./insights/session-timeline";
export {
  LIVE_REFRESH_MS,
  LiveNowStrip,
  InsightsWorkspace,
  useDigest,
  useInsightsData,
  type InsightsDepth,
  type InsightsViewState,
  type InsightsWorkspaceProps,
} from "./insights/insights-workspace";
export { InsightsMemberWorkspace, type InsightsMemberWorkspaceProps } from "./insights/member-workspace";
export { PeopleTable, PeopleSortControl, PeopleTabs, SilentMembersGrid, memberDisplayName, type PeopleTab, type PeopleTableProps, type SilentMember } from "./insights/people-table";
export { InsightsFilterBar, matchesPerson, modelOptionLabel, type InsightsFilterBarProps, type InsightsFilterOption } from "./insights/filter-bar";
export { DigestPanel, SummaryStateNote, ThemeChips, summaryStateOf } from "./insights/digest-panel";
export { SessionDetail } from "./insights/session-detail";
export { SessionSheet } from "./insights/session-sheet";
export { TrendChart } from "./insights/trend-chart";
export { BarList, Histogram, HourOfDayBars, type BarRow } from "./insights/bars";
export { Sparkline } from "./insights/sparkline";
export { ByMemberPanel, ByTeamPanel, ModelsToolsPanel, SessionShapePanel } from "./insights/insights-panels";
export { cacheHitRate, formatActive, formatLines, formatShare, hourProfile, hourShare } from "./insights/format";
export { rethrowSummaryState } from "./insights/source";
