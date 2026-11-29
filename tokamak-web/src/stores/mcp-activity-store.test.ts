import { beforeEach, expect, it, vi } from "vitest";
const read = vi.hoisted(() => vi.fn());
vi.mock("@/services/mcp-activity-service", () => ({ mcpActivityService: { read } }));
import { useMcpActivityStore } from "./mcp-activity-store";
import type { McpActivityPage } from "@/services/mcp-activity-service";
const filter = { hours: 24 as const, outcome: "" as const };
const page = (organization: number, scope = "self"): McpActivityPage => ({ organization_id: organization, scope, records: [] } as unknown as McpActivityPage);
beforeEach(() => { useMcpActivityStore.getState().reset(); read.mockReset(); });

it("discards late responses after organization, identity or scope changes", async () => {
  let resolve!: (page: McpActivityPage) => void;
  read.mockImplementationOnce(() => new Promise((r) => { resolve = r; }));
  const stale = useMcpActivityStore.getState().load({ userId: "one", organizationId: 42, scope: "organization" }, filter);
  read.mockResolvedValueOnce(page(43));
  await useMcpActivityStore.getState().load({ userId: "two", organizationId: 43, scope: "self" }, filter);
  resolve(page(42, "organization")); await stale;
  expect(useMcpActivityStore.getState().page?.organization_id).toBe(43);
  expect(useMcpActivityStore.getState().selection).toEqual({ userId: "two", organizationId: 43, scope: "self" });
});

it("keeps last data with an explicit error during a failed refresh, then clears it on reset", async () => {
  const selection = { userId: "one", organizationId: 42, scope: "self" as const };
  read.mockResolvedValueOnce(page(42)); await useMcpActivityStore.getState().load(selection, filter);
  read.mockRejectedValueOnce(new Error("Unavailable")); await useMcpActivityStore.getState().load(selection, filter);
  expect(useMcpActivityStore.getState()).toMatchObject({ page: { organization_id: 42 }, error: "Unavailable", loading: false });
  useMcpActivityStore.getState().reset();
  expect(useMcpActivityStore.getState().page).toBeNull();
});
