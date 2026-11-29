import { fireEvent, render, screen, within } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import { DigestPanel, SummaryStateNote, summaryStateOf } from "./digest-panel";
import { ByMemberPanel } from "./insights-panels";
import { PersonSheet } from "./person-sheet";
import { SessionSheet } from "./session-sheet";
import { cacheHitRate, formatActive, formatShare, hourProfile, hourShare } from "./format";
import { InsightsFilterBar, matchesPerson } from "./filter-bar";
import { PeopleTable } from "./people-table";
import { SessionDetail } from "./session-detail";
import { LiveNowStrip } from "./insights-workspace";
import { SessionsTable, attributionTitle } from "./sessions-table";
import { createHttpInsightsSource, rethrowSummaryState } from "./source";
import { InsightsSummaryError, type InsightsMemberStats, type InsightsSource, type InsightsSession, type InsightsSessionSummary, type InsightsTimeline } from "./types";

const member = (over: Partial<InsightsMemberStats> = {}): InsightsMemberStats => ({
  user_id: 1, name: "James Dam", email: "james@example.test", team_id: 5, team_name: "Jan", live: true,
  last_seen_at: new Date().toISOString(), sessions: 5, prompts: 37, api_requests: 526, api_errors: 6,
  active_seconds: 5.3 * 3600, wall_seconds: 15.9 * 3600, lines_added: 957, lines_removed: 77, commits: 23, pull_requests: 1,
  reported_cost_usd: "77.02", attributed_cost_usd: "155.91", attribution_overlapping: true, models: ["anthropic/claude-opus-5", "claude-fable-5-1", "claude-opus-4-8"],
  daily_active_seconds: [0, 0, 0, 3600, 9000, 6000, 500], previous_active_seconds: 3.2 * 3600, ...over,
});

describe("insights source (redesign routes)", () => {
  it("mounts the people, series, insights, summary and digest routes on member surfaces", async () => {
    const calls: { url: string; init?: RequestInit }[] = [];
    const fetchJson = async <T,>(url: string, init?: RequestInit): Promise<T> => {
      calls.push({ url, init });
      return {} as T;
    };
    const source = createHttpInsightsSource({ key: "k", title: "Org", base: "https://api.test/v1/admin/active-org/usage/analytics", fetchJson, filterKeys: ["model", "userId", "teamId"], supportsSessions: true });
    const query = { window: { start: "2026-09-11", end: "2026-09-18" }, filters: { userId: "23" } };
    await source.members?.(query, "cost", 420);
    await source.series?.(query, 420);
    await source.insights?.(query);
    await source.sessionSummary?.("abc");
    await source.digest?.(query, 420);
    await source.digest?.(query, 420, true);
    expect(calls[0].url).toBe("https://api.test/v1/admin/active-org/usage/analytics/activity/members?start_date=2026-09-11&end_date=2026-09-18&user_id=23&sort=cost&tz_offset=420");
    expect(calls[1].url).toContain("/activity/series?");
    expect(calls[2].url).toContain("/activity/insights?start_date=2026-09-11&end_date=2026-09-18&user_id=23");
    expect(calls[3].url).toBe("https://api.test/v1/admin/active-org/usage/analytics/sessions/abc/summary");
    expect(calls[4].url).toContain("/activity/digest?");
    expect(calls[4].init?.method).toBeUndefined();
    expect(calls[5].url).toContain("/activity/digest/regenerate?");
    expect(calls[5].init?.method).toBe("POST");
  });

  it("omits them on the platform surface", () => {
    const source = createHttpInsightsSource({ key: "p", title: "Platform", base: "/v1/admin/analytics", fetchJson: async <T,>() => ({}) as T, filterKeys: ["organizationId"], supportsSessions: false });
    expect(source.members).toBeUndefined();
    expect(source.digest).toBeUndefined();
    expect(source.sessionSummary).toBeUndefined();
  });

  it("maps the summary route refusals onto the summary states", () => {
    for (const [input, state] of [
      [{ code: "summaries_unavailable", status: 503 }, "unavailable"],
      [{ code: "summaries_disabled", status: 403 }, "disabled"],
      [{ code: "summary_pending", status: 404 }, "pending"],
      [{ code: "summary_no_prompts", status: 404 }, "no_prompts"],
      [{ status: 404 }, "pending"],
    ] as const) {
      expect(() => rethrowSummaryState(input)).toThrowError(InsightsSummaryError);
      try {
        rethrowSummaryState(input);
      } catch (e) {
        expect(summaryStateOf(e)).toBe(state);
      }
    }
    const other = new Error("boom");
    expect(() => rethrowSummaryState(other)).toThrow(other);
    expect(summaryStateOf(other)).toBeNull();
  });
});

