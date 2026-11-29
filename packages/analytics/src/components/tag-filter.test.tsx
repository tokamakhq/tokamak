import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { AnalyticsWorkspace } from "./workspace";
import { TagFilter, normalizeTag } from "./tag-filter";
import { analyticsParams, createHttpAnalyticsSource } from "../source";
import { invalidateAnalytics } from "../lib/query";
import { DEFAULT_VIEW_STATE, parseViewState, serializeViewState } from "../lib/state";
import type { AnalyticsQuery, BreakdownRow } from "../types";

beforeEach(() => invalidateAnalytics());

const NOW = () => new Date("2026-10-17T12:00:00Z");
const TOTALS = { request_count: 3, total_prompt_tokens: 20, total_completion_tokens: 10, total_tokens: 30, estimated_cost_usd: "1.5", active_users: 1, active_agents: 0, active_keys: 1, active_models: 1 };

function row(key: string, requests: number): BreakdownRow {
  return { key, label: "", request_count: requests, total_tokens: requests * 10, total_prompt_tokens: 0, total_completion_tokens: 0, estimated_cost_usd: "0.5", last_active_at: "" };
}

function tagSource(read: (url: string) => unknown, filterKeys: ("tag" | "model")[] = ["tag", "model"]) {
  return createHttpAnalyticsSource({
    key: `tag-test:${Math.random()}`,
    title: "Test",
    base: "/analytics",
    fetchJson: vi.fn(async (url: string) => read(url)) as never,
    dimensions: ["model", "tag"],
    filterKeys,
    supportsRequests: true,
  });
}

describe("tag filter plumbing", () => {
  it("normalises like ingest and refuses what ingest drops", () => {
    expect(normalizeTag("  Exp-42 ")).toBe("exp-42");
    expect(normalizeTag("task:pick-and-place")).toBe("task:pick-and-place");
    expect(normalizeTag("-leading")).toBeNull();
    expect(normalizeTag("a,b")).toBeNull();
    expect(normalizeTag("x".repeat(65))).toBeNull();
  });

  it("sends tag= only where the surface honours it", () => {
    const query: AnalyticsQuery = { window: { start: "2026-10-10", end: "2026-10-17" }, filters: { tag: "exp-42" } };
    expect(analyticsParams(query, ["tag"]).get("tag")).toBe("exp-42");
    expect(analyticsParams(query, ["model"]).has("tag")).toBe(false);
  });

  it("round-trips through the URL", () => {
    const state = { ...DEFAULT_VIEW_STATE, filters: { tag: "exp-42" } };
    const search = serializeViewState(state);
    expect(search.tag).toBe("exp-42");
    expect(parseViewState(search).filters.tag).toBe("exp-42");
  });
});

describe("TagFilter", () => {
  it("lists the window's tags without its own tag filter, and Untagged", async () => {
    const read = vi.fn((url: string) => ({ dimension: "tag", rows: [row("exp-42", 12), row("none", 40), row("exp-41", 3)], total: 3, limit: 50, offset: 0, url }));
    const source = tagSource(read);
    const onChange = vi.fn();
    const query: AnalyticsQuery = { window: { start: "2026-10-10", end: "2026-10-17" }, filters: { tag: "exp-41", model: "m" } };
    render(<TagFilter source={source} query={query} value="exp-41" onChange={onChange} />);
    fireEvent.click(screen.getByRole("button", { name: "Tag filter: exp-41" }));
    await screen.findByText("exp-42");
    const url = new URL(read.mock.calls[0][0], "http://x");
    expect(url.searchParams.get("by")).toBe("tag");
    expect(url.searchParams.has("tag")).toBe(false);
    expect(url.searchParams.get("model")).toBe("m");
    expect(screen.getByText(/Data capture default\s+tags are added to capture records only/)).toBeTruthy();

    fireEvent.click(screen.getByRole("option", { name: /Untagged/ }));
    expect(onChange).toHaveBeenLastCalledWith("none");
  });

  it("accepts a typed tag in its stored form and rejects a malformed one", async () => {
    const source = tagSource(() => ({ dimension: "tag", rows: [row("exp-42", 1)], total: 1, limit: 50, offset: 0 }));
    const onChange = vi.fn();
    render(<TagFilter source={source} query={{ window: { start: "2026-10-10", end: "2026-10-17" }, filters: {} }} onChange={onChange} />);
    fireEvent.click(screen.getByRole("button", { name: "Filter by tag" }));
    const input = await screen.findByLabelText("Search or type a tag");
    fireEvent.change(input, { target: { value: "bad tag" } });
    expect(screen.getByText(/Tags are up to 64 characters/)).toBeTruthy();
    fireEvent.change(input, { target: { value: " Batch-7 " } });
    fireEvent.keyDown(input, { key: "Enter" });
    expect(onChange).toHaveBeenLastCalledWith("batch-7");
  });
});

