import { describe, expect, it, vi } from "vitest";
import {
  MEMBER_DRAG_TYPE,
  type MoveApi,
  addableMembers,
  errorText,
  isTeamOwner,
  performMove,
  readMemberDrag,
} from "./team-membership";
import type { OrgTeam, OrgTeamMember } from "@/services/admin-service";

const team = (over: Partial<OrgTeam> = {}): OrgTeam => ({
  id: "team_1",
  internal_id: 1,
  organization_id: 1,
  name: "Jan",
  slug: "jan",
  description: "",
  owner_id: 99670,
  member_count: 2,
  archived: false,
  created_at: "2026-09-16T16:39:13Z",
  parent_id: null,
  kind_id: 3,
  kind: null,
  depth: 0,
  path_ids: [],
  path_names: [],
  path_slug: "",
  children_count: 0,
  descendant_member_count: 0,
  ...over,
});

const rosterMember = (over: Partial<OrgTeamMember> = {}): OrgTeamMember => ({
  id: "tm_1",
  team_id: 1,
  user_id: 23,
  email: "casey@example.com",
  name: "casey ngo",
  role: "admin",
  joined_at: "2026-09-16T16:40:00Z",
  ...over,
});

const orgMember = (user_id: number, name: string): OrganizationMember => ({
  id: `om_${user_id}`,
  internal_id: user_id,
  organization_id: 1,
  user_id,
  role: "member",
  name,
  email: `${name.toLowerCase()}@corp.test`,
  joined_at: "2026-09-16T00:00:00Z",
  created_at: "2026-09-16T00:00:00Z",
  updated_at: "2026-09-16T00:00:00Z",
});

// A DataTransfer stand-in: the node test environment has no DOM, and only
// getData is read.
function dataTransfer(entries: Record<string, string>): DataTransfer {
  return { getData: (type: string) => entries[type] ?? "" } as unknown as DataTransfer;
}

describe("isTeamOwner", () => {
  it("is true for the team's recorded owner", () => {
    // James Dam (99670) owns Jan on prod; his roster row is read-only because
    // the backend refuses a role change or removal through the member endpoint.
    expect(isTeamOwner(team(), 99670)).toBe(true);
  });

  it("is false for anyone else on the team", () => {
    expect(isTeamOwner(team(), 23)).toBe(false);
  });

  it("is false when the team has no owner recorded", () => {
    expect(isTeamOwner(team({ owner_id: null }), 99670)).toBe(false);
  });

  it("is false when the team is missing", () => {
    expect(isTeamOwner(undefined, 99670)).toBe(false);
  });
});

describe("addableMembers", () => {
  const pool = [orgMember(23, "Casey"), orgMember(99670, "James"), orgMember(1129, "Alan")];

  it("excludes people already on the roster", () => {
    const out = addableMembers(pool, [rosterMember({ user_id: 23 })]);
    expect(out.map((m) => m.user_id)).toEqual([1129, 99670]);
  });

  it("offers the whole organization when the team is empty", () => {
    expect(addableMembers(pool, []).map((m) => m.user_id).sort()).toEqual([23, 1129, 99670].sort());
  });

  it("treats a roster that has not loaded as empty rather than excluding everyone", () => {
    // null is "not loaded yet", not "nobody is on this team" — filtering the
    // pool to nothing there would silently disable the control.
    expect(addableMembers(pool, null)).toHaveLength(3);
  });

  it("sorts by display name so the picker is scannable", () => {
    expect(addableMembers(pool, []).map((m) => m.name)).toEqual(["Alan", "Casey", "James"]);
  });
});

describe("readMemberDrag", () => {
  it("reads a payload this table wrote", () => {
    expect(readMemberDrag(dataTransfer({ [MEMBER_DRAG_TYPE]: '{"teamId":5,"userId":23}' }))).toEqual({
      teamId: 5,
      userId: 23,
    });
  });

  it("ignores a drag from outside the table", () => {
    // Dragging a file or a text selection onto a team row must not move anyone.
    expect(readMemberDrag(dataTransfer({ "text/plain": "casey" }))).toBeNull();
  });

  it("ignores malformed JSON rather than throwing into the drop handler", () => {
    expect(readMemberDrag(dataTransfer({ [MEMBER_DRAG_TYPE]: "{not json" }))).toBeNull();
  });

  it("ignores a payload whose ids are not numbers", () => {
    expect(readMemberDrag(dataTransfer({ [MEMBER_DRAG_TYPE]: '{"teamId":"5","userId":23}' }))).toBeNull();
  });

  it("is null when there is no dataTransfer at all", () => {
    expect(readMemberDrag(null)).toBeNull();
  });
});

