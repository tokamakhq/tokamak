import {
  type AnalyticsFilters,
  type AnalyticsSource,
  type BreakdownDimension,
  type FilterKey,
  createHttpAnalyticsSource,
} from "@tokamak/analytics";

import { ApiError, fetchJsonWithAuth, fetchWithAuth } from "@/lib/api-client";

declare const TOKAMAK_API_BASE_URL: string;

// Where the analytics Value tab sends a reader who has no outcomes yet.
const VALUE_DOCS =
  "https://github.com/tokamakhq/tokamak/blob/main/tokamak-services/docs/reference/value-outcomes.md";
// The FOCUS export is a file, not JSON: fetch it with the app's credentials and
// hand the body back as a blob for the browser to save.
async function fetchBlobWithAuth(
  url: string,
  init?: RequestInit,
): Promise<Blob> {
  const res = await fetchWithAuth(url, { ...init });
  if (!res.ok) {
    throw new Error(`Export failed (${res.status})`);
  }
  return res.blob();
}

// The customer app mounts three scope levels of the usage analytics API. The
// platform level is deliberately absent: it answers across every
// organization, which is the Platform side of the wall, and lives in the
// admin console (tokamak-admin) instead.
//
//   me    /v1/usage/me/analytics                 the caller, every credential
//   team  /v1/usage/teams/:teamId/analytics      a team the caller is on (member view)
//         /v1/admin/active-org/usage/analytics   pinned to team_id (org-admin view)
//   org   /v1/admin/active-org/usage/analytics   org admins (org.usage_limits.manage)
//         /v1/usage/active-org/analytics         members of an org whose member_usage_transparency resolves on (default; per-org opt-out)

const API = TOKAMAK_API_BASE_URL;

/** Resolves an API key id to its name; undefined when the caller cannot name it. */
export type KeyLabeler = (id: string) => string | undefined;

/**
 * Identity the cache is partitioned by. Every source key carries it, so an
 * answer fetched as one principal (or inside one organization) is never shown
 * to another after a sign-in, an org switch or an impersonation — the cache
 * lives for the SPA's lifetime, not the session's.
 */
export interface AnalyticsIdentity {
  userId: string | number;
  organizationId?: number | null;
}

function identityKey(identity: AnalyticsIdentity): string {
  return `u${identity.userId}:o${identity.organizationId ?? 0}`;
}

// Pinned filters are part of the cache identity: sorted so insertion order
// cannot fork the cache, and prefixed with ":" only when something is pinned,
// so an empty pin set shares the unpinned source's entries instead of
// becoming a second identity for the same data.
function pinCacheKey(pinned: AnalyticsFilters): string {
  const parts = Object.entries(pinned)
    .filter(([, v]) => v !== undefined && v !== "")
    .map(([k, v]) => `${k}=${v}`)
    .sort();
  return parts.length ? `:${parts.join("&")}` : "";
}

export function meAnalyticsSource(
  identity: AnalyticsIdentity,
  keyLabel?: KeyLabeler,
  opts: { pinned?: AnalyticsFilters; agentLabel?: (id: string) => string | undefined } = {},
): AnalyticsSource {
  const pinned = opts.pinned ?? {};
  const pinKey = pinCacheKey(pinned);
  return createHttpAnalyticsSource({
    key: `me:${identityKey(identity)}${pinKey}`,
    title: "My usage",
    description: identity.organizationId
      ? "Your requests in the selected organization, across your API keys."
      : "Your requests across all organizations and API keys.",
    pinnedFilters: {
      ...(identity.organizationId ? { organizationId: String(identity.organizationId) } : {}),
      ...pinned,
    },
    base: `${API}v1/usage/me/analytics`,
    fetchJson: fetchJsonWithAuth,
    valueDocsHref: VALUE_DOCS,
    fetchBlob: fetchBlobWithAuth,
    dimensions: ["workload_class", "tag", "model", "provider", "api_key", "agent"],
    filterKeys: ["model", "provider", "apiKeyId", "agentId", "tag"],
    supportsRequests: true,
    labelFor: (dimension, key) => {
      if (dimension === "api_key") return keyLabel?.(key);
      if (dimension === "agent") return opts.agentLabel?.(key);
      return undefined;
    },
  });
}

/**
 * The active organization's surface narrowed to an entity the caller may not
 * remove: a team's member, one member, one agent. The pins ride as hidden
 * filters so the page is the scope rather than a removable chip, and the
 * cache key carries them so two pins never share an answer.
 */
