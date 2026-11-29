import { act, render, screen, waitFor } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { AnalyticsWorkspace } from "./workspace";
import { createHttpAnalyticsSource } from "../source";
import { invalidateAnalytics } from "../lib/query";
import { DEFAULT_VIEW_STATE } from "../lib/state";
import type { AnalyticsViewState, ToolReport, ToolRow } from "../types";

function report(client: string): ToolReport {
  const row: ToolRow = {
    client,
    requests: 1,
    active_owners: 1,
    active_keys: 1,
    tokens: 10,
    usage_cost_usd: "0.000001",
    settled_usage_cost_usd: "0",
    known_status: 1,
    failed: 0,
    throttled: 0,
    known_usage: 1,
    mean_latency_ms: 100,
    p95_latency_ms: 100,
    request_share: 1,
    owner_adoption: 1,
    token_share: 1,
    cost_share: 1,
    error_rate: 0,
    requests_per_minute: 0.01,
    cost_per_request: "0.000001",
  };
  return {
    period: { start_date: "2026-09-01", end_date: "2026-09-08" },
    totals: row,
    tools: [row],
    activity: [],
    attribution_coverage: 1,
    telemetry_available: true,
    warnings: [],
  };
}
const state: AnalyticsViewState = { ...DEFAULT_VIEW_STATE, tab: "tools" };
const now = () => new Date("2026-09-08T00:00:00Z");
function source(key: string) {
  const fetchJson = vi.fn(async () => {
    throw new Error("Hidden legacy query should not run");
  });
  return {
    ...createHttpAnalyticsSource({
      key,
      title: key,
      base: "/analytics",
      fetchJson,
      dimensions: ["model"],
      filterKeys: ["model"],
      supportsRequests: false,
    }),
    fetchJson,
  };
}

describe("Tools workspace isolation", () => {
  beforeEach(() => invalidateAnalytics());
  it("clears reports on filter/identity changes and ignores late responses", async () => {
    let release: (value: ToolReport) => void = () => {};
    const pending = new Promise<ToolReport>((resolve) => {
      release = resolve;
    });
    const first = {
      ...source("user1:org1"),
      tools: vi
        .fn()
        .mockResolvedValueOnce(report("claude-code"))
        .mockReturnValueOnce(pending),
    };
    const props = { source: first, state, now, onStateChange: vi.fn() };
    const { rerender } = render(<AnalyticsWorkspace {...props} />);
    await screen.findByText("Claude Code");
    expect(first.fetchJson).not.toHaveBeenCalled();
    rerender(
      <AnalyticsWorkspace
        {...props}
        state={{ ...state, filters: { model: "new" } }}
      />,
    );
    expect(screen.queryByText("Claude Code")).toBeNull();
    await waitFor(() => expect(first.tools).toHaveBeenCalledTimes(2));
    const second = {
      ...source("user2:org2"),
      tools: vi.fn().mockResolvedValue(report("droid")),
    };
    rerender(<AnalyticsWorkspace {...props} source={second} />);
    await screen.findByText("Droid");
    await act(async () => {
      release(report("opencode"));
    });
    expect(screen.queryByText("OpenCode")).toBeNull();
    expect(screen.queryByText("Claude Code")).toBeNull();
    expect(second.fetchJson).not.toHaveBeenCalled();
  });
  it("does not fetch tools or hidden legacy reports outside the raw-data window", () => {
    const current = { ...source("long-window"), tools: vi.fn() };
    render(
      <AnalyticsWorkspace
        source={current}
        state={{
          ...state,
          range: "custom",
          start: "2026-01-01",
          end: "2026-09-08",
        }}
        now={now}
        onStateChange={vi.fn()}
      />,
    );
    expect(
      screen.getByText("Choose a window of 92 days or fewer"),
    ).toBeTruthy();
    expect(current.tools).not.toHaveBeenCalled();
    expect(current.fetchJson).not.toHaveBeenCalled();
  });
});
