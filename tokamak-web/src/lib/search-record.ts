// Permissive search-param records for the workspace pages (People, Agents,
// Analytics). Every control on these pages lives in the URL so a drilled-in
// view is a link and survives back navigation and a Simple/Advanced switch.
//
// Numbers stay numbers so the router writes `team=1` rather than the
// JSON-quoted `team=%221%22` it uses to preserve a string's type; every
// reader stringifies.
export type SearchRecord = Record<string, string | number>;

export function validateSearchRecord(search: Record<string, unknown>): SearchRecord {
  const out: SearchRecord = {};
  for (const [k, v] of Object.entries(search)) {
    if (typeof v === "string" && v.trim() !== "") out[k] = v;
    else if (typeof v === "number" && Number.isFinite(v)) out[k] = v;
  }
  return out;
}

/** Numeric-looking strings become numbers so the URL reads `team=1`. */
export function tidySearch(search: Record<string, string>): SearchRecord {
  const out: SearchRecord = {};
  for (const [k, v] of Object.entries(search)) {
    if (v === "") continue;
    out[k] = /^\d+$/.test(v) ? Number(v) : v;
  }
  return out;
}

/** The record as strings, for everything that reads it. */
export function searchAsStrings(search: SearchRecord): Record<string, string> {
  const out: Record<string, string> = {};
  for (const [k, v] of Object.entries(search)) out[k] = String(v);
  return out;
}

/** Comma-separated positive ids, deduplicated, in order. */
export function parseIdList(raw: string | undefined): number[] {
  if (!raw) return [];
  const seen = new Set<number>();
  for (const part of raw.split(",")) {
    const n = Number(part);
    if (Number.isInteger(n) && n > 0) seen.add(n);
  }
  return [...seen];
}

export function formatIdList(ids: Iterable<number>): string {
  return [...ids].join(",");
}
