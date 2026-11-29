import { render, screen } from "@testing-library/react";
import { describe, expect, it } from "vitest";

import { StatCard } from "./stat-card";

describe("StatCard", () => {
  it("renders label, value and hint", () => {
    render(<StatCard label="Spend · 7d" value="$42.00" hint="21 members" />);
    expect(screen.getByText("Spend · 7d")).toBeTruthy();
    expect(screen.getByText("$42.00")).toBeTruthy();
    expect(screen.getByText("21 members")).toBeTruthy();
  });

  it("swaps the value for a skeleton while loading, keeping the label", () => {
    const { container } = render(<StatCard label="Requests" value="1,234" loading />);
    expect(screen.getByText("Requests")).toBeTruthy();
    expect(screen.queryByText("1,234")).toBeNull();
    expect(container.querySelector('[data-slot="stat-card-skeleton"]')).toBeTruthy();
  });

  it("uses semantic tone classes, never a palette hue", () => {
    const { container } = render(<StatCard label="x" value="1" icon={<svg />} tone="success" />);
    const well = container.querySelector('[data-slot="stat-card"] > div[aria-hidden]');
    expect(well?.className).toContain("text-success");
    expect(well?.className).not.toMatch(/green|emerald|blue|purple/);
  });
});
