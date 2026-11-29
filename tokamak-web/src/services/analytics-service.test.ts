import { beforeEach, expect, it, vi } from "vitest";
const read = vi.fn();
vi.mock("@/lib/api-client", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/lib/api-client")>()),
  fetchJsonWithAuth: (...args: unknown[]) => read(...args),
}));
import { ApiError } from "@/lib/api-client";
import {
  meAnalyticsSource,
  orgMemberAnalyticsAvailable,
  teamAnalyticsSource,
} from "./analytics-service";

beforeEach(() => read.mockReset().mockResolvedValue({ data: [] }));
const query = {
  window: { start: "2026-09-01", end: "2026-09-05" },
  filters: { organizationId: "999", teamId: "999" },
};
it("pins every personal analytics request to the selected organization", async () => {
  const source = meAnalyticsSource({ userId: 9, organizationId: 42 });
  await source.summary(query);
  await source.series(query, "day");
  await source.requests!(query);
  for (const [url] of read.mock.calls) {
    expect(new URL(url, "http://localhost:33001").searchParams.get("organization_id")).toBe("42");
    expect(new URL(url, "http://localhost:33001").searchParams.has("team_id")).toBe(false);
  }
  expect(source.key).not.toBe(
    meAnalyticsSource({ userId: 10, organizationId: 42 }).key,
  );
});
it("preserves caller-wide compatibility when no organization is selected", async () => {
  await meAnalyticsSource({ userId: 9 }).summary(query);
  expect(
    new URL(read.mock.calls[0][0], "http://localhost:33001").searchParams.has("organization_id"),
  ).toBe(false);
});
it("does not allow a stale filter to change the admin team audience", async () => {
  await teamAnalyticsSource(
    { userId: 9, organizationId: 42 },
    { id: 3, name: "Research" },
    { admin: true },
  ).summary(query);
  expect(new URL(read.mock.calls[0][0], "http://localhost:33001").searchParams.get("team_id")).toBe("3");
});
it("distinguishes an explicit permission denial from an access-probe outage", async () => {
  read.mockRejectedValueOnce(new ApiError(403, "denied"));
  await expect(orgMemberAnalyticsAvailable()).resolves.toBe(false);
  read.mockRejectedValueOnce(new ApiError(503, "unavailable"));
  await expect(orgMemberAnalyticsAvailable()).rejects.toThrow("unavailable");
});