describe("insights format helpers", () => {
  it("formats active time in the unit a manager reads", () => {
    expect(formatActive(0)).toBe("0 min");
    expect(formatActive(31.9)).toBe("32 s");
    expect(formatActive(59 * 60)).toBe("59 min");
    expect(formatActive(16.7 * 3600)).toBe("16.7 h");
    expect(formatActive(250 * 3600)).toBe("250 h");
    expect(formatShare(72, 100)).toBe("72%");
    expect(formatShare(1, 0)).toBe("—");
  });
  it("derives cache hit and hour-of-day shares", () => {
    expect(cacheHitRate({ input: 100, cache_read: 300, cache_creation: 100 })).toBeCloseTo(0.6);
    expect(cacheHitRate({ input: 0, cache_read: 0, cache_creation: 0 })).toBeNull();
    const profile = hourProfile([{ cells: [{ hour: 20, active_minutes: 30 }, { hour: 1, active_minutes: 10 }] }, { cells: [{ hour: 20, active_minutes: 20 }, { hour: 9, active_minutes: 40 }] }]);
    expect(profile[20]).toBe(50);
    expect(profile[9]).toBe(40);
    // 17:00–02:00 wraps midnight: 50 (20h) + 10 (1h) of 100.
    expect(hourShare(profile, 17, 2)).toBeCloseTo(0.6);
    expect(hourShare(new Array(24).fill(0), 17, 2)).toBeNull();
  });
});

describe("PeopleTable", () => {
  it("shows the essentials in Simple and the counters in Advanced", () => {
    const { rerender } = render(<PeopleTable members={[member()]} depth="simple" sort="active" />);
    const simpleHeaders = screen.getAllByRole("columnheader").map((h) => h.textContent);
    expect(simpleHeaders).toEqual(expect.arrayContaining(["Member", "Daily", "Active", "Last seen"]));
    expect(simpleHeaders).not.toContain("Cost");
    expect(screen.getByText("5.3 h")).toBeTruthy();
    expect(screen.getByTestId("insights-sparkline")).toBeTruthy();

    rerender(<PeopleTable members={[member()]} depth="advanced" sort="active" />);
    // Advanced keeps the columns a manager scans; the rest waits behind Details.
    const headers = screen.getAllByRole("columnheader").map((h) => h.textContent);
    expect(headers).toEqual(expect.arrayContaining(["Sessions", "Prompts", "Cost"]));
    expect(headers).not.toContain("Models");
    expect(headers).not.toContain("Errors");
    expect(headers).not.toContain("vs prev");
    // Metered cost, marked as an upper bound, is in the row.
    expect(screen.getByText(/\$155\.91/)).toBeTruthy();
    expect(screen.queryByText("15.9 h")).toBeNull();
    // No Details button without a side panel to open.
    expect(screen.queryByTestId("insights-people-details")).toBeNull();
    // Details hands the person to the side panel, without opening their page.
    const onSelect = vi.fn();
    const onDetails = vi.fn();
    rerender(<PeopleTable members={[member()]} depth="advanced" sort="active" onSelect={onSelect} onDetails={onDetails} />);
    fireEvent.click(screen.getByTestId("insights-people-details"));
    expect(onSelect).not.toHaveBeenCalled();
    expect(onDetails).toHaveBeenCalledWith(expect.objectContaining({ user_id: 1 }));
  });

  it("lists silent roster members under their own tab, and every click opens the person", () => {
    const onSelect = vi.fn();
    render(<PeopleTable members={[member()]} silent={[{ user_id: 9, name: "Selim Arguel", email: "" }, { user_id: 10, name: "", email: "daniel@example.test" }]} depth="simple" sort="active" onSelect={onSelect} />);
    // The table is the default tab; the silent list is not inlined under it.
    expect(screen.queryByTestId("insights-people-silent")).toBeNull();
    expect(screen.getByTestId("insights-people-tab-silent").textContent).toContain("2");
    screen.getByTestId("insights-people-row").click();
    expect(onSelect).toHaveBeenCalledWith(expect.objectContaining({ user_id: 1 }));

    fireEvent.click(screen.getByTestId("insights-people-tab-silent"));
    const silent = screen.getByTestId("insights-people-silent");
    expect(silent.textContent).toContain("2 members sent no telemetry");
    const cards = screen.getAllByTestId("insights-people-silent-row");
    expect(cards.map((c) => c.textContent)).toEqual([expect.stringContaining("Selim Arguel"), expect.stringContaining("daniel@example.test")]);
    within(cards[1]).getByRole("button").click();
    expect(onSelect).toHaveBeenLastCalledWith(expect.objectContaining({ user_id: 10 }));
  });

  it("renders the empty and the working-on states", () => {
    const { rerender } = render(<PeopleTable members={[]} depth="simple" sort="active" />);
    expect(screen.getByText("No sessions in this range.")).toBeTruthy();
    rerender(<PeopleTable members={[member({ working_on: "Fixing the platform aggregate", themes: ["insights aggregate", "ci"] })]} depth="simple" sort="active" workingOn />);
    expect(screen.getByText("Working on")).toBeTruthy();
    expect(screen.getByText("Fixing the platform aggregate")).toBeTruthy();
    expect(screen.getByText("insights aggregate")).toBeTruthy();
    // A member with sessions but no summary yet says so; the column never invents text.
    rerender(<PeopleTable members={[member({ working_on: "", themes: [] })]} depth="simple" sort="active" workingOn />);
    expect(screen.getByTestId("insights-working-on").textContent).toBe("Not summarised yet");
  });
});

