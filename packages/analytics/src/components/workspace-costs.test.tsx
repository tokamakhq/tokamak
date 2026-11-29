import { render, screen, waitFor } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { AnalyticsWorkspace } from "./workspace";
import { createHttpAnalyticsSource, type FetchJson } from "../source";
import { invalidateAnalytics } from "../lib/query";
import { DEFAULT_VIEW_STATE } from "../lib/state";
import type { AnalyticsViewState, Reliability, Series, Summary } from "../types";

const totals = (cost: string, requests: number, tokens: number) => ({
  request_count: requests,
  total_prompt_tokens: Math.round(tokens * 0.7),
  total_completion_tokens: Math.round(tokens * 0.3),
  total_tokens: tokens,
  estimated_cost_usd: cost,
  active_users: 1,
  active_keys: 1,
  active_models: 1,
});
const summary: Summary = {
  period: { start_date: "2026-09-01", end_date: "2026-09-08" },
  previous_period: { start_date: "2026-08-25", end_date: "2026-09-01" },
  current: totals("12.50", 250, 1_000_000),
  previous: totals("10.00", 200, 800_000),
};
const reliability: Reliability = {
  request_count: 250,
  error_count: 3,
  error_rate: 0.012,
  stream_count: 10,
  cache_read_tokens: 120_000,
  cache_creation_tokens: 4_000,
  avg_duration_ms: 900,
  p50_duration_ms: 800,
  p95_duration_ms: 2100,
  p99_duration_ms: 4000,
  avg_ttft_ms: 300,
  p95_ttft_ms: 700,
  errors: [],
};
const series: Series = { granularity: "day", points: [] };
const now = () => new Date("2026-09-08T00:00:00Z");

// The Costs tab is visible in Simple and Advanced alike, and it is fed by the
// summary and reliability queries. Those queries are gated on the active tab
// (the Requests, Value and Tools tabs do not need them), so the gate must name
// "costs" — otherwise the tab renders its empty states with no request made.
describe("Costs tab data", () => {
  beforeEach(() => invalidateAnalytics());
  it("requests the summary and reliability and renders the recorded cost", async () => {
    const fetchJson = vi.fn(async (url: string) => {
      if (url.includes("/summary")) return summary;
      if (url.includes("/reliability")) return reliability;
      if (url.includes("/series")) return series;
      throw new Error(`unexpected request ${url}`);
    });
    const source = createHttpAnalyticsSource({
      key: "costs:user1:org1",
      title: "Costs",
      base: "/analytics",
      fetchJson: fetchJson as unknown as FetchJson,
      dimensions: ["model"],
      filterKeys: ["model"],
      supportsRequests: false,
    });
    const state: AnalyticsViewState = { ...DEFAULT_VIEW_STATE, tab: "costs" };
    render(<AnalyticsWorkspace source={source} state={state} now={now} onStateChange={vi.fn()} depth="simple" />);
    await waitFor(() => expect(screen.getByTestId("costs-panel")).toBeTruthy());
    await waitFor(() => expect(screen.getAllByText("$12.50").length).toBeGreaterThan(0));
    const urls = fetchJson.mock.calls.map(([url]) => url);
    expect(urls.some((u) => u.includes("/summary"))).toBe(true);
    expect(urls.some((u) => u.includes("/reliability") && !u.includes("/reliability/series"))).toBe(true);
    expect(screen.queryByText("No usage totals for this window.")).toBeNull();
    expect(screen.getByText("120K")).toBeTruthy();
  });
});
