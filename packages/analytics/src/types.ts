// Wire types for the usage analytics API (core: handlers/usage/handler_analytics.go)
// and the kit's own vocabulary. Field names mirror the JSON exactly; money
// arrives as a decimal string and is parsed at the edge (see lib/format).

export type Granularity = "5min" | "hour" | "day";
/**
 * "today" is the current UTC calendar day; "week" is the current UTC week from
 * Monday through today. Both are explicit calendar windows (not rolling), so
 * "This week" on a Tuesday is two days, and a comparison period of equal
 * length is a partial window — the UI says so.
 */
export type RangePreset = "today" | "week" | "24h" | "7d" | "30d" | "90d" | "custom";
export type Metric = "requests" | "tokens" | "cost";
export type BreakdownDimension =
  | "model"
  | "provider"
  | "api_key"
  | "user"
  | "team"
  | "organization"
  | "workload_class"
  // The API key's manual agent classification as recorded at request time.
  // Row keys are stable agent identities
  // (claude_code | codex | opencode | custom:<hex>) or "none"; labels come
  // from auth's assignment projection, never from the usage fact.
  | "agent"
  // Caller X-Tokamak-Tag labels. A request with two
  // tags counts under both, so tag rows do not sum to the total; "none" is
  // untagged traffic.
  | "tag";
export type BreakdownSort = "tokens" | "cost" | "requests";
export type OutcomeFilter = "all" | "success" | "error";
export type WorkspaceTab = "overview" | "costs" | "breakdown" | "reliability" | "requests" | "value" | "tools" | "routing" | "leaderboard" | "efficiency" | "policies";

/** Filters a query may carry; which ones a surface honours is per source. */
export interface AnalyticsFilters {
  model?: string;
  provider?: string;
  apiKeyId?: string;
  userId?: string;
  teamId?: string;
  organizationId?: string;
  /** Stable agent identity, or "none" for usage recorded without an assignment. */
  agentId?: string;
  /** Coding-tool client name as the telemetry records it (Insights only): "claude-code", "codex-cli", … */
  client?: string;
  /**
   * One caller X-Tokamak-Tag label, or "none" for
   * untagged traffic. Request tags only: a data capture default tag is never
   * on the usage record. Answered from the fact table, so windows ≤ 92 days.
   */
  tag?: string;
}
export type FilterKey = keyof AnalyticsFilters;

/** A closed window; either bound is `YYYY-MM-DD` or RFC 3339, as the API accepts. */
export interface DateWindow {
  start: string;
  end: string;
}

export interface AnalyticsQuery {
  window: DateWindow;
  filters: AnalyticsFilters;
}

// ── Responses ────────────────────────────────────────────────────────────

export interface Period {
  start_date: string;
  end_date: string;
}

export interface Totals {
  request_count: number;
  total_prompt_tokens: number;
  total_completion_tokens: number;
  total_tokens: number;
  estimated_cost_usd: string | number;
  /** People with usage in the window; an organization's agents are counted in active_agents. */
  active_users: number;
  /** Agents (service accounts) with usage; absent from an older server. */
  active_agents?: number;
  active_keys: number;
  active_models: number;
}

export interface Summary {
  period: Period;
  previous_period: Period;
  current: Totals;
  previous: Totals;
}

export interface SeriesPoint {
  bucket_time: string;
  total_prompt_tokens: number;
  total_completion_tokens: number;
  total_tokens: number;
  request_count: number;
  estimated_cost_usd: string | number;
}

export interface GroupedSeriesPoint extends SeriesPoint {
  key: string;
}

export interface Series {
  granularity: Granularity;
  group_by?: BreakdownDimension;
  points: SeriesPoint[];
  groups?: GroupedSeriesPoint[];
}

export interface BreakdownRow {
  key: string;
  label: string;
  request_count: number;
  total_prompt_tokens: number;
  total_completion_tokens: number;
  total_tokens: number;
  estimated_cost_usd: string | number;
  last_active_at: string;
  /** "agent" on a member row whose principal is one of the organization's agents; absent for people. */
  principal_kind?: PrincipalKind;
}

