import { describe, expect, it } from "vitest";
import type { OrganizationDomain } from "@/services/admin-service";
import { domainBadge, normalizeDomainInput, sortDomains } from "./verified-domains-model";

const base: OrganizationDomain = {
  id: "odom_1",
  domain: "acme.com",
  status: "pending",
  verification_method: "dns_txt",
  auto_join: false,
  record_name: "_tokamak-verification.acme.com",
  record_value: "tokamak-domain-verification=abc",
  created_at: "2026-10-20T00:00:00Z",
};

describe("verified domains model", () => {
  it("reduces pasted addresses and URLs to the domain", () => {
    expect(normalizeDomainInput(" Ops@ACME.com ")).toBe("acme.com");
    expect(normalizeDomainInput("https://acme.com/about")).toBe("acme.com");
    expect(normalizeDomainInput("acme.com.")).toBe("acme.com");
  });

  it("labels each verification state", () => {
    expect(domainBadge(base)).toEqual({ label: "Pending verification", tone: "pending" });
    expect(domainBadge({ ...base, status: "verified" }).label).toBe("Verified");
    expect(domainBadge({ ...base, status: "verified", verification_method: "legacy" }).label).toBe("Verified (legacy)");
    expect(domainBadge({ ...base, status: "verified", failing_since: "2026-10-20T00:00:00Z" }).tone).toBe("warning");
  });

  it("lists verified domains first, then alphabetically", () => {
    const sorted = sortDomains([
      { ...base, id: "a", domain: "zeta.com", status: "pending" },
      { ...base, id: "b", domain: "beta.com", status: "verified" },
      { ...base, id: "c", domain: "alpha.com", status: "pending" },
    ]);
    expect(sorted.map((d) => d.domain)).toEqual(["beta.com", "alpha.com", "zeta.com"]);
  });
});
