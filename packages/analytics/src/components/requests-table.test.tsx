import { render, screen, fireEvent, cleanup } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { Generation } from "../types";
import { RequestsTable, type RequestsFeed } from "./requests-table";

afterEach(cleanup);

const row: Generation = {
  id: 1, model: "test-model", provider: "test-provider", prompt_tokens: 0,
  completion_tokens: 0, cache_read_tokens: 0, cache_creation_tokens: 0,
  total_tokens: 0, estimated_cost_usd: "0", stream: false, source: "passthrough",
  status: 200, billing_status: "final", created_at: "2026-09-05T00:00:00Z",
};
function feed(generation: Generation): RequestsFeed {
  return { rows: [generation], isLoading: false, isLoadingMore: false,
    hasMore: false, error: null, loadMore: () => {}, reload: () => {} };
}

describe("request usage presence", () => {
  it("shows unknown counts and cost while retaining the real finish reason", () => {
    render(<RequestsTable feed={feed({ ...row, usage_reported: false, finish_reason: "content_filter" })} />);
    expect(screen.getAllByText("Unknown")).toHaveLength(2);
    fireEvent.click(screen.getByText("test-model"));
    expect(screen.getByText("content_filter")).toBeTruthy();
    expect(screen.getAllByText("Unknown")).toHaveLength(5);
    expect(screen.queryByText("0 / 0")).toBeNull();
  });
  it("preserves measured zeroes", () => {
    render(<RequestsTable feed={feed({ ...row, usage_reported: true, finish_reason: "stop" })} />);
    expect(screen.queryByText("Unknown")).toBeNull();
    fireEvent.click(screen.getByText("test-model"));
    expect(screen.queryByText("Unknown")).toBeNull();
    expect(screen.getByText("0 / 0")).toBeTruthy();
  });
  it.each([undefined, null])("treats a missing usage flag (%s) as unknown", (usage_reported) => {
    render(<RequestsTable feed={feed({ ...row, usage_reported, finish_reason: "stop" })} />);
    expect(screen.getAllByText("Unknown")).toHaveLength(2);
    expect(screen.getByTitle("Usage unknown")).toBeTruthy();
    fireEvent.click(screen.getByText("test-model"));
    expect(screen.getAllByText("Unknown")).toHaveLength(5);
    expect(screen.queryByText("0 / 0")).toBeNull();
  });
  it("recognizes legacy missing-usage markers", () => {
    render(<RequestsTable feed={feed({ ...row, finish_reason: "usage_not_reported" })} />);
    expect(screen.getAllByText("Unknown")).toHaveLength(2);
  });
});

describe("request investigation", () => {
  it.each([undefined, 0, 302])("does not invent success for status %s", (status) => {
    render(<RequestsTable feed={feed({ ...row, status, usage_reported: true })} />);
    expect(screen.queryByText("Success")).toBeNull();
    expect(screen.getByText(status ? `HTTP ${status}` : status === 0 ? "HTTP 0" : "Unknown")).toBeTruthy();
  });
  it("keeps recorded failures distinct from settlement and loads evidence only on expansion", () => {
    const evidence = vi.fn(() => <p>Exact settlement evidence</p>);
    render(<RequestsTable feed={feed({ ...row, status: 429, execution_id: "execution-1", api_key_id: "key-1" })} keyLabel={() => "Build key"} renderEvidence={evidence} />);
    expect(screen.getByText("Build key")).toBeTruthy();
    expect(evidence).not.toHaveBeenCalled();
    fireEvent.click(screen.getByText("test-model"));
    expect(screen.getByText("execution-1")).toBeTruthy();
    expect(screen.getByText("final")).toBeTruthy();
    expect(screen.getByText("Exact settlement evidence")).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Hide request details" }));
    expect(screen.queryByText("Exact settlement evidence")).toBeNull();
  });
});

describe("auto routing", () => {
  it("marks a tokamak/auto request and explains the choice in the detail", () => {
    render(<RequestsTable feed={feed({ ...row, usage_reported: true, model_route: {
      requested: "tokamak/auto", tier: "fast", classified_tier: "fast", reason: "classified", confidence: 0.97, cached: true,
    } })} />);
    expect(screen.getByText("auto")).toBeTruthy();
    expect(screen.getByTitle("tokamak/auto → test-model")).toBeTruthy();
    fireEvent.click(screen.getByText("test-model"));
    expect(screen.getByText("tokamak/auto → fast tier · classified · confidence 0.97 · same turn as an earlier request")).toBeTruthy();
  });
  it("shows nothing extra for a request that named its model", () => {
    render(<RequestsTable feed={feed({ ...row, usage_reported: true })} />);
    expect(screen.queryByText("auto")).toBeNull();
    fireEvent.click(screen.getByText("test-model"));
    expect(screen.queryByText("Auto routing")).toBeNull();
  });
});
