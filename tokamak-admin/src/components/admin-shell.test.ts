import { describe, expect, it } from "vitest";
import { ADMIN_NAV, visibleAdminNav } from "./admin-shell";

describe("visibleAdminNav", () => {
  it("keeps the whole console, Billing included, while billing is on or unknown", () => {
    expect(visibleAdminNav(true).map((g) => g.id)).toEqual(ADMIN_NAV.map((g) => g.id));
    expect(visibleAdminNav(true).some((g) => g.id === "billing")).toBe(true);
  });

  it("drops only the Billing section on a deployment without billing", () => {
    const groups = visibleAdminNav(false);
    expect(groups.some((g) => g.id === "billing")).toBe(false);
    expect(groups.flatMap((g) => g.items).some((i) => i.to.startsWith("/billing"))).toBe(false);
    expect(groups.map((g) => g.id)).toEqual(ADMIN_NAV.filter((g) => g.id !== "billing").map((g) => g.id));
  });
});
