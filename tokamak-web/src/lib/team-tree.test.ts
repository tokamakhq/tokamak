import { describe, expect, it } from "vitest";
import type { OrgTeam } from "@/services/admin-service";
import {
  MAX_TEAM_DEPTH,
  buildTeamTree,
  canAddChild,
  depthOf,
  descendantsOf,
  flattenTree,
  pathOf,
  rollUpUsage,
  subtreeHeight,
  subtreeIds,
  suggestedKindKey,
  validMoveTargets,
} from "./team-tree";

const team = (internal_id: number, name: string, parent_id: number | null = null, extra: Partial<OrgTeam> = {}): OrgTeam => ({
  id: `team_${internal_id}`,
  internal_id,
  organization_id: 1,
  name,
  slug: name.toLowerCase().replace(/[^a-z0-9]+/g, "-"),
  description: "",
  owner_id: null,
  member_count: 1,
  archived: false,
  created_at: "2026-09-21T00:00:00Z",
  parent_id,
  kind_id: 3,
  kind: null,
  depth: 0,
  path_ids: [],
  path_names: [],
  path_slug: "",
  children_count: 0,
  descendant_member_count: 1,
  ...extra,
});

//  Engineering (1)
//  ├── Platform (2)
//  │   ├── Robot Control (3)
//  │   └── Brain (4)
//  └── Product (5)
//      └── Jan (6)
//  Business (7)
//  Overall (8)
const fixture = () => [
  team(1, "Engineering"),
  team(2, "Platform", 1),
  team(3, "Robot Control", 2),
  team(4, "Brain", 2),
  team(5, "Product", 1),
  team(6, "Jan", 5),
  team(7, "Business"),
  team(8, "Overall"),
];

const ids = (teams: OrgTeam[]) => teams.map((t) => t.internal_id);

describe("buildTeamTree", () => {
  it("sorts roots and siblings by name and indexes children", () => {
    const tree = buildTeamTree(fixture());
    expect(ids(tree.roots)).toEqual([7, 1, 8]);
    expect(ids(tree.children.get(1) ?? [])).toEqual([2, 5]);
    expect(ids(tree.children.get(2) ?? [])).toEqual([4, 3]);
  });
  it("treats a team whose parent is missing as a root", () => {
    const tree = buildTeamTree([team(3, "Robot Control", 2)]);
    expect(ids(tree.roots)).toEqual([3]);
    expect(depthOf(tree, 3)).toBe(0);
  });
});

describe("descendants, subtree and paths", () => {
  const tree = buildTeamTree(fixture());
  it("lists every descendant depth-first, excluding the team", () => {
    expect(ids(descendantsOf(tree, 1))).toEqual([2, 4, 3, 5, 6]);
    expect(subtreeIds(tree, 2)).toEqual([2, 4, 3]);
    expect(subtreeIds(tree, 8)).toEqual([8]);
  });
  it("computes the path from the tree when the server sent none", () => {
    expect(pathOf(tree, 3)).toEqual(["Engineering", "Platform", "Robot Control"]);
    expect(pathOf(tree, 7)).toEqual(["Business"]);
    expect(pathOf(tree, 99)).toEqual([]);
  });
  it("prefers the server path when present", () => {
    const t = buildTeamTree([team(3, "Robot Control", null, { path_names: ["A", "B", "Robot Control"] })]);
    expect(pathOf(t, 3)).toEqual(["A", "B", "Robot Control"]);
  });
  it("measures depth and subtree height", () => {
    expect(depthOf(tree, 3)).toBe(2);
    expect(subtreeHeight(tree, 1)).toBe(3);
    expect(subtreeHeight(tree, 8)).toBe(1);
  });
});

describe("flattenTree", () => {
  const tree = buildTeamTree(fixture());
  it("interleaves each parent with its open subtree in reading order", () => {
    const all = flattenTree(tree, () => true);
    expect(all.map((n) => `${n.depth}:${n.team.internal_id}`)).toEqual(["0:7", "0:1", "1:2", "2:4", "2:3", "1:5", "2:6", "0:8"]);
    expect(all.find((n) => n.team.internal_id === 1)?.hasChildren).toBe(true);
    expect(all.find((n) => n.team.internal_id === 8)?.hasChildren).toBe(false);
  });
  it("hides the descendants of a closed node", () => {
    const rows = flattenTree(tree, (id) => id !== 2);
    expect(rows.map((n) => n.team.internal_id)).toEqual([7, 1, 2, 5, 6, 8]);
  });
  it("lets the caller order siblings", () => {
    const rows = flattenTree(tree, () => false, (s) => [...s].sort((a, b) => b.internal_id - a.internal_id));
    expect(rows.map((n) => n.team.internal_id)).toEqual([8, 7, 1]);
  });
});

describe("rollUpUsage", () => {
  it("sums each team's own figures with every descendant's", () => {
    const tree = buildTeamTree(fixture());
    const direct: Record<number, { requests: number; tokens: number; cost: number }> = {
      3: { requests: 10, tokens: 100, cost: 5 },
      4: { requests: 2, tokens: 20, cost: 1 },
      6: { requests: 1, tokens: 10, cost: 0.5 },
      2: { requests: 1, tokens: 1, cost: 0.25 }, // a key attributed to the sub-department itself
    };
    const totals = rollUpUsage(tree, (id) => direct[id] ?? null);
    expect(totals.get(2)).toEqual({ requests: 13, tokens: 121, cost: 6.25 });
    expect(totals.get(1)).toEqual({ requests: 14, tokens: 131, cost: 6.75 });
    expect(totals.get(3)).toEqual(direct[3]);
    expect(totals.get(7)).toEqual({ requests: 0, tokens: 0, cost: 0 });
  });
});

describe("suggestedKindKey", () => {
  it("proposes a sub-department under a department and a team elsewhere", () => {
    expect(suggestedKindKey("department")).toBe("sub_department");
    expect(suggestedKindKey("sub_department")).toBe("team");
    expect(suggestedKindKey(null)).toBe("team");
  });
});

describe("validMoveTargets and canAddChild", () => {
  it("excludes the team, its descendants and archived teams", () => {
    const teams = fixture();
    teams.push(team(9, "Archived", null, { archived: true }));
    const tree = buildTeamTree(teams);
    const targets = validMoveTargets(tree, 1);
    expect([...targets].sort()).toEqual([7, 8]);
    expect(validMoveTargets(tree, 4).has(5)).toBe(true);
    expect(validMoveTargets(tree, 4).has(4)).toBe(false);
  });
  it("respects the depth cap for the moved subtree", () => {
    // Chain 10 -> 11 -> 12 -> 13 and a two-level subtree 20 -> 21.
    const tree = buildTeamTree([team(10, "a"), team(11, "b", 10), team(12, "c", 11), team(13, "d", 12), team(20, "x"), team(21, "y", 20)]);
    const targets = validMoveTargets(tree, 20);
    expect(targets.has(12)).toBe(true); // depth 2 + 1 + height 2 = 5
    expect(targets.has(13)).toBe(false); // would be six levels
    expect(MAX_TEAM_DEPTH).toBe(5);
    expect(canAddChild(tree, 13)).toBe(true); // 13 is at depth 3; a child sits at depth 4 (fifth level)
    const deeper = buildTeamTree([team(10, "a"), team(11, "b", 10), team(12, "c", 11), team(13, "d", 12), team(14, "e", 13)]);
    expect(canAddChild(deeper, 14)).toBe(false);
    expect(canAddChild(deeper, null)).toBe(true);
  });
});
