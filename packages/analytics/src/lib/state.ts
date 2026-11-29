import type {
  AnalyticsFilters,
  AnalyticsSource,
  AnalyticsViewState,
  BreakdownDimension,
  BreakdownSort,
  FilterKey,
  Granularity,
  Metric,
  OutcomeFilter,
  RangePreset,
  RouteFilter,
  WorkspaceTab,
} from "../types";
import { ROUTE_REASON_LABEL } from "./routing";

// View state lives in the URL so a view is a link: a filtered, drilled-in
// picture can be pasted to a colleague and opens the same way. These helpers
// parse a search-params record tolerantly (garbage falls back to defaults)
// and serialise back omitting defaults, so the common URL stays short.

// Cost is the default lens: what an administrator asks first is "what did
// this spend", so charts, breakdowns and leaderboards open on usage cost and
// rank by it. Requests and tokens stay one click away.
export const DEFAULT_VIEW_STATE: AnalyticsViewState = {
  range: "7d",
  metric: "cost",
  tab: "overview",
  sort: "cost",
  outcome: "all",
  filters: {},
};

const RANGES: RangePreset[] = ["today", "week", "24h", "7d", "30d", "90d", "custom"];
const GRANULARITIES: Granularity[] = ["5min", "hour", "day"];
const METRICS: Metric[] = ["requests", "tokens", "cost"];
const TABS: WorkspaceTab[] = ["overview", "costs", "breakdown", "reliability", "requests", "value", "tools", "routing", "leaderboard", "efficiency", "policies"];
const DIMENSIONS: BreakdownDimension[] = ["workload_class", "model", "provider", "api_key", "user", "team", "organization", "agent", "tag"];
const SORTS: BreakdownSort[] = ["tokens", "cost", "requests"];
const OUTCOMES: OutcomeFilter[] = ["all", "success", "error"];

/** URL parameter names for filters (short, stable, human-readable). */
export const FILTER_PARAM: Record<FilterKey, string> = {
  model: "model",
  provider: "provider",
  apiKeyId: "key",
  userId: "member",
  teamId: "team",
  organizationId: "org",
  agentId: "agent",
  client: "client",
  tag: "tag",
};

function str(v: unknown): string | undefined {
  if (typeof v === "string") return v.trim() || undefined;
  if (typeof v === "number") return String(v);
  return undefined;
}

function oneOf<T extends string>(v: unknown, allowed: T[], fallback: T): T {
  const s = str(v);
  return s && (allowed as string[]).includes(s) ? (s as T) : fallback;
}

/** Tier names are the administrator's: any short label; reasons are the router's vocabulary. */
// The router's reasons, from the one vocabulary the labels are written for.
const ROUTE_REASONS = Object.keys(ROUTE_REASON_LABEL);

function parseRoute(search: Record<string, unknown>): RouteFilter | undefined {
  const tier = str(search.rtier);
  const reason = str(search.rreason);
  const route: RouteFilter = {};
  if (str(search.auto) === "1") route.routed = true;
  if (tier && tier.length <= 32) route.tier = tier;
  if (reason && ROUTE_REASONS.includes(reason)) route.reason = reason;
  return route.routed || route.tier || route.reason ? route : undefined;
}

/** Parses a search record (TanStack Router, URLSearchParams entries, …) into view state. */
export function parseViewState(search: Record<string, unknown>): AnalyticsViewState {
  const filters: AnalyticsFilters = {};
  for (const key of Object.keys(FILTER_PARAM) as FilterKey[]) {
    const v = str(search[FILTER_PARAM[key]]);
    if (v) filters[key] = v;
  }
  const granularity = str(search.granularity);
  const groupBy = str(search.split);
  const by = str(search.by);
  return {
    range: oneOf(search.range, RANGES, DEFAULT_VIEW_STATE.range),
    start: str(search.start),
    end: str(search.end),
    granularity: granularity && GRANULARITIES.includes(granularity as Granularity) ? (granularity as Granularity) : undefined,
    metric: oneOf(search.metric, METRICS, DEFAULT_VIEW_STATE.metric),
    groupBy: groupBy && DIMENSIONS.includes(groupBy as BreakdownDimension) ? (groupBy as BreakdownDimension) : undefined,
    tab: oneOf(search.tab, TABS, DEFAULT_VIEW_STATE.tab),
    by: by && DIMENSIONS.includes(by as BreakdownDimension) ? (by as BreakdownDimension) : undefined,
    sort: oneOf(search.sort, SORTS, DEFAULT_VIEW_STATE.sort),
    outcome: oneOf(search.outcome, OUTCOMES, DEFAULT_VIEW_STATE.outcome),
    filters,
    route: parseRoute(search),
  };
}

