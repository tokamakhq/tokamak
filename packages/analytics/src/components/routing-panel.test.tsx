import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { RoutingPanel } from "./routing-panel";
import { AnalyticsWorkspace } from "./workspace";
import { createHttpAnalyticsSource } from "../source";
import { invalidateAnalytics } from "../lib/query";
import { DEFAULT_VIEW_STATE } from "../lib/state";
import type { AnalyticsViewState, RoutingMetrics, RoutingReport } from "../types";

function metrics(over: Partial<RoutingMetrics> = {}): RoutingMetrics {
  return {
    task_applied: 0,
    requests: 0,
    tokens: 0,
    spend_usd: "0",
    baseline_requests: 0,
    baseline_spend_usd: "0",
    baseline_cost_usd: "0",
    errors: 0,
    truncated: 0,
    cached: 0,
    escalated: 0,
    fallbacks: 0,
    p50_latency_ms: null,
    p95_latency_ms: null,
    p50_ttft_ms: null,
    avg_confidence: null,
    share: null,
    cost_per_request: null,
    savings_usd: "0",
    savings_pct: null,
    error_rate: null,
    truncation_rate: null,
    ...over,
  };
}

function sampleRoutingReport(): RoutingReport {
  return {
    period: { start_date: "2026-09-18T00:00:00Z", end_date: "2026-09-25T00:00:00Z" },
    granularity: "day",
    totals: {
      ...metrics({
        requests: 40,
        spend_usd: "1.20",
        baseline_requests: 38,
        baseline_spend_usd: "1.10",
        baseline_cost_usd: "5.10",
        savings_usd: "4.00",
        savings_pct: 0.784,
        errors: 1,
        truncated: 2,
        escalated: 4,
        fallbacks: 1,
        cost_per_request: "0.03",
        error_rate: 0.025,
        truncation_rate: 0.05,
      }),
      all_requests: 100,
      routed_share: 0.4,
      classifier: { calls: 30, input_tokens: 15000, p50_ms: 284, p95_ms: 610, cost_usd: "0.00063", fallback_rate: 0.025, cached_share: 0.25, escalated_share: 0.1 },
      sessions: { follow_ups: 12, corrections: 3, correction_rate: 0.25, remembered: 10, escalated: 2, sticky: 4, sticky_share: 0.1 },
    },
    series: [
      { bucket: "2026-09-23T00:00:00Z", tier: "fast", requests: 10, spend_usd: "0.05", baseline_cost_usd: "1", baseline_spend_usd: "0.05" },
      { bucket: "2026-09-23T00:00:00Z", tier: "frontier", requests: 5, spend_usd: "0.5", baseline_cost_usd: "0.5", baseline_spend_usd: "0.5" },
      { bucket: "2026-09-24T00:00:00Z", tier: "balanced", requests: 25, spend_usd: "0.65", baseline_cost_usd: "3.6", baseline_spend_usd: "0.55" },
    ],
    by_tier: [
      { tier: "fast", rank: 0, ...metrics({ requests: 10, share: 0.25, spend_usd: "0.05", baseline_requests: 10, savings_usd: "0.95", avg_confidence: 0.97 }) },
      { tier: "balanced", rank: 1, ...metrics({ requests: 25, share: 0.625, spend_usd: "0.65", baseline_requests: 23, savings_usd: "3.05", avg_confidence: 0.81 }) },
      { tier: "frontier", rank: 2, ...metrics({ requests: 5, share: 0.125, spend_usd: "0.5", baseline_requests: 5, avg_confidence: 0.99 }) },
    ],
    by_model: [
      { model: "anthropic/claude-sonnet-5", ...metrics({ requests: 25, share: 0.625 }) },
      { model: "openai/gpt-5.4-mini", ...metrics({ requests: 10, share: 0.25 }) },
      { model: "openai/gpt-6-astra", ...metrics({ requests: 5, share: 0.125 }) },
    ],
    reasons: [
      { key: "classified", requests: 35, share: 0.875 },
      { key: "low_confidence_escalated", requests: 4, share: 0.1 },
      { key: "classifier_failed", requests: 1, share: 0.025 },
    ],
    confidence: Array.from({ length: 10 }, (_, i) => ({ lower: i / 10, requests: i === 9 ? 30 : i === 4 ? 4 : 0 })),
    rejections: [{ model: "openai/gpt-5.4-nano", tier: "fast", reason: "access_policy", requests: 3 }],
    classifiers: [{ classifier: "jev/jev-latest", calls: 30, input_tokens: 15000 }],
    policies: [{ scope: "platform", version: 3, first_seen: "2026-09-18T01:00:00Z", last_seen: "2026-09-24T23:00:00Z", requests: 40 }],
    by_task: [
      { task: "coding", ...metrics({ requests: 22, task_applied: 21 }) },
      { task: "math", ...metrics({ requests: 8, task_applied: 8 }) },
      { task: "", ...metrics({ requests: 10 }) },
    ],
    task_models: [
      { task: "coding", model: "anthropic/claude-sonnet-5", ...metrics({ requests: 20, share: 20 / 22, errors: 1, error_rate: 0.05 }) },
      { task: "coding", model: "openai/gpt-6-astra", ...metrics({ requests: 2, share: 2 / 22 }) },
      { task: "math", model: "openai/gpt-6-astra", ...metrics({ requests: 8, share: 1 }) },
    ],
    picked_by: [
      { key: "", requests: 30, share: 0.75 },
      { key: "strength", requests: 10, share: 0.25 },
    ],
    by_previous_tier: [
      { tier: "fast", rank: 0, follow_ups: 4, corrections: 2, correction_rate: 0.5 },
      { tier: "balanced", rank: 1, follow_ups: 5, corrections: 1, correction_rate: 0.2 },
      { tier: "frontier", rank: 2, follow_ups: 1, corrections: 0, correction_rate: 0 },
    ],
    by_previous_model: [
      { model: "anthropic/claude-sonnet-5", follow_ups: 5, corrections: 1, correction_rate: 0.2 },
      { model: "openai/gpt-5.4-mini", follow_ups: 4, corrections: 2, correction_rate: 0.5 },
    ],
    recent_corrections: [
      { at: "2026-09-24T10:00:00Z", request_id: "req_a", previous_model: "openai/gpt-5.4-mini", previous_tier: "fast", model: "anthropic/claude-sonnet-5", tier: "balanced", task: "debugging", probability: 0.97, escalated: true },
      { at: "2026-09-24T09:00:00Z", request_id: "req_b", model: "openai/gpt-5.4-mini", tier: "fast", probability: 0.91, escalated: false },
    ],
  };
}