describe("DigestPanel", () => {
  const digest = {
    organization_id: 1, scope_kind: "org" as const, scope_id: 0, period: { start_date: "2026-09-11", end_date: "2026-09-18" },
    headline: "Two threads of work.", summary: "Two threads of work.",
    highlights: [
      { title: "Aggregate fix", detail: "Fixed a double count.", who: ["James Dam", "Jan"], days: ["2026-09-17"] },
      { title: "Rollback", detail: "A rollback path.", who: ["Long"], days: ["2026-09-16"] },
    ],
    themes: [{ label: "insights aggregate", sessions: 3 }, { label: "rollback", sessions: 0 }],
    by_day: [
      { date: "2026-09-17", headline: "Aggregate fix.", summary: "Aggregate fix.", bullets: ["Fixed the fold.", "Wrote a failing test."], status: "live" as const, sessions: 2, summarised_sessions: 1, people: 2, prompts: 9, commits: 3, pull_requests: 1, active_seconds: 5400, top_people: [{ name: "Ash", team: "Brain", sessions: 1, active_seconds: 3600 }], teams: ["Brain", "Jan"] },
      { date: "2026-09-16", headline: "Rollback.", summary: "Rollback.", bullets: ["Added the rollback path."], status: "final" as const, sessions: 1, summarised_sessions: 1, people: 1, prompts: 12, commits: 2 },
      { date: "2026-09-15", headline: "", summary: "", bullets: [], status: "unsummarised" as const, sessions: 1, summarised_sessions: 0, people: 1, prompts: 2, commits: 1 },
      { date: "2026-09-14", headline: "", summary: "", bullets: [], status: "pending" as const, sessions: 3, summarised_sessions: 2, people: 2, prompts: 5, commits: 0 },
    ],
    sessions: 7, prompts: 28, summarised_sessions: 4,
    model: "sonnet", generated_at: new Date().toISOString(), fresh: true, warnings: [],
  };
  it("shows the headline, highlights, themes and a one-line-per-day timeline that expands", () => {
    render(<DigestPanel title="This week" digest={digest} depth="simple" onRegenerate={() => undefined} />);
    expect(screen.getByTestId("insights-digest-headline").textContent).toBe("Two threads of work.");
    const highlights = screen.getAllByTestId("insights-digest-highlight");
    expect(highlights).toHaveLength(2);
    expect(highlights[0].textContent).toContain("Aggregate fix");
    expect(highlights[0].textContent).toContain("James Dam");
    expect(within(screen.getByTestId("insights-themes")).getByText("insights aggregate · 3")).toBeTruthy();
    expect(within(screen.getByTestId("insights-themes")).getByText("rollback")).toBeTruthy();
    expect(screen.getByText(/4 of 7 sessions summarised/)).toBeTruthy();
    expect(screen.getByRole("button", { name: /Refresh today/ })).toBeTruthy();
    // One row per day; the two newest start open.
    const days = screen.getAllByTestId("insights-digest-day");
    expect(days).toHaveLength(4);
    expect(days[0].getAttribute("data-status")).toBe("live");
    expect(within(days[0]).getByTestId("insights-digest-day-body").textContent).toContain("2 sessions · 2 people · 9 prompts · 3 commits · 1 PR · 1.5 h active");
    expect(within(days[0]).getByTestId("insights-digest-day-bullets").textContent).toContain("Wrote a failing test.");
    expect(days[0].textContent).toContain("Most active: Ash (Brain) · Teams: Brain, Jan");
    expect(days[0].textContent).toContain("From 1 of 2 sessions with summaries.");
    expect(within(days[1]).getByTestId("insights-digest-day-bullets").textContent).toContain("Added the rollback path.");
    expect(within(days[2]).queryByTestId("insights-digest-day-body")).toBeNull();
    expect(days[2].textContent).toContain("No prompt summaries");
    expect(days[3].textContent).toContain("Being written");
    // A click opens a day; another closes it.
    fireEvent.click(within(days[2]).getByTestId("insights-digest-day-toggle"));
    expect(within(days[2]).getByTestId("insights-digest-day-body").textContent).toContain("1 session");
    fireEvent.click(within(days[0]).getByTestId("insights-digest-day-toggle"));
    expect(within(days[0]).queryByTestId("insights-digest-day-body")).toBeNull();
    expect(screen.queryByTestId("insights-digest-days-toggle")).toBeNull();
  });
  it("always shows every highlight, and a long range's older days behind Show all", () => {
    const many = { ...digest, highlights: [1, 2, 3, 4, 5].map((i) => ({ title: `Thread ${i}`, detail: "", who: [], days: [] })), by_day: Array.from({ length: 10 }, (_, i) => ({ ...digest.by_day[1], date: `2026-09-${String(20 - i).padStart(2, "0")}` })) };
    render(<DigestPanel title="t" digest={many} />);
    expect(screen.getAllByTestId("insights-digest-highlight")).toHaveLength(5);
    expect(screen.queryByTestId("insights-digest-highlights-toggle")).toBeNull();
    expect(screen.getAllByTestId("insights-digest-day")).toHaveLength(7);
    fireEvent.click(screen.getByTestId("insights-digest-days-toggle"));
    expect(screen.getAllByTestId("insights-digest-day")).toHaveLength(10);
  });
  it("opens the newest day with text too when the two newest have none", () => {
    const blank = { ...digest.by_day[2], headline: "", summary: "" };
    render(<DigestPanel title="t" digest={{ ...digest, by_day: [{ ...blank, date: "2026-09-17" }, { ...blank, date: "2026-09-16" }, { ...digest.by_day[1], date: "2026-09-15" }, { ...digest.by_day[1], date: "2026-09-14", headline: "Older.", summary: "Older." }] }} />);
    const days = screen.getAllByTestId("insights-digest-day");
    expect(days.map((d) => Boolean(within(d).queryByTestId("insights-digest-day-body")))).toEqual([true, true, true, false]);
  });
  it("renders a digest from an older server: a paragraph and plain day lines", () => {
    const old = { ...digest, headline: undefined, highlights: undefined, summary: "A paragraph.", by_day: [{ date: "2026-09-17", summary: "Aggregate fix.", sessions: 2, prompts: 9, commits: 3 }] };
    render(<DigestPanel title="t" digest={old} depth="simple" />);
    expect(screen.getByTestId("insights-digest-headline").textContent).toBe("A paragraph.");
    expect(screen.queryByTestId("insights-digest-highlights")).toBeNull();
    expect(screen.getByTestId("insights-digest-day").getAttribute("data-status")).toBe("final");
  });
  it("keeps the counters and says why when the text could not be written", () => {
    const { rerender } = render(<DigestPanel title="t" digest={{ ...digest, headline: "", summary: "", highlights: [], stale: true, error: "The digest could not be generated right now; the counters below are current.", by_day: digest.by_day.map((d) => ({ ...d, headline: "", summary: "", bullets: [], status: d.status === "unsummarised" ? d.status : ("failed" as const) })) }} />);
    expect(screen.getByTestId("insights-digest-error").textContent).toContain("could not be generated");
    expect(screen.queryByTestId("insights-digest-headline")).toBeNull();
    expect(screen.getAllByTestId("insights-digest-day")[0].textContent).toContain("Could not be written");
    rerender(<DigestPanel title="t" digest={{ ...digest, stale: true }} />);
    expect(screen.getByTestId("insights-digest-stale")).toBeTruthy();
    expect(screen.getByTestId("insights-digest-headline")).toBeTruthy();
  });
  it("says it is writing the digest while the first read runs, and keeps the old text while a refresh runs", () => {
    const { rerender } = render(<DigestPanel title="t" digest={undefined} loading />);
    expect(screen.getByTestId("insights-digest-loading").textContent).toContain("Writing the digest for this period");
    // A refresh with an earlier digest on screen: the text stays, a status line appears.
    rerender(<DigestPanel title="t" digest={digest} fetching onRegenerate={() => undefined} />);
    expect(screen.getByText("Two threads of work.")).toBeTruthy();
    expect(screen.getByTestId("insights-digest-refreshing").textContent).toContain("Updating the digest");
    expect((screen.getByRole("button", { name: /Refresh today/ }) as HTMLButtonElement).disabled).toBe(true);
    rerender(<DigestPanel title="t" digest={digest} regenerating onRegenerate={() => undefined} />);
    expect(screen.getByTestId("insights-digest-refreshing").textContent).toContain("Rewriting today");
    rerender(<DigestPanel title="t" digest={digest} />);
    expect(screen.queryByTestId("insights-digest-refreshing")).toBeNull();
  });
  it("explains each no-text state", () => {
    const { rerender } = render(<DigestPanel title="t" digest={undefined} error={new InsightsSummaryError("disabled", "off")} />);
    expect(screen.getByTestId("insights-summary-disabled")).toBeTruthy();
    rerender(<DigestPanel title="t" digest={undefined} error={new InsightsSummaryError("unavailable", "no model")} />);
    expect(screen.getByTestId("insights-summary-unavailable").textContent).toContain("Internal model");
    rerender(<DigestPanel title="t" digest={{ ...digest, headline: "", summary: "", highlights: [], summarised_sessions: 0, by_day: [{ ...digest.by_day[2] }] }} />);
    expect(screen.getByTestId("insights-summary-pending")).toBeTruthy();
    render(<SummaryStateNote state="pending" />);
  });
});

