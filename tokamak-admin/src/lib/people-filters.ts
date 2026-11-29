// people-filters.ts — the People directory's filter state, as it lives in the
// /people route's search params, so a filtered view is a link an
// operator can share and a reload keeps.
//
// The URL is the single source of truth: the directory reads it, writes
// patches back to it, and derives the API query from it. validatePeopleSearch
// is the route's validateSearch, and it drops anything it does not recognise,
// so a hand-edited or stale link degrades to "fewer filters", never to a
// request the backend would refuse.
import type { PersonListParams } from "@/services/people-service";

/** Organization roles the backend's org_role filter accepts. */
export const ORG_ROLES = ["owner", "admin", "billing_admin", "member"] as const;
export type OrgRoleFilter = (typeof ORG_ROLES)[number];

export const ORG_ROLE_LABELS: Record<OrgRoleFilter, string> = {
  owner: "Owner",
  admin: "Admin",
  billing_admin: "Billing admin",
  member: "Member",
};

/** The Platform role filter's "holds no direct platform role" value. */
export const PLATFORM_ROLE_NONE = "none";

/**
 * The "Platform staff" quick chip. The plan named owner, admin and manager;
 * auth retired the manager role, so staff is the two
 * roles that remain.
 */
export const PLATFORM_STAFF_ROLES = ["owner", "admin"] as const;

export const ACTIVITY_FILTERS = [
  "active_today",
  "idle_14d",
  "never_logged_in",
  "never_requested",
  "errors_24h",
] as const;
export const SORT_KEYS = ["last_active", "requests", "created", "name"] as const;
export const WINDOW_KEYS = ["7d", "30d", "90d"] as const;

export interface PeopleSearch {
  /** Free-text search. */
  q?: string;
  activity?: (typeof ACTIVITY_FILTERS)[number];
  status?: "enabled" | "suspended";
  individuals?: true;
  sort?: (typeof SORT_KEYS)[number];
  window?: (typeof WINDOW_KEYS)[number];
  /** Zero-based page; absent means the first. */
  page?: number;
  /** Organization public id (or numeric id from an older link). */
  org?: string;
  /** Team public id (or numeric id); only meaningful with `org`. */
  team?: string;
  /** With `team`: include its sub-teams. */
  subteams?: true;
  /** Comma list of ORG_ROLES. */
  org_role?: string;
  /** Comma list of platform role names and/or "none". */
  platform_role?: string;
  /**
   * Only meaningful with `org`: also list members disabled in that
   * organization (hidden by default, owner decision 2026-11-24).
   */
  show_disabled?: true;
}

const ROLE_NAME = /^[a-z0-9_-]{1,64}$/;

function str(v: unknown): string | undefined {
  if (typeof v === "number" && Number.isFinite(v)) return String(v);
  if (typeof v !== "string") return undefined;
  const t = v.trim();
  return t === "" ? undefined : t;
}

function oneOf<T extends string>(v: unknown, allowed: readonly T[]): T | undefined {
  const s = str(v);
  return s !== undefined && (allowed as readonly string[]).includes(s) ? (s as T) : undefined;
}

function truthy(v: unknown): true | undefined {
  return v === true || v === "true" || v === "1" || v === 1 ? true : undefined;
}

/** Splits a comma list (or an array, from an older link), de-duplicated. */
export function splitList(v: unknown): string[] {
  const parts = Array.isArray(v) ? v : typeof v === "string" ? v.split(",") : [];
  const out: string[] = [];
  for (const p of parts) {
    if (typeof p !== "string") continue;
    const t = p.trim().toLowerCase();
    if (t && !out.includes(t)) out.push(t);
  }
  return out;
}

function joinList(values: readonly string[]): string | undefined {
  return values.length ? values.join(",") : undefined;
}

/** Longest search the URL keeps (the backend's own cap). */
export const PEOPLE_QUERY_MAX = 200;

/**
 * The search text exactly as the URL will hold it: trimmed, capped at
 * PEOPLE_QUERY_MAX, trimmed again (a cut can end on a space). The search box
 * compares its debounced value with the URL through this, so a longer input
 * cannot differ from its own round trip forever.
 */
export function normalizePeopleQuery(v: string): string {
  return v.trim().slice(0, PEOPLE_QUERY_MAX).trim();
}

