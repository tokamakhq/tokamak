import { describe, expect, it } from "vitest";
import { shouldFallBackToOwnUsage } from "./scope-redirect";

const base = { contextMatches: true, requestedScope: "org" as const, memberOrgAvailable: false, memberId: undefined };

describe("shouldFallBackToOwnUsage", () => {
  it("sends a member with a stale scope=org URL to their own usage once the probe said 403", () => {
    expect(shouldFallBackToOwnUsage(base)).toBe(true);
  });
  it("waits for the probe: an unknown answer is not a refusal", () => {
    expect(shouldFallBackToOwnUsage({ ...base, memberOrgAvailable: null })).toBe(false);
  });
  it("leaves the organization scope alone where the organization opted in (or the caller is an admin)", () => {
    expect(shouldFallBackToOwnUsage({ ...base, memberOrgAvailable: true })).toBe(false);
  });
  it("only acts on an explicit scope=org request", () => {
    expect(shouldFallBackToOwnUsage({ ...base, requestedScope: undefined })).toBe(false);
    expect(shouldFallBackToOwnUsage({ ...base, requestedScope: "me" })).toBe(false);
    expect(shouldFallBackToOwnUsage({ ...base, requestedScope: "team" })).toBe(false);
  });
  it("does not redirect while the URL names another organization or a member drill-down", () => {
    expect(shouldFallBackToOwnUsage({ ...base, contextMatches: false })).toBe(false);
    expect(shouldFallBackToOwnUsage({ ...base, memberId: "771" })).toBe(false);
  });
});
