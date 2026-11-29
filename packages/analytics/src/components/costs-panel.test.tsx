import { render, screen } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import type { Reliability, Summary } from "../types";
import { MAX_RELIABILITY_DAYS } from "../lib/ranges";
import { CostsPanel } from "./costs-panel";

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
  period: { start_date: "2026-09-07", end_date: "2026-09-14" },
  previous_period: { start_date: "2026-08-31", end_date: "2026-09-07" },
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

describe("CostsPanel", () => {
  it("reports recorded cost, a descriptive unit cost and cache tokens, and labels the unmeasured", () => {
    render(<CostsPanel summary={summary} reliability={reliability} reliabilityAvailable depth="simple" />);
    // The usage cost, and 12.50 / 1M tokens × 1M = $12.50 per 1M tokens.
    expect(screen.getAllByText("$12.50")).toHaveLength(2);
    expect(screen.getByText("Blended cost per 1M tokens")).toBeTruthy();
    expect(screen.getByText("120K")).toBeTruthy();
    expect(screen.getAllByText("Not established").length).toBeGreaterThanOrEqual(4);
    expect(screen.getByText(/not wallet debits/)).toBeTruthy();
    // Simple has no previous-period rows.
    expect(screen.queryByText("Previous period")).toBeNull();
  });
  it("adds the previous-period comparison in Advanced and states the partial-window caveat", () => {
    render(<CostsPanel summary={summary} reliability={reliability} reliabilityAvailable depth="advanced" />);
    expect(screen.getByText("Previous period")).toBeTruthy();
    expect(screen.getByText("$10.00")).toBeTruthy();
    expect(screen.getByText(/partial current window/)).toBeTruthy();
  });
  it("explains the window bound instead of showing zero cache tokens", () => {
    render(<CostsPanel summary={summary} reliability={undefined} reliabilityAvailable={false} depth="simple" />);
    expect(screen.getAllByText(`Windows ≤ ${MAX_RELIABILITY_DAYS} days`).length).toBe(2);
  });
});
