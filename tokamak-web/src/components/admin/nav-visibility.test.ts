import { describe, expect, it } from "vitest";

import { filterByPermissions, type NavPermissionItem } from "./nav-visibility";

interface Item extends NavPermissionItem {
  title: string;
}

const items: Item[] = [
  { title: "Overview" }, // no permissions -> always visible
  { title: "Models", permissions: ["admin.models.manage", "org.models.manage"] },
  { title: "Members", permissions: ["admin.users.manage"] },
];

describe("filterByPermissions", () => {
  it("fail-open: an empty permission set shows every section", () => {
    const result = filterByPermissions(items, new Set<string>());
    expect(result.map((i) => i.title)).toEqual(["Overview", "Models", "Members"]);
  });

  it("always shows sections with no permissions requirement", () => {
    const result = filterByPermissions(items, new Set(["something.unrelated"]));
    expect(result.map((i) => i.title)).toContain("Overview");
  });

  it("shows a section when the caller holds the platform admin.* permission", () => {
    const result = filterByPermissions(items, new Set(["admin.models.manage"]));
    expect(result.map((i) => i.title)).toEqual(["Overview", "Models"]);
  });

  it("shows a gated section when the caller holds the org.* permission (org admin)", () => {
    // An org admin holds org.models.manage but NOT the platform admin.* perms.
    const result = filterByPermissions(items, new Set(["org.models.manage"]));
    expect(result.map((i) => i.title)).toEqual(["Overview", "Models"]);
    expect(result.map((i) => i.title)).not.toContain("Members");
  });

  it("hides a gated section when the caller holds none of its permissions", () => {
    const result = filterByPermissions(items, new Set(["org.usage_limits.manage"]));
    expect(result.map((i) => i.title)).toEqual(["Overview"]);
  });

  it("shows platform-only sections to a full platform admin", () => {
    const result = filterByPermissions(
      items,
      new Set(["admin.models.manage", "admin.users.manage"]),
    );
    expect(result.map((i) => i.title)).toEqual(["Overview", "Models", "Members"]);
  });
});
