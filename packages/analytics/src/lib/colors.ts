import type { Metric } from "../types";

// Every colour is a design-system token. Series identity is fixed per metric
// (requests are always chart-1, completion tokens always chart-2, …) so the
// same thing reads the same across tiles, charts and legends, and dark mode
// follows the token rather than a hex value.

export const SERIES_COLOR = {
  requests: "var(--chart-1)",
  prompt: "var(--chart-1)",
  completion: "var(--chart-2)",
  cost: "var(--chart-3)",
  errors: "var(--chart-5)",
  latencyAvg: "var(--chart-3)",
  latencyP95: "var(--chart-4)",
  ttft: "var(--chart-6)",
  other: "var(--muted-foreground)",
} as const;

/** Identity palette for grouped series and breakdown swatches (8 + "other"). */
export const GROUP_COLORS = [
  "var(--chart-1)",
  "var(--chart-2)",
  "var(--chart-3)",
  "var(--chart-4)",
  "var(--chart-5)",
  "var(--chart-6)",
  "var(--chart-7)",
  "var(--chart-8)",
] as const;

export const OTHER_KEY = "__other__";

export function groupColor(index: number): string {
  return GROUP_COLORS[index % GROUP_COLORS.length];
}

export function metricColor(metric: Metric): string {
  switch (metric) {
    case "requests":
      return SERIES_COLOR.requests;
    case "tokens":
      return SERIES_COLOR.prompt;
    case "cost":
      return SERIES_COLOR.cost;
  }
}

/** Chrome shared by every chart: grid, axis and cursor come from the theme. */
export const CHART_CHROME = {
  grid: "var(--border)",
  cursor: "var(--muted)",
  axis: { tickLine: false, axisLine: false, tick: { fontSize: 11, fill: "var(--muted-foreground)" } },
} as const;