const window = { start: "2026-09-18T00:00:00.000Z", end: "2026-09-25T00:00:00.000Z" };

describe("RoutingPanel", () => {
  it("reads the report: savings, share, classifier health, tiers cheapest first", () => {
    render(<RoutingPanel report={sampleRoutingReport()} window={window} />);
    expect(screen.getByTestId("routing-kpi-requests").textContent).toContain("40.0% of 100 requests");
    expect(screen.getByTestId("routing-kpi-savings").textContent).toContain("$4.00");
    expect(screen.getByTestId("routing-kpi-savings").textContent).toContain("38 of 40 priced");
    expect(screen.getByTestId("routing-kpi-classifier").textContent).toContain("284 ms");
    const byTier = screen.getByText("By tier").closest("section") as HTMLElement;
    const tiers = within(byTier).getAllByRole("row").slice(1).map((r) => r.textContent ?? "");
    expect(tiers.map((t) => t.split(/\d/)[0])).toEqual(["fast", "balanced", "frontier"]);
    expect(screen.getByText("refused by an access policy")).toBeTruthy();
    expect(screen.getByTitle("low confidence, escalated one tier").textContent).toBe("Escalated");
    expect(screen.getByTestId("routing-policies").textContent).toContain("Platform policy v3");
  });

  it("opens the request listing narrowed to a tier or a reason", () => {
    const open = vi.fn();
    render(<RoutingPanel report={sampleRoutingReport()} window={window} onOpenRequests={open} />);
    fireEvent.click(screen.getByRole("button", { name: /balanced/ }));
    expect(open).toHaveBeenLastCalledWith({ tier: "balanced" });
    fireEvent.click(screen.getByRole("button", { name: /Classifier failed/ }));
    expect(open).toHaveBeenLastCalledWith({ reason: "classifier_failed" });
  });

  it("does not link rows where the surface has no request listing", () => {
    render(<RoutingPanel report={sampleRoutingReport()} window={window} />);
    expect(screen.queryByRole("button", { name: /balanced/ })).toBeNull();
  });

  it("explains an empty window and an unpriced classifier", () => {
    const empty = sampleRoutingReport();
    empty.totals = { ...empty.totals, requests: 0 };
    const { unmount } = render(<RoutingPanel report={empty} window={window} />);
    expect(screen.getByText("No auto-routed requests in this window")).toBeTruthy();
    unmount();
    const unpriced = sampleRoutingReport();
    unpriced.totals.classifier.cost_usd = null;
    render(<RoutingPanel report={unpriced} window={window} />);
    expect(screen.getByText("Unpriced")).toBeTruthy();
  });
});

describe("RoutingTaskMatrix", () => {
  it("lays kinds of work against served models, with how each fared", () => {
    render(<RoutingPanel report={sampleRoutingReport()} window={window} />);
    const matrix = screen.getByTestId("routing-task-matrix");
    expect(within(matrix).getByText("Coding")).toBeTruthy();
    expect(within(matrix).getByText("Not classified")).toBeTruthy();
    expect(within(matrix).getByText("22 · 95% confident")).toBeTruthy();
    const kinds = within(matrix).getAllByRole("rowheader").map((th) => th.querySelector("div")?.textContent);
    expect(kinds).toEqual(["Coding", "Math", "Not classified"]);
    expect(screen.getByTestId("task-cell-coding-anthropic/claude-sonnet-5").textContent).toContain("5% err");
    expect(screen.getByTestId("task-cell-math-openai/gpt-6-astra").textContent).toBe("8no errors");
    expect(screen.getByText("Strength")).toBeTruthy();
    expect(screen.getByText("Tier order")).toBeTruthy();
  });

  it("is left out when no kind of work was ever named", () => {
    const r = sampleRoutingReport();
    r.by_task = [{ ...r.by_task[2] }];
    r.task_models = [];
    render(<RoutingPanel report={r} window={window} />);
    expect(screen.queryByTestId("routing-task-matrix")).toBeNull();
  });
});

