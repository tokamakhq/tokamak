import { render, screen } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import type { Series } from "../types";
import { SeriesChart } from "./series-chart";

const window = { start: "2026-08-24", end: "2026-08-25" };

function point(day: string, requests: number, cost: string) {
  return {
    bucket_time: `${day}T00:00:00Z`,
    request_count: requests,
    total_prompt_tokens: 0,
    total_completion_tokens: 0,
    total_tokens: 0,
    estimated_cost_usd: cost,
  };
}

describe("SeriesChart", () => {
  it("shows an empty state when every bucket is zero", () => {
    const series: Series = { granularity: "day", points: [] };
    render(<SeriesChart series={series} window={window} granularity="day" metric="requests" labelFor={(_d, k) => k} />);
    expect(screen.getByText("No activity in this window")).toBeTruthy();
  });

  it("does not invent an 'Other' group from floating-point residue", () => {
    // Two groups whose decimal costs sum to the bucket's total exactly in
    // decimal but not in binary floating point.
    const series: Series = {
      granularity: "day",
      group_by: "organization",
      points: [point("2026-08-24", 3, "0.3"), point("2026-08-25", 2, "0.2")],
      groups: [
        { ...point("2026-08-24", 2, "0.1"), key: "1" },
        { ...point("2026-08-24", 1, "0.2"), key: "2" },
        { ...point("2026-08-25", 2, "0.2"), key: "1" },
      ],
    };
    render(
      <SeriesChart
        series={series}
        window={window}
        granularity="day"
        metric="cost"
        groupBy="organization"
        labelFor={(_d, k) => (k === "1" ? "Acme" : "Globex")}
      />,
    );
    expect(screen.getByText("Acme")).toBeTruthy();
    expect(screen.getByText("Globex")).toBeTruthy();
    expect(screen.queryByText("Other")).toBeNull();
  });

  it("folds a real remainder into 'Other'", () => {
    const series: Series = {
      granularity: "day",
      group_by: "model",
      points: [point("2026-08-24", 10, "1")],
      groups: [{ ...point("2026-08-24", 6, "0.6"), key: "gpt-4o" }],
    };
    render(
      <SeriesChart series={series} window={window} granularity="day" metric="requests" groupBy="model" labelFor={(_d, k) => k} />,
    );
    expect(screen.getByText("gpt-4o")).toBeTruthy();
    expect(screen.getByText("Other")).toBeTruthy();
  });
});
