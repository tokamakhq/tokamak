// @vitest-environment jsdom
//
// The URL caps the search at 200 characters. A longer
// input compared untruncated with search.q never matched its own round trip,
// so the debounce rewrote the URL (and raised the spinner) forever.
import { useState } from "react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";

import { validatePeopleSearch, type PeopleSearch } from "@/lib/people-filters";

import type { Person } from "@/services/people-service";

vi.mock("@tanstack/react-router", () => ({
  useNavigate: () => vi.fn(),
}));

vi.mock("@/stores/auth-store", () => ({
  useAuth: (select: (s: { startImpersonation: () => void }) => unknown) =>
    select({ startImpersonation: vi.fn() }),
}));

const person: Person = {
  id: "7",
  email: "ava.chen@example.com",
  name: "Ava Chen",
  object: "user",
  is_admin: false,
  enabled: true,
  created_at: "2026-11-01T00:00:00Z",
  updated_at: "2026-11-01T00:00:00Z",
  last_activity: {},
  login_count: 0,
  usage: { requests: 0, tokens: 0, prompt_tokens: 0, output_tokens: 0, cost_usd: 0, active_days: 0 },
  errors: { total: 0, failed: 0, rate: 0, window_hours: 24 },
  keys: { total: 0, live: 0, known: true },
  live_sessions: 0,
  org_count: 0,
  primary_org_is_personal: false,
  platform_roles: [],
  memberships: [
    { organization_id: 1, public_id: "org_acme", name: "Acme Labs", role: "admin", is_personal: false, is_owner: false },
  ],
  org_teams: [{ id: 11, public_id: "team_eng", name: "Research", path: "Engineering / Research" }],
};

vi.mock("@/services/people-service", () => ({
  peopleService: {
    list: vi.fn(async () => ({ data: [person], total: 1, window: { start: "", end: "" } })),
    stats: vi.fn(async () => ({
      total: 1, active_today: 0, idle_14d: 0, never_requested: 0, never_logged_in: 0, errors_24h: 0,
    })),
    platformRoles: vi.fn(async () => ["owner", "admin", "member"]),
    searchOrganizations: vi.fn(async () => []),
    orgTeams: vi.fn(async () => []),
  },
}));

vi.mock("@/services/admin-service", () => ({ userManagementService: {} }));

import { PeopleDirectory } from "./people-directory";

afterEach(() => {
  cleanup();
  vi.useRealTimers();
});

describe("People search box", () => {
  it("does not rewrite the URL forever when the input is longer than the 200 it holds", async () => {
    const writes: PeopleSearch[] = [];
    function Harness() {
      // Mirrors the router: every write goes through validateSearch.
      // The URL already holds the capped search (a first long paste got here).
      const [search, setSearch] = useState<PeopleSearch>({ q: "a".repeat(200) });
      return (
        <PeopleDirectory
          search={search}
          onSearchChange={(next) => {
            const validated = validatePeopleSearch(next as Record<string, unknown>);
            writes.push(validated);
            setSearch(validated);
          }}
        />
      );
    }
    vi.useFakeTimers();
    render(<Harness />);
    const box = screen.getByPlaceholderText("Search by name, email or username…");
    expect(box.getAttribute("maxlength")).toBe("200");

    // A paste longer than the cap (maxLength does not bind a programmatic change).
    fireEvent.change(box, { target: { value: "a".repeat(250) } });
    for (let i = 0; i < 10; i++) {
      await act(async () => {
        vi.advanceTimersByTime(400);
      });
    }
    // The capped value IS the URL's value: nothing to write, no spinner loop.
    expect(writes.length).toBeLessThanOrEqual(1);
    expect(writes.every((w) => w.q === "a".repeat(200))).toBe(true);
  });
});