describe("RoutingSessions", () => {
  it("charges corrections to the route before them and counts kept conversations", () => {
    render(<RoutingPanel report={sampleRoutingReport()} window={window} />);
    const byTier = screen.getByTestId("routing-corrections-by-tier");
    expect(within(byTier).getByTestId("correction-row-fast").textContent).toContain("50%");
    const stats = screen.getByTestId("routing-session-stats").textContent ?? "";
    expect(stats).toContain("3 · 25.0%");
    expect(stats).toContain("83%");
    expect(stats).toContain("4 · 10.0%");
    const recent = screen.getByTestId("routing-recent-corrections");
    expect(within(recent).getByText("escalated")).toBeTruthy();
    expect(within(recent).getByText("Not remembered")).toBeTruthy();
    expect(within(recent).getByText("Debugging")).toBeTruthy();
  });

  it("opens the escalated corrections, and names none where the surface lists no requests", () => {
    const open = vi.fn();
    const { unmount } = render(<RoutingPanel report={sampleRoutingReport()} window={window} onOpenRequests={open} />);
    fireEvent.click(screen.getByRole("button", { name: "Show escalated corrections" }));
    expect(open).toHaveBeenLastCalledWith({ reason: "correction_escalated" });
    unmount();
    const platform = sampleRoutingReport();
    platform.recent_corrections = null;
    render(<RoutingPanel report={platform} window={window} />);
    expect(screen.getByTestId("routing-corrections-by-tier")).toBeTruthy();
    expect(screen.queryByTestId("routing-recent-corrections")).toBeNull();
  });

  it("is left out before any follow-up", () => {
    const r = sampleRoutingReport();
    r.totals.sessions = { follow_ups: 0, corrections: 0, correction_rate: null, remembered: 0, escalated: 0, sticky: 0, sticky_share: null };
    render(<RoutingPanel report={r} window={window} />);
    expect(screen.queryByTestId("routing-sessions")).toBeNull();
  });
});

describe("Auto routing tab", () => {
  beforeEach(() => invalidateAnalytics());
  const now = () => new Date("2026-09-25T00:00:00Z");

  function source(supportsRequests: boolean) {
    const fetchJson = vi.fn(async (url: string) => {
      if (url.includes("/routing?")) return sampleRoutingReport();
      if (url.includes("/requests?")) return { data: [] };
      return {};
    });
    return {
      source: createHttpAnalyticsSource({
        key: `routing:${supportsRequests}`,
        title: "Acme",
        base: "/analytics",
        fetchJson: fetchJson as never,
        dimensions: ["model"],
        filterKeys: ["model"],
        supportsRequests,
      }),
      fetchJson,
    };
  }

  it("is offered in Advanced, and a tier opens Requests narrowed to it", async () => {
    const { source: s } = source(true);
    const onStateChange = vi.fn();
    const state: AnalyticsViewState = { ...DEFAULT_VIEW_STATE, tab: "routing" };
    render(<AnalyticsWorkspace source={s} state={state} now={now} onStateChange={onStateChange} />);
    expect(screen.getByTestId("tab-routing")).toBeTruthy();
    await screen.findByTestId("routing-panel");
    fireEvent.click(screen.getByRole("button", { name: /frontier/ }));
    expect(onStateChange).toHaveBeenLastCalledWith({ tab: "requests", route: { routed: true, tier: "frontier" } });
  });

  it("is hidden in Simple mode", () => {
    const { source: s } = source(true);
    render(<AnalyticsWorkspace source={s} state={DEFAULT_VIEW_STATE} now={now} onStateChange={vi.fn()} depth="simple" />);
    expect(screen.queryByTestId("tab-routing")).toBeNull();
  });

  it("narrows the request listing and clears the narrowing from its chip", async () => {
    const { source: s, fetchJson } = source(true);
    const onStateChange = vi.fn();
    const state: AnalyticsViewState = { ...DEFAULT_VIEW_STATE, tab: "requests", route: { routed: true, tier: "fast" } };
    render(<AnalyticsWorkspace source={s} state={state} now={now} onStateChange={onStateChange} />);
    await waitFor(() => expect(fetchJson.mock.calls.some(([u]) => String(u).includes("/requests?") && String(u).includes("routed=true&route_tier=fast"))).toBe(true));
    expect(screen.getByTestId("requests-route-filter").textContent).toContain("tier fast");
    fireEvent.click(screen.getByRole("button", { name: "Show every request" }));
    expect(onStateChange).toHaveBeenLastCalledWith({ route: undefined });
  });
});
