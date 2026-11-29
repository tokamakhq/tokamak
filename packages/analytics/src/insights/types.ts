import type { DateWindow, FilterKey } from "../types";

// Insights: coding-tool sessions reconstructed from the nonbilling client
// telemetry stream. Shapes mirror services/core domain/clientsessions.

export type InsightsGrain = "hour_weekday" | "member_hour" | "day";

/**
 * Where a session's facts came from: client telemetry only (`otel`), the
 * gateway's metered requests only (`api`: no telemetry arrived, so the session
 * was built from requests with a 30-minute gap), or both (`mixed`).
 */
export type InsightsSessionSource = "otel" | "api" | "mixed";

/**
 * How metered requests were joined to the session, strongest tier first:
 * `request` = the upstream request id; `session` = the client session id the
 * agent sent with its requests; `launch` = the launch id from `tokamak launch`;
 * `window` = owner + key + time window (an upper bound when sessions overlap);
 * `none` = no metered requests were found.
 */
export type InsightsLinkQuality = "request" | "session" | "launch" | "window" | "none";

export interface InsightsAttribution {
  /** The link tier; the same value as InsightsSession.link_quality. */
  method: InsightsLinkQuality;
  /** Metered requests linked to the session (equals metered_requests). */
  requests: number;
  /** Metered tokens of every kind linked to the session. */
  tokens: number;
  /** Gateway-metered cost (equals metered_cost_usd). */
  usage_cost_usd: string;
  /** Only meaningful for `window`: another session of the same owner and key overlapped, so the split is an upper bound. */
  overlapping: boolean;
}

export interface InsightsSession {
  id: string;
  user_id: number;
  user_name: string;
  user_email: string;
  team_id: number | null;
  team_name?: string;
  api_key_id?: string;
  client: string;
  session_ref: string;
  started_at: string;
  last_seen_at: string;
  live: boolean;
  duration_seconds: number;
  start_type?: string;
  terminal_type?: string;
  entrypoint?: string;
  app_version?: string;
  repository?: string;
  models: string[];
  prompts: number;
  api_requests: number;
  api_errors: number;
  tool_results: number;
  tool_decisions: number;
  lines_added: number;
  lines_removed: number;
  commits: number;
  pull_requests: number;
  reported_input_tokens: number;
  reported_output_tokens: number;
  reported_cache_read_tokens: number;
  reported_cache_creation_tokens: number;
  reported_cost_usd: string;
  active_seconds: number;
  events: number;
  source: InsightsSessionSource;
  link_quality: InsightsLinkQuality;
  /** The id `tokamak launch` minted for the process; absent when the agent was not launched through it. */
  launch_id?: string | null;
  /**
   * Sums over the token_usage rows linked to this session: what the gateway
   * metered, and therefore what usage and billing show. The reported_* fields
   * beside them are what the client said about itself.
   */
  metered_requests: number;
  metered_input_tokens: number;
  metered_output_tokens: number;
  metered_cache_read_tokens: number;
  metered_cache_creation_tokens: number;
  metered_cost_usd: string | number;
  attribution: InsightsAttribution;
}

export interface InsightsPage {
  period: { start_date: string; end_date: string };
  sessions: InsightsSession[];
  total: number;
  next_offset: number | null;
  warnings: string[];
}

export interface InsightsMember {
  user_id: number;
  name: string;
  email: string;
}

export interface InsightsSummary extends InsightsSummaryExtras {
  reconciliation?: InsightsReconciliation;
  period: { start_date: string; end_date: string };
  generated_at: string;
  sessions: number;
  live_now: number;
  prompts: number;
  api_requests: number;
  active_seconds: number;
  lines_added: number;
  lines_removed: number;
  commits: number;
  pull_requests: number;
  members_with_telemetry: number;
  members_in_scope: number | null;
  telemetry_coverage: number | null;
  by_client: { client: string; sessions: number }[];
  members_without_telemetry: InsightsMember[];
  warnings: string[];
}

export interface InsightsReconciliation {
  usage_sessions: number;
  usage_without_telemetry: number;
  telemetry_sessions: number;
  telemetry_without_usage: number;
}

export interface InsightsCell {
  /** 0 = Monday … 6 = Sunday (hour_weekday grain). */
  weekday?: number;
  hour: number;
  /** YYYY-MM-DD (day grain). */
  date?: string;
  sessions: number;
  active_minutes: number;
  /** active_minutes / max over the whole map, 0..1. */
  share: number;
}

export interface InsightsMemberRow extends InsightsMember {
  cells: InsightsCell[];
  total_active_minutes: number;
  sessions: number;
  has_telemetry: boolean;
}

export interface InsightsHeatmap {
  period: { start_date: string; end_date: string };
  grain: InsightsGrain;
  tz_offset_minutes: number;
  cells?: InsightsCell[];
  members?: InsightsMemberRow[];
  max_active_minutes: number;
  total_sessions: number;
  warnings: string[];
}