const session = (over: Partial<InsightsSession> = {}): InsightsSession => ({
  id: "s", user_id: 1, user_name: "James Dam", user_email: "", team_id: null, client: "claude-code", session_ref: "8e1f7cd5",
  started_at: "2026-09-17T22:03:00Z", last_seen_at: "2026-09-18T00:17:00Z", live: false, duration_seconds: 8040, models: ["opus-5"],
  prompts: 9, api_requests: 131, api_errors: 1, tool_results: 40, tool_decisions: 40, lines_added: 61, lines_removed: 12, commits: 3, pull_requests: 1,
  reported_input_tokens: 1200, reported_output_tokens: 340, reported_cache_read_tokens: 9000, reported_cache_creation_tokens: 800, reported_cost_usd: "13.9",
  active_seconds: 8040, events: 300, source: "mixed", link_quality: "session", launch_id: "0f3c2b1a9d8e4f5a8b7c6d5e4f3a2b1c",
  metered_requests: 131, metered_input_tokens: 1250, metered_output_tokens: 355, metered_cache_read_tokens: 9100, metered_cache_creation_tokens: 810, metered_cost_usd: "14.20",
  attribution: { method: "session", requests: 131, tokens: 11515, usage_cost_usd: "14.20", overlapping: false },
  ...over,
});

