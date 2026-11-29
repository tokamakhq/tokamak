import { beforeEach, expect, it, vi } from "vitest";
const read = vi.fn();
vi.mock("@/lib/api-client", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/lib/api-client")>()),
  fetchJsonWithAuth: (...args: unknown[]) => read(...args),
}));
import { memberInsightsSource, myInsightsSource, orgInsightsSource, teamInsightsSource } from "./insights-service";

beforeEach(() => read.mockReset().mockResolvedValue({}));
const query = {
  window: { start: "2026-09-01", end: "2026-09-17" },
  // Stale usage-only filters and an attempt to widen the audience: none may travel.
  filters: { provider: "openai", agentId: "codex", teamId: "999", userId: "999", model: "opus-5" },
};
const url = () => new URL(read.mock.calls.at(-1)?.[0] as string, "http://localhost:33001");

it("reads the caller's own sessions from the member mount, never sending a user id", async () => {
  // The signed-in identity carries the OIDC subject, a UUID; core's user_id
  // filter is numeric and answers 400 to it, so the scope must come from the
  // server, not from a pinned filter.
  const identity = { userId: "92867f7d-cb32-4918-9b40-b00ccbaf24b6", organizationId: 42 };
  const source = myInsightsSource(identity);
  await source.summary(query, 420);
  expect(url().pathname).toBe("/v1/usage/me/analytics/activity/summary");
  expect(url().searchParams.get("tz_offset")).toBe("420");
  expect(url().searchParams.get("model")).toBe("opus-5");
  for (const key of ["user_id", "provider", "agent_id", "team_id", "organization_id"]) expect(url().searchParams.has(key)).toBe(false);
  await source.sessions!(query, { limit: 20 });
  expect(url().pathname).toBe("/v1/usage/me/analytics/sessions");
  expect(url().searchParams.has("user_id")).toBe(false);
  // The member mount has no roster, series or advanced insights.
  expect(source.members).toBeUndefined();
  expect(source.series).toBeUndefined();
  expect(source.insights).toBeUndefined();
  expect(source.key).not.toBe(myInsightsSource({ ...identity, userId: "another-subject" }).key);
});

it("reads a team through the admin surface pinned to the team", async () => {
  const admin = teamInsightsSource({ userId: 9, organizationId: 42 }, { id: 7, name: "Platform" });
  await admin.heatmap(query, "member_hour", 0);
  expect(url().pathname).toBe("/v1/admin/active-org/usage/analytics/activity/heatmap");
  expect(url().searchParams.get("grain")).toBe("member_hour");
  await admin.sessions?.(query, { live: true });
  expect(url().pathname).toBe("/v1/admin/active-org/usage/analytics/sessions");
  // The pin wins over the stale team filter in the view state.
  expect(url().searchParams.get("team_id")).toBe("7");
  expect(url().searchParams.get("live")).toBe("true");
});

it("always uses the admin surface for the organization and pins a member for the member page", async () => {
  await orgInsightsSource({ userId: 9, organizationId: 42 }).summary(query, 0);
  expect(url().pathname).toBe("/v1/admin/active-org/usage/analytics/activity/summary");
  // The organization view honours a member narrowing from the view state.
  expect(url().searchParams.get("user_id")).toBe("999");

  const member = memberInsightsSource({ userId: 9, organizationId: 42 }, { id: 31, name: "Ann" }, { admin: true });
  await member.timeline?.("abc");
  expect(url().pathname).toBe("/v1/admin/active-org/usage/analytics/sessions/abc/timeline");
  await member.heatmap(query, "day", 0);
  expect(url().searchParams.get("user_id")).toBe("31");
  expect(member.filterKeys).toEqual(["model", "apiKeyId"]);
});