/** What kind of principal a member row is: only agents are marked. */
export type PrincipalKind = "agent";

export interface BreakdownPage {
  dimension: BreakdownDimension;
  rows: BreakdownRow[];
  total: number;
  limit: number;
  offset: number;
}

export interface ErrorClassCount {
  error_class: string;
  count: number;
}

export interface Reliability {
  request_count: number;
  error_count: number;
  error_rate: number;
  stream_count: number;
  cache_read_tokens: number;
  cache_creation_tokens: number;
  avg_duration_ms: number | null;
  p50_duration_ms: number | null;
  p95_duration_ms: number | null;
  p99_duration_ms: number | null;
  avg_ttft_ms: number | null;
  p95_ttft_ms: number | null;
  errors: ErrorClassCount[];
}

export interface ReliabilityPoint {
  bucket_time: string;
  request_count: number;
  error_count: number;
  avg_duration_ms: number | null;
  p95_duration_ms: number | null;
  avg_ttft_ms: number | null;
}

export interface ReliabilitySeries {
  granularity: Granularity;
  points: ReliabilityPoint[];
}

/** One raw generation (a token_usage row minus internal bookkeeping). */
export interface Generation {
  id: number;
  request_id?: string | null;
  execution_id?: string | null;
  billing_status?: string;
  model: string;
  provider: string;
  routing_target?: string;
  prompt_tokens: number;
  completion_tokens: number;
  cache_read_tokens: number;
  cache_creation_tokens: number;
  total_tokens: number;
  estimated_cost_usd: string | number;
  stream: boolean;
  source: string;
  status?: number;
  upstream_status?: number;
  error_class?: string;
  usage_reported?: boolean | null;
  finish_reason?: string;
  duration_ms?: number;
  time_to_first_token_ms?: number;
  api_key_id?: string;
  organization_id?: number;
  /** The key's agent classification as admitted for this request (may differ from the key's current one). */
  agent_type?: string;
  agent_id?: string;
  agent_revision?: number;
  /** The request's own X-Tokamak-Tag labels, sorted; absent when untagged. */
  tags?: string[];
  /** Present when the request named the `tokamak/auto` virtual model: `model` is then the model the router chose. */
  model_route?: ModelRouteSummary;
  created_at: string;
}

/** Why `tokamak/auto` sent a request to the model it did (routing_decision.model_route). */
export interface ModelRouteSummary {
  requested: string;
  tier: string;
  classified_tier?: string;
  reason:
    | "classified"
    | "low_confidence_escalated"
    | "classifier_failed"
    | "no_request_text"
    | "classifier_skipped"
    | "continuation"
    | "correction_escalated"
    | string;
  confidence?: number;
  cached?: boolean;
  /** The always-strongest-tier alternative and the same tokens priced at it. */
  baseline_model?: string;
  baseline_cost_usd?: string;
  /** The kind of work the classifier named, and why a model other than the tier's first served. */
  task?: string;
  picked_by?: "strength" | "native_api" | string;
  /** The request corrected the previous turn's answer, which `previous_model` gave. */
  correction?: boolean;
  previous_model?: string;
  previous_tier?: string;
  /** Kept on the previous turn's model for its prompt cache. */
  sticky?: boolean;
}

export interface GenerationPage {
  data: Generation[];
  next_cursor?: string;
}

// ── Source ───────────────────────────────────────────────────────────────

export interface BreakdownOptions {
  sort?: BreakdownSort;
  limit?: number;
  offset?: number;
}

export interface RequestsOptions {
  status?: Exclude<OutcomeFilter, "all">;
  limit?: number;
  cursor?: string;
  /** Narrow to auto-routed requests by their routing record. */
  route?: RouteFilter;
}

/** Narrows the request listing to `tokamak/auto` requests; tier or reason implies routed. */
export interface RouteFilter {
  routed?: boolean;
  tier?: string;
  reason?: string;
}

/**
 * One scope level, as the workspace sees it: where its analytics API lives
 * and what that surface honours. The kit never decides authorisation — the
 * server does — but it will not offer a control the surface would refuse.
 */
