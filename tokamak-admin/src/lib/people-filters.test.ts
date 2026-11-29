import { describe, expect, it } from "vitest";
import { defaultParseSearch, defaultStringifySearch } from "@tanstack/react-router";

import {
  clearAdvancedFilters,
  isFiltered,
  isPlatformStaff,
  patchSearch,
  toListParams,
  togglePlatformStaff,
  validatePeopleSearch,
  type PeopleSearch,
} from "./people-filters";

// Through the router's real serializer, the way a shared link or a reload
// would carry it.
function roundTrip(s: PeopleSearch): PeopleSearch {
  const url = defaultStringifySearch(s as Record<string, unknown>);
  return validatePeopleSearch(defaultParseSearch(url));
}

describe("People filters in the URL", () => {
  const full: PeopleSearch = {
    q: "ava",
    activity: "idle_14d",
    status: "enabled",
    individuals: true,
    sort: "name",
    window: "7d",
    page: 2,
    org: "org_acme",
    team: "team_eng",
    subteams: true,
    org_role: "owner,admin",
    platform_role: "admin,none",
  };

  it("survives the URL unchanged", () => {
    expect(roundTrip(full)).toEqual(full);
    expect(roundTrip({})).toEqual({});
  });

  it("keeps numeric org and team references as strings", () => {
    expect(roundTrip({ org: "12", team: "34" })).toEqual({ org: "12", team: "34" });
    // TanStack parses a bare ?org=12 as a number.
    expect(validatePeopleSearch({ org: 12, team: 34 })).toEqual({ org: "12", team: "34" });
  });

  it("drops values the backend would refuse", () => {
    expect(
      validatePeopleSearch({
        activity: "bogus",
        status: "maybe",
        sort: "random",
        window: "1y",
        page: -1,
        org_role: "owner,manager,ADMIN",
        platform_role: "admin,adm'in, none",
        team: "team_eng", // no org: a team means nothing on its own
      }),
    ).toEqual({ org_role: "owner,admin", platform_role: "admin,none" });
  });

  it("maps to the API query", () => {
    expect(toListParams(full, 20)).toEqual({
      limit: 20,
      offset: 40,
      search: "ava",
      enabled: true,
      activity: "idle_14d",
      personalOnly: true,
      sort: "name",
      window: "7d",
      orgId: "org_acme",
      teamId: "team_eng",
      includeDescendants: true,
      orgRoles: ["owner", "admin"],
      platformRoles: ["admin", "none"],
    });
    const bare = toListParams({}, 20);
    expect(bare.orgId).toBeUndefined();
    expect(bare.teamId).toBeUndefined();
    expect(bare.orgRoles).toEqual([]);
  });

  it("changing the organization drops its team and resets paging", () => {
    expect(patchSearch(full, { org: "org_globex" })).toEqual({
      ...full,
      org: "org_globex",
      team: undefined,
      subteams: undefined,
      page: undefined,
    } as PeopleSearch);
    const next = patchSearch(full, { org: "org_globex" });
    expect("team" in next).toBe(false);
    expect("page" in next).toBe(false);
    expect(patchSearch(full, { page: 3 }).page).toBe(3);
  });

  it("Clear all removes only the Advanced filters", () => {
    expect(clearAdvancedFilters(full)).toEqual({
      q: "ava",
      activity: "idle_14d",
      status: "enabled",
      individuals: true,
      sort: "name",
      window: "7d",
    });
  });

  it("the Platform staff chip toggles owner+admin", () => {
    const on = togglePlatformStaff({});
    expect(on.platform_role).toBe("owner,admin");
    expect(isPlatformStaff(on)).toBe(true);
    expect(isPlatformStaff({ platform_role: "admin,owner" })).toBe(true);
    expect(isPlatformStaff({ platform_role: "admin" })).toBe(false);
    expect(togglePlatformStaff(on).platform_role).toBeUndefined();
  });

  it("Show disabled lives in the URL, only with an organization", () => {
    const on: PeopleSearch = { org: "org_acme", show_disabled: true };
    expect(roundTrip(on)).toEqual(on);
    expect(toListParams(on, 20).includeDisabled).toBe(true);
    expect(toListParams({ org: "org_acme" }, 20).includeDisabled).toBeUndefined();
    // Without an organization it means nothing and is dropped.
    expect(validatePeopleSearch({ show_disabled: "true" })).toEqual({});
    expect(toListParams({ show_disabled: true }, 20).includeDisabled).toBeUndefined();
    expect(clearAdvancedFilters(on)).toEqual({});
  });

  it("knows when the view is filtered (the tile shows 'of N')", () => {
    expect(isFiltered({ sort: "name", window: "7d", page: 1 })).toBe(false);
    expect(isFiltered({ org: "org_acme" })).toBe(true);
    expect(isFiltered({ platform_role: "none" })).toBe(true);
  });
});