describe("performMove", () => {
  /** A destination roster containing exactly the given user ids. */
  const destination = (userIds: number[]) =>
    vi.fn(async () => ({ data: userIds.map((user_id) => rosterMember({ user_id, role: "admin" })) }));

  it("adds to the destination before removing from the source", async () => {
    const calls: string[] = [];
    const api: MoveApi = {
      listMembers: destination([]),
      upsertMember: vi.fn(async (t, u, r) => {
        calls.push(`add:${t}:${u}:${r}`);
      }),
      removeMember: vi.fn(async (t, u) => {
        calls.push(`remove:${t}:${u}`);
      }),
    };
    expect(await performMove(api, 5, 3, 23, "admin")).toBe("moved");
    expect(calls).toEqual(["add:3:23:admin", "remove:5:23"]);
  });

  it("leaves the source membership intact when the add fails", async () => {
    // The failure that matters: if the destination refuses, removing anyway
    // would drop the person from both teams.
    const removeMember = vi.fn(async () => undefined);
    const api: MoveApi = {
      listMembers: destination([]),
      upsertMember: vi.fn(async () => {
        throw new Error("org membership required");
      }),
      removeMember,
    };
    await expect(performMove(api, 5, 3, 23, "member")).rejects.toThrow("org membership required");
    expect(removeMember).not.toHaveBeenCalled();
  });

  it("carries the member's role to the destination team", async () => {
    const upsertMember = vi.fn(async () => undefined);
    await performMove(
      { listMembers: destination([]), upsertMember, removeMember: vi.fn(async () => undefined) },
      1,
      2,
      77,
      "admin",
    );
    expect(upsertMember).toHaveBeenCalledWith(2, 77, "admin");
  });

  it("does not touch the destination role when the member is already on that team", async () => {
    // Membership is many-to-many. Upserting here with the SOURCE role would
    // silently overwrite the role the destination granted — demoting an admin
    // or promoting a member — while reporting only that they had moved.
    const upsertMember = vi.fn(async () => undefined);
    const removeMember = vi.fn(async () => undefined);
    const outcome = await performMove(
      { listMembers: destination([23]), upsertMember, removeMember },
      5,
      3,
      23,
      "member",
    );
    expect(outcome).toBe("left-source");
    expect(upsertMember).not.toHaveBeenCalled();
    expect(removeMember).toHaveBeenCalledWith(5, 23);
  });

  it("still moves someone whose id only resembles a destination member", async () => {
    const upsertMember = vi.fn(async () => undefined);
    await performMove(
      { listMembers: destination([230, 2]), upsertMember, removeMember: vi.fn(async () => undefined) },
      5,
      3,
      23,
      "member",
    );
    expect(upsertMember).toHaveBeenCalledWith(3, 23, "member");
  });

  it("treats a destination roster with no data as empty rather than throwing", async () => {
    const upsertMember = vi.fn(async () => undefined);
    await performMove(
      {
        listMembers: vi.fn(async () => ({ data: undefined as unknown as OrgTeamMember[] })),
        upsertMember,
        removeMember: vi.fn(async () => undefined),
      },
      5,
      3,
      23,
      "member",
    );
    expect(upsertMember).toHaveBeenCalledWith(3, 23, "member");
  });
});

describe("errorText", () => {
  it("prefers the server's message so a 400 explains itself", () => {
    expect(errorText({ message: "the team owner's role cannot be changed here" })).toBe(
      "the team owner's role cannot be changed here",
    );
  });

  it("falls back for a value carrying no message", () => {
    expect(errorText({})).toBe("Something went wrong");
    expect(errorText(null)).toBe("Something went wrong");
  });
});