export function pinnedOrgAnalyticsSource(
  identity: AnalyticsIdentity,
  pinned: AnalyticsFilters,
  opts: { admin: boolean; title: string; description?: string; agentLabel?: (id: string) => string | undefined; keyLabel?: KeyLabeler; includeDescendants?: boolean },
): AnalyticsSource {
  const pinKey = pinCacheKey(pinned) + (opts.includeDescendants ? ":subtree" : "");
  const pinnedKeys = new Set(Object.keys(pinned));
  const dimensions: BreakdownDimension[] = (["workload_class", "tag", "model", "provider", "api_key", "user", "team", "agent"] as BreakdownDimension[])
    .filter((d) => !(d === "user" && pinnedKeys.has("userId")) && !(d === "team" && pinnedKeys.has("teamId")) && !(d === "agent" && pinnedKeys.has("agentId")));
  const filterKeys: FilterKey[] = (["model", "provider", "apiKeyId", "userId", "teamId", "agentId", "tag"] as FilterKey[]).filter((k) => !pinnedKeys.has(k));
  return createHttpAnalyticsSource({
    key: `${opts.admin ? "org-admin" : "org-member"}:${identityKey(identity)}${pinKey}`,
    title: opts.title,
    description: opts.description,
    base: opts.admin
      ? `${API}v1/admin/active-org/usage/analytics`
      : `${API}v1/usage/active-org/analytics`,
    fetchJson: fetchJsonWithAuth,
    valueDocsHref: VALUE_DOCS,
    fetchBlob: fetchBlobWithAuth,
    dimensions,
    filterKeys,
    supportsRequests: opts.admin,
    supportsCostToServe: opts.admin,
    pinnedFilters: pinned,
    extraParams: opts.includeDescendants ? { include_descendants: "true" } : undefined,
    labelFor: (dimension, key) => {
      if (dimension === "api_key") return opts.keyLabel?.(key);
      if (dimension === "agent") return opts.agentLabel?.(key);
      return undefined;
    },
  });
}

export interface AnalyticsTeamRef {
  id: number;
  name: string;
}

/**
 * One team's member surface narrowed to an entity inside it, e.g. one of the
 * team's agents for that team's owner or admin. The server gates the surface
 * on team membership and keeps every filter inside the team; the pins ride
 * as hidden filters and are part of the cache identity, as in
 * pinnedOrgAnalyticsSource.
 */
export function pinnedTeamAnalyticsSource(
  identity: AnalyticsIdentity,
  team: AnalyticsTeamRef,
  pinned: AnalyticsFilters,
  opts: { title: string; description?: string },
): AnalyticsSource {
  const pinnedKeys = new Set(Object.keys(pinned));
  const dimensions: BreakdownDimension[] = (["workload_class", "tag", "model", "provider", "api_key", "user", "agent"] as BreakdownDimension[])
    .filter((d) => !(d === "user" && pinnedKeys.has("userId")) && !(d === "agent" && pinnedKeys.has("agentId")));
  const filterKeys: FilterKey[] = (["model", "provider", "apiKeyId", "userId", "agentId", "tag"] as FilterKey[]).filter((k) => !pinnedKeys.has(k));
  return createHttpAnalyticsSource({
    key: `team:${team.id}:${identityKey(identity)}${pinCacheKey(pinned)}`,
    title: opts.title,
    description: opts.description,
    base: `${API}v1/usage/teams/${team.id}/analytics`,
    fetchJson: fetchJsonWithAuth,
    valueDocsHref: VALUE_DOCS,
    fetchBlob: fetchBlobWithAuth,
    dimensions,
    filterKeys,
    supportsRequests: false,
    pinnedFilters: pinned,
  });
}

/**
 * One team of the active organization. Org admins read it through the org
 * surface pinned to the team (they need not be on the roster); everyone else
 * reads the member surface, which the server gates on membership.
 */
