import type {
  AnalyticsSource,
  BreakdownDimension,
  BreakdownPage,
  Reliability,
  Summary,
  ValueReport,
} from "@tokamak/analytics";

export type HomeRange = "7d" | "30d";
export type HomeScope = "me" | "org";

export function homeScope(
  personal: boolean,
  canReadOrganization: boolean,
): HomeScope {
  return !personal && canReadOrganization ? "org" : "me";
}

export function investigationSearch(
  org: number,
  scope: HomeScope,
  range: HomeRange,
  extra: Record<string, string | number> = {},
) {
  return { ...extra, org, scope, range, metric: "cost", sort: "cost" };
}

export function driverSearch(
  org: number,
  scope: HomeScope,
  range: HomeRange,
  dimension: BreakdownDimension,
  key?: string,
) {
  const filters: Partial<Record<BreakdownDimension, string>> = {
    user: "member",
    team: "team",
    model: "model",
    provider: "provider",
    api_key: "key",
  };
  const filter = filters[dimension];
  return investigationSearch(org, scope, range, {
    tab: "breakdown",
    by: dimension,
    ...(filter &&
    key &&
    key !== "0" &&
    key !== "00000000-0000-0000-0000-000000000000"
      ? { [filter]: key }
      : {}),
  });
}

export interface HomeSnapshot {
  summary: Summary | null;
  reliability: Reliability | null;
  value: ValueReport | null;
  drivers: BreakdownPage | null;
}

/** Each independent failure stays unknown; one unavailable panel does not erase the others. */
export async function loadHomeSnapshot(
  source: AnalyticsSource,
  window: { start: string; end: string },
  by: BreakdownDimension,
  signal: AbortSignal,
): Promise<HomeSnapshot> {
  const query = { window, filters: {} };
  const [summary, reliability, value, drivers] = await Promise.allSettled([
    source.summary(query, signal),
    source.reliability(query, signal),
    source.value?.(query, signal) ?? Promise.resolve(null),
    source.breakdown(query, by, { sort: "cost", limit: 5 }, signal),
  ]);
  return {
    summary: summary.status === "fulfilled" ? summary.value : null,
    reliability: reliability.status === "fulfilled" ? reliability.value : null,
    value: value.status === "fulfilled" ? value.value : null,
    drivers: drivers.status === "fulfilled" ? drivers.value : null,
  };
}
