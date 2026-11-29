import type {
  AnalyticsFilters,
  AnalyticsQuery,
  AnalyticsSource,
  BreakdownDimension,
  BreakdownOptions,
  BreakdownPage,
  CostToServe,
  FilterKey,
  Generation,
  GenerationPage,
  Reliability,
  ReliabilitySeries,
  RequestsOptions,
  Series,
  Summary,
  ValueReport,
  ToolReport,
  RoutingReport,
} from "./types";

/** The app's authenticated JSON fetcher — both frontends expose one with this shape. */
export type FetchJson = <T>(url: string, init?: RequestInit) => Promise<T>;

export interface HttpAnalyticsSourceOptions {
  key: string;
  title: string;
  description?: string;
  /** Absolute or origin-relative base of the surface, e.g. `${API}v1/usage/me/analytics`. */
  base: string;
  fetchJson: FetchJson;
  /** Authenticated fetch returning the raw body; enables the FOCUS export. */
  fetchBlob?: (url: string, init?: RequestInit) => Promise<Blob>;
  dimensions: BreakdownDimension[];
  filterKeys: FilterKey[];
  supportsRequests: boolean;
  /** Serve the value view. Every core analytics surface does; default true. */
  supportsValue?: boolean;
  valueDocsHref?: string;
  /** The surface serves GET …/cost-to-serve (platform and organization-admin surfaces). */
  supportsCostToServe?: boolean;
  labelFor?: AnalyticsSource["labelFor"];
  /**
   * Filters applied to every query and hidden from the UI. This is how a
   * narrower level rides a wider surface: an org admin's view of one team is
   * the org surface pinned to team_id, so the team is the scope rather than
   * a removable chip.
   */
  pinnedFilters?: AnalyticsFilters;
  /**
   * Fixed query parameters outside the filter vocabulary, sent with every
   * request — `include_descendants=true` widens a pinned team to the team and
   * every team beneath it. Part of the cache key by the caller.
   */
  extraParams?: Record<string, string>;
}

const FILTER_PARAMS: Record<FilterKey, string> = {
  model: "model",
  provider: "provider",
  apiKeyId: "api_key_id",
  userId: "user_id",
  teamId: "team_id",
  organizationId: "organization_id",
  agentId: "agent_id",
  client: "client",
  tag: "tag",
};

/** Builds the query string every analytics endpoint shares. */
export function analyticsParams(
  query: AnalyticsQuery,
  allowed: FilterKey[],
  extra: Record<string, string | number | undefined> = {},
  pinned: AnalyticsFilters = {},
): URLSearchParams {
  const params = new URLSearchParams();
  params.set("start_date", query.window.start);
  params.set("end_date", query.window.end);
  // Only the filters the surface honours travel; the server refuses the
  // others with a 400, so dropping them here is what keeps a stale URL from
  // breaking the page when the caller switches to a narrower level.
  for (const key of allowed) {
    const value = query.filters[key];
    if (value != null && value !== "") params.set(FILTER_PARAMS[key], String(value));
  }
  // Pinned filters win over anything the view carries for the same key.
  for (const [key, value] of Object.entries(pinned) as [FilterKey, string | undefined][]) {
    if (value != null && value !== "") params.set(FILTER_PARAMS[key], String(value));
  }
  for (const [k, v] of Object.entries(extra)) {
    if (v != null && v !== "") params.set(k, String(v));
  }
  return params;
}

/** Drops filters a source does not honour so a query is valid for it. */
export function narrowFilters(filters: AnalyticsFilters, allowed: FilterKey[]): AnalyticsFilters {
  const out: AnalyticsFilters = {};
  for (const key of allowed) {
    const value = filters[key];
    if (value != null && value !== "") out[key] = value;
  }
  return out;
}

export function createHttpAnalyticsSource(opts: HttpAnalyticsSourceOptions): AnalyticsSource {
  const base = opts.base.replace(/\/$/, "");
  const pinned = opts.pinnedFilters ?? {};
  const params = (query: AnalyticsQuery, extra?: Record<string, string | number | undefined>) =>
    analyticsParams(query, opts.filterKeys, { ...(opts.extraParams ?? {}), ...(extra ?? {}) }, pinned);
  const get = <T>(path: string, params: URLSearchParams, signal?: AbortSignal) =>
    opts.fetchJson<T>(`${base}${path}?${params.toString()}`, signal ? { signal } : undefined);

  const source: AnalyticsSource = {
    key: opts.key,
    title: opts.title,
    description: opts.description,
    dimensions: opts.dimensions,
    filterKeys: opts.filterKeys,
    supportsRequests: opts.supportsRequests,
    supportsValue: opts.supportsValue ?? true,
    valueDocsHref: opts.valueDocsHref,
    labelFor: opts.labelFor,

    tools: (query, signal) => get<ToolReport>("/tools", params(query), signal),

    routing: (query, granularity, signal) => get<RoutingReport>("/routing", params(query, { granularity }), signal),

    summary: (query, signal) => get<Summary>("/summary", params(query), signal),

    series: (query, granularity, groupBy, top, signal) =>
      get<Series>("/series", params(query, { granularity, group_by: groupBy, top }), signal),

    breakdown: (query, by, options: BreakdownOptions = {}, signal) =>
      get<BreakdownPage>(
        "/breakdown",
        params(query, { by, sort: options.sort, limit: options.limit, offset: options.offset }),
        signal,
      ),

    reliability: (query, signal) => get<Reliability>("/reliability", params(query), signal),

    reliabilitySeries: (query, granularity, signal) =>
      get<ReliabilitySeries>("/reliability/series", params(query, { granularity }), signal),
  };

  if (source.supportsValue) {
    source.value = (query, signal) => get<ValueReport>("/value", params(query), signal);
  }

  if (opts.supportsCostToServe) {
    source.costToServe = (query, signal) => get<CostToServe>("/cost-to-serve", params(query), signal);
  }
  if (opts.fetchBlob) {
    const fetchBlob = opts.fetchBlob;
    source.exportFocus = (query, format, signal) =>
      fetchBlob(`${base}/export/focus?${params(query, { format }).toString()}`, signal ? { signal } : undefined);
  }
  if (opts.supportsRequests) {
    source.requests = async (query, options: RequestsOptions = {}, signal) => {
      const page = await get<GenerationPage>(
        "/requests",
        params(query, {
          status: options.status,
          limit: options.limit,
          cursor: options.cursor,
          routed: options.route?.routed ? "true" : undefined,
          route_tier: options.route?.tier,
          route_reason: options.route?.reason,
        }),
        signal,
      );
      return { data: (page.data ?? []) as Generation[], next_cursor: page.next_cursor };
    };
  }

  return source;
}