/** Cost to serve beside the price charged, over a scope and window (fact table). */
export interface CostToServeRow {
  model: string;
  provider: string;
  request_count: number;
  priced_requests: number;
  estimated_cost_usd: string | number;
  provider_cost_usd: string | number;
  margin_usd: string | number;
  margin_pct: number | null;
}

export interface CostToServe {
  usage_estimate_usd?: string;
  committed_charge_usd?: string;
  not_billed_usd?: string;
  unknown_basis_usd?: string;
  provider_estimate_usd?: string;

  request_count: number;
  priced_requests: number;
  /** priced_requests / request_count, 0..1. */
  coverage: number;
  estimated_cost_usd: string | number;
  priced_estimated_cost_usd: string | number;
  provider_cost_usd: string | number;
  margin_usd: string | number;
  margin_pct: number | null;
  by_model: CostToServeRow[];
  model_count?: number;
  remainder?: CostToServeRow;
}

export interface AnalyticsSource {
  /** Stable cache namespace, e.g. "me", "org:12", "team:3", "platform". */
  key: string;
  title: string;
  description?: string;
  dimensions: BreakdownDimension[];
  filterKeys: FilterKey[];
  supportsRequests: boolean;
  /** Whether the surface serves the value view (spend against reported outcomes). */
  supportsValue: boolean;
  /** Where the Value tab's "how do I report an outcome" link points. */
  valueDocsHref?: string;
  summary(query: AnalyticsQuery, signal?: AbortSignal): Promise<Summary>;
  series(
    query: AnalyticsQuery,
    granularity: Granularity,
    groupBy?: BreakdownDimension,
    top?: number,
    signal?: AbortSignal,
  ): Promise<Series>;
  breakdown(
    query: AnalyticsQuery,
    by: BreakdownDimension,
    options?: BreakdownOptions,
    signal?: AbortSignal,
  ): Promise<BreakdownPage>;
  reliability(query: AnalyticsQuery, signal?: AbortSignal): Promise<Reliability>;
  /** The value view: the window's spend read against the outcomes reported in this scope. */
  value?(query: AnalyticsQuery, signal?: AbortSignal): Promise<ValueReport>;
  tools?(query: AnalyticsQuery, signal?: AbortSignal): Promise<ToolReport>;
  /** The `tokamak/auto` routing quality report for the scope and window. */
  routing?(query: AnalyticsQuery, granularity?: RoutingGranularity, signal?: AbortSignal): Promise<RoutingReport>;
  /**
   * Present only on surfaces whose caller has administrative standing: the
   * platform pays its providers, so what it paid is not a member's figure.
   */
  costToServe?(query: AnalyticsQuery, signal?: AbortSignal): Promise<CostToServe>;
  /**
   * The surface's usage for the window as a FOCUS 1.2 dataset (FinOps Open Cost
   * and Usage Specification), for download. Present when the app supplied an
   * authenticated blob fetcher.
   */
  exportFocus?(query: AnalyticsQuery, format: "csv" | "json", signal?: AbortSignal): Promise<Blob>;
  reliabilitySeries(
    query: AnalyticsQuery,
    granularity: Granularity,
    signal?: AbortSignal,
  ): Promise<ReliabilitySeries>;
  requests?(
    query: AnalyticsQuery,
    options?: RequestsOptions,
    signal?: AbortSignal,
  ): Promise<GenerationPage>;
  /**
   * Resolves a display name for a breakdown key the server could not label
   * (API keys are auth's, so core returns them unnamed). Undefined falls back
   * to the key itself.
   */
  labelFor?(dimension: BreakdownDimension, key: string): string | undefined;
}

// ── View state ───────────────────────────────────────────────────────────

