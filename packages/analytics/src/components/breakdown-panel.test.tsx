import { fireEvent, render, screen } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import { BreakdownTable } from "./breakdown-panel";
import { parseViewState, serializeViewState } from "../lib/state";
import type { BreakdownPage } from "../types";

it("does not present unsupported workload filtering as a keyboard action", () => {
  const onDrill = vi.fn();
  const page: BreakdownPage = {
    dimension: "workload_class",
    total: 1,
    offset: 0,
    limit: 5,
    rows: [
      {
        key: "batch",
        label: "Batch",
        request_count: 2,
        total_prompt_tokens: 10,
        total_completion_tokens: 10,
        total_tokens: 20,
        estimated_cost_usd: "0.01",
        last_active_at: "2026-09-01T00:00:00Z",
      },
    ],
  };
  const { rerender } = render(
    <BreakdownTable
      dimension="workload_class"
      page={page}
      metric="requests"
      sort="requests"
      labelFor={(_, key) => key}
      onDrill={onDrill}
    />,
  );
  const row = screen.getByText("batch").closest("tr");
  if (!row) throw new Error("Expected workload table row");
  expect(row.getAttribute("tabindex")).toBeNull();
  fireEvent.click(row);
  expect(onDrill).not.toHaveBeenCalled();
  rerender(
    <BreakdownTable
      dimension="model"
      page={{ ...page, dimension: "model" }}
      metric="requests"
      sort="requests"
      labelFor={(_, key) => key}
      onDrill={onDrill}
    />,
  );
  fireEvent.keyDown(
    screen.getByRole("row", { name: "Filter by model batch" }),
    { key: "Enter" },
  );
  expect(onDrill).toHaveBeenCalledOnce();
});

it("keeps workload breakdown and split selections in bookmarks", () => {
  const state = parseViewState({
    tab: "breakdown",
    by: "workload_class",
    split: "workload_class",
    range: "30d",
  });
  expect(state.by).toBe("workload_class");
  expect(serializeViewState(state)).toMatchObject({
    by: "workload_class",
    split: "workload_class",
    range: "30d",
  });
});
