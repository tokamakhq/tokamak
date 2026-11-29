import { render, screen } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import { ReconciliationPanel } from "./reconciliation";

describe("session reconciliation", () => {
  it("distinguishes loading from unsupported counts", () => {
    render(<ReconciliationPanel loading />);
    expect(screen.getByRole("status").textContent).toContain("Loading reconciliation counts");
    expect(screen.queryByText("Reconciliation counts unavailable")).toBeNull();
  });
  it("distinguishes failures from unsupported counts", () => {
    render(<ReconciliationPanel error />);
    expect(screen.getByRole("alert").textContent).toContain("Could not load reconciliation counts");
    expect(screen.queryByText("Reconciliation counts unavailable")).toBeNull();
  });
  it("uses separate denominators and shows the counts", () => {
    render(<ReconciliationPanel counts={{ usage_sessions: 4, usage_without_telemetry: 1, telemetry_sessions: 6, telemetry_without_usage: 3 }} />);
    expect(screen.getByText("25.0%")).toBeTruthy();
    expect(screen.getByText("50.0%")).toBeTruthy();
    expect(screen.getByText("1 of 4 sessions")).toBeTruthy();
  });
  it("distinguishes a measured zero from an empty denominator", () => {
    render(<ReconciliationPanel counts={{ usage_sessions: 3, usage_without_telemetry: 0, telemetry_sessions: 0, telemetry_without_usage: 0 }} />);
    expect(screen.getByText("0.0%")).toBeTruthy();
    expect(screen.getByText("Not available")).toBeTruthy();
  });
  it("does not invent zeros for older servers", () => {
    render(<ReconciliationPanel />);
    expect(screen.getAllByText("Reconciliation counts unavailable")).toHaveLength(2);
  });
});
