export type AnalyticsSearch = Record<string, string | number>;

export function validateAnalyticsSearch(search: Record<string, unknown>): AnalyticsSearch {
  const out: AnalyticsSearch = {};
  for (const [key, value] of Object.entries(search)) {
    if (typeof value === "string" && value.trim() !== "") out[key] = value;
    else if (typeof value === "number" && Number.isFinite(value)) out[key] = value;
  }
  return out;
}
