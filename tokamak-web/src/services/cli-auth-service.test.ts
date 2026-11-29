import { beforeEach, expect, it, vi } from "vitest";
const fetchJsonWithAuth = vi.fn();
vi.mock("@/lib/api-client", () => ({
  fetchJsonWithAuth: (...args: unknown[]) => fetchJsonWithAuth(...args),
}));
import { decideCliLoginSession } from "./cli-auth-service";
beforeEach(() => fetchJsonWithAuth.mockReset().mockResolvedValue({ status: "approved" }));

it("sends the explicit payer and exact replaced key in the approval", async () => {
  await decideCliLoginSession("ABCD2345", true, 42, "old-key-id");
  const [url, init] = fetchJsonWithAuth.mock.calls[0] as [string, RequestInit];
  expect(url).toBe("/auth/cli/sessions/approve");
  expect(init.method).toBe("POST");
  expect(JSON.parse(init.body as string)).toEqual({ user_code: "ABCD2345", approve: true, organization_id: 42, replace_key_id: "old-key-id" });
});

it("does not invent a payer for an unprovisioned account", async () => {
  await decideCliLoginSession("ABCD2345", true);
  const [, init] = fetchJsonWithAuth.mock.calls[0] as [string, RequestInit];
  expect(JSON.parse(init.body as string)).toEqual({ user_code: "ABCD2345", approve: true });
});