/** Everything the workspace needs to render one view; the app keeps it in the URL. */
export interface AnalyticsViewState {
  range: RangePreset;
  /** Custom window bounds (YYYY-MM-DD), used when range is "custom". */
  start?: string;
  end?: string;
  granularity?: Granularity;
  metric: Metric;
  groupBy?: BreakdownDimension;
  tab: WorkspaceTab;
  by?: BreakdownDimension;
  sort: BreakdownSort;
  outcome: OutcomeFilter;
  filters: AnalyticsFilters;
  /** The requests tab's auto-routing narrowing (not a filter chip: the aggregates cannot honour it). */
  route?: RouteFilter;
}

// --- Value: spend against reported outcomes -------------------------------------------

/** One reported business outcome and the spend attributed to it. */
export interface ValueOutcome {
  id: number;
  organization_id: number;
  team_id?: number;
  user_id?: number;
  api_key_id?: string;
  kind: string;
  source: string;
  external_id?: string;
  repo?: string;
  ref?: string;
  title?: string;
  url?: string;
  workload_class?: string;
  metrics: Record<string, number>;
  execution_ids?: string[];
  window_start?: string;
  window_end?: string;
  attribution: "none" | "executions" | "window";
  attributed_cost_usd: string | number;
  attributed_tokens: number;
  attributed_requests: number;
  occurred_at: string;
  created_at: string;
}

/** One row of the value view's by-kind / by-workload-class tables. */
export interface ValueGroupRow {
  key: string;
  count: number;
  attributed_cost_usd: string | number;
  attributed_tokens: number;
  lines_changed: number;
  cost_per_outcome: string | number | null;
  cost_per_kloc: string | number | null;
}

export interface ValueTotals {
  count: number;
  attributed: number;
  attributed_cost_usd: string | number;
  attributed_tokens: number;
  attributed_requests: number;
  /** Attributed cost ÷ the window's spend; null when there was no spend. */
  attributed_share: string | number | null;
  /** The window's whole spend ÷ outcomes; null when there were none. */
  spend_per_outcome: string | number | null;
  lines_changed: number;
  spend_per_kloc: string | number | null;
}

/** GET {surface}/analytics/value. */
export interface ValueReport {
  period: Period;
  previous_period: Period;
  spend: Summary["current"];
  previous_spend: Summary["current"];
  outcomes: ValueTotals;
  previous_outcomes: ValueTotals;
  by_kind: ValueGroupRow[];
  by_workload_class: ValueGroupRow[];
  metrics: Record<string, number>;
  recent: ValueOutcome[];
}

/** Routed inference and client-reported activity are intentionally separate. */
export interface ToolRow {
  client: string;
  requests: number;
  active_owners: number;
  active_keys: number;
  tokens: number;
  usage_cost_usd: string;
  settled_usage_cost_usd: string;
  known_status: number;
  failed: number;
  throttled: number;
  known_usage: number;
  mean_latency_ms: number | null;
  p95_latency_ms: number | null;
  request_share: number | null;
  owner_adoption: number | null;
  token_share: number | null;
  cost_share: number | null;
  error_rate: number | null;
  requests_per_minute: number;
  cost_per_request: string | null;
}
export interface ToolActivity {
  client: string;
  logs: number;
  metric_samples: number;
  spans: number;
  reported_tool_executions: number;
  failed_tool_executions: number;
}
export interface ToolReport {
  period: Period;
  totals: ToolRow;
  tools: ToolRow[];
  activity: ToolActivity[];
  attribution_coverage: number | null;
  telemetry_available: boolean;
  warnings: string[];
}

// --- Auto routing: the tokamak/auto routing quality report ------------------------------

export type RoutingGranularity = "hour" | "day";

/** Figures every group of auto-routed requests carries (core routinginsights.Metrics). */
export interface RoutingMetrics {
  requests: number;
  tokens: number;
  spend_usd: string | number;
  /** Requests whose baseline cost is known; savings compare them with it. */
  baseline_requests: number;
  baseline_spend_usd: string | number;
  baseline_cost_usd: string | number;
  errors: number;
  truncated: number;
  cached: number;
  escalated: number;
  fallbacks: number;
  /** Requests whose kind of work was confident enough to order the tier. */
  task_applied: number;
  p50_latency_ms: number | null;
  p95_latency_ms: number | null;
  p50_ttft_ms: number | null;
  avg_confidence: number | null;
  share: number | null;
  cost_per_request: string | number | null;
  savings_usd: string | number;
  savings_pct: number | null;
  error_rate: number | null;
  truncation_rate: number | null;
}