describe("workspace with a tag filter", () => {
  it("narrows every read, shows the chip and lets a tag row set the filter", async () => {
    const read = vi.fn((url: string) => {
      if (url.includes("/breakdown?")) return { dimension: "tag", rows: [row("exp-42", 2), row("task:a", 1)], total: 2, limit: 25, offset: 0 };
      if (url.includes("/summary?")) return { period: { start_date: "", end_date: "" }, previous_period: { start_date: "", end_date: "" }, current: TOTALS, previous: TOTALS };
      return { points: [], granularity: "day" };
    });
    const source = tagSource(read);
    const onStateChange = vi.fn();
    render(<AnalyticsWorkspace source={source} state={{ ...DEFAULT_VIEW_STATE, range: "7d", tab: "breakdown", by: "tag", filters: { tag: "exp-42" } }} now={NOW} onStateChange={onStateChange} />);
    await screen.findByText("task:a");
    expect(screen.getByTestId("analytics-filters").textContent).toContain("exp-42");
    expect(screen.getByText(/The tags on requests tagged exp-42/)).toBeTruthy();
    const urls = read.mock.calls.map(([url]) => new URL(url, "http://x"));
    expect(urls.length).toBeGreaterThan(0);
    expect(urls.every((u) => u.searchParams.get("tag") === "exp-42")).toBe(true);

    fireEvent.click(screen.getByRole("row", { name: /Filter by tag task:a/ }));
    expect(onStateChange).toHaveBeenLastCalledWith(expect.objectContaining({ filters: { tag: "task:a" } }));
  });

  it("skips the reads past 92 days and offers the two ways out", async () => {
    const read = vi.fn(() => ({}));
    const source = tagSource(read);
    const onStateChange = vi.fn();
    render(<AnalyticsWorkspace source={source} state={{ ...DEFAULT_VIEW_STATE, range: "custom", start: "2025-10-17", end: "2026-10-16", filters: { tag: "exp-42" } }} now={NOW} onStateChange={onStateChange} />);
    expect(screen.getByTestId("analytics-tag-window").textContent).toContain("up to 92 days");
    expect(screen.queryByTestId("kpi-requests")).toBeNull();
    await waitFor(() => expect(read).not.toHaveBeenCalled());
    fireEvent.click(screen.getByRole("button", { name: "Use last 90 days" }));
    expect(onStateChange).toHaveBeenLastCalledWith(expect.objectContaining({ range: "90d" }));
    fireEvent.click(screen.getByRole("button", { name: "Remove tag filter" }));
    expect(onStateChange).toHaveBeenLastCalledWith(expect.objectContaining({ filters: {} }));
  });

  it("shows each request's tags in the listing", async () => {
    const source = tagSource((url) =>
      url.includes("/requests?")
        ? { data: [{ id: 1, model: "test-model", status: 200, billing_status: "final", created_at: "2026-10-17T00:00:00Z", tags: ["exp-42", "task:a", "team:robotics"] }] }
        : {},
    );
    render(<AnalyticsWorkspace source={source} state={{ ...DEFAULT_VIEW_STATE, tab: "requests", filters: { tag: "exp-42" } }} now={NOW} onStateChange={vi.fn()} />);
    await screen.findByText("test-model");
    const cell = screen.getByTestId("request-tags");
    expect(cell.textContent).toContain("exp-42");
    expect(cell.textContent).toContain("+1");
  });

  it("offers no tag picker where the surface has no tag filter", () => {
    const source = tagSource(() => ({}), ["model"]);
    render(<AnalyticsWorkspace source={source} state={{ ...DEFAULT_VIEW_STATE, tab: "requests" }} now={NOW} onStateChange={vi.fn()} />);
    expect(screen.queryByTestId("analytics-tag-filter")).toBeNull();
  });
});