/** Serialises view state to search params, omitting defaults and empties. */
export function serializeViewState(state: AnalyticsViewState): Record<string, string> {
  const out: Record<string, string> = {};
  if (state.range !== DEFAULT_VIEW_STATE.range) out.range = state.range;
  if (state.range === "custom") {
    if (state.start) out.start = state.start;
    if (state.end) out.end = state.end;
  }
  if (state.granularity) out.granularity = state.granularity;
  if (state.metric !== DEFAULT_VIEW_STATE.metric) out.metric = state.metric;
  if (state.groupBy) out.split = state.groupBy;
  if (state.tab !== DEFAULT_VIEW_STATE.tab) out.tab = state.tab;
  if (state.by) out.by = state.by;
  if (state.sort !== DEFAULT_VIEW_STATE.sort) out.sort = state.sort;
  if (state.outcome !== DEFAULT_VIEW_STATE.outcome) out.outcome = state.outcome;
  if (state.route?.routed) out.auto = "1";
  if (state.route?.tier) out.rtier = state.route.tier;
  if (state.route?.reason) out.rreason = state.route.reason;
  for (const key of Object.keys(FILTER_PARAM) as FilterKey[]) {
    const v = state.filters[key];
    if (v) out[FILTER_PARAM[key]] = v;
  }
  return out;
}

/**
 * Makes a state valid for a source: drops filters and dimensions the surface
 * does not honour, and the requests tab when it has none. Switching from an
 * org view to the personal one must not carry a team filter along.
 */
export function conformViewState(state: AnalyticsViewState, source: AnalyticsSource): AnalyticsViewState {
  const filters: AnalyticsFilters = {};
  for (const key of source.filterKeys) {
    const v = state.filters[key];
    if (v) filters[key] = v;
  }
  const by = state.by && source.dimensions.includes(state.by) ? state.by : undefined;
  const groupBy = state.groupBy && source.dimensions.includes(state.groupBy) ? state.groupBy : undefined;
  const tab =
    (state.tab === "requests" && !source.supportsRequests) ||
    (state.tab === "value" && !source.supportsValue) ||
    (state.tab === "tools" && !source.tools) ||
    (state.tab === "routing" && !source.routing)
      ? "overview"
      : state.tab;
  // The routing narrowing belongs to the request listing; a surface without
  // one has nothing to narrow.
  const route = source.supportsRequests ? state.route : undefined;
  return { ...state, filters, by, groupBy, tab, route };
}

/** Human labels for the dimension vocabulary. */
export const DIMENSION_LABELS: Record<BreakdownDimension, { singular: string; plural: string }> = {
  model: { singular: "Model", plural: "Models" },
  provider: { singular: "Provider", plural: "Providers" },
  api_key: { singular: "API key", plural: "API keys" },
  user: { singular: "Member", plural: "Members" },
  team: { singular: "Team", plural: "Teams" },
  organization: { singular: "Organization", plural: "Organizations" },
  workload_class: { singular: "Workload class", plural: "Workload classes" },
  agent: { singular: "Agent", plural: "Agents" },
  tag: { singular: "Tag", plural: "Tags" },
};

/** The filter a dimension's row drills into. */
// A dimension without a filter key (workload class lives only on the fact
// table, and the rollup-backed totals cannot be narrowed by it) is shown in
// breakdowns and splits but is not clickable into a filter.
export const DIMENSION_FILTER: Partial<Record<BreakdownDimension, FilterKey>> = {
  model: "model",
  provider: "provider",
  api_key: "apiKeyId",
  user: "userId",
  team: "teamId",
  organization: "organizationId",
  // Agent identities are stable keys, so a row drills into the agent filter
  // (the server answers it from the fact table within the reliability window).
  agent: "agentId",
  // Tags are the caller's own labels, so a row filters to one (fact table,
  // like the agent filter). "none" filters to untagged traffic.
  tag: "tag",
};

export const FILTER_LABELS: Record<FilterKey, string> = {
  model: "Model",
  provider: "Provider",
  apiKeyId: "API key",
  userId: "Member",
  teamId: "Team",
  organizationId: "Organization",
  agentId: "Agent",
  client: "Client",
  tag: "Tag",
};
