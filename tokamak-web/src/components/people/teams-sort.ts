import type { BreakdownRow } from "@tokamak/analytics";
import type { OrgTeam } from "@/services/admin-service";
import { type UsageFigures, figuresFrom } from "./people-data";

// Ordering for the People > Teams table.
//
// Pure on purpose: the comparison, the URL round-trip and the fallback all
// decide what an administrator sees, and each is far easier to pin down here
// than through a rendered table.
//
// DEFAULT IS USAGE, HIGHEST FIRST. The question this table answers first is
// "where is the spend going", so the costliest team leads. Alphabetical order
// buries it — and the API returns teams in its own order, which answers nothing.

export type TeamSortKey = "usage" | "name" | "tokens" | "unit";
export type SortDirection = "asc" | "desc";

export interface TeamSort {
  key: TeamSortKey;
  direction: SortDirection;
}

/** Usage-derived keys mean nothing without usage authority. */
const USAGE_KEYS: TeamSortKey[] = ["usage", "tokens", "unit"];
/** Only shown in Advanced, so only selectable there. */
const ADVANCED_KEYS: TeamSortKey[] = ["tokens", "unit"];

export const DEFAULT_SORT: TeamSort = { key: "usage", direction: "desc" };
/** What "default" means when usage figures are unavailable. */
export const NO_USAGE_SORT: TeamSort = { key: "name", direction: "asc" };

/** The direction a column starts in when first clicked: money and counts high-first, names A→Z. */
export function initialDirection(key: TeamSortKey): SortDirection {
  return key === "name" ? "asc" : "desc";
}

export function isUsageKey(key: TeamSortKey): boolean {
  return USAGE_KEYS.includes(key);
}

/**
 * Which sort is actually in force.
 *
 * A URL can name a column the caller cannot see — a shared link from an
 * administrator with usage authority, or one written while Advanced was on.
 * Rather than rendering rows in an order the headers cannot explain, those fall
 * back to the sort that IS available.
 */
export function effectiveSort(requested: TeamSort, { canViewUsage, advanced }: { canViewUsage: boolean; advanced: boolean }): TeamSort {
  if (isUsageKey(requested.key) && !canViewUsage) return NO_USAGE_SORT;
  if (ADVANCED_KEYS.includes(requested.key) && !advanced) return canViewUsage ? DEFAULT_SORT : NO_USAGE_SORT;
  return requested;
}

/** Read the sort out of the URL, falling back to the default for anything unrecognised. */
export function readSort(search: Record<string, string | undefined>): TeamSort {
  const key = search.sort;
  const dir = search.dir;
  const valid: TeamSortKey[] = ["usage", "name", "tokens", "unit"];
  if (!key || !valid.includes(key as TeamSortKey)) return DEFAULT_SORT;
  const k = key as TeamSortKey;
  return { key: k, direction: dir === "asc" || dir === "desc" ? dir : initialDirection(k) };
}

/**
 * The URL patch for a sort, omitting the default so a plain link stays clean —
 * the same reason `range=7d` is left out.
 */
export function sortSearch(sort: TeamSort): { sort?: string; dir?: string } {
  if (sort.key === DEFAULT_SORT.key && sort.direction === DEFAULT_SORT.direction) {
    return { sort: undefined, dir: undefined };
  }
  return {
    sort: sort.key,
    dir: sort.direction === initialDirection(sort.key) ? undefined : sort.direction,
  };
}

/** Clicking the active column flips it; clicking another starts it in its natural direction. */
export function nextSort(current: TeamSort, key: TeamSortKey): TeamSort {
  if (current.key !== key) return { key, direction: initialDirection(key) };
  return { key, direction: current.direction === "asc" ? "desc" : "asc" };
}

/** Cost per request, or null when the team made none — never a divide by zero. */
export function unitCostOf(figures: UsageFigures | null): number | null {
  if (!figures || figures.requests <= 0) return null;
  return figures.cost / figures.requests;
}

function valueOf(key: TeamSortKey, figures: UsageFigures | null): number | null {
  switch (key) {
    case "usage":
      return figures ? figures.cost : null;
    case "tokens":
      return figures ? figures.tokens : null;
    case "unit":
      return unitCostOf(figures);
    case "name":
      return null;
  }
}

/**
 * Order the teams.
 *
 * A team with no usage row sorts LAST in both directions rather than being
 * treated as zero. "We have no figure for this team" and "this team spent
 * nothing" are different statements, and ascending order would otherwise open
 * with a block of unknowns pretending to be the cheapest.
 *
 * Name is the tie-break throughout, so equal values — very common before any
 * usage lands, when every team is null — do not shuffle between renders.
 */
export function sortTeams(teams: OrgTeam[], sort: TeamSort, usageByTeam: Map<string, BreakdownRow>): OrgTeam[] {
  const byName = (a: OrgTeam, b: OrgTeam) => a.name.localeCompare(b.name, undefined, { sensitivity: "base" });
  const figures = new Map<number, UsageFigures | null>();
  for (const t of teams) figures.set(t.internal_id, figuresFrom(usageByTeam.get(String(t.internal_id))));

  return [...teams].sort((a, b) => {
    if (sort.key === "name") {
      const cmp = byName(a, b);
      return sort.direction === "asc" ? cmp : -cmp;
    }
    const av = valueOf(sort.key, figures.get(a.internal_id) ?? null);
    const bv = valueOf(sort.key, figures.get(b.internal_id) ?? null);
    if (av === null && bv === null) return byName(a, b);
    if (av === null) return 1;
    if (bv === null) return -1;
    if (av === bv) return byName(a, b);
    return sort.direction === "asc" ? av - bv : bv - av;
  });
}