export interface RoutingClassifier {
  calls: number;
  input_tokens: number;
  p50_ms: number | null;
  p95_ms: number | null;
  /** Null when a classifier in the window has no catalog price. */
  cost_usd: string | number | null;
  fallback_rate: number | null;
  cached_share: number | null;
  escalated_share: number | null;
}

export interface RoutingTotals extends RoutingMetrics {
  /** Every request in the scope and window, routed or not. */
  all_requests: number;
  routed_share: number | null;
  classifier: RoutingClassifier;
  sessions: RoutingSessions;
}

/** Follow-up turns: corrections of the answer before, and long conversations kept on their model. */
export interface RoutingSessions {
  /** Turns the correction question was asked on (each counted once). */
  follow_ups: number;
  corrections: number;
  correction_rate: number | null;
  /** Follow-ups whose previous turn's route was remembered. */
  remembered: number;
  /** Corrections started above the tier of the answer they corrected (each turn once). */
  escalated: number;
  /** Requests kept on the previous turn's model. */
  sticky: number;
  sticky_share: number | null;
}

/** Follow-ups after one previous route: a tier (with its rank) or a model. */
export interface RoutingCorrectionRow {
  tier?: string;
  rank?: number;
  model?: string;
  follow_ups: number;
  corrections: number;
  correction_rate: number | null;
}

/** One follow-up that corrected the previous answer. */
export interface RoutingCorrectionEvent {
  at: string;
  request_id?: string;
  previous_model?: string;
  previous_tier?: string;
  model: string;
  tier: string;
  task?: string;
  probability?: number;
  escalated: boolean;
}

export interface RoutingTierRow extends RoutingMetrics {
  tier: string;
  /** 0 = the cheapest tier. */
  rank: number;
}

export interface RoutingModelRow extends RoutingMetrics {
  model: string;
}

/** One kind of work ("" = none named). */
export interface RoutingTaskRow extends RoutingMetrics {
  task: string;
}

/** One kind of work served by one model; `share` is of the kind's own requests. */
export interface RoutingTaskModelRow extends RoutingMetrics {
  task: string;
  model: string;
}

export interface RoutingCount {
  key: string;
  requests: number;
  share: number | null;
}

export interface RoutingConfidenceBucket {
  lower: number;
  requests: number;
}

export interface RoutingRejection {
  model: string;
  tier: string;
  reason: string;
  requests: number;
}

export interface RoutingPolicyVersion {
  scope: string;
  version: number;
  first_seen: string;
  last_seen: string;
  requests: number;
}

export interface RoutingSeriesPoint {
  bucket: string;
  tier: string;
  requests: number;
  spend_usd: string | number;
  baseline_cost_usd: string | number;
  baseline_spend_usd: string | number;
}

export interface RoutingReport {
  period: Period;
  granularity: RoutingGranularity;
  totals: RoutingTotals;
  series: RoutingSeriesPoint[];
  by_tier: RoutingTierRow[];
  by_model: RoutingModelRow[];
  model_remainder?: RoutingModelRow;
  reasons: RoutingCount[];
  confidence: RoutingConfidenceBucket[];
  rejections: RoutingRejection[];
  classifiers: { classifier: string; calls: number; input_tokens: number }[];
  policies: RoutingPolicyVersion[];
  by_task: RoutingTaskRow[];
  task_models: RoutingTaskModelRow[];
  /** Why a model other than its tier's first served: "", strength, native_api. */
  picked_by: RoutingCount[];
  /** Follow-ups and corrections by the route that answered the turn before. */
  by_previous_tier: RoutingCorrectionRow[];
  by_previous_model: RoutingCorrectionRow[];
  /** The latest corrected follow-ups; null on surfaces that list no requests. */
  recent_corrections: RoutingCorrectionEvent[] | null;
}
