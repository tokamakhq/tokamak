import { describe, expect, it } from "vitest";
import { noUsageAttributedToAnyTeam } from "./people-data";

const base = {
  canViewUsage: true,
  loading: false,
  failed: false,
  teamRequestCounts: [0, 0, 0],
  unattributedRequests: 3504,
  // The breakdown answered completely: three team rows plus the unattributed
  // bucket, nothing left behind the page limit.
  breakdownRows: 4,
  breakdownTotal: 4,
};

describe("noUsageAttributedToAnyTeam", () => {
  it("is true when the organization has traffic and every team is at zero", () => {
    // Staging on 2026-09-14: 11 teams, 3,504 requests, none attributed.
    expect(noUsageAttributedToAnyTeam(base)).toBe(true);
  });

  it("is false once any team has a request, however few", () => {
    expect(noUsageAttributedToAnyTeam({ ...base, teamRequestCounts: [0, 1, 0] })).toBe(false);
  });

  it("is false when there is no traffic to attribute", () => {
    // A quiet period is not a misconfiguration.
    expect(noUsageAttributedToAnyTeam({ ...base, unattributedRequests: 0 })).toBe(false);
  });

  it("waits for the usage query rather than accusing a loading page", () => {
    expect(noUsageAttributedToAnyTeam({ ...base, loading: true })).toBe(false);
    expect(noUsageAttributedToAnyTeam({ ...base, failed: true })).toBe(false);
  });

  it("says nothing to a caller who cannot see usage at all", () => {
    expect(noUsageAttributedToAnyTeam({ ...base, canViewUsage: false })).toBe(false);
  });

  it("says nothing when the organization has no teams", () => {
    expect(noUsageAttributedToAnyTeam({ ...base, teamRequestCounts: [] })).toBe(false);
  });

  it("will not make an absolute claim from a truncated breakdown", () => {
    // The page is sorted by cost and capped, so a team ranked outside it reads
    // as zero here. An organization with more teams than the page holds could
    // have one with requests and no cost; the banner must not say otherwise.
    expect(noUsageAttributedToAnyTeam({ ...base, breakdownRows: 200, breakdownTotal: 260 })).toBe(false);
    // Exactly full is still complete: total equals what came back.
    expect(noUsageAttributedToAnyTeam({ ...base, breakdownRows: 200, breakdownTotal: 200 })).toBe(true);
  });
});