describe("SessionsTable", () => {
  it("opens the person from the member cell and the session only from Details", () => {
    const onSelect = vi.fn();
    const onMemberSelect = vi.fn();
    render(<SessionsTable sessions={[session()]} onSelect={onSelect} onMemberSelect={onMemberSelect} />);
    const row = screen.getByTestId("insights-session-row");
    row.click();
    expect(onSelect).not.toHaveBeenCalled();
    within(row).getByTestId("insights-session-member").click();
    expect(onMemberSelect).toHaveBeenCalledWith(expect.objectContaining({ user_id: session().user_id }));
    expect(onSelect).not.toHaveBeenCalled();
    within(row).getByTestId("insights-session-details").click();
    expect(onSelect).toHaveBeenCalledWith(expect.objectContaining({ id: session().id }));
  });

  it("shows the metered cost with its link tier, and the request-derived badge only on api sessions", () => {
    render(<SessionsTable sessions={[session(), session({ id: "api", source: "api", link_quality: "request", client: "codex-cli", attribution: { method: "request", requests: 12, tokens: 900, usage_cost_usd: "0.42", overlapping: false }, metered_requests: 12, metered_cost_usd: "0.42" })]} />);
    const rows = screen.getAllByTestId("insights-session-row");
    expect(rows).toHaveLength(2);
    expect(within(rows[0]).queryByTestId("insights-source-badge")).toBeNull();
    expect(within(rows[0]).getByText(/\$14\.20/).textContent).toContain("metered");
    const badge = within(rows[1]).getByTestId("insights-source-badge");
    expect(badge.textContent).toBe("request-derived");
    expect(badge.getAttribute("title")).toContain("no client telemetry was received");
    expect(within(rows[1]).getByText(/\$0\.42/).textContent).toContain("metered");
  });

  it("explains each link tier in the cost tooltip and falls back to the client figure when nothing linked", () => {
    expect(attributionTitle(session({ link_quality: "request", attribution: { method: "request", requests: 131, tokens: 11515, usage_cost_usd: "14.20", overlapping: false } }))).toContain("joined on the upstream request id");
    expect(attributionTitle(session())).toContain("joined on the client session id the agent sent with its requests");
    expect(attributionTitle(session({ link_quality: "launch" }))).toContain("joined on the launch id from tokamak launch");
    const window = attributionTitle(session({ link_quality: "window", attribution: { method: "window", requests: 131, tokens: 11515, usage_cost_usd: "14.20", overlapping: true } }));
    expect(window).toContain("matched by owner, key and time window");
    expect(window).toContain("upper bound");
    const none = attributionTitle(session({ link_quality: "none", metered_requests: 0, metered_cost_usd: "0", attribution: { method: "none", requests: 0, tokens: 0, usage_cost_usd: "0", overlapping: false } }));
    expect(none).toContain("No metered requests were found");
    expect(none).toContain("$13.90");
    render(<SessionsTable sessions={[session({ link_quality: "none", metered_requests: 0, metered_cost_usd: "0", attribution: { method: "none", requests: 0, tokens: 0, usage_cost_usd: "0", overlapping: false } })]} />);
    expect(screen.getByText(/\$13\.90/).textContent).toContain("client-reported");
  });
});

