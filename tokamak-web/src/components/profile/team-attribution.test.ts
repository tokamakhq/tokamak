import { describe, expect, it } from "vitest";
import type { MyTeam } from "@/services/analytics-service";
import {
  decideTeam,
  teamAttribution,
  teamDecisionBlocks,
  teamNameOrganizations,
} from "./team-attribution";

const team = (id: number, organization_id: number, name = `Team ${id}`): MyTeam => ({
  id,
  public_id: `team_${id}`,
  organization_id,
  name,
  slug: name.toLowerCase().replace(/\s+/g, "-"),
  role: "member",
});

describe("decideTeam — the creation-time question", () => {
  it("blocks while teams are loading so a fast click cannot skip the auto-select", () => {
    const decision = decideTeam(null, null, false);
    expect(decision.kind).toBe("loading");
    expect(teamDecisionBlocks(decision)).toBe(true);
  });
  it("lets the form proceed unattributed when the lookup failed", () => {
    const decision = decideTeam(null, null, true);
    expect(decision).toEqual({ kind: "unavailable", teamId: 0 });
    expect(teamDecisionBlocks(decision)).toBe(false);
  });
  it("answers for the user when there is nothing to choose", () => {
    expect(decideTeam([], null, false)).toEqual({ kind: "none", teamId: 0 });
    expect(decideTeam([team(7, 1)], null, false)).toEqual({ kind: "single", teamId: 7 });
  });
  it("with one team, an explicit decline sticks instead of snapping back to the team", () => {
    const decision = decideTeam([team(7, 1)], 0, false);
    expect(decision).toEqual({ kind: "declined", teamId: 0 });
    expect(teamDecisionBlocks(decision)).toBe(false);
  });
  it("with several teams, an untouched select is not an answer", () => {
    const teams = [team(7, 1), team(8, 1)];
    const undecided = decideTeam(teams, null, false);
    expect(undecided.kind).toBe("undecided");
    expect(teamDecisionBlocks(undecided)).toBe(true);
    expect(decideTeam(teams, 0, false)).toEqual({ kind: "declined", teamId: 0 });
    expect(decideTeam(teams, 8, false)).toEqual({ kind: "chosen", teamId: 8 });
    expect(teamDecisionBlocks(decideTeam(teams, 0, false))).toBe(false);
  });
});

describe("teamAttribution — what an existing key reports", () => {
  const teams = [team(7, 1, "Infra"), team(7, 2, "Other org's 7"), team(9, 1, "Research")];
  it("reads a stored team as fixed and names it within the key's own organization", () => {
    expect(
      teamAttribution({ default_team_id: 7, attributed_team_id: 7, organization_id: 1 }, teams),
    ).toEqual({ mode: "fixed", teamId: 7, name: "Infra" });
    expect(
      teamAttribution({ default_team_id: 7, attributed_team_id: 7, organization_id: 2 }, teams),
    ).toEqual({ mode: "fixed", teamId: 7, name: "Other org's 7" });
  });
  it("reads an attributed team with no stored one as derived from membership", () => {
    expect(
      teamAttribution({ attributed_team_id: 9, organization_id: 1 }, teams),
    ).toEqual({ mode: "derived", teamId: 9, name: "Research" });
  });
  it("leaves the name out rather than guessing when the team is not in the roster", () => {
    expect(
      teamAttribution({ attributed_team_id: 42, organization_id: 1 }, teams),
    ).toEqual({ mode: "derived", teamId: 42, name: undefined });
  });
  it("reports no attribution when auth reports neither field, including a pre-field auth service", () => {
    expect(teamAttribution({ organization_id: 1 }, teams)).toEqual({ mode: "none" });
    expect(teamAttribution({ attributed_team_id: 0, organization_id: 1 }, teams)).toEqual({ mode: "none" });
  });
  it("trusts a stored team even when an older auth service omits attributed_team_id", () => {
    expect(teamAttribution({ default_team_id: 9, organization_id: 1 }, teams)).toEqual({
      mode: "fixed",
      teamId: 9,
      name: "Research",
    });
  });
});

describe("teamNameOrganizations", () => {
  it("covers the active organization and every payer among the keys, once each", () => {
    expect(
      teamNameOrganizations(
        [{ organization_id: 3 }, { organization_id: 1 }, { organization_id: 3 }, {}],
        1,
      ),
    ).toEqual([1, 3]);
    expect(teamNameOrganizations([{ organization_id: 2 }], null)).toEqual([2]);
  });
});
