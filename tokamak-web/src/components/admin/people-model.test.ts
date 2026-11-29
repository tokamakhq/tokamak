import { describe, expect, it } from "vitest";

import {
  EMPTY_PEOPLE_FILTERS,
  activeMembersOnly,
  assignableRoles,
  filterPeople,
  memberLock,
  teamPathLabel,
  type PeopleActor,
} from "./people-model";

function member(id: number, role: OrganizationMember["role"], extra: Partial<OrganizationMember> = {}): OrganizationMember {
  return { id: `om_${id}`, internal_id: id, organization_id: 1, user_id: id, role, joined_at: "", created_at: "", updated_at: "", name: `User ${id}`, ...extra };
}

const owner = member(1, "admin", { is_owner: true });
const admin = member(2, "admin");
const admin2 = member(3, "admin");
const billing = member(4, "billing_admin");
const plain = member(5, "member");

const asOwner: PeopleActor = { userId: 1, isOwner: true, isAdmin: true };
const asAdmin: PeopleActor = { userId: 2, isOwner: false, isAdmin: true };
const asMember: PeopleActor = { userId: 5, isOwner: false, isAdmin: false };

describe("memberLock (the matrix, shared with core's authorizeMemberMutation)", () => {
  it("never lets anyone edit the owner row", () => {
    for (const actor of [asOwner, asAdmin, asMember]) expect(memberLock(actor, owner)).toBe("owner");
  });
  it("lets the owner act on admins and members", () => {
    for (const target of [admin, billing, plain]) expect(memberLock(asOwner, target)).toBeNull();
  });
  it("locks admin rows for another admin, with the owner-only reason", () => {
    expect(memberLock(asAdmin, admin2)).toBe("owner_only");
    expect(memberLock(asAdmin, billing)).toBeNull();
    expect(memberLock(asAdmin, plain)).toBeNull();
  });
  it("refuses acting on yourself", () => {
    expect(memberLock(asAdmin, admin)).toBe("self");
    expect(memberLock({ ...asMember, userId: 4 }, billing)).toBe("self");
  });
  it("locks every row for a member or billing admin", () => {
    for (const target of [admin, billing]) expect(memberLock(asMember, target)).toBe("not_admin");
  });
  it("shows platform-suspended accounts read-only", () => {
    expect(memberLock(asOwner, { ...plain, suspended: true })).toBe("suspended");
  });
});

describe("assignableRoles", () => {
  it("offers admin to the owner only", () => {
    expect(assignableRoles(asOwner)).toContain("admin");
    expect(assignableRoles(asAdmin)).toEqual(["member", "billing_admin"]);
  });
});

describe("filterPeople", () => {
  // Engineering(10) ⊃ Research(11) ⊃ ML(12); Support(20) separate.
  const paths = new Map<number, number[]>([[10, [10]], [11, [10, 11]], [12, [10, 11, 12]], [20, [20]]]);
  const t = (id: number, name: string) => ({ id, public_id: `team_${id}`, name, path: name });
  const people = [
    member(1, "admin", { is_owner: true, teams: [t(10, "Engineering")], last_login_at: new Date().toISOString() }),
    member(2, "member", { teams: [t(12, "Engineering / Research / ML")] }),
    member(3, "member", { teams: [t(20, "Support")], disabled_at: "2026-11-20T00:00:00Z", last_login_at: "2026-11-01T00:00:00Z" }),
    member(4, "billing_admin", { teams: [] }),
  ];
  const ids = (f: Partial<typeof EMPTY_PEOPLE_FILTERS>) => filterPeople(people, { ...EMPTY_PEOPLE_FILTERS, ...f }, paths, Date.parse("2026-11-24T00:00:00Z")).map((m) => m.user_id);

  it("matches a team's sub-teams through their ancestor paths", () => {
    expect(ids({ teamId: 10, includeSubTeams: true })).toEqual([1, 2]);
    expect(ids({ teamId: 11, includeSubTeams: true })).toEqual([2]);
  });
  it("matches only direct places without sub-teams", () => {
    expect(ids({ teamId: 10, includeSubTeams: false })).toEqual([1]);
    expect(ids({ teamId: 11, includeSubTeams: false })).toEqual([]);
  });
  it("applies the quick filters", () => {
    expect(ids({ quick: "no_team" })).toEqual([4]);
    expect(ids({ quick: "admins" })).toEqual([1]);
    expect(ids({ quick: "disabled" })).toEqual([3]);
    expect(ids({ quick: "never_signed_in" })).toEqual([2, 4]);
    expect(ids({ quick: "idle_14d" })).toEqual([2, 3, 4]);
  });
  it("filters by role (owner separate from admin), status and search", () => {
    expect(ids({ role: "owner" })).toEqual([1]);
    expect(ids({ role: "admin" })).toEqual([]);
    expect(ids({ role: "billing_admin" })).toEqual([4]);
    expect(ids({ status: "disabled" })).toEqual([3]);
    expect(ids({ status: "active" })).toEqual([1, 2, 4]);
    expect(ids({ search: "user 2" })).toEqual([2]);
  });
});

describe("activeMembersOnly", () => {
  it("drops disabled and suspended members from pickers", () => {
    const list = [plain, { ...billing, disabled_at: "2026-11-20T00:00:00Z" }, { ...admin, suspended: true }];
    expect(activeMembersOnly(list).map((m) => m.user_id)).toEqual([5]);
  });
});

describe("teamPathLabel", () => {
  it("renders a root-first path with chevrons", () => {
    expect(teamPathLabel("Engineering / Research")).toBe("Engineering › Research");
  });
});