describe("name search", () => {
  it("hides non-matching people and sessions without changing the headline counts", () => {
    render(<PeopleTable members={[member(), member({ user_id: 2, name: "Ashley Tran", email: "ashley@example.test" })]} silent={[{ user_id: 9, name: "Selim Arguel", email: "" }]} depth="simple" sort="active" search="ash" />);
    expect(screen.getAllByTestId("insights-people-row")).toHaveLength(1);
    expect(screen.getByText("Ashley Tran")).toBeTruthy();
    fireEvent.click(screen.getByTestId("insights-people-tab-silent"));
    expect(screen.getByTestId("insights-people-silent").textContent).toContain("1 member sent no telemetry");
    expect(screen.getByText("Nobody here matches the search.")).toBeTruthy();
  });
  it("matches on email too", () => {
    expect(matchesPerson("EXAMPLE.test", { name: "x", email: "a@example.test" })).toBe(true);
    expect(matchesPerson("zed", { name: "James", email: "j@e.t" })).toBe(false);
    expect(matchesPerson("  ", { name: "" })).toBe(true);
  });
});

describe("InsightsFilterBar", () => {
  it("offers only the keys the surface honours and clears the three narrowing filters", () => {
    const onFilterChange = vi.fn();
    const onClear = vi.fn();
    render(<InsightsFilterBar filters={{ model: "opus-5", client: "codex-cli" }} keys={["model", "client"]} models={[{ value: "opus-5", label: "opus-5", count: 3 }]} clients={[{ value: "codex-cli", label: "codex-cli", count: 1 }]} onFilterChange={onFilterChange} onClear={onClear} />);
    expect(screen.getByTestId("insights-filter-model")).toBeTruthy();
    expect(screen.getByTestId("insights-filter-client").textContent).toContain("Codex CLI");
    expect(screen.queryByTestId("insights-filter-team")).toBeNull();
    expect(screen.queryByTestId("insights-filter-search")).toBeNull();
    fireEvent.click(screen.getByTestId("insights-filter-clear"));
    expect(onClear).toHaveBeenCalled();
  });
});

describe("LiveNowStrip", () => {
  it("opens the person from the card and the session only from Details", () => {
    const onSelect = vi.fn();
    const onMemberSelect = vi.fn();
    render(<LiveNowStrip sessions={[session({ live: true })]} onSelect={onSelect} onMemberSelect={onMemberSelect} />);
    const card = screen.getByTestId("insights-live-card");
    fireEvent.click(within(card).getByTitle("Open James Dam's page"));
    expect(onMemberSelect).toHaveBeenCalledWith(expect.objectContaining({ user_id: 1 }));
    expect(onSelect).not.toHaveBeenCalled();
    fireEvent.click(within(card).getByTestId("insights-session-details"));
    expect(onSelect).toHaveBeenCalledWith(expect.objectContaining({ id: "s" }));
  });
});