export interface InsightsTimelineBucket {
  minute: string;
  prompts: number;
  api_requests: number;
  api_errors: number;
  tool_results: number;
  events: number;
}

export interface InsightsTimeline {
  session: InsightsSession;
  buckets: InsightsTimelineBucket[];
  warnings: string[];
}

export interface InsightsListOptions {
  live?: boolean;
  limit?: number;
  offset?: number;
  sort?: "last_seen" | "started" | "prompts" | "duration" | "cost";
}

export interface InsightsQuery {
  window: DateWindow;
  filters: Partial<Record<FilterKey, string | undefined>>;
}

/** One mount of the Insights API (a scope level), the way AnalyticsSource is for usage. */
export interface InsightsSource {
  /** Cache namespace; carries the principal identity so answers never cross sign-ins. */
  key: string;
  title: string;
  description?: string;
  /** Filters this level honours; Insights never takes provider or agent. */
  filterKeys: FilterKey[];
  /** Whether the level names members: sessions list, detail, timeline, member_hour grain. */
  supportsSessions: boolean;
  summary(query: InsightsQuery, tzOffset: number, signal?: AbortSignal): Promise<InsightsSummary>;
  heatmap(query: InsightsQuery, grain: InsightsGrain, tzOffset: number, signal?: AbortSignal): Promise<InsightsHeatmap>;
  sessions?(query: InsightsQuery, options: InsightsListOptions, signal?: AbortSignal): Promise<InsightsPage>;
  session?(id: string, signal?: AbortSignal): Promise<InsightsSession>;
  timeline?(id: string, signal?: AbortSignal): Promise<InsightsTimeline>;
  /** The People table (member surfaces only). */
  members?(query: InsightsQuery, sort: InsightsMembersSort, tzOffset: number, signal?: AbortSignal): Promise<InsightsMembersPage>;
  /** Daily active-time trend against the previous window. */
  series?(query: InsightsQuery, tzOffset: number, signal?: AbortSignal): Promise<InsightsActivitySeries>;
  /** Advanced-depth breakdowns. */
  insights?(query: InsightsQuery, signal?: AbortSignal): Promise<InsightsInsights>;
  /** Generated text; rejects with InsightsSummaryError when off, pending or unconfigured. */
  sessionSummary?(id: string, signal?: AbortSignal): Promise<InsightsSessionSummary>;
  digest?(query: InsightsQuery, tzOffset: number, regenerate?: boolean, signal?: AbortSignal): Promise<InsightsDigest>;
}

// ── People, trend, insights and generated summaries (Insights redesign) ────────

export interface InsightsMemberStats extends InsightsMember {
  team_id: number | null;
  team_name?: string;
  live: boolean;
  last_seen_at: string;
  sessions: number;
  prompts: number;
  api_requests: number;
  api_errors: number;
  /** Client-reported active time; wall is the clipped span sum. */
  active_seconds: number;
  wall_seconds: number;
  lines_added: number;
  lines_removed: number;
  commits: number;
  pull_requests: number;
  reported_cost_usd: string;
  /** Gateway-metered cost summed over the member's linked sessions. */
  attributed_cost_usd: string;
  /** Some of the member's sessions were joined by time window and overlapped on one key, so the metered sum is an upper bound. */
  attribution_overlapping: boolean;
  models: string[];
  /** Generated summary of the member's latest summarised session in range; empty until summaries exist. */
  working_on?: string;
  /** Distinct theme labels across their summarised sessions, most frequent first. */
  themes?: string[];
  /** Active seconds per local day across the window, oldest first. */
  daily_active_seconds: number[];
  previous_active_seconds: number;
}

export interface InsightsMembersPage {
  period: { start_date: string; end_date: string };
  tz_offset_minutes: number;
  members: InsightsMemberStats[];
  sort: InsightsMembersSort;
  warnings: string[];
}

export type InsightsMembersSort = "active" | "cost" | "prompts" | "last_seen" | "errors" | "sessions";

export interface InsightsSeriesPoint {
  date: string;
  active_seconds: number;
  sessions: number;
  prompts: number;
}

export interface InsightsActivitySeries {
  period: { start_date: string; end_date: string };
  previous_period: { start_date: string; end_date: string };
  tz_offset_minutes: number;
  current: InsightsSeriesPoint[];
  /** Empty when the previous window falls outside retention. */
  previous: InsightsSeriesPoint[];
  warnings: string[];
}

export interface InsightsSummaryTotals {
  sessions: number;
  prompts: number;
  api_requests: number;
  api_errors: number;
  active_seconds: number;
  lines_added: number;
  lines_removed: number;
  commits: number;
  pull_requests: number;
  members_with_telemetry: number;
  reported_cost_usd: string;
  /** Gateway-metered cost summed over the window's linked sessions. */
  attributed_cost_usd: string;
}