export function teamAnalyticsSource(
  identity: AnalyticsIdentity,
  team: AnalyticsTeamRef,
  opts: { admin: boolean; includeDescendants?: boolean },
): AnalyticsSource {
  // Widening to the subtree is part of the cache identity: the same team's
  // direct figures and its rolled-up figures are different answers.
  const extraParams = opts.includeDescendants ? { include_descendants: "true" } : undefined;
  const subtreeKey = opts.includeDescendants ? ":subtree" : "";
  if (opts.admin) {
    return createHttpAnalyticsSource({
      key: `org-team:${team.id}${subtreeKey}:${identityKey(identity)}`,
      title: team.name,
      description: `Spend and requests attributed to ${team.name}.`,
      base: `${API}v1/admin/active-org/usage/analytics`,
      fetchJson: fetchJsonWithAuth,
      valueDocsHref: VALUE_DOCS,
      fetchBlob: fetchBlobWithAuth,
      dimensions: ["workload_class", "tag", "model", "provider", "api_key", "user", "agent"],
      filterKeys: ["model", "provider", "apiKeyId", "userId", "agentId", "tag"],
      supportsRequests: true,
      supportsCostToServe: true,
      pinnedFilters: { teamId: String(team.id) },
      extraParams,
    });
  }
  return createHttpAnalyticsSource({
    key: `team:${team.id}${subtreeKey}:${identityKey(identity)}`,
    title: team.name,
    description: `Spend and requests attributed to ${team.name}.`,
    base: `${API}v1/usage/teams/${team.id}/analytics`,
    fetchJson: fetchJsonWithAuth,
    valueDocsHref: VALUE_DOCS,
    fetchBlob: fetchBlobWithAuth,
    dimensions: ["workload_class", "tag", "model", "provider", "api_key", "user", "agent"],
    filterKeys: ["model", "provider", "apiKeyId", "userId", "agentId", "tag"],
    supportsRequests: false,
    extraParams,
  });
}

/** The active organization: admins get the full surface, members the aggregate view. */
export function orgAnalyticsSource(
  identity: AnalyticsIdentity,
  opts: { admin: boolean; orgName?: string; agentLabel?: (id: string) => string | undefined; keyLabel?: KeyLabeler },
): AnalyticsSource {
  const title = opts.orgName ?? "Organization";
  return createHttpAnalyticsSource({
    key: `${opts.admin ? "org-admin" : "org-member"}:${identityKey(identity)}`,
    title,
    description: `Spend and requests across ${title}, by team, member, key, agent and model.`,
    base: opts.admin
      ? `${API}v1/admin/active-org/usage/analytics`
      : `${API}v1/usage/active-org/analytics`,
    fetchJson: fetchJsonWithAuth,
    valueDocsHref: VALUE_DOCS,
    fetchBlob: fetchBlobWithAuth,
    dimensions: [
      "workload_class",
      "tag",
      "model",
      "provider",
      "api_key",
      "user",
      "team",
      "agent",
    ],
    filterKeys: ["model", "provider", "apiKeyId", "userId", "teamId", "agentId", "tag"],
    supportsRequests: opts.admin,
    supportsCostToServe: opts.admin,
    labelFor: (dimension, key) => {
      if (dimension === "api_key") return opts.keyLabel?.(key);
      if (dimension === "agent") return opts.agentLabel?.(key);
      return undefined;
    },
  });
}

export interface MyTeam {
  id: number;
  public_id: string;
  organization_id: number;
  name: string;
  slug: string;
  role: string;
  // Structure, so a picker can show where the team sits.
  parent_id?: number | null;
  kind_key?: string;
  kind_label?: string;
  depth?: number;
  path_names?: string[];
  path_slug?: string;
}

/** "Engineering / Platform / Robot Control" — the name alone when the team is top-level. */
export function teamPathLabel(team: { name: string; path_names?: string[] }): string {
  return team.path_names && team.path_names.length > 1 ? team.path_names.join(" / ") : team.name;
}

/**
 * The teams the caller is on. Defaults to the active organization (the member
 * analytics picker); pass organizationId to ask about another organization the
 * caller belongs to, which is what the key-creation form needs — a key's payer
 * can be an organization the browser has not switched to, and its team has to
 * come from the payer. The server refuses an organization the caller is not a
 * member of with 403 rather than answering an empty list.
 */
export const analyticsTeamsService = {
  myTeams: async (organizationId?: number): Promise<MyTeam[]> => {
    const res = await fetchJsonWithAuth<{ data: MyTeam[] }>(
      organizationId
        ? `${API}v1/usage/me/teams?organization_id=${organizationId}`
        : `${API}v1/usage/me/teams`,
    );
    return res.data ?? [];
  },
};

/**
 * Probes the member-facing organization surface. It answers only for the
 * platform default org (403 elsewhere), so the page hides the Organization
 * scope from members of other orgs rather than showing a wall of errors.
 */
export async function orgMemberAnalyticsAvailable(): Promise<boolean> {
  try {
    const today = new Date().toISOString().slice(0, 10);
    await fetchJsonWithAuth(
      `${API}v1/usage/active-org/analytics/summary?start_date=${today}&end_date=${today}`,
    );
    return true;
  } catch (error) {
    if (error instanceof ApiError && error.status === 403) return false;
    throw error;
  }
}