describe("SessionDetail", () => {
  const timeline: InsightsTimeline = {
    session: session(),
    buckets: [{ minute: "2026-09-17T22:04:00Z", prompts: 1, api_requests: 3, api_errors: 0, tool_results: 2, events: 6 }],
    warnings: [],
  };
  const summary: InsightsSessionSummary = {
    session_id: "s", organization_id: 1, user_id: 1, summary: "Fixed a double count.", themes: ["insights aggregate"],
    requests: [
      { at: "2026-09-17T22:04:00Z", summary: "Asked why the aggregate double counts.", tools: { Read: 6, Grep: 4 }, outcome: "no edits" },
      { at: "2026-09-17T22:41:00Z", summary: "Asked for the fix.", tools: { Edit: 3, Bash: 4 }, outcome: "tests green" },
    ],
    prompts_covered: 2, prompts_pending: 1, model: "sonnet", generated_at: "2026-09-18T00:20:00Z", warnings: [],
  };
  it("lists one line per request with tools, and the tool mix only in Advanced", () => {
    const { rerender } = render(<SessionDetail timeline={timeline} summary={summary} depth="simple" />);
    expect(screen.getByText("Fixed a double count.")).toBeTruthy();
    const requests = screen.getByTestId("insights-session-requests");
    expect(within(requests).getAllByRole("listitem")).toHaveLength(2);
    expect(within(requests).getByText("Read ×6")).toBeTruthy();
    expect(within(requests).getByText("tests green")).toBeTruthy();
    expect(screen.getByText(/1 newer prompts not yet summarised/)).toBeTruthy();
    expect(screen.queryByTestId("insights-bar-list")).toBeNull();
    rerender(<SessionDetail timeline={timeline} summary={summary} depth="advanced" />);
    expect(screen.getByTestId("insights-bar-list").textContent).toContain("Read");
  });
  it("labels the metered figures apart from the client-reported ones and badges request-derived sessions", () => {
    const { rerender } = render(<SessionDetail timeline={timeline} />);
    expect(screen.getByTestId("insights-session-cost").textContent).toBe("Metered cost $14.20");
    expect(screen.queryByTestId("insights-source-badge")).toBeNull();
    const metered = screen.getByTestId("insights-session-tokens-metered");
    expect(metered.textContent).toContain("Metered by the gateway");
    expect(metered.textContent).toContain("linked by session id");
    expect(within(metered).getByText("1,250")).toBeTruthy();
    expect(within(metered).getByText("9,100")).toBeTruthy();
    const reported = screen.getByTestId("insights-session-tokens-reported");
    expect(reported.textContent).toContain("Client-reported");
    expect(within(reported).getByText("1,200")).toBeTruthy();
    expect(within(reported).getByText("$13.90")).toBeTruthy();

    rerender(<SessionDetail timeline={{ ...timeline, session: session({ source: "api", link_quality: "request", attribution: { method: "request", requests: 131, tokens: 11515, usage_cost_usd: "14.20", overlapping: false } }) }} />);
    expect(screen.getByTestId("insights-source-badge").textContent).toBe("request-derived");
    expect(screen.getByTestId("insights-session-tokens-metered").textContent).toContain("linked by request id");

    rerender(<SessionDetail timeline={{ ...timeline, session: session({ link_quality: "none", metered_requests: 0, metered_input_tokens: 0, metered_output_tokens: 0, metered_cache_read_tokens: 0, metered_cache_creation_tokens: 0, metered_cost_usd: "0", attribution: { method: "none", requests: 0, tokens: 0, usage_cost_usd: "0", overlapping: false } }) }} />);
    expect(screen.getByTestId("insights-session-cost").textContent).toBe("Cost $13.90 client-reported");
    expect(screen.getByTestId("insights-session-tokens-metered").textContent).toContain("no metered requests linked");
  });

  it("shows the pending note instead of an empty summary, and the counts-only footnote when summaries are off", () => {
    const { rerender } = render(<SessionDetail timeline={timeline} summaryError={new InsightsSummaryError("pending", "none")} />);
    expect(screen.getByTestId("insights-summary-pending")).toBeTruthy();
    rerender(<SessionDetail timeline={timeline} />);
    expect(screen.getByText(/Prompt text and tool arguments are never stored/)).toBeTruthy();
  });
});

