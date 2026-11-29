// The Analytics page's answer to a URL that asks for the organization scope a
// member does not have — a legacy redirect (`/usage/*`, `/leaderboard`,
// `/organization-usage`) or an old bookmark, in an organization that has opted
// OUT of member usage transparency. The page lands them on their own usage
// instead of a notice. Pure, so the wiring is testable without the route.

export interface ScopeRedirectInput {
  /** The URL names the active organization (or none), so the page's answer applies to it. */
  contextMatches: boolean;
  /** The scope the URL asked for, if it named one. */
  requestedScope: "me" | "team" | "org" | undefined;
  /** The member probe's answer: null while unknown, false when the server said 403. */
  memberOrgAvailable: boolean | null;
  /** A member drill-down page pins the org scope itself and is not redirected. */
  memberId: string | undefined;
}

/** True when the page must replace `scope=org` with `scope=me`. */
export function shouldFallBackToOwnUsage({ contextMatches, requestedScope, memberOrgAvailable, memberId }: ScopeRedirectInput): boolean {
  return contextMatches && requestedScope === "org" && memberOrgAvailable === false && !memberId;
}
