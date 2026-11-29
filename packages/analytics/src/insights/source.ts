import type { FilterKey } from "../types";
import { analyticsParams, type FetchJson } from "../source";
import {
  type InsightsActivitySeries,
  type InsightsDigest,
  type InsightsHeatmap,
  type InsightsInsights,
  type InsightsMembersPage,
  type InsightsPage,
  type InsightsQuery,
  type InsightsSession,
  type InsightsSessionSummary,
  type InsightsSource,
  type InsightsSummary,
  InsightsSummaryError,
  type InsightsTimeline,
} from "./types";

export interface HttpInsightsSourceOptions {
  key: string;
  title: string;
  description?: string;
  /** Base of the analytics surface, e.g. `${API}v1/usage/me/analytics`; Insights routes hang under it. */
  base: string;
  fetchJson: FetchJson;
  filterKeys: FilterKey[];
  /** The surface names members (every level but platform). */
  supportsSessions: boolean;
  /** Hidden filters applied to every query (a team pinned onto the org surface). */
  pinnedFilters?: Partial<Record<FilterKey, string | undefined>>;
  /** Fixed query parameters sent with every request (`include_descendants`). */
  extraParams?: Record<string, string>;
}

/** Insights never carries the usage-only filters; the server refuses them with a 400. */
export const INSIGHTS_FILTER_KEYS: FilterKey[] = ["model", "apiKeyId", "userId", "teamId", "organizationId", "client"];

export function insightsFilterKeys(keys: FilterKey[]): FilterKey[] {
  return keys.filter((k) => INSIGHTS_FILTER_KEYS.includes(k));
}

/** The browser's UTC offset in minutes, signed the way the server expects (+420 is UTC+7). */
export function localTZOffset(now: Date = new Date()): number {
  return -now.getTimezoneOffset();
}

export function createHttpInsightsSource(opts: HttpInsightsSourceOptions): InsightsSource {
  const base = opts.base.replace(/\/$/, "");
  const filterKeys = insightsFilterKeys(opts.filterKeys);
  const pinned = opts.pinnedFilters ?? {};
  const params = (query: InsightsQuery, extra?: Record<string, string | number | undefined>) =>
    analyticsParams({ window: query.window, filters: query.filters }, filterKeys, { ...(opts.extraParams ?? {}), ...(extra ?? {}) }, pinned);
  const get = <T>(path: string, search: URLSearchParams | null, signal?: AbortSignal) =>
    opts.fetchJson<T>(`${base}${path}${search ? `?${search.toString()}` : ""}`, signal ? { signal } : undefined);

  const source: InsightsSource = {
    key: opts.key,
    title: opts.title,
    description: opts.description,
    filterKeys,
    supportsSessions: opts.supportsSessions,
    summary: (query, tzOffset, signal) =>
      get<InsightsSummary>("/activity/summary", params(query, { tz_offset: tzOffset }), signal),
    heatmap: (query, grain, tzOffset, signal) =>
      get<InsightsHeatmap>("/activity/heatmap", params(query, { grain, tz_offset: tzOffset }), signal),
  };
  if (opts.supportsSessions) {
    source.sessions = (query, options, signal) =>
      get<InsightsPage>(
        "/sessions",
        params(query, {
          live: options.live ? "true" : undefined,
          limit: options.limit,
          offset: options.offset,
          sort: options.sort,
        }),
        signal,
      );
    source.session = (id, signal) => get<InsightsSession>(`/sessions/${encodeURIComponent(id)}`, null, signal);
    source.timeline = (id, signal) => get<InsightsTimeline>(`/sessions/${encodeURIComponent(id)}/timeline`, null, signal);
    source.members = (query, sort, tzOffset, signal) =>
      get<InsightsMembersPage>("/activity/members", params(query, { sort, tz_offset: tzOffset }), signal);
    source.series = (query, tzOffset, signal) =>
      get<InsightsActivitySeries>("/activity/series", params(query, { tz_offset: tzOffset }), signal);
    source.insights = (query, signal) => get<InsightsInsights>("/activity/insights", params(query), signal);
    source.sessionSummary = (id, signal) =>
      get<InsightsSessionSummary>(`/sessions/${encodeURIComponent(id)}/summary`, null, signal).catch(rethrowSummaryState);
    source.digest = (query, tzOffset, regenerate, signal) => {
      const search = params(query, { tz_offset: tzOffset });
      const path = regenerate ? "/activity/digest/regenerate" : "/activity/digest";
      const url = `${base}${path}?${search.toString()}`;
      const init = regenerate ? { method: "POST" as const, ...(signal ? { signal } : {}) } : signal ? { signal } : undefined;
      return opts.fetchJson<InsightsDigest>(url, init).catch(rethrowSummaryState);
    };
  }
  return source;
}

/**
 * The summary routes answer 503 `summaries_unavailable`, 403
 * `summaries_disabled`, 404 `summary_no_prompts` (nothing to summarise will
 * arrive) or 404 `summary_pending`; the app's fetch helper surfaces the code
 * on the error. Anything else propagates unchanged.
 */
export function rethrowSummaryState(err: unknown): never {
  const code = (err as { code?: unknown } | null)?.code;
  const status = (err as { status?: unknown } | null)?.status;
  const message = err instanceof Error ? err.message : String(err);
  if (code === "summaries_unavailable" || status === 503) throw new InsightsSummaryError("unavailable", message);
  if (code === "summaries_disabled" || status === 403) throw new InsightsSummaryError("disabled", message);
  if (code === "summary_no_prompts") throw new InsightsSummaryError("no_prompts", message);
  if (code === "summary_pending" || status === 404) throw new InsightsSummaryError("pending", message);
  throw err;
}
