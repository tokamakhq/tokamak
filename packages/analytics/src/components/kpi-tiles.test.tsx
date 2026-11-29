import { render, screen } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import { computeDelta } from "../lib/format";
import { KpiTile } from "./kpi-tiles";

describe("KpiTile", () => {
  it("shows the value, the hint and a signed delta", () => {
    render(<KpiTile label="Requests" value="1.2K" hint="900 previous" delta={computeDelta(1200, 900)} polarity="neutral" />);
    expect(screen.getByText("Requests")).toBeTruthy();
    expect(screen.getByText("1.2K")).toBeTruthy();
    expect(screen.getByText("900 previous")).toBeTruthy();
    expect(screen.getByText("+33.3%")).toBeTruthy();
  });

  it("colours a rise as bad when lower is good, and hides the delta while loading", () => {
    const { container, rerender } = render(
      <KpiTile label="Error rate" value="2.0%" delta={computeDelta(0.02, 0.01)} polarity="lower-is-good" />,
    );
    const badge = screen.getByText("+100%").closest("span");
    expect(badge?.className).toContain("text-destructive");

    rerender(<KpiTile label="Error rate" value="2.0%" delta={computeDelta(0.02, 0.01)} polarity="lower-is-good" loading />);
    expect(screen.queryByText("+100%")).toBeNull();
    expect(container.querySelector("[data-slot=skeleton], .animate-pulse")).toBeTruthy();
  });

  it("marks traffic with no baseline as new", () => {
    render(<KpiTile label="Spend" value="$4.00" delta={computeDelta(4, 0)} polarity="neutral" />);
    expect(screen.getByText("new")).toBeTruthy();
  });
});
