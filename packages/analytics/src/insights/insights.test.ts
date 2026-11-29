import { describe, expect, it } from "vitest";
import { heatStep } from "./heatmap";
import { collapseBuckets } from "./session-timeline";
import { clientLabel, initials } from "./sessions-table";
import { createHttpInsightsSource, localTZOffset, insightsFilterKeys } from "./source";

describe("insights source", () => {
  it("drops the usage-only filters and builds the Insights routes under the surface", async () => {
    const calls: string[] = [];
    const fetchJson = async <T,>(url: string): Promise<T> => {
      calls.push(url);
      return {} as T;
    };
    const source = createHttpInsightsSource({
      key: "org:u1:o2",
      title: "Org",
      base: "https://api.example.test/v1/admin/active-org/usage/analytics/",
      fetchJson,
      filterKeys: ["model", "provider", "apiKeyId", "userId", "teamId", "agentId"],
      supportsSessions: true,
      pinnedFilters: { teamId: "7" },
    });
    expect(source.filterKeys).toEqual(["model", "apiKeyId", "userId", "teamId"]);
    const query = { window: { start: "2026-09-01", end: "2026-09-17" }, filters: { provider: "openai", model: "opus-5", agentId: "codex" } };
    await source.summary(query, 420);
    await source.heatmap(query, "member_hour", 420);
    expect(source.sessions).toBeDefined();
    await source.sessions?.(query, { live: true, limit: 25, offset: 50, sort: "prompts" });
    await source.session?.("abc/def");
    await source.timeline?.("abc");
    expect(calls[0]).toBe("https://api.example.test/v1/admin/active-org/usage/analytics/activity/summary?start_date=2026-09-01&end_date=2026-09-17&model=opus-5&team_id=7&tz_offset=420");
    expect(calls[1]).toContain("/activity/heatmap?");
    expect(calls[1]).toContain("grain=member_hour");
    expect(calls[1]).not.toContain("provider=");
    expect(calls[1]).not.toContain("agent_id=");
    expect(calls[2]).toContain("/sessions?");
    expect(calls[2]).toContain("live=true&limit=25&offset=50&sort=prompts");
    expect(calls[3]).toBe("https://api.example.test/v1/admin/active-org/usage/analytics/sessions/abc%2Fdef");
    expect(calls[4]).toBe("https://api.example.test/v1/admin/active-org/usage/analytics/sessions/abc/timeline");
  });

  it("omits the member routes on a surface without a member dimension", () => {
    const source = createHttpInsightsSource({ key: "platform", title: "Platform", base: "/v1/admin/analytics", fetchJson: async <T,>() => ({}) as T, filterKeys: ["organizationId"], supportsSessions: false });
    expect(source.sessions).toBeUndefined();
    expect(source.session).toBeUndefined();
    expect(source.timeline).toBeUndefined();
    expect(insightsFilterKeys(["provider", "agentId"])).toEqual([]);
  });

  it("signs the browser offset the way the server reads it", () => {
    const utcPlus7 = new Date("2026-09-17T00:00:00Z");
    // getTimezoneOffset is -420 in UTC+7; the server wants +420.
    expect(localTZOffset(utcPlus7)).toBe(-utcPlus7.getTimezoneOffset());
  });
});

describe("heat map steps", () => {
  it("maps share to six steps with an explicit empty step", () => {
    expect(heatStep(0)).toBe(0);
    expect(heatStep(Number.NaN)).toBe(0);
    expect(heatStep(0.01)).toBe(1);
    expect(heatStep(0.5)).toBe(3);
    expect(heatStep(1)).toBe(5);
  });
});

describe("timeline collapse", () => {
  it("keeps one bar per minute for a short session and sums counts per bar", () => {
    const start = "2026-09-17T09:00:00Z";
    const end = "2026-09-17T09:05:00Z";
    const bars = collapseBuckets([
      { minute: "2026-09-17T09:00:00Z", prompts: 1, api_requests: 2, api_errors: 0, tool_results: 1, events: 4 },
      { minute: "2026-09-17T09:04:00Z", prompts: 0, api_requests: 3, api_errors: 1, tool_results: 0, events: 4 },
    ], start, end);
    expect(bars).toHaveLength(5);
    expect(bars[0]).toMatchObject({ prompts: 1, api_requests: 2, tool_results: 1, minutes: 1 });
    expect(bars[4]).toMatchObject({ api_requests: 3, api_errors: 1 });
  });
  it("collapses a two-day session into at most the bar budget", () => {
    const bars = collapseBuckets([], "2026-09-15T00:00:00Z", "2026-09-17T00:00:00Z", 240);
    expect(bars.length).toBeLessThanOrEqual(240);
    expect(bars[0].minutes).toBe(12);
  });
});

describe("labels", () => {
  it("names clients and initials", () => {
    expect(clientLabel("claude-code")).toBe("Claude Code");
    expect(clientLabel("jan-agent")).toBe("Jan Agent");
    expect(clientLabel("something-new")).toBe("something-new");
    expect(initials("Trần Lâm")).toBe("TL");
    expect(initials("ann")).toBe("AN");
    expect(initials("")).toBe("?");
  });
});
