import { fireEvent, render, screen } from "@testing-library/react";
import { beforeEach, expect, it, vi } from "vitest";
import { AnalyticsWorkspace } from "./workspace";
import { createHttpAnalyticsSource } from "../source";
import { invalidateAnalytics } from "../lib/query";
import { DEFAULT_VIEW_STATE } from "../lib/state";

beforeEach(() => invalidateAnalytics());

it("opens request investigations without depending on overview services", async () => {
  const read = vi.fn(async (url: string) => {
    if (url.includes("/requests?")) return { data: [{ id: 1, execution_id: "execution-1", model: "test-model", status: 200, billing_status: "pending", created_at: "2026-09-08T00:00:00Z" }] };
    throw new Error("Overview unavailable");
  });
  const source = createHttpAnalyticsSource({ key: "request-test:org42", title: "Test", base: "/analytics", fetchJson: read as never, dimensions: ["model"], filterKeys: ["model"], supportsRequests: true });
  render(<AnalyticsWorkspace source={source} state={{ ...DEFAULT_VIEW_STATE, tab: "requests" }} now={() => new Date("2026-09-08T00:00:00Z")} onStateChange={vi.fn()} requestTools={<p>Execution lookup</p>} renderRequestEvidence={() => <p>Host supplied evidence</p>} />);
  await screen.findByText("test-model");
  expect(screen.getByText("Execution lookup")).toBeTruthy();
  expect(screen.queryByText("Host supplied evidence")).toBeNull();
  expect(screen.queryByTestId("kpi-requests")).toBeNull();
  expect(read.mock.calls.every(([url]) => url.includes("/requests?"))).toBe(true);
  fireEvent.click(screen.getByRole("button", { name: "Show request details" }));
  expect(screen.getByText("Host supplied evidence")).toBeTruthy();
});

it("keeps existing hosts compatible when they supply no evidence extensions", async () => {
  const source = createHttpAnalyticsSource({ key: "platform-requests", title: "Platform", base: "/analytics", fetchJson: vi.fn().mockResolvedValue({ data: [] }), dimensions: ["model"], filterKeys: ["model"], supportsRequests: true });
  render(<AnalyticsWorkspace source={source} state={{ ...DEFAULT_VIEW_STATE, tab: "requests" }} onStateChange={vi.fn()} />);
  await screen.findByText("No requests match");
  expect(screen.queryByText("Execution lookup")).toBeNull();
});
