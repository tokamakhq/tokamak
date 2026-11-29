import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import { BreakdownTable } from "./breakdown-panel";
import { LeaderboardPanel } from "./leaderboard-panel";
import type { AnalyticsQuery, AnalyticsSource, BreakdownPage, BreakdownRow, Totals } from "../types";

const row = (key: string, label: string, cost: string, agent = false): BreakdownRow => ({
  key,
  label,
  request_count: 2,
  total_prompt_tokens: 10,
  total_completion_tokens: 10,
  total_tokens: 20,
  estimated_cost_usd: cost,
  last_active_at: "2026-09-01T00:00:00Z",
  ...(agent ? { principal_kind: "agent" as const } : {}),
});

const page: BreakdownPage = {
  dimension: "user",
  total: 2,
  offset: 0,
  limit: 25,
  rows: [row("50", "invoice-reader", "2", true), row("9", "ada@acme.test", "1")],
};

it("marks an agent's member row so it never reads as a person", () => {
  render(<BreakdownTable dimension="user" page={page} metric="cost" sort="cost" labelFor={(_, key) => page.rows.find((r) => r.key === key)?.label ?? key} />);
  const badges = screen.getAllByTestId("agent-badge");
  expect(badges).toHaveLength(1);
  expect(badges[0].closest("tr")?.textContent).toContain("invoice-reader");
  expect(screen.getByText("ada@acme.test").closest("tr")?.querySelector("[data-testid=agent-badge]")).toBeNull();
});

it("only member rows carry the badge", () => {
  render(<BreakdownTable dimension="model" page={{ ...page, dimension: "model" }} metric="cost" sort="cost" labelFor={(_, key) => key} />);
  expect(screen.queryByTestId("agent-badge")).toBeNull();
});

it("ranks an agent with its name and badge, and opens it as an agent", async () => {
  const totals: Totals = { request_count: 4, total_prompt_tokens: 20, total_completion_tokens: 20, total_tokens: 40, estimated_cost_usd: "3", active_users: 2, active_keys: 1, active_models: 1 };
  const source = {
    key: "org:5",
    dimensions: ["user"],
    breakdown: vi.fn(async () => page),
    summary: vi.fn(async () => ({ period: { start_date: "", end_date: "" }, previous_period: { start_date: "2026-08-01", end_date: "2026-09-01" }, current: totals, previous: totals })),
  } as unknown as AnalyticsSource;
  const query: AnalyticsQuery = { window: { start: "2026-09-01", end: "2026-10-01" }, filters: {} } as unknown as AnalyticsQuery;
  const onDrill = vi.fn();
  render(<LeaderboardPanel source={source} query={query} metric="cost" dimension="user" onMetric={() => {}} onDimension={() => {}} onDrill={onDrill} />);
  const open = await screen.findByRole("button", { name: "Open agent invoice-reader" });
  expect(screen.getByRole("button", { name: "Open member ada@acme.test" })).toBeTruthy();
  await waitFor(() => expect(screen.getAllByTestId("agent-badge").length).toBeGreaterThanOrEqual(2));
  fireEvent.click(open);
  expect(onDrill).toHaveBeenCalledWith("user", expect.objectContaining({ key: "50", principal_kind: "agent" }));
});
