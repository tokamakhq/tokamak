import { beforeEach, expect, it, vi } from "vitest";

const service = vi.hoisted(() => ({ configuration: vi.fn(), connections: vi.fn(), revoke: vi.fn() }));
vi.mock("@/services/mcp-service", () => ({ mcpService: service }));
import { useMcpStore } from "./mcp-store";
import type { McpConnection } from "@/services/mcp-service";

const connection = (organizationId: number, id = "grant-a"): McpConnection => ({ id, organization_id: organizationId, email: "member@example.test", client_id: "tokamak-cli", scopes: ["tokamak.usage.read"], resource: "https://api.example.test/v1/mcp", created_at: "2026-10-08T00:00:00Z", expires_at: "2026-11-01T00:00:00Z", last_used_at: null, revoked_at: null });

beforeEach(() => {
  useMcpStore.getState().reset();
  service.configuration.mockReset().mockResolvedValue({ enabled: true });
  service.connections.mockReset().mockResolvedValue([]);
  service.revoke.mockReset().mockResolvedValue(undefined);
});

it("discards late responses after switching organization", async () => {
  let finish: (value: McpConnection[]) => void = () => {};
  service.connections.mockReturnValueOnce(new Promise<McpConnection[]>((resolve) => { finish = resolve; })).mockResolvedValueOnce([connection(43, "grant-b")]);
  const first = useMcpStore.getState().load("user-a", 42);
  await useMcpStore.getState().load("user-a", 43);
  finish([connection(42)]); await first;
  expect(useMcpStore.getState().connections.map((row) => row.id)).toEqual(["grant-b"]);
});

it("discards late responses after identity reset", async () => {
  let finish: (value: McpConnection[]) => void = () => {};
  service.connections.mockReturnValueOnce(new Promise<McpConnection[]>((resolve) => { finish = resolve; }));
  const pending = useMcpStore.getState().load("user-a", 42);
  useMcpStore.getState().reset(); finish([connection(42)]); await pending;
  expect(useMcpStore.getState().selection).toBeNull(); expect(useMcpStore.getState().connections).toEqual([]);
});

it("revokes immutably and refuses stale scopes", async () => {
  service.connections.mockResolvedValue([connection(42)]);
  await useMcpStore.getState().load("user-a", 42);
  const previous = useMcpStore.getState().connections;
  await expect(useMcpStore.getState().revoke("other-user", 42, "grant-a")).rejects.toThrow("changed");
  expect(service.revoke).not.toHaveBeenCalled();
  await useMcpStore.getState().revoke("user-a", 42, "grant-a");
  expect(previous[0].revoked_at).toBeNull(); expect(useMcpStore.getState().connections[0].revoked_at).not.toBeNull();
});

it("never applies a late revocation to the next account", async () => {
  service.connections.mockResolvedValue([connection(42)]);
  await useMcpStore.getState().load("user-a", 42);
  let finish: () => void = () => {};
  service.revoke.mockReturnValue(new Promise<void>((resolve) => { finish = resolve; }));
  const pending = useMcpStore.getState().revoke("user-a", 42, "grant-a");
  await useMcpStore.getState().load("user-b", 42);
  finish(); await pending;
  expect(useMcpStore.getState().connections[0].revoked_at).toBeNull();
});
