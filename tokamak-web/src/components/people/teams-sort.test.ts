import { describe, expect, it } from "vitest";
import type { BreakdownRow } from "@tokamak/analytics";
import type { OrgTeam } from "@/services/admin-service";
import {
  DEFAULT_SORT,
  NO_USAGE_SORT,
  type TeamSort,
  effectiveSort,
  initialDirection,
  nextSort,
  readSort,
  sortSearch,
  sortTeams,
  unitCostOf,
} from "./teams-sort";

const team = (internal_id: number, name: string, member_count = 3): OrgTeam => ({
  id: `team_${internal_id}`,
  internal_id,
  organization_id: 1,
  name,
  slug: name.toLowerCase().replace(/[^a-z0-9]+/g, "-"),
  description: "",
  owner_id: null,
  member_count,
  archived: false,
  created_at: "2026-09-16T00:00:00Z",
  parent_id: null,
  kind_id: 3,
  kind: null,
  depth: 0,
  path_ids: [],
  path_names: [],
  path_slug: "",
  children_count: 0,
  descendant_member_count: 0,
});

/** A breakdown row as the analytics API returns it: cost is a string. */
const row = (cost: number, requests: number, tokens: number): BreakdownRow =>
  ({ key: "", request_count: requests, total_tokens: tokens, estimated_cost_usd: String(cost) }) as unknown as BreakdownRow;

const usage = (entries: Record<number, BreakdownRow>) =>
  new Map(Object.entries(entries).map(([k, v]) => [k, v]));

const names = (teams: OrgTeam[]) => teams.map((t) => t.name);

describe("readSort", () => {
  it("defaults to usage, highest first", () => {
    // The page answers "where is the spend going" before anything else.
    expect(readSort({})).toEqual({ key: "usage", direction: "desc" });
  });

  it("reads an explicit column and direction", () => {
    expect(readSort({ sort: "name", dir: "desc" })).toEqual({ key: "name", direction: "desc" });
  });

  it("gives a named column its natural direction when none is given", () => {
    expect(readSort({ sort: "name" })).toEqual({ key: "name", direction: "asc" });
    expect(readSort({ sort: "tokens" })).toEqual({ key: "tokens", direction: "desc" });
  });

  it("falls back to the default for an unknown column or direction", () => {
    expect(readSort({ sort: "salary" })).toEqual(DEFAULT_SORT);
    expect(readSort({ sort: "name", dir: "sideways" })).toEqual({ key: "name", direction: "asc" });
  });
});

describe("sortSearch", () => {
  it("writes nothing for the default, so a plain link stays clean", () => {
    expect(sortSearch(DEFAULT_SORT)).toEqual({ sort: undefined, dir: undefined });
  });

  it("omits a direction that is already the column's natural one", () => {
    expect(sortSearch({ key: "name", direction: "asc" })).toEqual({ sort: "name", dir: undefined });
  });

  it("writes the direction when it is the reverse", () => {
    expect(sortSearch({ key: "name", direction: "desc" })).toEqual({ sort: "name", dir: "desc" });
    expect(sortSearch({ key: "usage", direction: "asc" })).toEqual({ sort: "usage", dir: "asc" });
  });

  it("round-trips through readSort", () => {
    for (const s of [
      { key: "usage", direction: "asc" },
      { key: "name", direction: "desc" },
      { key: "tokens", direction: "desc" },
      { key: "unit", direction: "asc" },
      DEFAULT_SORT,
    ] as TeamSort[]) {
      const patch = sortSearch(s);
      expect(readSort({ sort: patch.sort, dir: patch.dir })).toEqual(s);
    }
  });
});

describe("nextSort", () => {
  it("starts a new column in its natural direction", () => {
    expect(nextSort({ key: "usage", direction: "desc" }, "name")).toEqual({ key: "name", direction: "asc" });
    expect(nextSort({ key: "name", direction: "asc" }, "usage")).toEqual({ key: "usage", direction: "desc" });
  });

  it("flips the column that is already active", () => {
    expect(nextSort({ key: "usage", direction: "desc" }, "usage")).toEqual({ key: "usage", direction: "asc" });
    expect(nextSort({ key: "usage", direction: "asc" }, "usage")).toEqual({ key: "usage", direction: "desc" });
  });
});

