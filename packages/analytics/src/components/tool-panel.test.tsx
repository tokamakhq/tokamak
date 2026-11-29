import { render, screen } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import { ToolPanel, clientLabel, coverage } from "./tool-panel";
import type { ToolReport, ToolRow } from "../types";
const row: ToolRow = {
  client: "unknown",
  requests: 1,
  active_owners: 1,
  active_keys: 1,
  tokens: 0,
  usage_cost_usd: "0.000001234567",
  settled_usage_cost_usd: "0",
  known_status: 0,
  failed: 0,
  throttled: 0,
  known_usage: 0,
  mean_latency_ms: null,
  p95_latency_ms: null,
  request_share: 1,
  owner_adoption: 1,
  token_share: null,
  cost_share: 1,
  error_rate: null,
  requests_per_minute: 0.01,
  cost_per_request: "0.000001234567",
};
const report: ToolReport = {
  period: { start_date: "2026-09-01", end_date: "2026-09-02" },
  totals: row,
  tools: [row],
  activity: [],
  attribution_coverage: 0,
  telemetry_available: true,
  warnings: ["Caller-declared labels cannot change quotas."],
};
describe("ToolPanel", () => {
  it("uses unknown labels for removed integrations without dropping usage", () => {
    expect(clientLabel("cline")).toBe("Unknown");
    expect(clientLabel("goose")).toBe("Unknown");
    expect(clientLabel("jan-agent")).toBe("Jan Agent");
    render(
      <ToolPanel
        report={{ ...report, tools: [{ ...row, client: "goose" }] }}
      />,
    );
    expect(screen.getByText("Unknown")).toBeTruthy();
    expect(screen.getAllByTitle("0.000001234567")).toHaveLength(2);
  });
  it("distinguishes unknown attribution and missing activity from zero tool use", () => {
    render(<ToolPanel report={report} />);
    expect(screen.getByText("Unknown")).toBeTruthy();
    expect(screen.getByText("No client activity received")).toBeTruthy();
    expect(screen.getByText(/does not establish zero tool use/)).toBeTruthy();
    expect(
      screen.getByText("Caller-declared labels cannot change quotas."),
    ).toBeTruthy();
    expect(screen.getAllByTitle("0.000001234567")).toHaveLength(2);
    expect(coverage(0, 0)).toBeNull();
    expect(coverage(0, 4)).toBe(0);
  });
  it("hides stale reports on an error and explains unavailable provider attribution", () => {
    const { rerender } = render(
      <ToolPanel report={report} error={new Error("failed")} />,
    );
    expect(screen.queryByText("Unknown")).toBeNull();
    rerender(<ToolPanel report={{ ...report, telemetry_available: false }} />);
    expect(
      screen.getByText("Activity unavailable for this filter"),
    ).toBeTruthy();
  });
});