export interface InsightsReportedTokens {
  input: number;
  output: number;
  cache_read: number;
  cache_creation: number;
}

/** Fields the summary gained in the redesign; optional so an older server still renders. */
export interface InsightsSummaryExtras {
  api_errors?: number;
  reported_cost_usd?: string;
  attributed_cost_usd?: string;
  reported_tokens?: InsightsReportedTokens;
  previous?: InsightsSummaryTotals | null;
}

export interface InsightsTeamStat {
  team_id: number | null;
  team_name: string;
  /** Structure: where the team sits, when the server knows. */
  path?: string[];
  kind?: string;
  members_with_telemetry: number;
  sessions: number;
  active_seconds: number;
  prompts: number;
  attributed_cost_usd: string;
}

export interface InsightsKeyCount {
  key: string;
  count: number;
}

export interface InsightsBucket {
  label: string;
  sessions: number;
}

export interface InsightsReliability {
  api_errors: number;
  retries_exhausted: number;
  refusals: number;
  compactions: number;
  subagents_completed: number;
  skill_activations: number;
}

export interface InsightsInsights {
  period: { start_date: string; end_date: string };
  reported_tokens: InsightsReportedTokens;
  by_team: InsightsTeamStat[];
  by_model: InsightsKeyCount[];
  by_tool: InsightsKeyCount[];
  reliability: InsightsReliability;
  length_distribution: InsightsBucket[];
  prompts_distribution: InsightsBucket[];
  warnings: string[];
}

export interface InsightsRequestSummary {
  at: string;
  summary: string;
  tools?: Record<string, number>;
  outcome?: string;
}

export interface InsightsSessionSummary {
  session_id: string;
  organization_id: number;
  user_id: number;
  summary: string;
  themes: string[];
  requests: InsightsRequestSummary[];
  prompts_covered: number;
  prompts_pending: number;
  model: string;
  generated_at: string;
  warnings: string[];
}

export interface InsightsTheme {
  label: string;
  sessions: number;
}

/**
 * Where a day line's text came from: `final` (the day has ended; its text is
 * kept), `live` (today, refreshed as summaries land), `unsummarised` (sessions
 * but no summaries — counters only), `pending` (not written yet; a later read
 * fills it), `failed` (generation failed and nothing was cached).
 */
export type InsightsDayStatus = "final" | "live" | "unsummarised" | "pending" | "failed";

export interface InsightsDayPerson {
  name: string;
  team?: string;
  sessions: number;
  active_seconds: number;
}

export interface InsightsDayLine {
  date: string;
  /** The day's main thread in one sentence; `summary` repeats it for older readers. */
  headline?: string;
  summary: string;
  bullets?: string[];
  themes?: string[];
  status?: InsightsDayStatus;
  sessions: number;
  summarised_sessions?: number;
  people?: number;
  prompts: number;
  commits: number;
  pull_requests?: number;
  lines_added?: number;
  lines_removed?: number;
  active_seconds?: number;
  top_people?: InsightsDayPerson[];
  teams?: string[];
  model?: string;
  generated_at?: string;
}

/** One thread of work across the period. */
export interface InsightsHighlight {
  title: string;
  detail: string;
  who: string[];
  /** Dates (YYYY-MM-DD) of the day lines the thread appears on, newest first. */
  days: string[];
}

export type InsightsDigestScope = "org" | "member" | "team";

export interface InsightsDigest {
  organization_id: number;
  scope_kind: InsightsDigestScope;
  scope_id: number;
  period: { start_date: string; end_date: string };
  tz_offset_minutes?: number;
  /** The period in one sentence; `summary` repeats it (or, from an older server, is a paragraph). */
  headline?: string;
  highlights?: InsightsHighlight[];
  summary: string;
  themes: InsightsTheme[];
  by_day: InsightsDayLine[];
  sessions: number;
  prompts: number;
  summarised_sessions: number;
  model: string;
  generated_at: string;
  fresh: boolean;
  /** Some text could not be refreshed; an earlier cached version is shown. */
  stale?: boolean;
  /** Nothing cached to fall back on after a failed generation; the counters are still current. */
  error?: string;
  warnings: string[];
}

/**
 * Why a summary read answered nothing: the deployment has no model
 * (`unavailable`), the organization did not opt in (`disabled`), or the
 * session has no summary yet (`pending`).
 */
export type InsightsSummaryState = "unavailable" | "disabled" | "pending" | "no_prompts";

export class InsightsSummaryError extends Error {
  readonly state: InsightsSummaryState;
  constructor(state: InsightsSummaryState, message: string) {
    super(message);
    this.state = state;
    this.name = "InsightsSummaryError";
  }
}