describe("effectiveSort", () => {
  const both = { canViewUsage: true, advanced: true };

  it("keeps a sort the caller can see", () => {
    expect(effectiveSort({ key: "usage", direction: "desc" }, both)).toEqual({ key: "usage", direction: "desc" });
  });

  it("falls back to name when usage figures are restricted", () => {
    // Ordering by a column that reads "Restricted" in every row would be an
    // order over nothing.
    expect(effectiveSort({ key: "usage", direction: "desc" }, { canViewUsage: false, advanced: true })).toEqual(NO_USAGE_SORT);
    expect(effectiveSort({ key: "tokens", direction: "desc" }, { canViewUsage: false, advanced: true })).toEqual(NO_USAGE_SORT);
  });

  it("falls back when a shared URL names an Advanced-only column in Simple", () => {
    expect(effectiveSort({ key: "tokens", direction: "desc" }, { canViewUsage: true, advanced: false })).toEqual(DEFAULT_SORT);
    expect(effectiveSort({ key: "unit", direction: "asc" }, { canViewUsage: false, advanced: false })).toEqual(NO_USAGE_SORT);
  });

  it("leaves name alone in every combination", () => {
    for (const ctx of [both, { canViewUsage: false, advanced: false }]) {
      expect(effectiveSort({ key: "name", direction: "desc" }, ctx)).toEqual({ key: "name", direction: "desc" });
    }
  });
});

describe("unitCostOf", () => {
  it("is null for a team that made no requests, never a divide by zero", () => {
    expect(unitCostOf({ requests: 0, tokens: 0, cost: 0 })).toBeNull();
    expect(unitCostOf(null)).toBeNull();
  });

  it("is cost per request otherwise", () => {
    expect(unitCostOf({ requests: 4, tokens: 100, cost: 1 })).toBe(0.25);
  });
});

describe("sortTeams", () => {
  const brain = team(1, "Brain");
  const jan = team(2, "Jan");
  const infra = team(3, "Sigma");
  const teams = [brain, jan, infra];
  const figures = usage({
    1: row(5, 100, 900),
    2: row(20, 50, 4000),
    3: row(1, 10, 50),
  });

  it("puts the costliest team first by default", () => {
    expect(names(sortTeams(teams, DEFAULT_SORT, figures))).toEqual(["Jan", "Brain", "Sigma"]);
  });

  it("reverses on ascending", () => {
    expect(names(sortTeams(teams, { key: "usage", direction: "asc" }, figures))).toEqual(["Sigma", "Brain", "Jan"]);
  });

  it("sorts by name in both directions", () => {
    expect(names(sortTeams(teams, { key: "name", direction: "asc" }, figures))).toEqual(["Brain", "Jan", "Sigma"]);
    expect(names(sortTeams(teams, { key: "name", direction: "desc" }, figures))).toEqual(["Sigma", "Jan", "Brain"]);
  });

  it("sorts by tokens and by cost per request", () => {
    expect(names(sortTeams(teams, { key: "tokens", direction: "desc" }, figures))).toEqual(["Jan", "Brain", "Sigma"]);
    // Jan 20/50 = 0.40, Brain 5/100 = 0.05, Sigma 1/10 = 0.10
    expect(names(sortTeams(teams, { key: "unit", direction: "desc" }, figures))).toEqual(["Jan", "Sigma", "Brain"]);
  });

  it("sorts a team with no usage row LAST in both directions", () => {
    // "No figure for this team" is not "this team spent nothing"; ascending
    // order would otherwise open with unknowns pretending to be the cheapest.
    const partial = usage({ 1: row(5, 100, 900) });
    expect(names(sortTeams(teams, { key: "usage", direction: "desc" }, partial))).toEqual(["Brain", "Jan", "Sigma"]);
    expect(names(sortTeams(teams, { key: "usage", direction: "asc" }, partial))).toEqual(["Brain", "Jan", "Sigma"]);
  });

  it("breaks ties by name so the order does not shuffle between renders", () => {
    const tied = usage({ 1: row(3, 1, 1), 2: row(3, 1, 1), 3: row(3, 1, 1) });
    expect(names(sortTeams(teams, DEFAULT_SORT, tied))).toEqual(["Brain", "Jan", "Sigma"]);
  });

  it("orders by name while no usage has loaded at all", () => {
    // Every value is null before the breakdown lands; without the tie-break the
    // rows would be in API order and then jump.
    expect(names(sortTeams(teams, DEFAULT_SORT, new Map()))).toEqual(["Brain", "Jan", "Sigma"]);
  });

  it("does not mutate the array it was given", () => {
    const original = [...teams];
    sortTeams(teams, { key: "name", direction: "desc" }, figures);
    expect(teams).toEqual(original);
  });

  it("compares names case-insensitively", () => {
    const mixed = [team(4, "zeta"), team(5, "Alpha")];
    expect(names(sortTeams(mixed, { key: "name", direction: "asc" }, new Map()))).toEqual(["Alpha", "zeta"]);
  });
});

describe("initialDirection", () => {
  it("opens names A→Z and every figure high-first", () => {
    expect(initialDirection("name")).toBe("asc");
    for (const k of ["usage", "tokens", "unit"] as const) expect(initialDirection(k)).toBe("desc");
  });
});
