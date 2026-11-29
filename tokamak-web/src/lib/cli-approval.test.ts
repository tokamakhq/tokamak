import { describe, expect, it } from "vitest";
import { approvalOrganization, installationKey } from "./cli-approval";

describe("CLI approval payer and recovery", () => {
  it("requires a choice for multiple memberships and preserves zero-org provisioning", () => {
    expect(approvalOrganization([])).toBeUndefined();
    expect(approvalOrganization([{ id: 7 }])).toBe(7);
    expect(approvalOrganization([{ id: 7 }, { id: 8 }])).toBeUndefined();
  });
  it("keeps an explicit requested payer and rejects another account's organization", () => {
    expect(approvalOrganization([{ id: 7 }, { id: 8 }], 8)).toBe(8);
    expect(() => approvalOrganization([{ id: 7 }], 8)).toThrow("does not belong");
  });
  it("only asks to replace the current CLI installation in the selected organization", () => {
    const current = { id: "current", source: "cli", organization_id: 7, installation_id: "device", expires_at: "2030-01-01T00:00:00Z" } as ApiKey;
    const keys = [
      { ...current, id: "manual", source: "manual" },
      { ...current, id: "other-org", organization_id: 8 },
      { ...current, id: "other-device", installation_id: "other" },
      { ...current, id: "revoked", revoked_at: "2025-01-01" },
      { ...current, id: "expired", expires_at: "2025-01-01" },
      current,
    ];
    expect(installationKey(keys, "device", 7, Date.parse("2026-01-01"))?.id).toBe("current");
    expect(installationKey(keys, undefined, 7)).toBeUndefined();
    expect(installationKey(keys, "device", undefined)).toBeUndefined();
  });
});
