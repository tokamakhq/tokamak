import { describe, expect, it, vi } from "vitest";
import type { AnalyticsSource } from "@tokamak/analytics";
import {
  driverSearch,
  homeScope,
  investigationSearch,
  loadHomeSnapshot,
} from "./home-model";

describe("Home investigation links", () => {
  it.each([
    [false, true, "org"],
    [false, false, "me"],
    [true, true, "me"],
    [true, false, "me"],
  ] as const)("chooses scope for personal=%s, permitted=%s", (personal, permitted, expected) => {
    expect(homeScope(personal, permitted)).toBe(expected);
  });
  it("pins the current organization, scope, range and cost ranking", () => {
    expect(
      investigationSearch(42, "org", "30d", {
        org: 99,
        scope: "me",
        range: "7d",
        tab: "requests",
      }),
    ).toEqual({
      org: 42,
      scope: "org",
      range: "30d",
      metric: "cost",
      sort: "cost",
      tab: "requests",
    });
    expect(driverSearch(42, "org", "30d", "user", "7")).toMatchObject({
      org: 42,
      member: "7",
      by: "user",
      tab: "breakdown",
      range: "30d",
    });
  });
  it("does not pretend workload categories or unattributed IDs are request filters", () => {
    expect(driverSearch(42, "org", "7d", "workload_class", "coding")).toEqual({
      org: 42,
      scope: "org",
      range: "7d",
      metric: "cost",
      sort: "cost",
      tab: "breakdown",
      by: "workload_class",
    });
    expect(driverSearch(42, "org", "7d", "user", "0")).not.toHaveProperty(
      "member",
    );
    expect(
      driverSearch(
        42,
        "org",
        "7d",
        "api_key",
        "00000000-0000-0000-0000-000000000000",
      ),
    ).not.toHaveProperty("key");
  });
  it("retains independent successful reports when another service is unavailable", async () => {
    const signal = new AbortController().signal;
    const summary = { current: { request_count: 0, estimated_cost_usd: "0" } };
    const breakdown = vi.fn().mockResolvedValue({ rows: [] });
    const source = {
      summary: vi.fn().mockResolvedValue(summary),
      reliability: vi.fn().mockRejectedValue(new Error("offline")),
      breakdown,
    } as unknown as AnalyticsSource;
    const window = { start: "2026-09-01", end: "2026-09-08" };
    expect(await loadHomeSnapshot(source, window, "user", signal)).toEqual({
      summary,
      reliability: null,
      value: null,
      drivers: { rows: [] },
    });
    expect(breakdown).toHaveBeenCalledWith(
      { window, filters: {} },
      "user",
      { sort: "cost", limit: 5 },
      signal,
    );
  });
});
