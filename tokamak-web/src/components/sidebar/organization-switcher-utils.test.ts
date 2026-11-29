import { describe, expect, it } from "vitest";

import { resolveSelectedOrgId, showOrganizationSwitcher } from "./organization-switcher-utils";
import type { UserOrganization } from "@/services/organization-service";

const org = (id: number, active = false): UserOrganization => ({
  id,
  public_id: `org_${id}`,
  name: `Org ${id}`,
  active,
});

describe("resolveSelectedOrgId", () => {
  it("returns null when there are no organizations", () => {
    expect(resolveSelectedOrgId([], 5)).toBeNull();
  });

  it("selects the active org when present in the list", () => {
    expect(resolveSelectedOrgId([org(1), org(9, true)], 9)).toBe("9");
  });

  it("falls back to the first org when there is no active id", () => {
    expect(resolveSelectedOrgId([org(1), org(9)], null)).toBe("1");
  });

  it("falls back to the first org when the active id is not in the list", () => {
    expect(resolveSelectedOrgId([org(1), org(9)], 42)).toBe("1");
  });
});

describe("showOrganizationSwitcher", () => {
  it("keeps creation available when the only organization is personal", () => {
    expect(showOrganizationSwitcher([{ ...org(1, true), is_personal: true }])).toBe(true);
  });

  it("shows it for a lone REAL organization, and whenever there is more than one", () => {
    expect(showOrganizationSwitcher([org(1, true)])).toBe(true);
    expect(showOrganizationSwitcher([{ ...org(1, true), is_personal: false }])).toBe(true);
    expect(
      showOrganizationSwitcher([{ ...org(1, true), is_personal: true }, org(2)]),
    ).toBe(true);
  });

  it("shows it when there are no organizations at all (the create path lives there)", () => {
    expect(showOrganizationSwitcher([])).toBe(true);
  });
});
