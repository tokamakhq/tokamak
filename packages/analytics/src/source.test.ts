import { describe, expect, it, vi } from "vitest";
import { analyticsParams, createHttpAnalyticsSource, narrowFilters } from "./source";

describe("createHttpAnalyticsSource", () => {
  const query = { window: { start: "2026-08-01", end: "2026-08-07" }, filters: { model: "gpt-4o", teamId: "3", userId: "9" } };

  it("builds each endpoint and sends only the filters the surface honours", async () => {
    const fetchJson = vi.fn(async () => ({ ok: true })) as never;
    const source = createHttpAnalyticsSource({
      key: "org:5",
      title: "Acme",
      base: "/v1/admin/active-org/usage/analytics/",
      fetchJson,
      dimensions: ["model", "user", "team"],
      filterKeys: ["model", "teamId"],
      supportsRequests: true,
    });
    await source.summary(query);
    await source.series(query, "hour", "model", 5);
    await source.breakdown(query, "user", { sort: "cost", limit: 25, offset: 50 });
    await source.reliability(query);
    await source.reliabilitySeries(query, "day");
    await source.requests?.(query, { status: "error", limit: 50, cursor: "abc" });

    const urls = (fetchJson as ReturnType<typeof vi.fn>).mock.calls.map((c) => c[0] as string);
    expect(urls[0]).toBe("/v1/admin/active-org/usage/analytics/summary?start_date=2026-08-01&end_date=2026-08-07&model=gpt-4o&team_id=3");
    expect(urls[1]).toContain("/series?");
    expect(urls[1]).toContain("granularity=hour&group_by=model&top=5");
    expect(urls[2]).toContain("/breakdown?");
    expect(urls[2]).toContain("by=user&sort=cost&limit=25&offset=50");
    expect(urls[3]).toContain("/reliability?");
    expect(urls[4]).toContain("/reliability/series?");
    expect(urls[4]).toContain("granularity=day");
    expect(urls[5]).toContain("/requests?");
    expect(urls[5]).toContain("status=error&limit=50&cursor=abc");
    await source.tools?.(query);
    expect((fetchJson as ReturnType<typeof vi.fn>).mock.calls.at(-1)?.[0]).toBe("/v1/admin/active-org/usage/analytics/tools?start_date=2026-08-01&end_date=2026-08-07&model=gpt-4o&team_id=3");
    // user_id was not in filterKeys, so it never left the client.
    for (const u of urls) expect(u).not.toContain("user_id");
  });

  it("serves the routing report and narrows the listing by the routing record", async () => {
    const fetchJson = vi.fn(async () => ({ data: [] })) as never;
    const source = createHttpAnalyticsSource({
      key: "org:5",
      title: "Acme",
      base: "/v1/admin/active-org/usage/analytics",
      fetchJson,
      dimensions: ["model"],
      filterKeys: ["model"],
      supportsRequests: true,
    });
    await source.routing?.(query, "day");
    await source.requests?.(query, { limit: 50, route: { tier: "fast", reason: "low_confidence_escalated" } });
    await source.requests?.(query, { limit: 50, route: { routed: true } });
    await source.requests?.(query, { limit: 50 });
    const urls = (fetchJson as ReturnType<typeof vi.fn>).mock.calls.map((c) => c[0] as string);
    expect(urls[0]).toBe("/v1/admin/active-org/usage/analytics/routing?start_date=2026-08-01&end_date=2026-08-07&model=gpt-4o&granularity=day");
    expect(urls[1]).toContain("route_tier=fast&route_reason=low_confidence_escalated");
    expect(urls[2]).toContain("routed=true");
    expect(urls[3]).not.toContain("route");
  });

  it("pins filters onto every query and keeps them out of the view's hands", async () => {
    const fetchJson = vi.fn(async () => ({})) as never;
    const source = createHttpAnalyticsSource({
      key: "org:5:team:3",
      title: "Platform team",
      base: "/v1/admin/active-org/usage/analytics",
      fetchJson,
      dimensions: ["model", "user"],
      filterKeys: ["model", "userId"],
      supportsRequests: false,
      pinnedFilters: { teamId: "3" },
    });
    await source.summary({ window: { start: "a", end: "b" }, filters: { model: "m", teamId: "99" } });
    const url = (fetchJson as ReturnType<typeof vi.fn>).mock.calls[0][0] as string;
    expect(url).toContain("team_id=3");
    expect(url).not.toContain("team_id=99");
    expect(source.filterKeys).not.toContain("teamId");
  });

  it("omits the request listing when the surface has none", () => {
    const source = createHttpAnalyticsSource({
      key: "team:3",
      title: "Platform team",
      base: "/v1/usage/teams/3/analytics",
      fetchJson: vi.fn() as never,
      dimensions: ["model"],
      filterKeys: ["model"],
      supportsRequests: false,
    });
    expect(source.requests).toBeUndefined();
  });

  it("normalises a null data array on the requests page", async () => {
    const fetchJson = vi.fn(async () => ({ data: null })) as never;
    const source = createHttpAnalyticsSource({
      key: "me",
      title: "Me",
      base: "/v1/usage/me/analytics",
      fetchJson,
      dimensions: ["model"],
      filterKeys: ["model"],
      supportsRequests: true,
    });
    await expect(source.requests?.(query)).resolves.toEqual({ data: [], next_cursor: undefined });
  });
});

describe("helpers", () => {
  it("narrowFilters keeps only honoured, non-empty filters", () => {
    expect(narrowFilters({ model: "a", provider: "", teamId: "3" }, ["model", "provider"])).toEqual({ model: "a" });
  });
  it("analyticsParams skips empty extras", () => {
    const p = analyticsParams({ window: { start: "a", end: "b" }, filters: {} }, [], { granularity: "day", group_by: undefined, top: 0 });
    expect(p.toString()).toBe("start_date=a&end_date=b&granularity=day&top=0");
  });
});
