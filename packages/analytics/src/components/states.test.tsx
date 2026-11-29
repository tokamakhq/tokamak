import { fireEvent, render, screen } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import { EmptyState, ErrorBanner, Panel } from "./states";

describe("states", () => {
  it("Panel renders a header only when it has one", () => {
    const { container, rerender } = render(<Panel>body</Panel>);
    expect(container.querySelector("header")).toBeNull();
    rerender(
      <Panel title="Activity" description="over time" actions={<button type="button">act</button>}>
        body
      </Panel>,
    );
    expect(screen.getByRole("heading", { name: "Activity" })).toBeTruthy();
    expect(screen.getByText("over time")).toBeTruthy();
    expect(screen.getByRole("button", { name: "act" })).toBeTruthy();
  });

  it("ErrorBanner offers a retry that calls back", () => {
    const retry = vi.fn();
    render(<ErrorBanner message="Could not load" onRetry={retry} />);
    fireEvent.click(screen.getByRole("button", { name: /retry/i }));
    expect(retry).toHaveBeenCalledTimes(1);
    expect(screen.getByRole("alert")).toBeTruthy();
  });

  it("EmptyState is announced as a status", () => {
    render(<EmptyState title="No activity" description="Try a wider window." />);
    expect(screen.getByRole("status")).toBeTruthy();
    expect(screen.getByText("Try a wider window.")).toBeTruthy();
  });
});
