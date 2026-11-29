import { createHttpInsightsSource, type InsightsSource } from "@tokamak/analytics";

import { fetchJsonWithAuth } from "@/lib/api-client";
import type { AnalyticsIdentity, AnalyticsTeamRef } from "@/services/analytics-service";

declare const TOKAMAK_API_BASE_URL: string;

const API = TOKAMAK_API_BASE_URL;

// Insights (formerly Insights) is an ORGANISATION-ADMINISTRATOR view. The server mounts it on the
// organization-admin analytics surface only (gateway gate
// org.usage_limits.manage) plus, aggregates only, the platform level, and the
// organisation has to switch the `insights` feature on (off by default, toggled
// from the platform console; the routes answer 403 `insights_disabled` otherwise).
// The organization, team and member scopes are the admin surface narrowed by a
// pinned filter; the caller's own sessions use the member-facing mount, where
// the server pins the scope to the caller:
//
//   org     /v1/admin/active-org/usage/analytics/{activity/*,sessions*}
//   team    same surface pinned to team_id
//   member  same surface pinned to user_id (a roster member's numeric id)
//   mine    /v1/usage/me/analytics/{activity/*,sessions*} (no user_id sent)
//
// Never pin user_id from the signed-in identity: `useAuth().user.id` is the
// OIDC subject (a UUID), and core's user_id filter is the numeric user id, so
// such a pin answers 400 "user_id must be a numeric user id".

function identityKey(identity: AnalyticsIdentity): string {
  return `u${identity.userId}:o${identity.organizationId ?? 0}`;
}

/**
 * The caller's OWN sessions through the member-facing mount
 * (`/v1/usage/me/analytics/{activity/*,sessions*}`, core's MeInsightsSurface).
 * No permission beyond sign-in: the server pins the scope to the caller inside
 * their active organization, whose `insights` switch still applies. Home and
 * the Insights page's "My sessions" scope read it.
 * Members, series and regenerate are not mounted there, so this source omits them.
 */
export function myInsightsSource(identity: AnalyticsIdentity): InsightsSource {
  const source = createHttpInsightsSource({
    key: `insights:my:${identityKey(identity)}`,
    title: "Your sessions",
    description: "Your coding-tool sessions launched through Tokamak.",
    base: `${API}v1/usage/me/analytics`,
    fetchJson: fetchJsonWithAuth,
    filterKeys: ["model", "apiKeyId", "client"],
    supportsSessions: true,
  });
  const { members: _members, series: _series, insights: _insights, digest, ...mounted } = source;
  // The member mount has no /activity/digest/regenerate; a regenerate flag
  // would 404, so it is dropped here rather than sent.
  return { ...mounted, digest: digest ? (query, tzOffset, _regenerate, signal) => digest(query, tzOffset, false, signal) : undefined };
}

/** One team, through the admin surface pinned to it. The `admin` option is kept for call-site symmetry; there is no member variant. */
export function teamInsightsSource(identity: AnalyticsIdentity, team: AnalyticsTeamRef, opts: { admin: boolean; includeDescendants?: boolean } = { admin: true }): InsightsSource {
  return createHttpInsightsSource({
    key: `insights:org-team:${team.id}${opts.includeDescendants ? ":subtree" : ""}:${identityKey(identity)}`,
    extraParams: opts.includeDescendants ? { include_descendants: "true" } : undefined,
    title: team.name,
    description: `Sessions of ${team.name}'s members.`,
    base: `${API}v1/admin/active-org/usage/analytics`,
    fetchJson: fetchJsonWithAuth,
    filterKeys: ["model", "apiKeyId", "userId", "client"],
    supportsSessions: true,
    pinnedFilters: { teamId: String(team.id) },
  });
}

export function orgInsightsSource(identity: AnalyticsIdentity, opts: { admin?: boolean; orgName?: string } = {}): InsightsSource {
  const title = opts.orgName ?? "Organization";
  return createHttpInsightsSource({
    key: `insights:org-admin:${identityKey(identity)}`,
    title,
    description: `Who is coding through Tokamak across ${title}, and when.`,
    base: `${API}v1/admin/active-org/usage/analytics`,
    fetchJson: fetchJsonWithAuth,
    filterKeys: ["model", "apiKeyId", "userId", "teamId", "client"],
    supportsSessions: true,
  });
}

/** One member of the active organisation, through the admin surface pinned to them. */
export function memberInsightsSource(identity: AnalyticsIdentity, member: { id: number; name: string }, _opts: { admin: boolean } = { admin: true }): InsightsSource {
  return createHttpInsightsSource({
    key: `insights:org-admin:member:${member.id}:${identityKey(identity)}`,
    title: member.name,
    description: `${member.name}'s coding-tool sessions.`,
    base: `${API}v1/admin/active-org/usage/analytics`,
    fetchJson: fetchJsonWithAuth,
    filterKeys: ["model", "apiKeyId"],
    supportsSessions: true,
    pinnedFilters: { userId: String(member.id) },
  });
}