/** The /people route's validateSearch. */
export function validatePeopleSearch(raw: Record<string, unknown>): PeopleSearch {
  const out: PeopleSearch = {};
  const q = normalizePeopleQuery(str(raw.q) ?? "");
  if (q) out.q = q;
  const activity = oneOf(raw.activity, ACTIVITY_FILTERS);
  if (activity) out.activity = activity;
  const status = oneOf(raw.status, ["enabled", "suspended"] as const);
  if (status) out.status = status;
  if (truthy(raw.individuals)) out.individuals = true;
  const sort = oneOf(raw.sort, SORT_KEYS);
  if (sort && sort !== "last_active") out.sort = sort;
  const win = oneOf(raw.window, WINDOW_KEYS);
  if (win && win !== "30d") out.window = win;
  const page = Number(raw.page);
  if (Number.isInteger(page) && page > 0) out.page = page;

  const org = str(raw.org);
  if (org) {
    out.org = org;
    // A team only means something inside the organization it belongs to.
    const team = str(raw.team);
    if (team) {
      out.team = team;
      if (truthy(raw.subteams)) out.subteams = true;
    }
    if (truthy(raw.show_disabled)) out.show_disabled = true;
  }
  const orgRoles = splitList(raw.org_role).filter((r) =>
    (ORG_ROLES as readonly string[]).includes(r),
  );
  if (orgRoles.length) out.org_role = joinList(orgRoles);
  const platformRoles = splitList(raw.platform_role).filter((r) => ROLE_NAME.test(r));
  if (platformRoles.length) out.platform_role = joinList(platformRoles);
  return out;
}

/** The API query the search describes. */
export function toListParams(s: PeopleSearch, pageSize: number): PersonListParams {
  const page = s.page ?? 0;
  return {
    limit: pageSize,
    offset: page * pageSize,
    search: s.q,
    enabled: s.status === undefined ? undefined : s.status === "enabled",
    activity: s.activity,
    personalOnly: s.individuals,
    sort: s.sort ?? "last_active",
    window: s.window ?? "30d",
    orgId: s.org,
    teamId: s.org ? s.team : undefined,
    includeDescendants: s.org && s.team ? s.subteams : undefined,
    includeDisabled: s.org ? s.show_disabled : undefined,
    orgRoles: splitList(s.org_role),
    platformRoles: splitList(s.platform_role),
  };
}

/**
 * Applies a filter change. Any change other than paging returns to the first
 * page, and changing the organization drops the team (it belonged to the old
 * one). Undefined / empty values are removed rather than written as blanks.
 */
export function patchSearch(current: PeopleSearch, patch: Partial<PeopleSearch>): PeopleSearch {
  const next: PeopleSearch = { ...current, ...patch };
  if (!("page" in patch)) delete next.page;
  if ("org" in patch && patch.org !== current.org) {
    delete next.team;
    delete next.subteams;
  }
  if (!next.team) delete next.subteams;
  for (const key of Object.keys(next) as (keyof PeopleSearch)[]) {
    const v = next[key];
    if (v === undefined || v === "") delete next[key];
  }
  return validatePeopleSearch(next as Record<string, unknown>);
}

/**
 * True when two (validated) searches describe the same URL. A filter change
 * that yields the same search triggers no new load, so the directory must
 * not raise its spinner for it (nothing would lower it).
 */
export function sameSearch(a: PeopleSearch, b: PeopleSearch): boolean {
  const keys = new Set([...Object.keys(a), ...Object.keys(b)] as (keyof PeopleSearch)[]);
  for (const key of keys) {
    if (a[key] !== b[key]) return false;
  }
  return true;
}

/** True when any of the Advanced filters is set. */
export function hasAdvancedFilters(s: PeopleSearch): boolean {
  return Boolean(s.org || s.team || s.org_role || s.platform_role);
}

/** Clears the Advanced filters, keeping search, quick filters and sort. */
export function clearAdvancedFilters(s: PeopleSearch): PeopleSearch {
  return patchSearch(s, {
    org: undefined,
    team: undefined,
    subteams: undefined,
    show_disabled: undefined,
    org_role: undefined,
    platform_role: undefined,
  });
}

/** True when the search narrows the platform (anything but sort/window/page). */
export function isFiltered(s: PeopleSearch): boolean {
  return Boolean(
    s.q || s.activity || s.status || s.individuals || hasAdvancedFilters(s),
  );
}

/** True when the platform-role filter is exactly the staff set. */
export function isPlatformStaff(s: PeopleSearch): boolean {
  const roles = splitList(s.platform_role);
  return (
    roles.length === PLATFORM_STAFF_ROLES.length &&
    PLATFORM_STAFF_ROLES.every((r) => roles.includes(r))
  );
}

export function togglePlatformStaff(s: PeopleSearch): PeopleSearch {
  return patchSearch(s, {
    platform_role: isPlatformStaff(s) ? undefined : joinList(PLATFORM_STAFF_ROLES),
  });
}

/** Human label for a platform role name from auth's catalog. */
export function platformRoleLabel(role: string): string {
  if (role === PLATFORM_ROLE_NONE) return "No platform role";
  return role
    .split(/[_-]/)
    .map((w) => (w ? w[0].toUpperCase() + w.slice(1) : w))
    .join(" ");
}

export { joinList };