describe("side panels", () => {
  it("steps through the sessions it was opened from, by button and by j/k", () => {
    const onSelect = vi.fn();
    const list = [session({ id: "a", user_name: "James Dam" }), session({ id: "b", user_name: "Ash" }), session({ id: "c", user_name: "Long" })];
    render(<SessionSheet sessionId="b" sessions={list} timeline={undefined} depth="simple" onSelect={onSelect} />);
    const sheet = screen.getByTestId("insights-session-sheet");
    // The row names the panel before the timeline arrives.
    expect(within(sheet).getByText("Ash")).toBeTruthy();
    expect(sheet.textContent).toContain("2 / 3");
    fireEvent.click(screen.getByTestId("insights-session-newer"));
    expect(onSelect).toHaveBeenLastCalledWith("a");
    fireEvent.click(screen.getByTestId("insights-session-older"));
    expect(onSelect).toHaveBeenLastCalledWith("c");
    fireEvent.keyDown(sheet, { key: "j" });
    expect(onSelect).toHaveBeenLastCalledWith("c");
    fireEvent.keyDown(sheet, { key: "k" });
    expect(onSelect).toHaveBeenLastCalledWith("a");
    fireEvent.keyDown(sheet, { key: "Escape" });
    expect(onSelect).toHaveBeenLastCalledWith(undefined);
  });
  it("shows a person's figures, what they work on and their latest sessions", async () => {
    const onOpenSession = vi.fn();
    const onOpenPage = vi.fn();
    const calls: unknown[] = [];
    const source = {
      key: "test-person-sheet", title: "Acme", filterKeys: [],
      sessions: async (q: unknown) => { calls.push(q); return { period: { start_date: "", end_date: "" }, sessions: [session({ id: "x", repository: "tokamakhq/tokamak" })], total: 12, next_offset: null, warnings: [] }; },
    } as unknown as InsightsSource;
    render(<PersonSheet member={member({ working_on: "Fixing the aggregate.", themes: ["aggregate"] })} source={source} query={{ window: { start: "2026-09-18", end: "2026-09-24" }, filters: { teamId: "5" } }} onClose={() => undefined} onOpenPage={onOpenPage} onOpenSession={onOpenSession} />);
    const facts = screen.getByTestId("insights-person-facts");
    expect(facts.textContent).toContain("15.9 h");
    expect(facts.textContent).toContain("+957 −77");
    expect(facts.textContent).toContain("▲ 66%");
    expect(facts.textContent).toContain("$155.91");
    expect(screen.getByText("Fixing the aggregate.")).toBeTruthy();
    const rows = await screen.findByTestId("insights-person-sessions");
    // Read with the page's filters plus the person's id.
    expect(calls[0]).toEqual({ window: { start: "2026-09-18", end: "2026-09-24" }, filters: { teamId: "5", userId: "1" } });
    fireEvent.click(within(rows).getByText(/tokamakhq\/tokamak/));
    expect(onOpenSession).toHaveBeenCalledWith(expect.objectContaining({ id: "x" }));
    fireEvent.click(screen.getByText(/All 12 sessions/));
    fireEvent.click(screen.getByTestId("insights-person-open-page"));
    expect(onOpenPage).toHaveBeenCalledTimes(2);
  });
});

describe("ByMemberPanel", () => {
  it("ranks people by active time, shows ten, and opens one on click", () => {
    const onMemberClick = vi.fn();
    const people = Array.from({ length: 12 }, (_, i) => member({ user_id: i + 1, name: `P${i + 1}`, active_seconds: (i + 1) * 600, team_name: i % 2 ? "Brain" : "" }));
    render(<ByMemberPanel members={people} depth="advanced" onMemberClick={onMemberClick} />);
    const panel = screen.getByTestId("insights-by-member");
    expect(panel.textContent).toContain("P12");
    expect(panel.textContent).not.toContain("P2Brain");
    expect(panel.textContent?.indexOf("P12")).toBeLessThan(panel.textContent?.indexOf("P11") ?? 0);
    expect(panel.textContent).toContain("No team");
    fireEvent.click(screen.getByTestId("insights-by-member-toggle"));
    expect(panel.textContent).toContain("P1");
    fireEvent.click(within(panel).getByText("P12"));
    expect(onMemberClick).toHaveBeenCalledWith(expect.objectContaining({ user_id: 12 }));
  });
});
