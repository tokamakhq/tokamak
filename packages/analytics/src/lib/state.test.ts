import { describe, expect, it } from "vitest";
import type { AnalyticsSource } from "../types";
import { DEFAULT_VIEW_STATE, conformViewState, parseViewState, serializeViewState } from "./state";

describe("view state ↔ search params", () => {
  it("parses tolerantly and falls back to defaults on garbage", () => {
    const state = parseViewState({
      range: "30d",
      metric: "cost",
      tab: "breakdown",
      by: "user",
      split: "model",
      granularity: "hour",
      sort: "requests",
      outcome: "error",
      key: "a3f1c5d2-8b4e-4f6a-9c7d-1e2f3a4b5c6d",
      team: "3",
      bogus: "x",
    });
    expect(state.range).toBe("30d");
    expect(state.metric).toBe("cost");
    expect(state.tab).toBe("breakdown");
    expect(state.by).toBe("user");
    expect(state.groupBy).toBe("model");
    expect(state.granularity).toBe("hour");
    expect(state.sort).toBe("requests");
    expect(state.outcome).toBe("error");
    expect(state.filters).toEqual({ apiKeyId: "a3f1c5d2-8b4e-4f6a-9c7d-1e2f3a4b5c6d", teamId: "3" });

    const junk = parseViewState({ range: "forever", metric: 3, tab: "", by: "galaxy", granularity: "week" });
    expect(junk.range).toBe(DEFAULT_VIEW_STATE.range);
    expect(junk.metric).toBe(DEFAULT_VIEW_STATE.metric);
    expect(junk.tab).toBe(DEFAULT_VIEW_STATE.tab);
    expect(junk.by).toBeUndefined();
    expect(junk.granularity).toBeUndefined();
  });

  it("serialises omitting defaults so the common URL stays short", () => {
    expect(serializeViewState(DEFAULT_VIEW_STATE)).toEqual({});
    const out = serializeViewState({
      ...DEFAULT_VIEW_STATE,
      range: "custom",
      start: "2026-08-01",
      end: "2026-08-31",
      metric: "tokens",
      groupBy: "provider",
      filters: { model: "gpt-4o", userId: "7" },
    });
    expect(out).toEqual({
      range: "custom",
      start: "2026-08-01",
      end: "2026-08-31",
      metric: "tokens",
      split: "provider",
      model: "gpt-4o",
      member: "7",
    });
    // Custom bounds are dropped when the range is a preset.
    expect(serializeViewState({ ...DEFAULT_VIEW_STATE, range: "7d", start: "2026-08-01", end: "2026-08-31" })).toEqual({});
  });

  it("round-trips", () => {
    const state = parseViewState({ range: "90d", tab: "requests", outcome: "success", provider: "openai", org: "5" });
    expect(parseViewState(serializeViewState(state))).toEqual(state);
  });
});

describe("conformViewState", () => {
  const me: AnalyticsSource = {
    key: "me",
    title: "Me",
    dimensions: ["model", "provider", "api_key"],
    filterKeys: ["model", "provider", "apiKeyId"],
    supportsRequests: false,
    supportsValue: false,
    summary: async () => ({}) as never,
    series: async () => ({}) as never,
    breakdown: async () => ({}) as never,
    reliability: async () => ({}) as never,
    reliabilitySeries: async () => ({}) as never,
  };

  it("drops what the surface does not honour and leaves the rest alone", () => {
    const conformed = conformViewState(
      {
        ...DEFAULT_VIEW_STATE,
        tab: "requests",
        by: "team",
        groupBy: "user",
        filters: { model: "gpt-4o", teamId: "3", userId: "9" },
      },
      me,
    );
    expect(conformed.filters).toEqual({ model: "gpt-4o" });
    expect(conformed.by).toBeUndefined();
    expect(conformed.groupBy).toBeUndefined();
    expect(conformed.tab).toBe("overview");

    const kept = conformViewState({ ...DEFAULT_VIEW_STATE, by: "api_key", groupBy: "model", tab: "breakdown" }, me);
    expect(kept.by).toBe("api_key");
    expect(kept.groupBy).toBe("model");
    expect(kept.tab).toBe("breakdown");
  });
});

describe("tool analytics URL", () => {
  it("round trips the Tools tab", () => {
    const state = parseViewState({ tab: "tools" });
    expect(serializeViewState(state).tab).toBe("tools");
  });
});

describe("auto-routing URL", () => {
  it("round trips the Routing tab and the requests tab's routing narrowing", () => {
    const state = parseViewState({ tab: "requests", auto: "1", rtier: "fast", rreason: "low_confidence_escalated" });
    expect(state.route).toEqual({ routed: true, tier: "fast", reason: "low_confidence_escalated" });
    expect(serializeViewState(state)).toEqual({ tab: "requests", auto: "1", rtier: "fast", rreason: "low_confidence_escalated" });
    expect(serializeViewState(parseViewState({ tab: "routing" })).tab).toBe("routing");
  });

  it("keeps the escalated corrections a report link opens across a reload", () => {
    const state = parseViewState({ tab: "requests", rreason: "correction_escalated" });
    expect(state.route).toEqual({ reason: "correction_escalated" });
    expect(serializeViewState(state).rreason).toBe("correction_escalated");
  });

  it("drops a reason the router does not give and an overlong tier", () => {
    expect(parseViewState({ rreason: "because", rtier: "x".repeat(40) }).route).toBeUndefined();
    expect(parseViewState({ auto: "yes" }).route).toBeUndefined();
  });

  it("keeps the Routing tab only where the surface serves the report", () => {
    const base = {
      key: "me",
      title: "Me",
      dimensions: [],
      filterKeys: [],
      supportsRequests: false,
      supportsValue: false,
      summary: async () => ({}) as never,
      series: async () => ({}) as never,
      breakdown: async () => ({}) as never,
      reliability: async () => ({}) as never,
      reliabilitySeries: async () => ({}) as never,
    } satisfies AnalyticsSource;
    const routed = { ...DEFAULT_VIEW_STATE, tab: "routing" as const, route: { tier: "fast" } };
    expect(conformViewState(routed, base).tab).toBe("overview");
    const withReport = conformViewState(routed, { ...base, routing: async () => ({}) as never });
    expect(withReport.tab).toBe("routing");
    // No request listing on this surface, so nothing to narrow.
    expect(withReport.route).toBeUndefined();
    expect(conformViewState(routed, { ...base, supportsRequests: true }).route).toEqual({ tier: "fast" });
  });
});

describe("default lens", () => {
  it("opens on usage cost and ranks by it", () => {
    const state = parseViewState({});
    expect(state.metric).toBe("cost");
    expect(state.sort).toBe("cost");
    // The default stays out of the URL; an explicit requests view is kept.
    expect(serializeViewState(state).metric).toBeUndefined();
    expect(serializeViewState({ ...state, metric: "requests" }).metric).toBe("requests");
  });
});
